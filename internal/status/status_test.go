package status

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

var now = time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)

func TestRequestShapeStages(t *testing.T) {
	cases := []struct {
		name string
		in   RequestShapeInput
		want Stage
		host string
	}{
		// The Cmonte2 case: monitored, queued at Search, no job -> NOT downloading.
		{"monitored no job fresh", RequestShapeInput{2, 3, nil, now.Add(-time.Hour), now}, WaitingInLine, "queued"},
		{"monitored no job old", RequestShapeInput{2, 3, nil, now.Add(-72 * time.Hour), now}, StillLooking, "queued"},
		{"pending", RequestShapeInput{1, 2, nil, now, now}, WaitingInLine, "queued"},
		{"job requested", RequestShapeInput{2, 3, []string{"requested"}, now, now}, WaitingInLine, "queued"},
		{"job searching", RequestShapeInput{2, 3, []string{"searching"}, now, now}, Searching, "queued"},
		{"job release selected", RequestShapeInput{2, 3, []string{"release_selected"}, now, now}, Searching, "queued"},
		{"job acquiring", RequestShapeInput{2, 3, []string{"acquiring"}, now, now}, Downloading, "downloading"},
		{"job published", RequestShapeInput{2, 3, []string{"published"}, now, now}, GettingReady, "downloading"},
		{"job uncertain", RequestShapeInput{2, 3, []string{"submission_uncertain"}, now, now}, NeedsAttention, "queued"},
		{"available", RequestShapeInput{2, 5, nil, now, now}, ReadyToWatch, "completed"},
		{"partial no job", RequestShapeInput{2, 4, nil, now, now}, ReadyToWatch, "completed"},
		{"partial acquiring", RequestShapeInput{2, 4, []string{"acquiring"}, now, now}, Downloading, "downloading"},
		{"declined", RequestShapeInput{3, 3, nil, now, now}, NeedsAttention, "failed"},
		{"unknown media", RequestShapeInput{2, 1, nil, now, now}, NeedsAttention, "queued"},
	}
	for _, c := range cases {
		p := FromRequestShape(c.in)
		if p.Stage != c.want || p.HostStatus != c.host {
			t.Errorf("%s: got %s/%s want %s/%s", c.name, p.Stage, p.HostStatus, c.want, c.host)
		}
		if w := p.Wording(); w != nil {
			if err := manifest.ValidateRequestStatusWording(w); err != nil {
				t.Errorf("%s: wording invalid: %v", c.name, err)
			}
		}
	}
}

func TestGenericAdapters(t *testing.T) {
	if p := FromArr(ArrInput{HasFile: true}); p.Stage != ReadyToWatch {
		t.Errorf("arr file: %s", p.Stage)
	}
	if p := FromArr(ArrInput{Monitored: true, QueueStatus: "queued"}); p.Stage != WaitingInLine {
		t.Errorf("arr queued: %s", p.Stage)
	}
	if p := FromArr(ArrInput{TrackedState: "downloading", QueueStatus: "downloading"}); p.Stage != Downloading {
		t.Errorf("arr downloading: %s", p.Stage)
	}
	if p := FromArr(ArrInput{TrackedState: "importPending"}); p.Stage != GettingReady {
		t.Errorf("arr import: %s", p.Stage)
	}
	if p := FromArr(ArrInput{Monitored: true, AddedAt: now.Add(-72 * time.Hour), Now: now}); p.Stage != StillLooking {
		t.Errorf("arr still looking: %s", p.Stage)
	}
	if p := FromSeerr(SeerrInput{2, 3, "", now, now}); p.HostStatus == "downloading" {
		t.Errorf("seerr processing with no download must not be downloading")
	}
	if p := FromGeneric(GenericInput{CreatedAt: now, Now: now}); p.Stage != WaitingInLine {
		t.Errorf("generic: %s", p.Stage)
	}
}

func TestAllWordingWithinHostLimits(t *testing.T) {
	for _, s := range []Stage{WaitingInLine, Searching, Downloading, GettingReady, ReadyToWatch, StillLooking, NeedsAttention} {
		p := Present(s)
		if len([]rune(p.Label)) > 24 || len([]rune(p.Detail)) > 140 {
			t.Errorf("%s label/detail too long: %q %q", s, p.Label, p.Detail)
		}
	}
}
