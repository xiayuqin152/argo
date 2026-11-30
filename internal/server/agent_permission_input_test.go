package server

import (
	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
	"testing"
	"time"
)

func TestPermissionInputClearsOnlyPermission(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, kind string
		input      time.Time
		open       bool // the dialog is still on screen
		want       state.State
	}{
		{"answered", "permission", now.Add(time.Second), false, state.Working},
		{"keys while the dialog stays", "permission", now.Add(time.Second), true, state.Waiting},
		{"no input", "permission", now, false, state.Waiting},
		{"question", "question", now.Add(time.Second), false, state.Waiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := model.Snapshot{Agents: []model.Agent{{Status: model.Active, StatusAt: now, Ask: &model.Ask{Kind: tc.kind, At: now}}}}
			got := answeredPermissions(original, tc.input, tc.open)
			if r := state.Of(got, time.Time{}, now.Add(2*time.Second)); r.State != tc.want {
				t.Fatalf("got %+v, want %s", r, tc.want)
			}
			if original.Agents[0].Ask == nil {
				t.Fatal("changed the cached snapshot")
			}
		})
	}
}

func TestPermissionAnsweredAtNoWaitDoesNotBlockOnUnreadySignals(t *testing.T) {
	t.Parallel()
	now := time.Now()
	workingAt := now.Add(2 * time.Second)
	s := &Server{
		PTY: &ptyd.Client{},
		signalWatch: map[string]*signalWatch{
			"t-unready": {ready: make(chan struct{})},
			"t-ready": {
				ready: func() chan struct{} { ch := make(chan struct{}); close(ch); return ch }(),
				signals: termSignals{
					ok:     true,
					status: termStatus{State: "working", At: workingAt},
				},
			},
		},
	}
	h := &agentHub{s: s}

	start := time.Now()
	if got := h.permissionAnsweredAt("t-unready", now, false); !got.Equal(now) {
		t.Fatalf("unready wait=false returned %v, want %v", got, now)
	}
	if elapsed := time.Since(start); elapsed >= signalReplayWait/2 {
		t.Fatalf("permissionAnsweredAt(..., false) blocked for %v (signalReplayWait=%v)", elapsed, signalReplayWait)
	}
	if got := h.permissionAnsweredAt("t-ready", now, false); !got.Equal(workingAt) {
		t.Fatalf("ready wait=false returned %v, want %v", got, workingAt)
	}
}
