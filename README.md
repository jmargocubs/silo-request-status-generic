# Request Status (Generic) — Silo plugin

Honest, plain-language request status for Silo servers that fulfil requests
through **Sonarr, Radarr, or Seerr/Overseerr**.

Your users stop asking "it says Downloading, is it actually downloading?" —
because **Downloading is only shown when something is actually downloading**,
never for a title that is merely monitored or waiting in a queue.

## What users see

| Stage | Means |
|---|---|
| 🕐 **Waiting in line** | Accepted, in the queue, nothing started yet. Nothing for the user to do. |
| 🔎 **Searching** | Looking for a good copy. Can take a while for older titles. |
| ⬇️ **Downloading** | Actually downloading now (with progress when the backend reports it). |
| 🛠️ **Getting it ready** | Downloaded, being imported into the library. |
| ✅ **Ready to watch** | In the library. Tap to play. |
| 🌱 **Still looking** | No good copy found yet; searching continues automatically. No need to re-request. |
| ⚠️ **Needs attention** | Something failed or is blocked; the server owner should take a look. |

Silo still draws its own request track (requested → approved → *Getting your
title* → in library) and may show its own "Processing" label — plugins can't
replace that. This plugin supplies the honest stage label + one-line
explanation underneath it, per request.

## What it does

- Routes Silo requests to your existing backend: movies → Radarr or Seerr,
  series → Sonarr or Seerr. One connection per backend instance.
- Radarr: adds the movie monitored (TMDB id), optional immediate search.
  Sonarr: adds the series monitored, all seasons (TVDB id), optional
  immediate search for missing episodes. Seerr: creates the request
  (TMDB id, all seasons for TV) and tracks it, including already-requested
  titles.
- Tracks status from the backend queue + library state and reports the
  stages above, with download progress (bytes left, ETA) when available.
- Stores no credentials: Silo passes each connection's URL + API key to the
  plugin per call, the standard Silo plugin model.

## What it doesn't do

- It does not replace Sonarr/Radarr/Seerr, manage indexers/download clients,
  or change your quality profiles. Root folder / quality profile default to
  the first ones configured in Radarr/Sonarr unless you pick others.
- Sonarr needs a TVDB id. If a series request only carries a TMDB id, use a
  Seerr connection for series (or it will fail with a clear message).
- 4K: a connection only receives 2160p requests if you tick "handles 4K" —
  point that at your 4K instance/profile.
- Notifications are Silo's job, not the plugin's.

## Install

1. Download the zip for your server's architecture
   (`request-status-generic-0.1.0-linux-amd64.zip` for most PCs/servers,
   `...-linux-arm64.zip` for Raspberry Pi / ARM boards).
2. In Silo: **Admin → Plugins → Catalog → Install from a file** → upload the zip.
3. **Admin → Requests → Integrations → add a Request Status (Generic)
   connection** for each backend you use:
   - **Service**: Radarr (movies), Sonarr (series), or Seerr/Overseerr (both).
   - **Base URL**: e.g. `http://192.168.1.10:7878` (Radarr), `:8989`
     (Sonarr), `:5055` (Seerr). Use an address reachable *from the Silo
     server* (Docker service name / LAN IP, not `localhost` unless Silo runs
     on the same host network).
   - **API key**: Radarr/Sonarr → Settings → General → API Key.
     Seerr → Settings → General → API Key.
   - Optional: root folder, quality profile, search-on-add, 4K flag.
   - Use **Test connection** before saving.
4. Point your Silo **request routes** at the new connections (movies →
   Radarr/Seerr, series → Sonarr/Seerr). Existing integrations stay in place
   until you remove them, so you can switch back anytime.

## Uninstall / rollback

Point routes back to your previous integration, then remove the plugin in
Admin → Plugins. Requests already fulfilled keep their backend entries;
nothing is deleted from Sonarr/Radarr/Seerr.

## Building from source

Go 1.26+. `go test ./...`, then
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o plugin .` and zip
`plugin` + `manifest.json` (set `checksum` in the packaged manifest to the
SHA-256 of the `plugin` binary). MIT licensed.
