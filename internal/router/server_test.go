package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func conn(id, url, kind string, extra map[string]any) *pluginv1.RouterConnection {
	cfg := map[string]any{"service_kind": kind}
	for k, v := range extra {
		cfg[k] = v
	}
	st, _ := structpb.NewStruct(cfg)
	return &pluginv1.RouterConnection{Id: id, BaseUrl: url, ApiKey: "test-key", Config: st}
}

func fulfill(t *testing.T, s *Server, mediaType string, ids map[string]string, conns ...*pluginv1.RouterConnection) *pluginv1.FulfillResponse {
	t.Helper()
	resp, err := s.Fulfill(t.Context(), &pluginv1.FulfillRequest{
		Request:     &pluginv1.RequestDescriptor{MediaType: mediaType, Title: "Example", ExternalIds: ids},
		Connections: conns,
		Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func check(t *testing.T, s *Server, c *pluginv1.RouterConnection, extID string) *pluginv1.TargetStatus {
	t.Helper()
	resp, err := s.CheckStatus(t.Context(), &pluginv1.CheckStatusRequest{
		Connections: []*pluginv1.RouterConnection{c},
		Targets:     []*pluginv1.TargetRef{{ConnectionId: c.GetId(), Quality: "1080p", ExternalId: extID}},
	})
	if err != nil || len(resp.GetStatuses()) != 1 {
		t.Fatalf("CheckStatus err=%v statuses=%+v", err, resp.GetStatuses())
	}
	return resp.GetStatuses()[0]
}

func TestRadarrFulfillAndHonestStatus(t *testing.T) {
	queue := `{"records":[]}`
	movie := map[string]any{"id": 7, "title": "Example", "monitored": true, "hasFile": false, "added": time.Now().UTC().Format(time.RFC3339)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/movie", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[]`)) })
	mux.HandleFunc("GET /api/v3/rootfolder", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[{"path":"/movies"}]`)) })
	mux.HandleFunc("GET /api/v3/qualityprofile", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[{"id":4,"name":"HD"}]`)) })
	mux.HandleFunc("POST /api/v3/movie", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["rootFolderPath"] != "/movies" || body["qualityProfileId"] != float64(4) || body["monitored"] != true {
			t.Errorf("add body = %v", body)
		}
		json.NewEncoder(w).Encode(movie)
	})
	mux.HandleFunc("GET /api/v3/movie/7", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(movie) })
	mux.HandleFunc("GET /api/v3/queue", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(queue)) })
	ts := httptest.NewServer(mux)
	defer ts.Close()
	s := New()
	c := conn("radarr1", ts.URL, "radarr", nil)

	resp := fulfill(t, s, "movie", map[string]string{"tmdb": "604"}, c)
	if len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetExternalId() != "7" {
		t.Fatalf("fulfill = %+v msg=%q", resp.GetTargets(), resp.GetMessage())
	}
	if resp.GetTargets()[0].GetStatus() == "downloading" {
		t.Fatal("freshly added monitored movie must not be downloading")
	}

	// Monitored, empty queue: queued + Searching, never downloading.
	st := check(t, s, c, "7")
	if st.GetStatus() != "queued" || st.GetWording().GetLabel() != "Searching" {
		t.Fatalf("empty-queue status = %q wording=%+v", st.GetStatus(), st.GetWording())
	}
	// Queue actually downloading: downloading + progress.
	queue = `{"records":[{"status":"downloading","trackedDownloadState":"downloading","trackedDownloadStatus":"ok","size":1000,"sizeleft":250}]}`
	st = check(t, s, c, "7")
	if st.GetStatus() != "downloading" || st.GetWording().GetLabel() != "Downloading" || st.GetProgress().GetBytesLeft() != 250 {
		t.Fatalf("downloading status = %+v progress=%+v", st, st.GetProgress())
	}
	// Importing: Getting it ready.
	queue = `{"records":[{"status":"completed","trackedDownloadState":"importing","size":1000,"sizeleft":0}]}`
	st = check(t, s, c, "7")
	if st.GetWording().GetLabel() != "Getting it ready" {
		t.Fatalf("importing wording = %+v", st.GetWording())
	}
	// Has file: completed.
	movie["hasFile"] = true
	st = check(t, s, c, "7")
	if st.GetStatus() != "completed" {
		t.Fatalf("hasFile status = %q", st.GetStatus())
	}
}

func TestSonarrRequiresTVDBAndPartialEpisodes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/series/9", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":9,"monitored":true,"added":"` + time.Now().UTC().Format(time.RFC3339) + `","statistics":{"episodeCount":4,"episodeFileCount":2}}`))
	})
	mux.HandleFunc("GET /api/v3/queue", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"records":[]}`)) })
	ts := httptest.NewServer(mux)
	defer ts.Close()
	s := New()
	c := conn("sonarr1", ts.URL, "sonarr", nil)

	resp := fulfill(t, s, "series", map[string]string{"tmdb": "123"}, c)
	if len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetStatus() != "failed" ||
		!strings.Contains(resp.GetTargets()[0].GetMessage(), "TVDB") {
		t.Fatalf("tmdb-only sonarr fulfill = %+v", resp.GetTargets())
	}
	st := check(t, s, c, "9")
	if st.GetStatus() != "queued" || !strings.Contains(st.GetWording().GetDetail(), "2 of 4 episodes") {
		t.Fatalf("partial series status = %+v wording=%+v", st, st.GetWording())
	}
}

func TestSeerrFulfillConflictAndStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/request", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"already requested"}`, http.StatusConflict)
	})
	mux.HandleFunc("GET /api/v1/request", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"results":[{"id":42,"status":2,"is4k":false,"createdAt":"` + time.Now().UTC().Format(time.RFC3339) + `","media":{"mediaType":"movie","tmdbId":604,"status":3,"downloadStatus":[]}}]}`))
	})
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"version":"1.0"}`)) })
	ts := httptest.NewServer(mux)
	defer ts.Close()
	s := New()
	c := conn("seerr1", ts.URL, "seerr", nil)

	resp := fulfill(t, s, "movie", map[string]string{"tmdb": "604"}, c)
	tgt := resp.GetTargets()[0]
	if tgt.GetExternalId() != "42" || tgt.GetStatus() != "queued" || tgt.GetWording().GetLabel() != "Waiting in line" {
		t.Fatalf("seerr conflict target = %+v wording=%+v", tgt, tgt.GetWording())
	}
	tc, _ := s.TestConnection(t.Context(), &pluginv1.TestConnectionRequest{Connection: c})
	if !tc.GetOk() {
		t.Fatalf("TestConnection = %+v", tc)
	}
}

func TestRoutingAndValidate(t *testing.T) {
	s := New()
	radarr := conn("r", "http://localhost:7878", "radarr", nil)
	// Series request with only a Radarr connection: no targets, clear message.
	resp := fulfill(t, s, "series", map[string]string{"tvdb": "1"}, radarr)
	if len(resp.GetTargets()) != 0 || resp.GetMessage() == "" {
		t.Fatalf("misrouted fulfill = %+v", resp)
	}
	bad := conn("x", "http://localhost", "", nil)
	v, _ := s.Validate(t.Context(), &pluginv1.ValidateRequest{Connection: bad})
	if v.GetFieldErrors()["service_kind"] == "" {
		t.Fatalf("validate = %+v", v)
	}
}
