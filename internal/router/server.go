// Package router implements Silo's request_router.v1 gRPC service against
// Sonarr, Radarr, and Seerr/Overseerr, reporting plain-language status (see
// internal/status). One Silo connection = one backend instance; the host
// passes base URL + API key per call and the plugin stores no credentials.
//
// Honesty rule: host status "downloading" is reported only when the backend
// queue shows an actual download (or import). A monitored title with no
// queue item is queued: Waiting in line / Searching / Still looking.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"github.com/requeststatus/silo-request-status-generic/internal/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Server struct {
	pluginv1.UnimplementedRequestRouterServer
	now func() time.Time
}

func New() *Server { return &Server{now: time.Now} }

type connection struct {
	ID               string
	BaseURL          string
	APIKey           string
	Kind             string // radarr | sonarr | seerr
	Supports4K       bool
	SearchOnAdd      bool
	RootFolder       string
	QualityProfileID int
}

func parseConnection(c *pluginv1.RouterConnection) connection {
	conn := connection{
		ID:          c.GetId(),
		BaseURL:     strings.TrimRight(strings.TrimSpace(c.GetBaseUrl()), "/"),
		APIKey:      strings.TrimSpace(c.GetApiKey()),
		SearchOnAdd: true,
	}
	if cfg := c.GetConfig(); cfg != nil {
		m := cfg.AsMap()
		if v, ok := m["service_kind"].(string); ok {
			conn.Kind = strings.ToLower(strings.TrimSpace(v))
		}
		if v, ok := m["supports_4k"].(bool); ok {
			conn.Supports4K = v
		}
		if v, ok := m["search_on_add"].(bool); ok {
			conn.SearchOnAdd = v
		}
		if v, ok := m["root_folder"].(string); ok {
			conn.RootFolder = strings.TrimSpace(v)
		}
		switch v := m["quality_profile_id"].(type) {
		case string:
			conn.QualityProfileID, _ = strconv.Atoi(strings.TrimSpace(v))
		case float64:
			conn.QualityProfileID = int(v)
		}
	}
	return conn
}

func (c connection) client() *httpclient.Client {
	return httpclient.New(c.BaseURL, c.APIKey, nil)
}

// handles reports whether this connection can fulfil the media type.
func (c connection) handles(mediaType string) bool {
	switch c.Kind {
	case "radarr":
		return mediaType == "movie"
	case "sonarr":
		return mediaType == "series"
	case "seerr":
		return mediaType == "movie" || mediaType == "series"
	}
	return false
}

func externalID(d *pluginv1.RequestDescriptor, key string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(d.GetExternalIds()[key]))
	return n
}

// --- Fulfill -----------------------------------------------------------------

func (s *Server) Fulfill(ctx context.Context, req *pluginv1.FulfillRequest) (*pluginv1.FulfillResponse, error) {
	d := req.GetRequest()
	mediaType := d.GetMediaType()
	var targets []*pluginv1.FulfillmentTarget
	for _, c := range req.GetConnections() {
		conn := parseConnection(c)
		if !conn.handles(mediaType) {
			continue
		}
		for _, q := range req.GetQualities() {
			if q.GetIs4K() && !conn.Supports4K {
				continue
			}
			targets = append(targets, s.fulfillOne(ctx, conn, q, d))
		}
	}
	if len(targets) == 0 {
		return &pluginv1.FulfillResponse{Message: "no configured connection handles this request (check service type and 4K setting)"}, nil
	}
	return &pluginv1.FulfillResponse{Targets: targets}, nil
}

func (s *Server) fulfillOne(ctx context.Context, conn connection, q *pluginv1.RequestedQuality, d *pluginv1.RequestDescriptor) *pluginv1.FulfillmentTarget {
	t := &pluginv1.FulfillmentTarget{Quality: q.GetId(), ConnectionId: conn.ID}
	var (
		extID string
		pres  status.Presentation
		msg   string
		err   error
	)
	switch conn.Kind {
	case "radarr":
		extID, pres, msg, err = s.fulfillRadarr(ctx, conn, d)
	case "sonarr":
		extID, pres, msg, err = s.fulfillSonarr(ctx, conn, d)
	case "seerr":
		extID, pres, msg, err = s.fulfillSeerr(ctx, conn, q.GetIs4K(), d)
	}
	if err != nil {
		t.Status = "failed"
		t.Message = err.Error()
		return t
	}
	t.ExternalId = extID
	t.Status = pres.HostStatus
	t.Wording = pres.Wording()
	t.ExternalStatus = string(pres.Stage)
	t.Message = msg
	return t
}

// arrDefaults resolves root folder + quality profile, defaulting to the
// first configured in the ARR when the connection leaves them blank.
func arrDefaults(ctx context.Context, conn connection) (root string, profileID int, err error) {
	root, profileID = conn.RootFolder, conn.QualityProfileID
	client := conn.client()
	if root == "" {
		var folders []struct {
			Path string `json:"path"`
		}
		if err := client.GetJSON(ctx, "/api/v3/rootfolder", &folders); err != nil {
			return "", 0, fmt.Errorf("list root folders: %w", err)
		}
		if len(folders) == 0 {
			return "", 0, errors.New("no root folder configured in " + conn.Kind + " — add one there or set it on this connection")
		}
		root = folders[0].Path
	}
	if profileID == 0 {
		var profiles []struct {
			ID int `json:"id"`
		}
		if err := client.GetJSON(ctx, "/api/v3/qualityprofile", &profiles); err != nil {
			return "", 0, fmt.Errorf("list quality profiles: %w", err)
		}
		if len(profiles) == 0 {
			return "", 0, errors.New("no quality profile configured in " + conn.Kind)
		}
		profileID = profiles[0].ID
	}
	return root, profileID, nil
}

type arrMovie struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	Monitored bool   `json:"monitored"`
	HasFile   bool   `json:"hasFile"`
	Added     string `json:"added"`
}

func (s *Server) fulfillRadarr(ctx context.Context, conn connection, d *pluginv1.RequestDescriptor) (string, status.Presentation, string, error) {
	tmdbID := externalID(d, "tmdb")
	if tmdbID <= 0 {
		return "", status.Presentation{}, "", errors.New("request has no TMDB id; Radarr requires a TMDB id")
	}
	client := conn.client()
	var existing []arrMovie
	if err := client.GetJSON(ctx, fmt.Sprintf("/api/v3/movie?tmdbId=%d", tmdbID), &existing); err == nil && len(existing) > 0 {
		m := existing[0]
		pres, _ := s.radarrStatus(ctx, conn, m)
		return strconv.Itoa(m.ID), pres, "already in Radarr", nil
	}
	root, profileID, err := arrDefaults(ctx, conn)
	if err != nil {
		return "", status.Presentation{}, "", err
	}
	body := map[string]any{
		"tmdbId": tmdbID, "title": d.GetTitle(), "year": d.GetYear(),
		"qualityProfileId": profileID, "rootFolderPath": root, "monitored": true,
		"minimumAvailability": "released",
		"addOptions":          map[string]any{"searchForMovie": conn.SearchOnAdd},
	}
	var created arrMovie
	if err := client.PostJSON(ctx, "/api/v3/movie", body, &created); err != nil {
		return "", status.Presentation{}, "", fmt.Errorf("add to Radarr: %w", err)
	}
	if created.ID <= 0 {
		return "", status.Presentation{}, "", errors.New("Radarr returned an empty movie id")
	}
	pres := status.Present(status.WaitingInLine)
	if conn.SearchOnAdd {
		pres = status.Present(status.Searching)
	}
	if created.HasFile {
		pres = status.Present(status.ReadyToWatch)
	}
	return strconv.Itoa(created.ID), pres, "", nil
}

type arrSeries struct {
	ID         int    `json:"id"`
	Title      string `json:"title"`
	Monitored  bool   `json:"monitored"`
	Added      string `json:"added"`
	Statistics struct {
		EpisodeCount     int `json:"episodeCount"`
		EpisodeFileCount int `json:"episodeFileCount"`
	} `json:"statistics"`
}

func (s *Server) fulfillSonarr(ctx context.Context, conn connection, d *pluginv1.RequestDescriptor) (string, status.Presentation, string, error) {
	tvdbID := externalID(d, "tvdb")
	if tvdbID <= 0 {
		return "", status.Presentation{}, "", errors.New("request has no TVDB id; Sonarr requires a TVDB id (use a Seerr connection for TMDB-only series)")
	}
	client := conn.client()
	var existing []arrSeries
	if err := client.GetJSON(ctx, fmt.Sprintf("/api/v3/series?tvdbId=%d", tvdbID), &existing); err == nil && len(existing) > 0 {
		sr := existing[0]
		pres, _ := s.sonarrStatus(ctx, conn, sr)
		return strconv.Itoa(sr.ID), pres, "already in Sonarr", nil
	}
	root, profileID, err := arrDefaults(ctx, conn)
	if err != nil {
		return "", status.Presentation{}, "", err
	}
	body := map[string]any{
		"tvdbId": tvdbID, "title": d.GetTitle(),
		"qualityProfileId": profileID, "rootFolderPath": root, "monitored": true,
		"seasonFolder": true,
		"addOptions":   map[string]any{"searchForMissingEpisodes": conn.SearchOnAdd, "monitor": "all"},
	}
	var created arrSeries
	if err := client.PostJSON(ctx, "/api/v3/series", body, &created); err != nil {
		return "", status.Presentation{}, "", fmt.Errorf("add to Sonarr: %w", err)
	}
	if created.ID <= 0 {
		return "", status.Presentation{}, "", errors.New("Sonarr returned an empty series id")
	}
	pres := status.Present(status.WaitingInLine)
	if conn.SearchOnAdd {
		pres = status.Present(status.Searching)
	}
	return strconv.Itoa(created.ID), pres, "", nil
}

type seerrRequest struct {
	ID        int    `json:"id"`
	Status    int    `json:"status"`
	CreatedAt string `json:"createdAt"`
	Is4K      bool   `json:"is4k"`
	Media     struct {
		MediaType      string `json:"mediaType"`
		TMDBID         int    `json:"tmdbId"`
		Status         int    `json:"status"`
		Status4K       int    `json:"status4k"`
		DownloadStatus []struct {
			Size     int64  `json:"size"`
			SizeLeft int64  `json:"sizeLeft"`
			Status   string `json:"status"`
		} `json:"downloadStatus"`
	} `json:"media"`
}

// presentation maps every download item onto the shared stages.
func (r *seerrRequest) presentation(now time.Time) status.Presentation {
	mediaStatus := r.Media.Status
	if r.Is4K && r.Media.Status4K > 0 {
		mediaStatus = r.Media.Status4K
	}
	var states []string
	for _, dl := range r.Media.DownloadStatus {
		states = append(states, dl.Status)
	}
	created, _ := time.Parse(time.RFC3339, r.CreatedAt)
	return status.FromRequestShape(status.RequestShapeInput{
		RequestStatus: r.Status, MediaStatus: mediaStatus,
		JobStates: states, CreatedAt: created, Now: now,
	})
}

func (s *Server) fulfillSeerr(ctx context.Context, conn connection, is4k bool, d *pluginv1.RequestDescriptor) (string, status.Presentation, string, error) {
	tmdbID := externalID(d, "tmdb")
	if tmdbID <= 0 {
		return "", status.Presentation{}, "", errors.New("request has no TMDB id; Seerr requires a TMDB id")
	}
	mediaType := "movie"
	if d.GetMediaType() == "series" {
		mediaType = "tv"
	}
	body := map[string]any{"mediaType": mediaType, "mediaId": tmdbID, "is4k": is4k}
	if mediaType == "tv" {
		body["seasons"] = "all"
	}
	var created seerrRequest
	err := conn.client().PostJSON(ctx, "/api/v1/request", body, &created)
	if err != nil {
		var se *httpclient.StatusError
		if errors.As(err, &se) && se.StatusCode == http.StatusConflict {
			// Already requested: find it so status keeps tracking.
			var page struct {
				Results []seerrRequest `json:"results"`
			}
			if gerr := conn.client().GetJSON(ctx, "/api/v1/request?take=100&skip=0&filter=all", &page); gerr == nil {
				for i := range page.Results {
					r := &page.Results[i]
					if r.Media.MediaType == mediaType && r.Media.TMDBID == tmdbID && r.Is4K == is4k && r.ID > 0 {
						return strconv.Itoa(r.ID), r.presentation(s.now()), "already requested in Seerr", nil
					}
				}
			}
			return "", status.Presentation{}, "", errors.New("already requested in Seerr, but existing request id could not be resolved")
		}
		return "", status.Presentation{}, "", fmt.Errorf("add to Seerr: %w", err)
	}
	if created.ID <= 0 {
		return "", status.Presentation{}, "", errors.New("Seerr returned an empty request id")
	}
	return strconv.Itoa(created.ID), created.presentation(s.now()), "", nil
}

// --- CheckStatus -------------------------------------------------------------

type queueRecord struct {
	Status              string  `json:"status"`
	TrackedState        string  `json:"trackedDownloadState"`
	TrackedStatus       string  `json:"trackedDownloadStatus"`
	Size                float64 `json:"size"`
	SizeLeft            float64 `json:"sizeleft"`
	EstimatedCompletion string  `json:"estimatedCompletionTime"`
}

func (s *Server) queueFor(ctx context.Context, conn connection, param string, id int) []queueRecord {
	var page struct {
		Records []queueRecord `json:"records"`
	}
	path := fmt.Sprintf("/api/v3/queue?%s=%d&pageSize=100&includeUnknownMovieItems=true&includeUnknownSeriesItems=true", param, id)
	if err := conn.client().GetJSON(ctx, path, &page); err != nil {
		return nil
	}
	return page.Records
}

// arrPresentation folds queue records (best = furthest along) over library
// state. Downloading only when a queue record is actually downloading.
func (s *Server) arrPresentation(hasFile, monitored bool, added string, queue []queueRecord) (status.Presentation, *pluginv1.DownloadProgress) {
	addedAt, _ := time.Parse(time.RFC3339, added)
	if len(queue) == 0 {
		return status.FromArr(status.ArrInput{
			HasFile: hasFile, Monitored: monitored, AddedAt: addedAt, Now: s.now(),
		}), nil
	}
	best := status.Presentation{}
	bestRank := -1
	var total, left int64
	var eta *time.Time
	for _, rec := range queue {
		p := status.FromArr(status.ArrInput{
			HasFile: hasFile, Monitored: monitored,
			QueueStatus: rec.Status, TrackedState: rec.TrackedState, TrackedStatus: rec.TrackedStatus,
			AddedAt: addedAt, Now: s.now(),
		})
		if r := stageRank(p.Stage); r > bestRank {
			best, bestRank = p, r
		}
		if rec.Size > 0 {
			total += int64(rec.Size)
		}
		if rec.SizeLeft > 0 {
			left += int64(rec.SizeLeft)
		}
		if ts, err := time.Parse(time.RFC3339, rec.EstimatedCompletion); err == nil {
			if eta == nil || ts.After(*eta) {
				t := ts
				eta = &t
			}
		}
	}
	prog := &pluginv1.DownloadProgress{
		Phase: best.Phase, BytesTotal: total, BytesLeft: left,
		Downloads: int32(len(queue)),
	}
	if prog.Phase == "" {
		prog.Phase = "queued"
	}
	if eta != nil {
		prog.EstimatedCompletion = timestamppb.New(*eta)
	}
	return best, prog
}

func stageRank(s status.Stage) int {
	switch s {
	case status.NeedsAttention:
		return 6
	case status.GettingReady:
		return 5
	case status.Downloading:
		return 4
	case status.Searching:
		return 3
	case status.WaitingInLine:
		return 2
	case status.StillLooking:
		return 1
	}
	return 0
}

func (s *Server) radarrStatus(ctx context.Context, conn connection, m arrMovie) (status.Presentation, *pluginv1.DownloadProgress) {
	if m.HasFile {
		return status.Present(status.ReadyToWatch), nil
	}
	return s.arrPresentation(false, m.Monitored, m.Added, s.queueFor(ctx, conn, "movieId", m.ID))
}

func (s *Server) sonarrStatus(ctx context.Context, conn connection, sr arrSeries) (status.Presentation, *pluginv1.DownloadProgress) {
	files, aired := sr.Statistics.EpisodeFileCount, sr.Statistics.EpisodeCount
	if aired > 0 && files >= aired {
		return status.Present(status.ReadyToWatch), nil
	}
	pres, prog := s.arrPresentation(false, sr.Monitored, sr.Added, s.queueFor(ctx, conn, "seriesId", sr.ID))
	if files > 0 && pres.Stage != status.Downloading && pres.Stage != status.GettingReady {
		pres = pres.WithDetail(fmt.Sprintf("%d of %d episodes are ready to watch. We'll add the rest as they arrive.", files, aired))
		if pres.Stage == status.NeedsAttention {
			pres = status.Present(status.StillLooking).WithDetail(pres.Detail)
		}
	}
	return pres, prog
}

func (s *Server) CheckStatus(ctx context.Context, req *pluginv1.CheckStatusRequest) (*pluginv1.CheckStatusResponse, error) {
	byID := map[string]connection{}
	for _, c := range req.GetConnections() {
		conn := parseConnection(c)
		byID[conn.ID] = conn
	}
	var statuses []*pluginv1.TargetStatus
	for _, tref := range req.GetTargets() {
		conn, ok := byID[tref.GetConnectionId()]
		if !ok {
			continue
		}
		id, err := strconv.Atoi(tref.GetExternalId())
		if err != nil || id <= 0 {
			continue
		}
		st := &pluginv1.TargetStatus{Quality: tref.GetQuality(), ConnectionId: tref.GetConnectionId()}
		var pres status.Presentation
		var prog *pluginv1.DownloadProgress
		var fetchErr error
		switch conn.Kind {
		case "radarr":
			var m arrMovie
			fetchErr = conn.client().GetJSON(ctx, fmt.Sprintf("/api/v3/movie/%d", id), &m)
			if fetchErr == nil {
				pres, prog = s.radarrStatus(ctx, conn, m)
			}
		case "sonarr":
			var sr arrSeries
			fetchErr = conn.client().GetJSON(ctx, fmt.Sprintf("/api/v3/series/%d", id), &sr)
			if fetchErr == nil {
				pres, prog = s.sonarrStatus(ctx, conn, sr)
			}
		case "seerr":
			var rec seerrRequest
			fetchErr = conn.client().GetJSON(ctx, fmt.Sprintf("/api/v1/request/%d", id), &rec)
			if fetchErr == nil {
				pres = rec.presentation(s.now())
				if pres.HostStatus == "queued" || pres.HostStatus == "downloading" {
					var total, left int64
					for _, dl := range rec.Media.DownloadStatus {
						total += dl.Size
						left += dl.SizeLeft
					}
					prog = &pluginv1.DownloadProgress{Phase: pres.Phase, BytesTotal: total, BytesLeft: left, Downloads: int32(len(rec.Media.DownloadStatus))}
				}
			}
		default:
			continue
		}
		if fetchErr != nil {
			var se *httpclient.StatusError
			if errors.As(fetchErr, &se) && se.StatusCode == http.StatusNotFound {
				st.Status = "failed"
				st.Message = "request no longer present in " + conn.Kind
				statuses = append(statuses, st)
			}
			continue // transient: host retries next reconcile
		}
		st.Status = pres.HostStatus
		st.ExternalStatus = string(pres.Stage)
		st.Wording = pres.Wording()
		if pres.HostStatus == "queued" || pres.HostStatus == "downloading" {
			st.Progress = prog
		}
		statuses = append(statuses, st)
	}
	return &pluginv1.CheckStatusResponse{Statuses: statuses}, nil
}

// --- Connection admin --------------------------------------------------------

func (s *Server) TestConnection(ctx context.Context, req *pluginv1.TestConnectionRequest) (*pluginv1.TestConnectionResponse, error) {
	conn := parseConnection(req.GetConnection())
	if conn.BaseURL == "" {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: "base URL is required"}, nil
	}
	if _, err := url.ParseRequestURI(conn.BaseURL); err != nil {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: "base URL is not a valid URL"}, nil
	}
	if conn.APIKey == "" {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: "API key is required"}, nil
	}
	var path, name string
	switch conn.Kind {
	case "radarr", "sonarr":
		path, name = "/api/v3/system/status", conn.Kind
	case "seerr":
		path, name = "/api/v1/status", "Seerr"
	default:
		return &pluginv1.TestConnectionResponse{Ok: false, Message: "choose a service type (Radarr, Sonarr, or Seerr)"}, nil
	}
	var raw json.RawMessage
	if err := conn.client().GetJSON(ctx, path, &raw); err != nil {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: "connection failed: " + err.Error()}, nil
	}
	return &pluginv1.TestConnectionResponse{Ok: true, Message: "Connected to " + name}, nil
}

func (s *Server) ListConfigOptions(ctx context.Context, req *pluginv1.ListConfigOptionsRequest) (*pluginv1.ListConfigOptionsResponse, error) {
	conn := parseConnection(req.GetConnection())
	out := &pluginv1.ListConfigOptionsResponse{OptionsByField: map[string]*pluginv1.ConfigOptionList{}}
	if conn.Kind != "radarr" && conn.Kind != "sonarr" {
		return out, nil
	}
	var folders []struct {
		Path string `json:"path"`
	}
	if err := conn.client().GetJSON(ctx, "/api/v3/rootfolder", &folders); err == nil {
		list := &pluginv1.ConfigOptionList{}
		for _, f := range folders {
			list.Options = append(list.Options, &pluginv1.ConfigOption{Value: f.Path, Label: f.Path})
		}
		out.OptionsByField["root_folder"] = list
	}
	var profiles []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	if err := conn.client().GetJSON(ctx, "/api/v3/qualityprofile", &profiles); err == nil {
		list := &pluginv1.ConfigOptionList{}
		for _, p := range profiles {
			list.Options = append(list.Options, &pluginv1.ConfigOption{Value: strconv.Itoa(p.ID), Label: p.Name})
		}
		out.OptionsByField["quality_profile_id"] = list
	}
	return out, nil
}

func (s *Server) Validate(_ context.Context, req *pluginv1.ValidateRequest) (*pluginv1.ValidateResponse, error) {
	conn := parseConnection(req.GetConnection())
	errs := map[string]string{}
	switch conn.Kind {
	case "radarr", "sonarr", "seerr":
	case "":
		errs["service_kind"] = "choose a service type"
	default:
		errs["service_kind"] = "must be radarr, sonarr, or seerr"
	}
	if req.GetConnection() != nil && req.GetConnection().GetConfig() != nil {
		m := req.GetConnection().GetConfig().AsMap()
		for _, k := range []string{"supports_4k", "search_on_add"} {
			if v, ok := m[k]; ok {
				if _, isBool := v.(bool); !isBool {
					errs[k] = "must be true or false"
				}
			}
		}
	}
	return &pluginv1.ValidateResponse{FieldErrors: errs}, nil
}
