package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/procid"
)

// TestExternalRoundPerformance is the UD-01 step 1 budget: one poll round
// (Argo's owners + registry + /proc + incremental record reads) at the scale
// of the dev machine, 2400 transcripts and 50 registered Claude sessions.
//
//	LOOM_EXTERNAL_PERF=1 go test ./internal/sessions -run TestExternalRoundPerformance -v
//
// The process table is the machine's real /proc (its full cost is paid each
// round); only the user's own agent CLIs are dropped from it afterwards, so
// the fixture never binds a real session. LOOM_EXTERNAL_PERF_HOME=<home>
// (optionally LOOM_EXTERNAL_PERF_STATE=<XDG_STATE_HOME>) measures the same
// round read-only against a real home and process table instead.
func TestExternalRoundPerformance(t *testing.T) {
	if os.Getenv("LOOM_EXTERNAL_PERF") == "" {
		t.Skip("set LOOM_EXTERNAL_PERF=1 to measure one external-session round")
	}
	if real := os.Getenv("LOOM_EXTERNAL_PERF_HOME"); real != "" {
		externalRealRounds(t, real)
		return
	}
	ix, home, _ := newIndex(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "config"))
	claude := filepath.Join(home, ".claude")
	codex := filepath.Join(home, ".codex")
	pad := strings.Repeat("x", 6000)
	const perEngine = 1200
	var claudePaths []string
	for i := 0; i < perEngine; i++ {
		cwd := fmt.Sprintf("/work/repo-%02d", i%60)
		id := fmt.Sprintf("33333333-0000-4000-8000-%012d", i)
		path := filepath.Join(claude, "projects", providers.ClaudeProjectPath(cwd), id+".jsonl")
		writeFile(t, path, ""+
			`{"type":"user","sessionId":"`+id+`","cwd":"`+cwd+`","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":"任务 `+id+`"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+id+`","cwd":"`+cwd+`","timestamp":"2026-11-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"`+pad+`"}]}}`+"\n")
		claudePaths = append(claudePaths, path)
		aged(t, path)
	}
	var codexPaths []string
	for i := 0; i < perEngine; i++ {
		id := fmt.Sprintf("019a5f00-0000-7000-8000-%012d", i)
		path := filepath.Join(codex, "sessions", "2026", "11", fmt.Sprintf("%02d", 1+i%30), "rollout-"+id+".jsonl")
		writeFile(t, path, ""+
			`{"timestamp":"2026-11-01T10:00:00Z","type":"session_meta","payload":{"id":"`+id+`","cwd":"/work/codex"}}`+"\n"+
			`{"timestamp":"2026-11-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"任务"}]}}`+"\n"+
			`{"timestamp":"2026-11-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+pad+`"}]}}`+"\n")
		codexPaths = append(codexPaths, path)
		aged(t, path)
	}
	// 50 registered Claude CLIs (real processes, so the registry's pid and
	// start identity are checked against the real table), two not written yet.
	ours := map[int]bool{}
	var live []string
	for i := 0; i < 50; i++ {
		cmd := exec.Command("sleep", "600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		pid := cmd.Process.Pid
		ours[pid] = true
		id := fmt.Sprintf("33333333-0000-4000-8000-%012d", i*20)
		if i >= 48 {
			id = fmt.Sprintf("44444444-0000-4000-8000-%012d", i)
		} else {
			live = append(live, claudePaths[i*20])
		}
		start := ""
		for deadline := time.Now().Add(5 * time.Second); start == "" && time.Now().Before(deadline); {
			start = procid.Start(pid)
		}
		register(t, claude, pid, map[string]any{"sessionId": id, "procStart": start, "cwd": fmt.Sprintf("/work/repo-%02d", (i*20)%60)})
	}
	// Two Codex CLIs holding their rollouts open.
	for i := 0; i < 2; i++ {
		dir := t.TempDir()
		cwd, _ := filepath.EvalSymlinks(dir)
		path := codexPaths[i]
		b, _ := os.ReadFile(path)
		writeFile(t, path, strings.Replace(string(b), `"cwd":"/work/codex"`, `"cwd":"`+cwd+`"`, 1))
		cmd := codexScript(t, cwd, path)
		waitHolds(t, cmd.Process.Pid, path)
		ours[cmd.Process.Pid] = true
		live = append(live, path)
	}
	for i := 0; i < 20; i++ {
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().Add(-time.Hour), CWD: "/work", RootSessionID: fmt.Sprintf("55555555-0000-4000-8000-%012d", i),
			Profile: model.Profile{Name: "x", Engine: "claude", Command: "claude"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	// The user's own agent CLIs read as gone; every other process of the
	// machine costs what it costs in production.
	classify := providers.NewProcessClassifier()
	old := readProcess
	readProcess = func(pid int, f func(procid.Info) bool) (procid.Info, bool) {
		p, ok := procid.Read(pid, f)
		if e, _ := classify.Engine(providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv}); ok && e != "" && !ours[pid] {
			return procid.Info{}, false
		}
		return p, ok
	}
	t.Cleanup(func() { readProcess = old })
	src := NewLive(ix)
	t.Cleanup(src.Close)

	ctx := context.Background()
	scan := time.Now()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	scanMS := time.Since(scan).Milliseconds()
	var rep ExternalReport
	epoch := time.Now()
	round := func(i int) time.Duration {
		// Ten live CLIs append a record between rounds.
		for j := 0; j < 10; j++ {
			path := live[((i+1)*10+j)%len(live)]
			appendFile(t, path, `{"type":"assistant","timestamp":"2026-11-05T10:00:00Z","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}`+"\n")
		}
		start := time.Now()
		owned, err := providers.ArgoSessions()
		if err != nil {
			t.Fatal(err)
		}
		// The poller's 5 s cadence (the expanded group), on a simulated
		// clock: rounds run back to back here.
		rep, err = src.External(ctx, owned, epoch.Add(time.Duration(i)*5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	var lists []time.Duration
	measured := func(i int) time.Duration {
		d := round(i)
		// A full /proc listing alone, right after the round: what every
		// round would cost without PIDsBetween, at this load.
		start := time.Now()
		procid.PIDs()
		lists = append(lists, time.Since(start))
		return d
	}
	stats := externalRounds(t, 200, measured)
	sort.Slice(lists, func(i, j int) bool { return lists[i] < lists[j] })
	stats["fullListP50Ms"] = float64(lists[len(lists)/2].Microseconds()) / 1000
	liveRows := 0
	for _, s := range rep.Sessions {
		if s.Live {
			liveRows++
		}
	}
	if liveRows != 52 {
		t.Fatalf("live rows = %d, want 50 registered + 2 codex: %+v", liveRows, rep)
	}
	stats["files"], stats["registry"], stats["scanMs"], stats["processes"] = 2*perEngine, 50, scanMS, processCount()
	reportExternalPerf(t, stats)
}

// aged dates a fixture record an hour back, as most of a real history is.
func aged(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func externalRealRounds(t *testing.T, home string) {
	if state := os.Getenv("LOOM_EXTERNAL_PERF_STATE"); state != "" {
		t.Setenv("XDG_STATE_HOME", state)
	}
	ix := New(Options{ClaudeHomes: []string{filepath.Join(home, ".claude")}, CodexHomes: []string{filepath.Join(home, ".codex")}, CacheDir: t.TempDir()})
	ctx := context.Background()
	scan := time.Now()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	scanMS := time.Since(scan).Milliseconds()
	var rep ExternalReport
	src := NewLive(ix)
	t.Cleanup(src.Close)
	// Where a round's time goes, per round.
	var tRead, tBind time.Duration
	rp, bs := readProcess, bindSession
	t.Cleanup(func() { readProcess, bindSession = rp, bs })
	readProcess = func(pid int, f func(procid.Info) bool) (procid.Info, bool) {
		start := time.Now()
		defer func() { tRead += time.Since(start) }()
		return rp(pid, f)
	}
	bindSession = func(engine string, procs []providers.ForegroundProcess) (providers.ManualSession, bool) {
		start := time.Now()
		defer func() { tBind += time.Since(start) }()
		return bs(engine, procs)
	}
	var series [][3]float64
	// Real time between rounds, as the poller would wait: the pids born in
	// between are what a round reads.
	interval := 5 * time.Second
	if v, err := time.ParseDuration(os.Getenv("LOOM_EXTERNAL_PERF_INTERVAL")); err == nil {
		interval = v
	}
	stats := externalRounds(t, 60, func(i int) time.Duration {
		time.Sleep(interval)
		tRead, tBind = 0, 0
		start := time.Now()
		owned, err := providers.ArgoSessions()
		if err != nil {
			t.Fatal(err)
		}
		rep, err = src.External(ctx, owned, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		d := time.Since(start)
		ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
		series = append(series, [3]float64{ms(d), ms(tRead), ms(tBind)})
		return d
	})
	stats["series_total_read_bind_ms"] = series
	live := 0
	for _, s := range rep.Sessions {
		if s.Live {
			live++
		}
	}
	stats["intervalS"] = interval.Seconds()
	stats["real"], stats["scanMs"], stats["rows"], stats["liveRows"], stats["unbound"], stats["unrecognized"], stats["processes"] =
		true, scanMS, len(rep.Sessions), live, rep.Unbound, rep.Unrecognized, processCount()
	reportExternalPerf(t, stats)
}

func externalRounds(t *testing.T, n int, round func(int) time.Duration) map[string]any {
	t.Helper()
	round(-1) // the first round reads every process and Touches every live file
	times := make([]time.Duration, n)
	for i := range times {
		times[i] = round(i)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	return map[string]any{"rounds": n, "p50Ms": ms(times[n/2]), "p95Ms": ms(times[n*95/100]), "maxMs": ms(times[n-1])}
}

// processCount is the number of this user's processes, of all in /proc.
func processCount() [2]int {
	l, _ := procid.PIDs()
	pids := l.PIDs
	own := 0
	for _, pid := range pids {
		if p, ok := procid.Read(pid, nil); ok && p.UID == uint32(os.Getuid()) {
			own++
		}
	}
	return [2]int{own, len(pids)}
}

func reportExternalPerf(t *testing.T, stats map[string]any) {
	b, _ := json.Marshal(stats)
	fmt.Printf("PERF %s\n", b)
	if out := os.Getenv("LOOM_EXTERNAL_PERF_OUT"); out != "" {
		name := "external-perf.json"
		if stats["real"] == true {
			name = "external-perf-real.json"
		}
		if err := os.WriteFile(filepath.Join(out, name), append(b, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
