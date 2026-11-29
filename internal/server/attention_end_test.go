package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

const attentionEndFixture = "../../mac/Tests/LoomKitTests/Fixtures/attention-asking-and-killed.json"

func attentionEntry(snap map[string]any, run string) map[string]any {
	for _, item := range snap["agents"].([]any) {
		if m := item.(map[string]any); m["run"] == run {
			return m
		}
	}
	return nil
}

// attentionOf is one run's entry in GET /api/attention, nil when absent.
func attentionOf(t *testing.T, e *env, run string) (map[string]any, map[string]any) {
	t.Helper()
	var snap map[string]any
	e.api(http.MethodGet, "/api/attention", nil, &snap)
	return snap, attentionEntry(snap, run)
}

func waitAttentionSnapshot(t *testing.T, e *env, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var snap map[string]any
		e.api(http.MethodGet, "/api/attention", nil, &snap)
		if ok(snap) {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("attention snapshot never matched: %v", snap)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitAttention(t *testing.T, e *env, run string, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	var entry map[string]any
	snap := waitAttentionSnapshot(t, e, func(snap map[string]any) bool {
		entry = attentionEntry(snap, run)
		return entry != nil && ok(entry)
	})
	return snap
}

// killCLI SIGKILLs the run's CLI and records what the real _agent wrapper
// records then (the test's fake wrapper execs the CLI and writes nothing;
// cmd/loomd TestWrapperEndReason and e2e-end-reason cover the real one).
func killCLI(t *testing.T, e *env, term string, m model.Manifest) {
	t.Helper()
	info, err := e.s.PTY.Get(term)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(info.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	now, code := time.Now().UTC(), 137
	full, avail := 0.0, 41.5
	rt := model.Runtime{LaunchID: m.LaunchID, PID: info.PID, Started: now.Add(-time.Minute), Exited: &now, ExitCode: &code,
		EndReason: model.EndSignal(9), EndMemory: &model.EndMemory{FullAvg60: &full, AvailablePercent: &avail}}
	if err := store.Write(m.ID, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
}

// FT79-01 and FT74-01 on the shell's snapshot: a done turn that ends with a
// question carries it until the user looks at the run; a CLI killed by
// SIGKILL carries its end reason, the page's sentence and endUnseen until
// the user looks. The shape is the one the shell's fixture pins.
func TestAttentionCarriesAskingAndUnexpectedEnds(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, ask := notificationAgent(t, e, ws, a)
	killedTerm, killed := notificationAgent(t, e, ws, a)

	transcript := filepath.Join(e.home, ".claude", "projects", "p", ask.RootSessionID+".jsonl")
	write(t, transcript, "")
	notificationHook(t, ask, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcript})
	notificationHook(t, ask, "UserPromptSubmit", map[string]any{"prompt": "改一下登录"})
	waitCard(t, e, ws, ask.ID, func(c agentCard) bool { return c.State == state.Working })
	at := time.Now().UTC()
	stamp := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339Nano) }
	write(t, transcript, strings.Join([]string{
		`{"type":"user","timestamp":"` + stamp(0) + `","uuid":"u1","message":{"role":"user","content":"改一下登录"}}`,
		`{"type":"assistant","timestamp":"` + stamp(time.Millisecond) + `","uuid":"a1","message":{"role":"assistant","content":[{"type":"text","text":"改完了，测试通过。\n\n要我 push 到 !1651 跑 CI 吗？"}]}}`,
	}, "\n")+"\n")
	notificationHook(t, ask, "Stop", nil)
	// The transcript and the Stop hook are read on their own ticks.
	card := waitCard(t, e, ws, ask.ID, func(c agentCard) bool { return c.State == state.Done && c.EndsAsking != "" })
	if card.EndsAsking != "要我 push 到 !1651 跑 CI 吗？" {
		t.Fatalf("card endsAsking %q", card.EndsAsking)
	}

	killCLI(t, e, killedTerm.ID, killed)
	snap := waitAttentionSnapshot(t, e, func(snap map[string]any) bool {
		killedEntry := attentionEntry(snap, killed.ID)
		askingEntry := attentionEntry(snap, ask.ID)
		return snap["errors"] == float64(1) && snap["working"] == float64(0) &&
			killedEntry != nil && killedEntry["state"] == string(state.Error) && killedEntry["endReason"] == "signal:9" &&
			askingEntry != nil && askingEntry["asking"] == "要我 push 到 !1651 跑 CI 吗？"
	})
	_, k := attentionOf(t, e, killed.ID)
	if text, _ := k["endText"].(string); !strings.HasPrefix(text, "Agent 进程被信号 9（SIGKILL）结束；当时") || !strings.Contains(text, "可用内存") || k["endUnseen"] != true {
		t.Fatalf("killed entry %v", k)
	}
	if _, a := attentionOf(t, e, ask.ID); a["asking"] != "要我 push 到 !1651 跑 CI 吗？" {
		t.Fatalf("asking entry %v", a)
	}

	data, err := os.ReadFile(attentionEndFixture)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Snapshot map[string]any `json:"snapshot"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	matchAttentionFixture(t, "snapshot", snap, fixture.Snapshot, map[string]string{ask.ID: "run-asking", killed.ID: "run-killed"})

	// Looking at a run clears both marks.
	e.api(http.MethodPost, "/api/agents/"+ask.ID+"/seen", nil, nil)
	e.api(http.MethodPost, "/api/agents/"+killed.ID+"/seen", nil, nil)
	if _, a := attentionOf(t, e, ask.ID); a["asking"] != nil || a["lastReply"] != "改完了，测试通过。 要我 push 到 !1651 跑 CI 吗？" {
		t.Fatalf("after seen: no asking, and 「完成了」 quotes the reply (FT74-02): %v", a)
	}
	if _, k := attentionOf(t, e, killed.ID); k["endUnseen"] != nil || k["endReason"] != "signal:9" {
		t.Fatalf("killed after seen: %v", k)
	}
	// A new turn clears the question as well (the state is working again).
	notificationHook(t, ask, "UserPromptSubmit", map[string]any{"prompt": "好"})
	waitCard(t, e, ws, ask.ID, func(c agentCard) bool { return c.EndsAsking == "" })
}

// A run lost on another ptyd has no terminal in this one: the snapshot lists
// it while it stays lost and undismissed, and says it is still scanning this
// ptyd for lost runs (a missing run may be one of them) until it is done.
// Its label is the page's cliLabel name, like a live run's.
func TestAttentionListsLostRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	// The wrapper is this test process, which "runs under another ptyd".
	m := model.Manifest{Version: 1, ID: "lost-run", WorkspaceID: ws, CWD: a, LaunchID: "L-lost", Created: time.Now(), Profile: model.Profile{Name: "claude", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	rt := model.Runtime{LaunchID: m.LaunchID, PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now().UTC()}
	if err := store.Write(m.ID, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
	scanning, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	free := func() { released.Do(func() { close(release) }) }
	t.Cleanup(free) // a failure below must not leave the poll blocked
	e.s.ends.parent = func(pid int) (int, bool) {
		if pid != os.Getpid() {
			return 0, false
		}
		once.Do(func() { close(scanning); <-release })
		return 1, true
	}
	_, unsub := e.s.agents.subscribe() // the poll scans while someone listens
	defer unsub()
	<-scanning
	snap, entry := attentionOf(t, e, m.ID)
	if snap["scanning"] != true || entry != nil {
		t.Fatalf("during the scan: scanning %v, entry %v", snap["scanning"], entry)
	}
	free()
	waitAttention(t, e, m.ID, func(entry map[string]any) bool {
		return entry["endReason"] == model.EndPTYDLost && entry["terminal"] == "" && entry["endUnseen"] == true && entry["label"] == "Claude Code" &&
			strings.Contains(entry["endText"].(string), "旧的 ptyd")
	})
	if snap, _ := attentionOf(t, e, m.ID); snap["scanning"] != nil {
		t.Fatalf("after the scan: scanning %v", snap["scanning"])
	}
	// BG105-02: looking at it (the session library lists it) clears the mark.
	// A poll can evict this terminal-less run from the hub; attention may first
	// report its reload as loading before the entry and the cleared mark appear.
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", nil, nil)
	waitAttention(t, e, m.ID, func(entry map[string]any) bool { return entry["endUnseen"] == nil })
	// BG105-03: a note that cannot be read reports the run unreadable, so the
	// shell does not take it for deleted.
	dir, _ := store.Dir(m.ID)
	note := filepath.Join(dir, "end_note.json")
	good, _ := os.ReadFile(note)
	if err := os.WriteFile(note, []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}
	waitAttentionSnapshot(t, e, func(snap map[string]any) bool {
		return attentionEntry(snap, m.ID) == nil && strings.Contains(fmt.Sprint(snap["unreadable"]), m.ID)
	})
	os.WriteFile(note, good, 0600)
	// Dismissed in the restore bar between two snapshots: gone from the next.
	if err := store.UpdateEndNote(m.ID, m.LaunchID, func(n *model.EndNote) { n.Dismissed = true }); err != nil {
		t.Fatal(err)
	}
	waitAttentionSnapshot(t, e, func(snap map[string]any) bool {
		return snap["loading"] == nil && attentionEntry(snap, m.ID) == nil && !strings.Contains(fmt.Sprint(snap["unreadable"]), m.ID)
	})
}

// FT99-02 end to end on loomd: a turn that ends with ScheduleWakeup (the real
// Claude record shapes) is done but not unread; the card and the shell's
// snapshot carry the agreed time; the next user prompt clears it.
func TestAWakeupTurnIsDoneButNotCounted(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	transcript := filepath.Join(e.home, ".claude", "projects", "p", m.RootSessionID+".jsonl")
	write(t, transcript, "")
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcript})
	notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "跑全量测试"})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	at := time.Now().UTC()
	stamp := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339Nano) }
	write(t, transcript, strings.Join([]string{
		`{"type":"user","timestamp":"` + stamp(0) + `","uuid":"u1","message":{"role":"user","content":"跑全量测试"}}`,
		`{"type":"assistant","timestamp":"` + stamp(time.Millisecond) + `","uuid":"a1","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_w","name":"ScheduleWakeup","input":{"delaySeconds":1500,"prompt":"检查测试结果。然后继续","reason":"fallback heartbeat","noop":false}}]}}`,
		`{"type":"user","timestamp":"` + stamp(2*time.Millisecond) + `","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_w","content":"Next wakeup scheduled for 20:02:00 (in 1520s). If you owe the user a status update this tick, write it now"}]}}`,
		`{"type":"assistant","timestamp":"` + stamp(3*time.Millisecond) + `","uuid":"a2","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"测试在跑，25 分钟后回来看。"}]}}`,
	}, "\n")+"\n")
	notificationHook(t, m, "Stop", nil)
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Wakeup != nil })
	want := at.Add(2 * time.Millisecond).Add(1520 * time.Second)
	if !card.Wakeup.At.Equal(want) || card.Wakeup.Prompt != "检查测试结果" || card.Unread || card.Attention != 1 {
		t.Fatalf("card: wakeup %+v unread %v attention %d (want at %s)", card.Wakeup, card.Unread, card.Attention, want)
	}
	if _, entry := attentionOf(t, e, m.ID); entry["wakeAt"] != want.Format(time.RFC3339Nano) || entry["state"] != "done" {
		t.Fatalf("attention entry %v", entry)
	}
	// The user does not wait: their prompt wakes it now, and the mark goes.
	notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "继续呗"})
	write(t, transcript, mustRead(t, transcript)+`{"type":"user","timestamp":"`+stamp(time.Second)+`","uuid":"u2","message":{"role":"user","content":"继续呗"}}`+"\n")
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Wakeup == nil })
	if _, entry := attentionOf(t, e, m.ID); entry["wakeAt"] != nil {
		t.Fatalf("wakeAt after a prompt: %v", entry)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
