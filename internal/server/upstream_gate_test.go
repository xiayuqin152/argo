package server

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/usagestats"
)

func TestUpstreamLimitsGateAndActivityEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, svc)
	t.Cleanup(svc.Close)
	limits, err := providers.LoadTaskLimits()
	if err != nil {
		t.Fatal(err)
	}
	next := providers.EditOf(limits)
	next.Upstream, next.UpstreamErrors, next.UpstreamSessions, next.UpstreamHold = true, 8, 4, "15m"
	var saved providers.LimitsSaved
	e.api(http.MethodPut, "/api/tasks/limits", map[string]any{"base": providers.EditOf(limits), "next": next}, &saved)
	if len(saved.Changes) == 0 {
		t.Fatal("upstream settings were not saved")
	}
	limits, err = providers.LoadTaskLimits()
	if err != nil || !limits.Upstream || limits.UpstreamErrors != 8 || limits.UpstreamSessions != 4 || limits.UpstreamHold.Minutes() != 15 {
		t.Fatalf("saved limits: %+v %v", limits, err)
	}
	var gate usagestats.UpstreamGateResponse
	e.api(http.MethodGet, "/api/upstream/gate", nil, &gate)
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("gate without errors: %+v", gate)
	}

	called := false
	e.s.UpstreamAudit = func(from, to time.Time) ([]usagestats.UpstreamGateEvent, error) {
		called = true
		return []usagestats.UpstreamGateEvent{{At: time.Now().Add(-time.Minute), Mode: providers.UpstreamHold, Kind: "no_eligible_upstream", Text: "上游异常，暂缓 10 分钟"}}, nil
	}
	var activity struct {
		Items []activityEvent `json:"items"`
	}
	e.api(http.MethodGet, "/api/activity?type=upstream", nil, &activity)
	if len(activity.Items) != 1 || activity.Items[0].Type != "upstream" || activity.Items[0].Kind != providers.UpstreamHold || activity.Items[0].Text == "" {
		t.Fatalf("upstream activity: %+v (audit called %t)", activity.Items, called)
	}
}
