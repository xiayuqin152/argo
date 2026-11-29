package server

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

// Claude's registry has no heartbeat while a permission dialog is open.
// Its process and pending question, rather than transcript age, keep it live.
func TestExternalLiveSurvivesAnOldTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{ExternalEvery: time.Hour})
	root := sessionRoot(t, e, "waiting")
	ws := e.workspace(root)
	cli := filepath.Join(e.home, "bin", "fake-cc")
	write(t, cli, "#!/bin/sh\nexec sleep 120\n")
	if err := os.Chmod(cli, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	type fixture struct {
		status string
		age    time.Duration
		stamp  bool
		keep   bool
	}
	cases := []fixture{
		{"waiting", 5 * time.Minute, true, true},
		{"waiting", 45 * time.Minute, true, true},
		{"waiting", 45 * time.Minute, false, true},
		{"busy", 45 * time.Minute, true, true},
		{"idle", 45 * time.Minute, true, true},
		{"idle", 45 * time.Minute, false, true},
		{"", 45 * time.Minute, false, true},
	}
	ids := make([]string, len(cases))
	starts := map[int]string{}
	for i, c := range cases {
		ids[i] = fmt.Sprintf("5f0c6a7e-3333-4000-8000-%012d", 800+i)
		at := now.Add(-c.age)
		path := writeLongClaudeSession(t, e.home, root, ids[i], 1)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		p := exec.Command(cli)
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Process.Kill(); p.Wait() })
		pid := p.Process.Pid
		start := providers.ProcessStart(pid)
		if start == "" {
			t.Fatal("fake CLI has no process identity")
		}
		starts[pid] = start
		statusAt := int64(0)
		if c.stamp {
			statusAt = at.UnixMilli()
		}
		status := ""
		if c.status != "" {
			status = fmt.Sprintf(`,"status":%q`, c.status)
		}
		write(t, filepath.Join(e.home, ".claude", "sessions", fmt.Sprintf("%d.json", pid)),
			fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"procStart":%q,"kind":"interactive","entrypoint":"cli","waitingFor":"permission prompt","updatedAt":%d,"statusUpdatedAt":%d%s}`,
				pid, ids[i], root, start, at.UnixMilli(), statusAt, status))
	}
	assertList := func(label string, listed externalList) {
		t.Helper()
		for i, c := range cases {
			present := slices.ContainsFunc(listed.Sessions, func(r externalSessionView) bool { return r.ID == ids[i] && r.Live })
			if present != c.keep {
				t.Errorf("%s: %s age=%s statusAt=%v present=%v, want %v", label, c.status, c.age, c.stamp, present, c.keep)
			}
		}
	}
	var listed externalList
	e.api("GET", "/api/sessions/external?ws="+ws, nil, &listed)
	assertList("GET", listed)
	conn := e.feed(t, "external", ws, nil)
	defer conn.CloseNow()
	readJSON(t, conn, &listed)
	assertList("feed", listed)
	var attention struct {
		Waiting []attentionQuestion `json:"waiting"`
		Working int                 `json:"working"`
	}
	e.api("GET", "/api/attention", nil, &attention)
	for i, c := range cases {
		present := slices.ContainsFunc(attention.Waiting, func(q attentionQuestion) bool { return q.Run == externalRun("claude", ids[i]) })
		if present != (c.status == "waiting") {
			t.Errorf("attention: %s age=%s statusAt=%v pending=%v", c.status, c.age, c.stamp, present)
		}
	}
	first := slices.Clone(attention.Waiting)
	e.api("GET", "/api/attention", nil, &attention)
	for _, q := range first {
		if !slices.ContainsFunc(attention.Waiting, func(next attentionQuestion) bool { return next.Run == q.Run && next.QuestionID == q.QuestionID }) {
			t.Errorf("waiting notification identity changed: %s", q.Run)
		}
	}
	if attention.Working != 0 {
		t.Fatal("external waiting work entered keep-awake count")
	}
	for pid, start := range starts {
		if providers.ProcessStart(pid) != start {
			t.Error("observing changed a fake CLI process")
		}
	}
}

func TestExternalAttentionReusesProjectionAndRefreshesItsInputs(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	real := sessionRoot(t, e, "real")
	alias := filepath.Join(e.home, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	owner := e.workspace(alias)
	viewer := e.workspace(sessionRoot(t, e, "viewer"))
	row := sessions.External{Engine: "claude", ID: "waiting", CWD: real, Live: true, Status: "waiting", StatusAt: time.Now(), WaitingFor: "permission prompt"}
	rep := sessions.ExternalReport{Supported: true, Sessions: []sessions.External{row, {Engine: "codex", ID: "elsewhere", CWD: filepath.Join(e.home, "unassigned"), Live: true}}}
	ch := make(chan struct{})
	publish := func(report sessions.ExternalReport, ws string) {
		e.s.external.mu.Lock()
		defer e.s.external.mu.Unlock()
		e.s.external.report, e.s.external.ready = report, true
		e.s.external.subs = map[chan struct{}]string{ch: ws}
	}
	read := func() ([]attentionAgent, []attentionQuestion) {
		t.Helper()
		a, q, err := e.s.externalAttention()
		if err != nil || len(a) != 2 || len(q) != 1 {
			t.Fatalf("attention projection: agents=%d questions=%d err=%v", len(a), len(q), err)
		}
		return a, q
	}
	publish(rep, owner)
	a, q := read()
	if a[0].WS != owner || a[0].Context != "root:"+alias || a[1].WS != owner {
		t.Fatalf("workspace placement through saved symlink: %+v", a)
	}
	for i := 0; i < 3; i++ {
		next, questions := read()
		if &a[0] != &next[0] || &q[0] != &questions[0] {
			t.Error("unchanged observation rebuilt the attention projection")
		}
	}
	// User notification settings and names must update even while the
	// observed process/registry/transcript snapshot stays unchanged.
	e.api("PUT", "/api/workspaces/"+owner+"/notify", map[string]string{"level": "needs"}, nil)
	next, questions := read()
	if next[0].Notify != "needs" || questions[0].QuestionID != q[0].QuestionID {
		t.Fatal("workspace settings stayed cached or changed question identity")
	}
	name := "Renamed workspace"
	if _, err := e.s.WS.Update(owner, &name, nil); err != nil {
		t.Fatal(err)
	}
	next, questions = read()
	if next[0].Workspace != name || questions[0].Workspace != name {
		t.Fatal("workspace rename stayed cached")
	}
	publish(rep, viewer)
	next, _ = read()
	if next[0].WS != owner || next[1].WS != viewer {
		t.Fatal("changing viewers lost the owner or retained the old fallback workspace")
	}
	changed := rep
	changed.Sessions = slices.Clone(rep.Sessions)
	changed.Sessions[0].WaitingFor = "input needed"
	changed.Sessions[0].StatusAt = row.StatusAt.Add(time.Minute)
	publish(changed, viewer)
	next, questions = read()
	if questions[0].Question != "input needed" || questions[0].QuestionID == q[0].QuestionID {
		t.Fatal("new observation kept the old waiting question")
	}
	e.s.external.mu.Lock()
	e.s.external.ready = false
	e.s.external.mu.Unlock()
	if a, q, err := e.s.externalAttention(); err != nil || len(a) != 0 || len(q) != 0 {
		t.Fatal("closed observation returned its cached attention")
	}
}

// Explicit opt-in: real directory resolution and workspace-file reads, with
// synthetic observations. No user session, daemon or CLI is used for timing.
func TestExternalAttentionProjectionPerformance(t *testing.T) {
	out := os.Getenv("LOOM_EXTERNAL_ATTENTION_PERF_OUT")
	if out == "" {
		t.Skip("set LOOM_EXTERNAL_ATTENTION_PERF_OUT to measure projection cost")
	}
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var viewer string
	for i := 0; i < 60; i++ {
		root := filepath.Join(e.home, "workspaces", fmt.Sprintf("team%02d", i), "repos", "service", "worktrees", fmt.Sprintf("feat-%d", i), "src")
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		ws := e.workspace(root)
		if viewer == "" {
			viewer = ws
		}
	}
	stats := []map[string]any{}
	for _, rows := range []int{10, 50, 150, 300} {
		var cold, cached []float64
		for round := 0; round < 7; round++ {
			rep := sessions.ExternalReport{Supported: true}
			for i := 0; i < rows; i++ {
				rep.Sessions = append(rep.Sessions, sessions.External{Engine: "claude", ID: fmt.Sprintf("s-%d-%d", round, i), CWD: filepath.Join(e.home, "unassigned", fmt.Sprint(i)), Live: true, Status: "busy"})
			}
			e.s.external.mu.Lock()
			e.s.external.report, e.s.external.ready = rep, true
			e.s.external.subs = map[chan struct{}]string{make(chan struct{}): viewer}
			e.s.external.mu.Unlock()
			for _, samples := range []*[]float64{&cold, &cached} {
				start := time.Now()
				a, q, err := e.s.externalAttention()
				d := float64(time.Since(start).Microseconds()) / 1000
				if err != nil || len(a) != rows || len(q) != 0 {
					t.Fatalf("projection: rows=%d agents=%d questions=%d err=%v", rows, len(a), len(q), err)
				}
				*samples = append(*samples, d)
			}
		}
		slices.Sort(cold)
		slices.Sort(cached)
		stats = append(stats, map[string]any{"rows": rows, "workspaces": 60, "rounds": len(cold), "coldP50Ms": cold[len(cold)/2], "coldP95Ms": cold[len(cold)*95/100], "cachedP50Ms": cached[len(cached)/2], "cachedP95Ms": cached[len(cached)*95/100]})
	}
	data, err := json.MarshalIndent(stats, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
}
