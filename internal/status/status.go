// Package status is the shared plain-language request-status language for Silo
// request-router plugins. Every backend (Sonarr/Radarr, Seerr,
// generic) maps its own states onto these seven stages so users see the same
// honest words no matter what fulfils the request.
//
// Silo host contract (silo-plugin-sdk v0.40.0, request_router.proto):
//   - Host-normalized target status is only queued|downloading|completed|failed.
//   - A plugin may attach per-target RequestStatusWording (label <=24 runes,
//     detail <=140 runes, single line) while status is queued or downloading;
//     it replaces the manifest wording for that status in clients.
//   - Manifest RequestRouterWording names the router step + queued/downloading
//     defaults. Clients draw requested -> approved -> router step -> in library.
//   - DownloadProgress.phase is queued|downloading|paused|stalled|importing|
//     import_blocked; unknown phases are treated as downloading by hosts.
//
// Therefore the seven stages are expressed as (host status, wording, phase):
// never report host status "downloading" unless bytes are actually moving or
// the title is being imported.
package status

import (
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Stage is one of the seven plain-language request stages.
type Stage string

const (
	WaitingInLine  Stage = "waiting_in_line"
	Searching      Stage = "searching"
	Downloading    Stage = "downloading"
	GettingReady   Stage = "getting_ready"
	ReadyToWatch   Stage = "ready_to_watch"
	StillLooking   Stage = "still_looking"
	NeedsAttention Stage = "needs_attention"
)

// Presentation is how a stage is reported to the Silo host.
type Presentation struct {
	Stage      Stage
	HostStatus string // queued | downloading | completed | failed
	Label      string // <=24 runes
	Detail     string // <=140 runes, one sentence
	Phase      string // DownloadProgress phase, "" for none
}

// Wording returns the per-target wording, or nil when the host's own words
// should stand (completed/failed: wording is only honoured while queued or
// downloading).
func (p Presentation) Wording() *pluginv1.RequestStatusWording {
	if p.HostStatus != "queued" && p.HostStatus != "downloading" {
		return nil
	}
	return &pluginv1.RequestStatusWording{Label: p.Label, Detail: p.Detail}
}

var presentations = map[Stage]Presentation{
	WaitingInLine: {
		Stage: WaitingInLine, HostStatus: "queued", Phase: "queued",
		Label:  "Waiting in line",
		Detail: "You're in the queue. We'll start searching soon — nothing for you to do.",
	},
	Searching: {
		Stage: Searching, HostStatus: "queued", Phase: "queued",
		Label:  "Searching",
		Detail: "We're looking for a good copy. This can take a while for older titles.",
	},
	Downloading: {
		Stage: Downloading, HostStatus: "downloading", Phase: "downloading",
		Label:  "Downloading",
		Detail: "Actually downloading now. We'll let you know when it's ready.",
	},
	GettingReady: {
		Stage: GettingReady, HostStatus: "downloading", Phase: "importing",
		Label:  "Getting it ready",
		Detail: "Downloaded — now being added to the library so you can watch it.",
	},
	ReadyToWatch: {
		Stage: ReadyToWatch, HostStatus: "completed",
		Label:  "Ready to watch",
		Detail: "It's in the library. Tap to play.",
	},
	StillLooking: {
		Stage: StillLooking, HostStatus: "queued", Phase: "queued",
		Label:  "Still looking",
		Detail: "No good copy found yet. We keep checking automatically — no need to re-request.",
	},
	NeedsAttention: {
		Stage: NeedsAttention, HostStatus: "queued", Phase: "import_blocked",
		Label:  "Needs attention",
		Detail: "Something needs a look from the server owner. They've been notified.",
	},
}

// Present returns the default presentation for a stage.
func Present(s Stage) Presentation {
	if p, ok := presentations[s]; ok {
		return p
	}
	return presentations[NeedsAttention]
}

// WithDetail overrides the detail sentence (truncated to the host limit).
func (p Presentation) WithDetail(detail string) Presentation {
	detail = strings.TrimSpace(strings.ReplaceAll(detail, "\n", " "))
	if r := []rune(detail); len(r) > 140 {
		detail = strings.TrimSpace(string(r[:140]))
	}
	if detail != "" {
		p.Detail = detail
	}
	return p
}

// Legend is the user-facing explainer for request views / plugin pages.
const Legend = "What do these mean? Waiting in line → Searching → Downloading → " +
	"Getting it ready → Ready to watch. Still looking means no good copy yet " +
	"and we keep trying automatically. Needs attention means the server owner " +
	"has been notified."

// --- Seerr-shaped request adapter -------------------------------------------

// RequestShapeInput is a Seerr-shaped request: request/media status codes
// plus downloadStatus job states.
type RequestShapeInput struct {
	RequestStatus int // 1 pending, 2 approved, 3 declined
	MediaStatus   int // 1 unknown, 2 pending, 3 processing, 4 partially available, 5 available
	JobStates     []string
	CreatedAt     time.Time
	Now           time.Time
}

// StillLookingAfter is how long a monitored title with no active job may sit
// before "Waiting in line" becomes the more honest "Still looking".
const StillLookingAfter = 24 * time.Hour

func FromRequestShape(in RequestShapeInput) Presentation {
	if in.RequestStatus == 3 { // declined
		p := Present(NeedsAttention)
		p.HostStatus = "failed"
		p.Phase = ""
		return p.WithDetail("This request was declined by the server owner.")
	}
	switch in.MediaStatus {
	case 5: // available
		return Present(ReadyToWatch)
	case 4: // partially available (some episodes in)
		if len(in.JobStates) == 0 {
			return Present(ReadyToWatch).WithDetail("Some episodes are ready to watch. We'll add the rest as they arrive.")
		}
		// fall through: more is actively coming
	}
	best := Stage("")
	for _, raw := range in.JobStates {
		if s := requestShapeJobStage(strings.ToLower(strings.TrimSpace(raw))); stageRank(s) > stageRank(best) {
			best = s
		}
	}
	if best != "" {
		return Present(best)
	}
	// No active job. Monitored/processing with nothing moving is NOT
	// downloading — this was the original bug (mapStatus returned
	// "downloading" for every monitored title).
	switch in.MediaStatus {
	case 3, 4: // processing / partially available, nothing in flight
		if !in.CreatedAt.IsZero() && in.Now.Sub(in.CreatedAt) >= StillLookingAfter {
			return Present(StillLooking)
		}
		return Present(WaitingInLine)
	case 2: // pending
		return Present(WaitingInLine)
	default: // unknown: title not in catalog / unmatched
		return Present(NeedsAttention)
	}
}

func requestShapeJobStage(state string) Stage {
	switch state {
	case "requested", "admitted", "queued", "delay":
		return WaitingInLine
	case "searching":
		return Searching
	case "release_selected", "submitting", "accepted":
		return Searching // found a copy, handing off; no bytes yet
	case "acquiring", "downloading", "paused":
		return Downloading
	case "backend_ready", "published", "media_server_notified", "indexed", "importing":
		return GettingReady
	case "submission_uncertain", "failed", "import_blocked", "stalled":
		return NeedsAttention
	}
	return ""
}

func stageRank(s Stage) int {
	switch s {
	case NeedsAttention:
		return 6
	case GettingReady:
		return 5
	case Downloading:
		return 4
	case Searching:
		return 3
	case WaitingInLine:
		return 2
	case StillLooking:
		return 1
	}
	return 0
}

// --- Generic adapters (Phase 2) ---------------------------------------------
// These map other backends onto the same stages. They are pure functions so a
// standalone generic plugin (or per-backend plugins) can reuse them verbatim.

// ArrInput is a Sonarr/Radarr queue item + library state.
type ArrInput struct {
	HasFile        bool // movie/episode file present and playable
	Monitored      bool
	QueueStatus    string // queue record status: queued|downloading|paused|completed|failed|warning|delay
	TrackedState   string // trackedDownloadState: downloading|importPending|importing|imported|failedPending|failed|ignored
	TrackedStatus  string // trackedDownloadStatus: ok|warning|error
	Size, SizeLeft int64
	AddedAt        time.Time
	Now            time.Time
}

func FromArr(in ArrInput) Presentation {
	if in.HasFile {
		return Present(ReadyToWatch)
	}
	switch strings.ToLower(in.TrackedState) {
	case "importing", "importpending":
		return Present(GettingReady)
	case "failed", "failedpending":
		return Present(NeedsAttention)
	case "downloading":
		if strings.EqualFold(in.QueueStatus, "paused") {
			return Present(Downloading).WithDetail("Download is paused. The server owner has been notified.")
		}
		return Present(Downloading)
	}
	switch strings.ToLower(in.QueueStatus) {
	case "downloading":
		return Present(Downloading)
	case "queued", "delay":
		return Present(WaitingInLine)
	case "failed", "warning":
		return Present(NeedsAttention)
	case "completed":
		return Present(GettingReady)
	}
	if in.Monitored {
		if !in.AddedAt.IsZero() && in.Now.Sub(in.AddedAt) >= StillLookingAfter {
			return Present(StillLooking)
		}
		return Present(Searching)
	}
	return Present(NeedsAttention)
}

// SeerrInput is a Seerr/Overseerr request + media status.
type SeerrInput struct {
	RequestStatus int // 1 pending, 2 approved, 3 declined
	MediaStatus   int // 1 unknown, 2 pending, 3 processing, 4 partially available, 5 available
	DownloadState string
	CreatedAt     time.Time
	Now           time.Time
}

func FromSeerr(in SeerrInput) Presentation {
	// Seerr media/download semantics match this shape.
	return FromRequestShape(RequestShapeInput{
		RequestStatus: in.RequestStatus,
		MediaStatus:   in.MediaStatus,
		JobStates:     []string{in.DownloadState},
		CreatedAt:     in.CreatedAt,
		Now:           in.Now,
	})
}

// GenericInput is the fallback for unknown backends.
type GenericInput struct {
	InLibrary bool
	Failed    bool
	CreatedAt time.Time
	Now       time.Time
}

func FromGeneric(in GenericInput) Presentation {
	switch {
	case in.InLibrary:
		return Present(ReadyToWatch)
	case in.Failed:
		return Present(NeedsAttention)
	case !in.CreatedAt.IsZero() && in.Now.Sub(in.CreatedAt) >= StillLookingAfter:
		return Present(StillLooking)
	default:
		return Present(WaitingInLine)
	}
}
