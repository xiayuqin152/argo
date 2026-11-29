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
	)

	register(t, claude, 201, map[string]any{"sessionId": sidArgoOwned, "cwd": "/work/ws", "procStart": "s201"})
	register(t, claude, 202, map[string]any{"sessionId": sidPersonaWS, "cwd": "/work/ws", "procStart": "s202"})
	register(t, claude, 203, map[string]any{"sessionId": sidPersonaEx, "cwd": "/tmp/scratch", "procStart": "s203"})
	register(t, claude, 204, map[string]any{"sessionId": sidPersonaBg, "cwd": "/work/ws", "procStart": "s204"})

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
	)

	oldEnv := processEnv
	t.Cleanup(func() { processEnv = oldEnv })
	envs := map[int]map[string]string{
		201: {"LOOM_TERMINAL_ID": "t001122334455", "HC_TERMINAL_ID": "t1"},
		202: {"HC_TERMINAL_ID": "t7"},
		203: {"HC_TERMINAL_ID": "t8"},
		204: {"HC_TERMINAL_ID": "t7"},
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
}
