package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
)

var (
	errSkipV1074Build = errors.New("skip v1.0.74 build")

	v1074BinaryOnce = sync.OnceValues(func() (string, error) {
		if prebuilt := strings.TrimSpace(os.Getenv("LOOM_TEST_V1074_BINARY")); prebuilt != "" {
			return prebuilt, nil
		}
		repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			return "", err
		}
		if err := exec.Command("git", "-C", repoRoot, "rev-parse", "--verify", "v1.0.74^{commit}").Run(); err != nil {
			return "", fmt.Errorf("%w: v1.0.74 tag not present: %v", errSkipV1074Build, err)
		}
		baseDir := strings.TrimSpace(os.Getenv("LOOM_TEST_HOME"))
		outDir, err := os.MkdirTemp(baseDir, "argo-v74-bin-")
		if err != nil {
			return "", err
		}
		srcDir, err := os.MkdirTemp(baseDir, "argo-v74-src-")
		if err != nil {
			return "", err
		}
		defer func() { _ = os.RemoveAll(srcDir) }()

		tarPath := filepath.Join(srcDir, "v74.tar")
		arch := exec.Command("git", "-C", repoRoot, "archive", "--format=tar", "-o", tarPath, "v1.0.74^{tree}")
		if out, err := arch.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git archive v1.0.74: %w %s", err, out)
		}
		untar := exec.Command("tar", "-xf", tarPath, "-C", srcDir)
		if out, err := untar.CombinedOutput(); err != nil {
			return "", fmt.Errorf("untar v1.0.74: %w %s", err, out)
		}
		_ = os.Remove(tarPath)

		goBin := strings.TrimSpace(os.Getenv("GO"))
		if goBin == "" {
			goBin = "go"
		}
		v74Bin := filepath.Join(outDir, "argo-v1.0.74")
		buildCmd := exec.Command(goBin, "build", "-buildvcs=false", "-ldflags", "-X loom/internal/server.Version=v1.0.74 -X loom/internal/server.Commit=adbd641d", "-o", v74Bin, "./cmd/loomd")
		buildCmd.Dir = srcDir
		buildCmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			text := string(out)
			if strings.Contains(text, "GOPROXY=off") || strings.Contains(text, "missing go.sum entry") || strings.Contains(text, "dial tcp") {
				return "", fmt.Errorf("%w: offline v1.0.74 module cache: %s", errSkipV1074Build, text)
			}
			return "", fmt.Errorf("build v1.0.74: %w %s", err, text)
		}
		return v74Bin, nil
	})
)

type attentionAgentCheck struct {
	Scanning bool `json:"scanning"`
	Loading  int  `json:"loading"`
	Agents   []struct {
		Run       string `json:"run"`
		Terminal  string `json:"terminal"`
		EndReason string `json:"endReason"`
	} `json:"agents"`
}

// TestE2ELosslessUpgradeFromRealV1074 verifies the exact production upgrade
// scenario: a real v1.0.74 ptyd owning live interactive shells and a live
// v1.0.74 `argo _agent` wrapper session is hot-upgraded in one click via
// POST /api/components/ptyd/restart on a HEAD serve process, with:
//   - 0 terminals lost and identical OS child PIDs before and after,
//   - 0 false ptyd_restart alerts or EndPTYDRestart/end_note.json verdicts,
//   - clean WebSocket reconnect across ?since=<offset>&epoch=legacy (Resume:false)
//     AND positive Resume:true on matching ?since=<offset>&epoch=<streamEpoch>,
//   - clean post-upgrade v1.0.74 `_agent` -> HEAD `release-agent-safe` login
//     shell handoff verified via arithmetic shell evaluation (non-echo).
func TestE2ELosslessUpgradeFromRealV1074(t *testing.T) {
	if testing.Short() {
		t.Skip("builds v1.0.74 and HEAD binaries")
	}
	v74Bin, err := v1074BinaryOnce()
	if err != nil {
		if errors.Is(err, errSkipV1074Build) {
			t.Skip(err)
		}
		t.Fatal(err)
	}

	e := newE2E(t)
	headBytes, err := os.ReadFile(e.bin)
	if err != nil {
		t.Fatal(err)
	}
	v74Bytes, err := os.ReadFile(v74Bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.bin); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.bin, v74Bytes, 0755); err != nil {
		t.Fatal(err)
	}

	fakeCLI := filepath.Join(e.base, "bin", "fakev74cc")
	fakeScript := "#!/bin/sh\necho \"v74-agent-ready run=$LOOM_RUN_ID pid=$$\"\nwhile IFS= read -r line; do\n  echo \"v74-agent-echo:$line\"\n  if [ \"$line\" = \"EXIT_AGENT\" ]; then\n    exit 0\n  fi\ndone\n"
	if err := os.WriteFile(fakeCLI, []byte(fakeScript), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"FakeV74","engine":"claude","command":"fakev74cc"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}

	e.startDaemon()
	tokOut, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tokOut)

	project := filepath.Join(e.base, "home", "proj-v74")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if c := e.project("v74-upgrade", []string{project}, &ws); c != 200 {
		t.Fatalf("create project: %d", c)
	}

	// 1. Open interactive shell terminal on v1.0.74 ptyd.
	var shellTerm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "command": []string{"/bin/sh"}}, &shellTerm); c != 200 {
		t.Fatalf("create shell terminal: %d", c)
	}
	shellConn := e.attach(shellTerm.ID)
	shellConn.Write(context.Background(), websocket.MessageBinary, []byte("export V74_SECRET_STATE=INTACT_9001; echo $$ > shell.pid; echo v74-shell-ready\n"))
	screenUntil(t, shellConn, "v74-shell-ready")
	shellConn.CloseNow()

	var shellOSPID int
	waitUntil(t, 5*time.Second, "v74 shell.pid", func() bool {
		raw, rerr := os.ReadFile(filepath.Join(project, "shell.pid"))
		if rerr != nil {
			return false
		}
		shellOSPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return shellOSPID > 0
	})

	// 2. Open managed v1.0.74 `argo _agent` session on v1.0.74 ptyd.
	var agentTerm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": project, "profile": "FakeV74"}, &agentTerm); c != 200 || agentTerm.Agent == nil {
		t.Fatalf("create v1.0.74 agent: %d %+v", c, agentTerm)
	}
	agentConn := e.attach(agentTerm.ID)
	screenUntil(t, agentConn, "v74-agent-ready run="+agentTerm.Agent.Run)
	agentConn.Write(context.Background(), websocket.MessageBinary, []byte("PRE_UPGRADE_PING\n"))
	screenUntil(t, agentConn, "v74-agent-echo:PRE_UPGRADE_PING")
	agentConn.CloseNow()

	rtPath := filepath.Join(e.base, "state", "loom", "sessions", agentTerm.Agent.Run, "runtime.json")
	var rtBefore model.Runtime
	if rawRT, rerr := os.ReadFile(rtPath); rerr != nil || json.Unmarshal(rawRT, &rtBefore) != nil || rtBefore.PID <= 0 {
		t.Fatalf("read runtime.json before upgrade: err=%v raw=%s", rerr, rawRT)
	}

	v74PTYDPID := e.ptydPID()
	if v74PTYDPID <= 0 {
		t.Fatal("missing v1.0.74 ptyd pid")
	}

	// 3. Upgrade binary on disk to HEAD and restart serve.
	if err := os.WriteFile(e.bin+".head", headBytes, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.bin+".head", e.bin); err != nil {
		t.Fatal(err)
	}
	oldServe := e.servePID()
	if oldServe <= 0 {
		t.Fatal("missing v1.0.74 serve pid")
	}
	_ = syscall.Kill(oldServe, syscall.SIGKILL)
	e.waitServe(30*time.Second, func(pid int) bool { return pid != oldServe })
	waitUntil(t, 30*time.Second, "HEAD serve healthy", func() bool {
		return e.api(http.MethodGet, "/api/health", nil, nil) == 200
	})

	// Ensure HEAD serve's agentHub/endRecorder observed v74PTYDPID BEFORE hot restart!
	waitUntil(t, 10*time.Second, "attention observed v1.0.74 ptyd", func() bool {
		var snap attentionAgentCheck
		if e.api(http.MethodGet, "/api/attention", nil, &snap) != 200 || snap.Scanning || snap.Loading > 0 {
			return false
		}
		for _, a := range snap.Agents {
			if a.Run == agentTerm.Agent.Run && a.Terminal == agentTerm.ID && a.EndReason == "" {
				return true
			}
		}
		return false
	})

	if gotPID := e.ptydPID(); gotPID != v74PTYDPID {
		t.Fatalf("ptyd pid changed during serve restart: %d -> %d", v74PTYDPID, gotPID)
	}
	var dv driftView
	if c := e.api(http.MethodGet, "/api/components", nil, &dv); c != 200 {
		t.Fatalf("GET /api/components: %d", c)
	}
	foundHotPTYD := false
	for _, comp := range dv.Components {
		if comp.Name == "ptyd" {
			if comp.Current || comp.Restart != "hot" {
				t.Fatalf("unexpected ptyd component state before hot upgrade: %+v", comp)
			}
			if comp.BlockedBy != "supervise" || comp.BlockedReason == "" {
				t.Fatalf("expected ptyd blocked by old v1.0.74 supervisor, got %+v", comp)
			}
			foundHotPTYD = true
		}
	}
	if !foundHotPTYD {
		t.Fatalf("ptyd missing from /api/components: %+v", dv.Components)
	}

	// 4. The old v1.0.74 supervisor cannot recognize the lossless handoff
	// marker, so ptyd hot restart must be refused until supervise is current.
	if c := e.api(http.MethodPost, "/api/components/ptyd/restart", nil, nil); c != http.StatusConflict {
		t.Fatalf("POST /api/components/ptyd/restart while supervise stale: %d, want 409", c)
	}
	if gotPID := e.ptydPID(); gotPID != v74PTYDPID {
		t.Fatalf("blocked ptyd restart changed ptyd pid: %d -> %d", v74PTYDPID, gotPID)
	}
	oldSup := e.supervisorPID()
	if c := e.api(http.MethodPost, "/api/components/supervise/restart", nil, nil); c != http.StatusAccepted {
		t.Fatalf("POST /api/components/supervise/restart: %d", c)
	}
	waitUntil(t, 60*time.Second, "a new HEAD supervisor", func() bool {
		p := e.supervisorPID()
		return p > 0 && p != oldSup
	})
	waitUntil(t, 30*time.Second, "HEAD serve back", func() bool {
		return e.api(http.MethodGet, "/api/health", nil, nil) == 200
	})
	waitUntil(t, 60*time.Second, "the restart helper exits", func() bool { return !e.running("_restart-stack") })
	if got := e.components(); got["supervise"] != 1 || got["serve"] != 1 || got["ptyd"] != 0 {
		t.Fatalf("after supervisor upgrade: %v", got)
	}
	if gotPID := e.ptydPID(); gotPID != v74PTYDPID {
		t.Fatalf("supervisor upgrade changed v1.0.74 ptyd pid: %d -> %d", v74PTYDPID, gotPID)
	}
	waitUntil(t, 10*time.Second, "new HEAD serve observed v1.0.74 ptyd", func() bool {
		var snap attentionAgentCheck
		if e.api(http.MethodGet, "/api/attention", nil, &snap) != 200 || snap.Scanning || snap.Loading > 0 {
			return false
		}
		for _, a := range snap.Agents {
			if a.Run == agentTerm.Agent.Run && a.Terminal == agentTerm.ID && a.EndReason == "" {
				return true
			}
		}
		return false
	})

	// 5. Trigger one-click lossless ptyd upgrade from v1.0.74 -> HEAD!
	if c := e.api(http.MethodPost, "/api/components/ptyd/restart", nil, nil); c != 202 {
		t.Fatalf("POST /api/components/ptyd/restart: %d", c)
	}
	waitUntil(t, 30*time.Second, "ptyd upgraded to HEAD", func() bool {
		return e.components()["ptyd"] == 1
	})
	headPTYDPID := e.ptydPID()
	if headPTYDPID <= 0 || headPTYDPID == v74PTYDPID {
		t.Fatalf("expected new HEAD ptyd PID != %d, got %d", v74PTYDPID, headPTYDPID)
	}
	var afterHandoff driftView
	if c := e.api(http.MethodGet, "/api/components", nil, &afterHandoff); c != 200 {
		t.Fatalf("GET /api/components after handoff: %d", c)
	}
	if afterHandoff.Handoff == nil || afterHandoff.Handoff.Status != "preserved" ||
		afterHandoff.Handoff.BeforeTerminals < 2 || afterHandoff.Handoff.KeptTerminals != afterHandoff.Handoff.BeforeTerminals ||
		afterHandoff.Handoff.BeforeAgents < 1 || afterHandoff.Handoff.KeptAgents != afterHandoff.Handoff.BeforeAgents {
		t.Fatalf("handoff report after v1.0.74 -> HEAD upgrade = %+v", afterHandoff.Handoff)
	}

	// Verify /api/attention scanned HEAD ptyd with zero false endReason!
	waitUntil(t, 10*time.Second, "attention observed HEAD ptyd", func() bool {
		var snap attentionAgentCheck
		if e.api(http.MethodGet, "/api/attention", nil, &snap) != 200 || snap.Scanning || snap.Loading > 0 {
			return false
		}
		for _, a := range snap.Agents {
			if a.Run == agentTerm.Agent.Run {
				if a.EndReason != "" {
					t.Fatalf("readopted v1.0.74 agent got false endReason=%q in /api/attention: %+v", a.EndReason, a)
				}
				return a.Terminal == agentTerm.ID
			}
		}
		return false
	})

	// 5. Verify shell terminal survived with exact OS PID and env state, then test
	//    both legacy-epoch rejection (Resume:false) and matching-epoch Resume:true!
	verifyShellConn := e.attach(shellTerm.ID)
	verifyShellConn.Write(context.Background(), websocket.MessageBinary, []byte("echo check-$V74_SECRET_STATE-$$\n"))
	screenUntil(t, verifyShellConn, fmt.Sprintf("check-INTACT_9001-%d", shellOSPID))
	verifyShellConn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	dialSnapshot := func(query string) (bool, int64, int64, string) {
		t.Helper()
		wsURL := fmt.Sprintf("ws://127.0.0.1:%d/api/terminals/%s/io?%s", e.port(), shellTerm.ID, query)
		wsConn, _, derr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPClient: client,
			HTTPHeader: http.Header{
				"Authorization": {"Bearer " + e.token},
				"Origin":        {origin},
			},
		})
		if derr != nil {
			t.Fatalf("dial %s: %v", query, derr)
		}
		defer wsConn.CloseNow()
		_, frame, rerr := wsConn.Read(ctx)
		if rerr != nil {
			t.Fatalf("read first frame (%s): %v", query, rerr)
		}
		var snap struct {
			Type        string `json:"type"`
			Resume      bool   `json:"resume"`
			Offset      int64  `json:"offset"`
			End         *int64 `json:"end"`
			StreamEpoch string `json:"streamEpoch"`
		}
		if err := json.Unmarshal(frame, &snap); err != nil || snap.Type != "snapshot" || snap.End == nil {
			t.Fatalf("invalid snapshot (%s): %v (%s)", query, err, frame)
		}
		return snap.Resume, snap.Offset, *snap.End, snap.StreamEpoch
	}

	// Un-reloaded pre-v1.0.170 browser tab (no epoch= query param at all) MUST also get Resume:false!
	resumed0, _, end0, epoch0 := dialSnapshot("flow=1&since=5")
	if resumed0 || epoch0 == "" || end0 < 5 {
		t.Fatalf("missing-epoch pre-v1.0.170 tab reconnect: resume=%v end=%d epoch=%q (want resume=false, end>=5, non-empty epoch)", resumed0, end0, epoch0)
	}
	resumed1, _, end1, epoch1 := dialSnapshot("flow=1&since=5&epoch=legacy")
	if resumed1 || epoch1 == "" || end1 < 5 {
		t.Fatalf("legacy epoch reconnect: resume=%v end=%d epoch=%q (want resume=false, end>=5, non-empty epoch)", resumed1, end1, epoch1)
	}
	resumed2, off2, _, epoch2 := dialSnapshot(fmt.Sprintf("flow=1&since=5&epoch=%s", epoch1))
	if !resumed2 || off2 != 5 || epoch2 != epoch1 {
		t.Fatalf("matching epoch reconnect: resume=%v offset=%d epoch=%q (want true, 5, %q)", resumed2, off2, epoch2, epoch1)
	}

	// 6. Verify v1.0.74 `_agent` wrapper survived with exact PID and hands off
	//    cleanly to an interactive login shell via release-agent-safe!
	var agentInfoAfter term
	if c := e.api(http.MethodGet, "/api/terminals/"+agentTerm.ID, nil, &agentInfoAfter); c != 200 || !agentInfoAfter.Alive || agentInfoAfter.Agent == nil {
		t.Fatalf("v1.0.74 agent wrapper did not survive lossless upgrade: code=%d got=%+v", c, agentInfoAfter)
	}
	if syscall.Kill(rtBefore.PID, 0) != nil {
		t.Fatalf("v1.0.74 wrapper PID %d died during lossless upgrade", rtBefore.PID)
	}

	verifyAgentConn := e.attach(agentTerm.ID)
	defer verifyAgentConn.CloseNow()
	if c := e.api(http.MethodPost, "/api/terminals/"+agentTerm.ID+"/input", map[string]any{"data": "PING_AFTER_HOT_UPGRADE\n"}, nil); c != http.StatusOK {
		t.Fatalf("POST /input PING_AFTER_HOT_UPGRADE: %d", c)
	}
	screenUntil(t, verifyAgentConn, "v74-agent-echo:PING_AFTER_HOT_UPGRADE")

	if c := e.api(http.MethodPost, "/api/terminals/"+agentTerm.ID+"/input", map[string]any{"data": "EXIT_AGENT\n"}, nil); c != http.StatusOK {
		t.Fatalf("POST /input EXIT_AGENT: %d", c)
	}
	screenUntil(t, verifyAgentConn, "Agent 已退出（代码 0）。已在此终端返回 shell")
	waitUntil(t, 10*time.Second, "v1.0.74 wrapper releases terminal back to login shell", func() bool {
		var released term
		return e.api(http.MethodGet, "/api/terminals/"+agentTerm.ID, nil, &released) == http.StatusOK && released.Alive && released.Agent == nil
	})

	const shellCmd = "echo SHELL_AFTER_V74_AGENT_$((20+22))\n"
	const shellWant = "SHELL_AFTER_V74_AGENT_42"
	if c := e.api(http.MethodPost, "/api/terminals/"+agentTerm.ID+"/input", map[string]any{"data": shellCmd}, nil); c != http.StatusOK {
		t.Fatalf("POST /input post-exit shell check: %d", c)
	}
	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	frames := make(chan []byte, 32)
	readErr := make(chan error, 1)
	go func() {
		for {
			kind, data, rerr := verifyAgentConn.Read(readCtx)
			if rerr != nil {
				select {
				case readErr <- rerr:
				default:
				}
				return
			}
			if kind == websocket.MessageBinary {
				select {
				case frames <- data:
				case <-readCtx.Done():
					return
				}
			}
		}
	}()
	var shellOut strings.Builder
	retryTicker := time.NewTicker(500 * time.Millisecond)
	for !strings.Contains(shellOut.String(), shellWant) {
		select {
		case data := <-frames:
			shellOut.Write(data)
		case <-retryTicker.C:
			if c := e.api(http.MethodPost, "/api/terminals/"+agentTerm.ID+"/input", map[string]any{"data": shellCmd}, nil); c != http.StatusOK {
				retryTicker.Stop()
				readCancel()
				t.Fatalf("POST /input post-exit shell retry: %d", c)
			}
		case rerr := <-readErr:
			retryTicker.Stop()
			readCancel()
			t.Fatalf("waiting for %q: %v; got %q", shellWant, rerr, shellOut.String())
		}
	}
	retryTicker.Stop()
	readCancel()

	// Strict post-exit checks on runtime.json AND end_note.json!
	rawRT, err := os.ReadFile(rtPath)
	if err != nil {
		t.Fatalf("read runtime.json after agent exit: %v", err)
	}
	var rtAfter model.Runtime
	if err := json.Unmarshal(rawRT, &rtAfter); err != nil {
		t.Fatalf("unmarshal runtime.json after agent exit: %v (%s)", err, rawRT)
	}
	if rtAfter.Exited == nil || rtAfter.ExitCode == nil || *rtAfter.ExitCode != 0 || rtAfter.EndReason != model.EndExit {
		t.Fatalf("unexpected runtime.json after v1.0.74 agent exit: want exit_code=0 end_reason=%q, got %s", model.EndExit, rawRT)
	}
	endNotePath := filepath.Join(e.base, "state", "loom", "sessions", agentTerm.Agent.Run, "end_note.json")
	rawEndNote, err := os.ReadFile(endNotePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read end_note.json: %v", err)
	}
	if err == nil {
		var note model.EndNote
		if err := json.Unmarshal(rawEndNote, &note); err != nil {
			t.Fatalf("unmarshal end_note.json: %v (%s)", err, rawEndNote)
		}
		if note.LostAt != nil {
			t.Fatalf("readopted v1.0.74 agent was falsely marked lost in end_note.json: %s", rawEndNote)
		}
	}
}
