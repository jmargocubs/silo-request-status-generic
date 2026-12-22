// Command request-status-generic is a standalone Silo request_router.v1
// plugin for Sonarr / Radarr / Seerr servers, with plain-language request
// status. It stores no credentials: Silo passes each connection's base URL
// and API key per call.
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/requeststatus/silo-request-status-generic/internal/router"
)

var version = "0.1.0"

//go:embed manifest.json
var manifestJSON []byte

func main() {
	runtime.ServeManifest(manifestJSON, version, runtime.CapabilityServers{
		RequestRouter: router.New(),
	})
}
