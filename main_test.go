package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestManifestValidates(t *testing.T) {
	m, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("manifest.Load: %v", err)
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatalf("manifest.Validate: %v", err)
	}
	if m.GetPluginId() != "requeststatus.generic" {
		t.Fatalf("PluginId = %q", m.GetPluginId())
	}
	if len(m.GetCapabilities()) != 1 || m.GetCapabilities()[0].GetType() != "request_router.v1" {
		t.Fatalf("capabilities = %+v", m.GetCapabilities())
	}
}

func TestGRPCHandshakeAndRPCs(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "plugin")
	build := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/system/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "k" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"version": "5.0", "appName": "Radarr"})
	})
	mux.HandleFunc("GET /api/v3/movie", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"id":7,"monitored":true,"hasFile":true}]`))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  runtime.HandshakeConfig(),
		Plugins:          runtime.DefaultPluginSet(runtime.CapabilityServers{}),
		Cmd:              exec.Command(binPath),
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
	})
	defer client.Kill()
	rpcClient, err := client.Client()
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	raw, err := rpcClient.Dispense("silo")
	if err != nil {
		t.Fatal(err)
	}
	sc := raw.(*runtime.Client)
	mResp, err := sc.Runtime().GetManifest(t.Context(), &pluginv1.GetManifestRequest{})
	if err != nil || mResp.GetManifest().GetPluginId() != "requeststatus.generic" {
		t.Fatalf("GetManifest err=%v id=%q", err, mResp.GetManifest().GetPluginId())
	}
	cfg, _ := structpb.NewStruct(map[string]any{"service_kind": "radarr"})
	conn := &pluginv1.RouterConnection{Id: "r1", BaseUrl: ts.URL, ApiKey: "k", Config: cfg}
	tc, err := sc.RequestRouter().TestConnection(t.Context(), &pluginv1.TestConnectionRequest{Connection: conn})
	if err != nil || !tc.GetOk() {
		t.Fatalf("TestConnection ok=%v msg=%q err=%v", tc.GetOk(), tc.GetMessage(), err)
	}
	ful, err := sc.RequestRouter().Fulfill(t.Context(), &pluginv1.FulfillRequest{
		Request:     &pluginv1.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "604"}},
		Connections: []*pluginv1.RouterConnection{conn},
		Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}},
	})
	if err != nil || len(ful.GetTargets()) != 1 || ful.GetTargets()[0].GetStatus() != "completed" {
		t.Fatalf("Fulfill err=%v targets=%+v", err, ful.GetTargets())
	}
}
