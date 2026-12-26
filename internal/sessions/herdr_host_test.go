package sessions

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/procid"
)

func TestHerdrCoreHostLabelAndWorkspaceDeduplication(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")

	const (
		sidArgoOwned = "22222222-0000-4000-8000-000000000001"
		sidPersonaWS = "22222222-0000-4000-8000-000000000002"
		sidPersonaEx = "22222222-0000-4000-8000-000000000003"
		sidPersonaBg = "22222222-0000-4000-8000-000000000004"
		sidClassic   = "22222222-0000-4000-8000-000000000005"
	)

	register(t, claude, 201, map[string]any{"sessionId": sidArgoOwned, "cwd": "/work/ws", "procStart": "s201"})
	register(t, claude, 202, map[string]any{"sessionId": sidPersonaWS, "cwd": "/work/ws", "procStart": "s202"})
	register(t, claude, 203, map[string]any{"sessionId": sidPersonaEx, "cwd": "/tmp/scratch", "procStart": "s203"})
	register(t, claude, 204, map[string]any{"sessionId": sidPersonaBg, "cwd": "/work/ws", "procStart": "s204"})
	register(t, claude, 205, map[string]any{"sessionId": sidClassic, "cwd": "/work/ws", "procStart": "s205"})

	// An indexed foreground conversation is still live, even when its
	// terminal is already shown in the workspace.
	liveRecord(t, claude, "/work/ws", sidPersonaWS, "workspace session")
	if err := ix.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}

	fakeProcesses(t,
		procid.Info{PID: 50, PPID: 1, Name: "herdr-core", Argv: []string{"herdr-core", "hold"}, Start: "s50"},
		// 1. Argo-owned terminal on herdr-core (has LOOM_TERMINAL_ID)
		procid.Info{PID: 101, PPID: 50, PGID: 101, Session: 101, TPGID: 201, Name: "bash", Start: "s101"},
		procid.Info{PID: 201, PPID: 101, PGID: 201, Session: 101, TPGID: 201, Name: "claude", Argv: []string{"claude"}, Start: "s201"},
		// 2. Persona-started terminal inside Argo workspace /work/ws (HC_TERMINAL_ID=t7) + background job 204
		procid.Info{PID: 102, PPID: 50, PGID: 102, Session: 102, TPGID: 202, Name: "zsh", Start: "s102"},
		procid.Info{PID: 202, PPID: 102, PGID: 202, Session: 102, TPGID: 202, Name: "claude", Argv: []string{"claude"}, Start: "s202"},
		procid.Info{PID: 204, PPID: 102, PGID: 204, Session: 102, TPGID: 202, Name: "claude", Argv: []string{"claude"}, Start: "s204"},
		// 3. Herdr terminal outside Argo workspaces (/tmp/scratch, HC_TERMINAL_ID=t8)
		procid.Info{PID: 103, PPID: 50, PGID: 103, Session: 103, TPGID: 203, Name: "zsh", Start: "s103"},
		procid.Info{PID: 203, PPID: 103, PGID: 203, Session: 103, TPGID: 203, Name: "claude", Argv: []string{"claude"}, Start: "s203"},
		// A classic Herdr pane can inherit the enclosing core terminal ID.
		procid.Info{PID: 205, PGID: 205, Session: 205, TPGID: 205, Name: "claude", Start: "s205"},
	)

	oldEnv := processEnv
	t.Cleanup(func() { processEnv = oldEnv })
	envs := map[int]map[string]string{
		201: {"LOOM_TERMINAL_ID": "t001122334455", "HC_TERMINAL_ID": "t1"},
		202: {"HC_TERMINAL_ID": "t7"},
		203: {"HC_TERMINAL_ID": "t8"},
		204: {"HC_TERMINAL_ID": "t7"},
		205: {"HC_TERMINAL_ID": "t7", "HERDR_PANE_ID": "p5"},
	}
	processEnv = func(pid int, _ string, _ ...string) (map[string]string, bool) {
		return envs[pid], true
	}

	src := NewLive(ix)
	t.Cleanup(src.Close)
	src.SetArgoHCTerminal(func(hcID, cwd string, shellPID int) bool {
		return cwd == "/work/ws" || hcID == "t7" || shellPID == 102
	})

	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rep)
	if _, dup := got[sidArgoOwned]; dup {
		t.Fatalf("Argo-owned herdr-core terminal duplicated in External: %+v", got[sidArgoOwned])
	}
	if _, dup := got[sidPersonaWS]; dup {
		t.Fatalf("Workspace-matched Persona herdr-core terminal duplicated in External: %+v", got[sidPersonaWS])
	}
	outside, ok := got[sidPersonaEx]
	if !ok || outside.Host != "Herdr (t8)" {
		t.Fatalf("outside herdr-core session = %+v (ok=%v), want Host 'Herdr (t8)'", outside, ok)
	}
	bg, ok := got[sidPersonaBg]
	if !ok || bg.Host != "Herdr (t7)" {
		t.Fatalf("background job in herdr-core terminal = %+v (ok=%v), want Host 'Herdr (t7)'", bg, ok)
	}
	if classic := got[sidClassic]; !classic.Live || classic.Host != "Herdr (p5)" {
		t.Errorf("classic pane lost its identity: %q", classic.Host)
	}
}

func TestInArgoTerminalCachesProcEnvPerIncarnation(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")

	const (
		sidCached = "33333333-0000-4000-8000-000000000001"
		sidRetry  = "33333333-0000-4000-8000-000000000002"
	)

	// Choose pidCached = 243 so round 3 (243 % 24 == 3) triggers refresh re-read.
	const (
		pidCached = 243 // 243 % 24 == 3
		pidRetry  = 245
	)

	register(t, claude, pidCached, map[string]any{"sessionId": sidCached, "cwd": "/work/a", "procStart": "s1"})
	register(t, claude, pidRetry, map[string]any{"sessionId": sidRetry, "cwd": "/work/b", "procStart": "r1"})

	table := fakeProcesses(t,
		procid.Info{PID: 50, PPID: 1, Name: "herdr-core", Argv: []string{"herdr-core", "hold"}, Start: "s50"},
		procid.Info{PID: 101, PPID: 50, PGID: 101, Session: 101, TPGID: pidCached, Name: "zsh", Start: "s101"},
		procid.Info{PID: pidCached, PPID: 101, PGID: pidCached, Session: 101, TPGID: pidCached, Name: "claude", Argv: []string{"claude"}, Start: "s1"},
		procid.Info{PID: 102, PPID: 50, PGID: 102, Session: 102, TPGID: pidRetry, Name: "zsh", Start: "s102"},
		procid.Info{PID: pidRetry, PPID: 102, PGID: pidRetry, Session: 102, TPGID: pidRetry, Name: "claude", Argv: []string{"claude"}, Start: "r1"},
	)

	oldEnv := processEnv
	t.Cleanup(func() { processEnv = oldEnv })

	envReads := map[int]int{}
	retryFail := true
	cachedEnv := map[string]string{"HC_TERMINAL_ID": "hc-a"}
	processEnv = func(pid int, _ string, keys ...string) (map[string]string, bool) {
		isTermLookup := false
		for _, k := range keys {
			if k == "LOOM_TERMINAL_ID" {
				isTermLookup = true
				break
			}
		}
		if isTermLookup {
			envReads[pid]++
		}
		switch pid {
		case pidCached:
			return cachedEnv, true
		case pidRetry:
			if retryFail {
				return nil, false
			}
			return map[string]string{"LOOM_TERMINAL_ID": "loom-1"}, true
		default:
			return nil, true
		}
	}

	src := NewLive(ix)
	t.Cleanup(src.Close)
	matchHC := false
	argoHCCalls := 0
	src.SetArgoHCTerminal(func(hcID, cwd string, shellPID int) bool {
		if hcID == "hc-a" {
			argoHCCalls++
			return matchHC
		}
		return false
	})

	now := time.Now()
	// Round 1: pidCached reads env once (not excluded because matchHC=false);
	// pidRetry gets !ok (transient failure -> not excluded, not cached).
	rep, err := src.External(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rep)
	if _, ok := got[sidCached]; !ok {
		t.Fatalf("round 1: expected sidCached external")
	}
	if _, ok := got[sidRetry]; !ok {
		t.Fatalf("round 1: expected sidRetry external on transient !ok")
	}
	if envReads[pidCached] != 1 || envReads[pidRetry] != 1 {
		t.Fatalf("round 1 envReads = %v, want 1 each", envReads)
	}

	// Round 2: flip matchHC=true dynamically and resolve pidRetry's transient error.
	// pidCached must NOT re-read processEnv, yet MUST re-evaluate argoHC and now be excluded.
	// pidRetry MUST retry processEnv because !ok was not cached, and now be excluded (LOOM_TERMINAL_ID).
	matchHC = true
	retryFail = false
	rep, err = src.External(context.Background(), nil, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	got = byID(rep)
	if _, dup := got[sidCached]; dup {
		t.Fatalf("round 2: sidCached should be excluded after argoHC flipped true")
	}
	if _, dup := got[sidRetry]; dup {
		t.Fatalf("round 2: sidRetry should be excluded after transient !ok healed")
	}
	if envReads[pidCached] != 1 {
		t.Fatalf("round 2: pidCached processEnv reads = %d, want 1 (cached)", envReads[pidCached])
	}
	if envReads[pidRetry] != 2 {
		t.Fatalf("round 2: pidRetry processEnv reads = %d, want 2 (retried after !ok)", envReads[pidRetry])
	}
	if argoHCCalls != 2 {
		t.Fatalf("round 2: argoHCCalls = %d, want 2 (re-evaluated dynamically)", argoHCCalls)
	}

	// Round 3 (l.round == 3 == pidCached % procRotation): change pidCached Start
	// and its env to LOOM_TERMINAL_ID (no longer calling argoHC).
	// refresh() must invalidate cur.termEnv on Start change, forcing a fresh read.
	matchHC = false
	cachedEnv = map[string]string{"LOOM_TERMINAL_ID": "loom-reincarnated"}
	p := table[pidCached]
	p.Start = "s2-reincarnated"
	table[pidCached] = p
	register(t, claude, pidCached, map[string]any{"sessionId": sidCached, "cwd": "/work/a", "procStart": "s2-reincarnated"})

	rep, err = src.External(context.Background(), nil, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, dup := byID(rep)[sidCached]; dup {
		t.Fatalf("round 3: reincarnated pidCached with LOOM_TERMINAL_ID should be excluded")
	}
	if envReads[pidCached] != 2 {
		t.Fatalf("round 3: pidCached processEnv reads = %d, want 2 (invalidated on Start change)", envReads[pidCached])
	}

	// Also verify Name change invalidates termEnv during refresh.
	src.mu.Lock()
	cur := src.procs[pidCached]
	if cur.termEnv == nil || cur.termEnv.loomID != "loom-reincarnated" {
		src.mu.Unlock()
		t.Fatalf("expected cached termEnv after round 3, got %+v", cur.termEnv)
	}
	// Align next round with pidCached's rotation turn so refresh re-reads it.
	src.round = pidCached - 1
	p.Name = "claude-new"
	table[pidCached] = p
	cachedEnv = map[string]string{}
	src.mu.Unlock()

	rep, err = src.External(context.Background(), nil, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if envReads[pidCached] != 3 {
		t.Fatalf("round 4: pidCached processEnv reads = %d, want 3 (invalidated on Name change)", envReads[pidCached])
	}
	if _, ok := byID(rep)[sidCached]; !ok {
		t.Fatalf("round 4: pidCached with empty env after Name change should be external")
	}
}

func TestDirectHerdrChildUnderScriptInitNotClassifiedAsScript(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	const sid = "44444444-0000-4000-8000-000000000001"
	register(t, claude, 301, map[string]any{"sessionId": sid, "cwd": "/tmp/direct-hc", "procStart": "s301"})

	// PID 1 is python3 (e.g. sandbox-init.py or container entrypoint), PID 20 is
	// a shell launcher (`sh -c herdr-core hold`), PID 50 is herdr-core, and
	// PID 301 is a direct `claude --resume` child without an intermediate shell.
	fakeProcesses(t,
		procid.Info{PID: 1, PPID: 0, Name: "python3", Argv: []string{"python3", "sandbox-init.py"}, Start: "s1"},
		procid.Info{PID: 20, PPID: 1, Name: "sh", Argv: []string{"sh", "-c", "herdr-core hold"}, Start: "s20"},
		procid.Info{PID: 50, PPID: 20, Name: "herdr-core", Argv: []string{"herdr-core", "hold"}, Start: "s50"},
		procid.Info{PID: 301, PPID: 50, PGID: 301, Session: 301, TPGID: 301, Name: "claude", Argv: []string{"claude", "--resume", sid}, Start: "s301"},
	)

	oldEnv := processEnv
	t.Cleanup(func() { processEnv = oldEnv })
	processEnv = func(pid int, _ string, _ ...string) (map[string]string, bool) {
		if pid == 301 {
			return map[string]string{"HC_TERMINAL_ID": "t2"}, true
		}
		return nil, true
	}

	src := NewLive(ix)
	t.Cleanup(src.Close)
	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got, ok := byID(rep)[sid]
	if !ok || got.Host != "Herdr (t2)" {
		t.Fatalf("direct herdr-core child under script PID 1 = %+v (ok=%v), want Host 'Herdr (t2)'", got, ok)
	}
}

