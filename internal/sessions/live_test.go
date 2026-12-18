package sessions

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

// fakeProcesses replaces the process table for one test. The returned map
// may be changed between rounds.
func fakeProcesses(t *testing.T, procs ...procid.Info) map[int]procid.Info {
	t.Helper()
	table := map[int]procid.Info{}
	for _, p := range procs {
		p.UID = uint32(os.Getuid())
		table[p.PID] = p
	}
	oldList, oldRead, oldExists := listPIDs, readProcess, exists
	exists = func(pid int) bool { _, ok := table[pid]; return ok }
	listPIDs = func() (procid.Listing, bool) {
		var l procid.Listing
		for pid := range table {
			l.PIDs = append(l.PIDs, pid)
		}
		return l, true // no Step: every round is a full listing
	}
	readProcess = func(pid int, _ func(procid.Info) bool) (procid.Info, bool) {
		p, ok := table[pid]
		return p, ok
	}
	t.Cleanup(func() { listPIDs, readProcess, exists = oldList, oldRead, oldExists })
	return table
}

// onlyProcesses keeps the real /proc but only the given pids, so a test never
// binds the user's own CLIs.
func onlyProcesses(t *testing.T, pids ...int) {
	t.Helper()
	old := listPIDs
	listPIDs = func() (procid.Listing, bool) { return procid.Listing{PIDs: pids}, true }
	t.Cleanup(func() { listPIDs = old })
}

// register writes a Claude registry entry the way Claude Code 2.1.289 does
// (field set of a real ~/.claude/sessions/<pid>.json, values replaced).
func register(t *testing.T, home string, pid int, fields map[string]any) {
	t.Helper()
	entry := map[string]any{
		"pid": pid, "sessionId": "", "cwd": "/work/repo", "startedAt": 1793876309758,
		"procStart": "", "version": "2.1.289", "peerProtocol": 1,
		"peerFeatures": []string{"notify_idle"}, "kind": "interactive", "entrypoint": "cli",
		"pidDomain": "linux:x:pid:[4026531836]", "messagingSocketPath": "/run/user/1/cc-socks/1.sock",
		"name": "repo-1", "nameSource": "derived", "nameSince": 1793876309758,
		"updatedAt": 1793876310577, "status": "busy", "statusUpdatedAt": 1793876310577,
	}
	for k, v := range fields {
		if v == nil {
			delete(entry, k)
		} else {
			entry[k] = v
		}
	}
	b, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, "sessions", fmt.Sprintf("%d.json", pid)), string(b))
}

func liveRecord(t *testing.T, home, cwd, id, title string) string {
	t.Helper()
	path := filepath.Join(home, "projects", providers.ClaudeProjectPath(cwd), id+".jsonl")
	writeFile(t, path, ""+
		`{"type":"user","sessionId":"`+id+`","cwd":"`+cwd+`","timestamp":"2026-11-05T10:00:00Z","message":{"role":"user","content":"看看这个仓库"}}`+"\n"+
		`{"type":"ai-title","sessionId":"`+id+`","aiTitle":"`+title+`"}`+"\n")
	return path
}

func byID(rep ExternalReport) map[string]External {
	out := map[string]External{}
	for _, s := range rep.Sessions {
		out[s.ID] = s
	}
	return out
}

const (
	sidBusy    = "11111111-0000-4000-8000-000000000001"
	sidWaiting = "11111111-0000-4000-8000-000000000002"
	sidIdle    = "11111111-0000-4000-8000-000000000003"
	sidReused  = "11111111-0000-4000-8000-000000000004"
	sidBg      = "11111111-0000-4000-8000-000000000005"
	sidOwned   = "11111111-0000-4000-8000-000000000006"
	sidPane    = "11111111-0000-4000-8000-000000000007"
	sidPaneBg  = "11111111-0000-4000-8000-000000000008"
)

func TestExternalClaudeRegistry(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	cwd := "/work/repo"
	path := liveRecord(t, claude, cwd, sidBusy, "登录失败排查")
	register(t, claude, 101, map[string]any{"sessionId": sidBusy, "procStart": "s101", "status": "busy", "entrypoint": "sdk-cli"})
	register(t, claude, 102, map[string]any{"sessionId": sidWaiting, "procStart": "s102", "status": "waiting", "waitingFor": "permission prompt"})
	// A session that has not written its transcript yet is still live.
	register(t, claude, 103, map[string]any{"sessionId": sidIdle, "procStart": "s103", "status": "idle", "waitingFor": "stale"})
	// The pid now belongs to another process: not this session any more.
	register(t, claude, 104, map[string]any{"sessionId": sidReused, "procStart": "old-start"})
	// --bg jobs belong to Argo's background group.
	register(t, claude, 105, map[string]any{"sessionId": sidBg, "procStart": "s105", "kind": "bg"})
	register(t, claude, 106, map[string]any{"sessionId": sidOwned, "procStart": "s106"})
	// A process that exited leaves its file behind.
	register(t, claude, 107, map[string]any{"sessionId": "11111111-0000-4000-8000-000000000009", "procStart": "s107"})
	// Unrecognized formats are counted, never guessed.
	register(t, claude, 110, map[string]any{"sessionId": "11111111-0000-4000-8000-00000000000a", "procStart": "s110", "kind": nil})
	register(t, claude, 111, map[string]any{"sessionId": "11111111-0000-4000-8000-00000000000b", "procStart": "s111", "status": "thinking"})
	register(t, claude, 112, map[string]any{"sessionId": "--dangerous", "procStart": "s112"})
	register(t, claude, 113, map[string]any{"sessionId": "11111111-0000-4000-8000-00000000000c", "procStart": nil})
	register(t, claude, 114, map[string]any{"sessionId": "11111111-0000-4000-8000-00000000000d", "procStart": "s114", "pid": 999})
	writeFile(t, filepath.Join(claude, "sessions", "115.json"), "{not json")
	writeFile(t, filepath.Join(claude, "sessions", "0116.json"), "{}") // Claude ignores non-canonical names
	writeFile(t, filepath.Join(claude, "sessions", "101.f8eb.key"), "secret")

	var procs []procid.Info
	for _, pid := range []int{101, 102, 103, 104, 105, 106, 110, 111, 112, 113, 114} {
		procs = append(procs, procid.Info{PID: pid, PPID: 1, PGID: pid, TPGID: pid, Session: pid, Name: "claude", Start: fmt.Sprintf("s%d", pid)})
	}
	fakeProcesses(t, procs...)

	owned := []providers.ArgoSession{{Engine: "claude", ID: sidOwned, Active: true}}
	rep, err := src.External(context.Background(), owned, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Supported || rep.Unrecognized != 6 {
		t.Fatalf("report: supported=%v unrecognized=%d", rep.Supported, rep.Unrecognized)
	}
	got := byID(rep)
	if len(got) != 3 {
		t.Fatalf("sessions: %+v", rep.Sessions)
	}
	busy := got[sidBusy]
	if !busy.Live || busy.Evidence != "claude-registry" || busy.Status != "busy" || busy.PID != 101 ||
		busy.Entrypoint != "sdk-cli" || busy.Title != "登录失败排查" || busy.Transcript != path || busy.CWD != cwd || busy.Home != claude {
		t.Fatalf("busy row: %+v", busy)
	}
	if w := got[sidWaiting]; w.Status != "waiting" || w.WaitingFor != "permission prompt" || w.Title != "" || w.Transcript != "" {
		t.Fatalf("waiting row: %+v", w)
	}
	if i := got[sidIdle]; i.Status != "idle" || i.WaitingFor != "" {
		t.Fatalf("idle row keeps a waitingFor: %+v", i)
	}
	// The reused pid's process is some other Claude CLI whose session no
	// evidence proves; the unrecognized files are counted once, above.
	if len(rep.Unbound) != 1 || rep.Unbound["claude"] != 1 {
		t.Fatalf("unbound: %v", rep.Unbound)
	}

	// An owner that is no longer running does not hide a live session: the
	// user resumed an ended Argo conversation in their own terminal.
	owned[0].Active = false
	rep, err = src.External(context.Background(), owned, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byID(rep)[sidOwned]; !ok {
		t.Fatalf("inactive owner hid a live session: %+v", rep.Sessions)
	}
}

// A CLI in the foreground of an Argo terminal is that terminal's agent in the
// sidebar; a background job in the same terminal is not.
func TestExternalSkipsArgoTerminalForeground(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	register(t, claude, 20, map[string]any{"sessionId": sidPane, "procStart": "s20"})
	register(t, claude, 30, map[string]any{"sessionId": sidPaneBg, "procStart": "s30"})
	register(t, claude, 40, map[string]any{"sessionId": sidBusy, "procStart": "s40"})
	fakeProcesses(t,
		procid.Info{PID: 10, PPID: 1, PGID: 10, Session: 10, Name: "argo", Argv: []string{"/opt/argo", "ptyd"}, Start: "s10"},
		procid.Info{PID: 11, PPID: 10, PGID: 11, Session: 11, TPGID: 20, Name: "bash", Start: "s11"},
		procid.Info{PID: 20, PPID: 11, PGID: 20, Session: 11, TPGID: 20, Name: "claude", Start: "s20"},
		procid.Info{PID: 30, PPID: 11, PGID: 30, Session: 11, TPGID: 20, Name: "claude", Start: "s30"},
		// A foreground CLI in a terminal of something else than ptyd.
		procid.Info{PID: 39, PPID: 1, PGID: 39, Session: 39, TPGID: 40, Name: "tmux: server", Argv: []string{"tmux"}, Start: "s39"},
		procid.Info{PID: 40, PPID: 39, PGID: 40, Session: 39, TPGID: 40, Name: "claude", Start: "s40"},
	)
	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rep)
	if _, ok := got[sidPane]; ok || len(got) != 2 || !got[sidPaneBg].Live || !got[sidBusy].Live {
		t.Fatalf("sessions: %+v", rep.Sessions)
	}
}

func TestExternalNestedTerminal(t *testing.T) {
	for _, tc := range []struct {
		parent  string
		session int
	}{{"tmux: server", 11}, {"SCREEN", 11}, {"bash", 13}} {
		inner := procid.Info{PID: 13, PPID: 12, Session: tc.session, Name: "claude"}
		table := newProcTable([]procid.Info{
			{PID: 10, Name: "argo", Argv: []string{"argo", "ptyd"}, Session: 10},
			{PID: 11, PPID: 10, Session: 11, Name: "claude"},
			{PID: 12, PPID: 11, Session: 11, Name: tc.parent},
			inner,
		})
		table.engines = map[int]string{11: "claude", 13: "claude"}
		if trees := table.agentTrees(); len(trees) != 2 || len(trees[0].members) != 1 || trees[1].top.PID != 13 {
			t.Errorf("%s: nested CLI merged into outer tree", tc.parent)
		}
		if o := table.owner(inner, "argv-session"); o.Where != providers.OwnerExternal || o.Shell != 0 {
			t.Errorf("%s: nested CLI inherited shell %d", tc.parent, o.Shell)
		}
		if shell, ok := table.argoShell(table.byPID[11]); !ok || shell != 11 {
			t.Error("lost direct PTY child")
		}
		table.byPID[11] = procid.Info{PID: 11, Session: 11, Name: "argo"}
		delete(table.engines, 11)
		if table.startedByArgo(inner) || !table.startedByArgo(table.byPID[12]) {
			t.Errorf("%s: wrong launcher across terminal boundary", tc.parent)
		}
	}
}

// codexScript is a fake Codex CLI: a shell script named codex (so comm and
// the interpreter's script argument both say codex) that holds its rollout
// open on fd 3, the evidence BindManualSession reads from /proc.
func codexScript(t *testing.T, dir, rollout string) *exec.Cmd {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "codex")
	body := "#!/bin/sh\nsleep 60\n"
	if rollout != "" {
		body = "#!/bin/sh\nexec 3<\"$1\"\nsleep 60\n"
	}
	if err := os.WriteFile(bin, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, rollout)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

func waitHolds(t *testing.T, pid int, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Contains(procid.FDs(pid), path) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d never opened %s", pid, path)
}

func TestExternalCodexUnknownSource(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process listing is Linux-only")
	}
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	cwd := t.TempDir()
	id := "019a5f00-0000-7000-8000-000000000002"
	rollout := filepath.Join(t.TempDir(), "rollout-"+id+".jsonl")
	writeFile(t, rollout, `{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+cwd+`"}}`+"\n")
	cmd := codexScript(t, cwd, rollout)
	waitHolds(t, cmd.Process.Pid, rollout)
	onlyProcesses(t, cmd.Process.Pid)
	owned := []providers.ArgoSession{{Engine: "codex", ID: id, Home: filepath.Join(home, ".codex"), Active: true}}
	rep, err := src.External(context.Background(), owned, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	row, found := byID(rep)[id]
	if !found || !row.Live || row.Home != "" || row.Transcript != rollout {
		t.Fatalf("sessions: %+v", rep.Sessions)
	}
}

func TestExternalCodexBoundByOpenRollout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process listing is Linux-only")
	}
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := "019a5f00-0000-7000-8000-000000000001"
	rollout := filepath.Join(home, ".codex", "sessions", "2026", "11", "05", "rollout-2026-11-05T10-00-00-"+id+".jsonl")
	writeFile(t, rollout, ""+
		`{"timestamp":"2026-11-05T10:00:00Z","type":"session_meta","payload":{"id":"`+id+`","cwd":"`+cwd+`"}}`+"\n"+
		`{"timestamp":"2026-11-05T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"修一下构建"}]}}`+"\n")
	// An idle CLI keeps an old rollout open without a registry heartbeat.
	oldRecord := time.Now().Add(-4 * time.Hour)
	if err := os.Chtimes(rollout, oldRecord, oldRecord); err != nil {
		t.Fatal(err)
	}
	bound := codexScript(t, cwd, rollout)
	waitHolds(t, bound.Process.Pid, rollout)
	unbound := codexScript(t, cwd, "")
	onlyProcesses(t, bound.Process.Pid, unbound.Process.Pid)

	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s, ok := byID(rep)[id]
	if !ok || len(rep.Sessions) != 1 {
		t.Fatalf("sessions: %+v", rep.Sessions)
	}
	if !s.Live || s.Engine != "codex" || s.Evidence != "process-fd" || s.PID != bound.Process.Pid ||
		s.Title != "修一下构建" || s.Transcript != rollout || s.Home != filepath.Join(home, ".codex") || s.Status != "" {
		t.Fatalf("codex row: %+v", s)
	}
	if !s.Updated.Before(time.Now().Add(-RecentlyEnded)) || !s.StatusAt.IsZero() {
		t.Fatalf("idle Codex fixture must carry old activity without a heartbeat: %+v", s)
	}
	if rep.Unbound["codex"] != 0 {
		t.Fatalf("unbound: %v", rep.Unbound)
	}

	codexHome := filepath.Join(home, ".codex")
	alias := filepath.Join(t.TempDir(), "codex-alias")
	if err := os.Symlink(codexHome, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, ownerHome string
		active, visible bool
	}{
		{"same source", codexHome, true, false},
		{"symlink to same source", alias, true, false},
		{"unknown owner source", "", true, true},
		{"inactive same-source owner", codexHome, false, true},
		{"different source", t.TempDir(), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned := []providers.ArgoSession{{Engine: "codex", ID: id, Active: tc.active, Home: tc.ownerHome}}
			rep, err := src.External(context.Background(), owned, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			row, found := byID(rep)[id]
			if found != tc.visible || found && (!row.Live || row.Home != codexHome || row.PID != bound.Process.Pid) {
				t.Fatalf("visible = %v, sessions = %+v", found, rep.Sessions)
			}
		})
	}

	if err := bound.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = bound.Wait()
	owned := []providers.ArgoSession{{Engine: "codex", ID: id, Active: true, Home: t.TempDir()}}
	rep, err = src.External(context.Background(), owned, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	row, found := byID(rep)[id]
	if !found || row.Live || row.EndedAt.IsZero() || row.Home != codexHome {
		t.Fatalf("different-source owner hid the recently exited session: %+v", rep.Sessions)
	}
	owned[0].Home = codexHome
	rep, err = src.External(context.Background(), owned, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, found := byID(rep)[id]; found {
		t.Fatalf("same-source owner left the recently exited session visible: %+v", rep.Sessions)
	}
}

func TestAutomationHomesDoNotLetAForeignCopyShadowTheSession(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "019a5f00-0000-7000-8000-000000000099"
	local := filepath.Join(home, ".codex", "sessions", "2026", "11", "12", "rollout-"+sid+".jsonl")
	foreign := filepath.Join(t.TempDir(), ".codex", "sessions", "2026", "11", "12", "rollout-"+sid+".jsonl")
	for _, file := range []string{local, foreign} {
		writeFile(t, file, `{"type":"session_meta","payload":{"id":"`+sid+`","cwd":"/work/project"}}`+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"finish"}]}}`+"\n")
	}
	fakeProcesses(t, procid.Info{PID: 101, PPID: 1, PGID: 101, TPGID: 101, Name: "codex", Argv: []string{"codex"}, Start: "s101"}, procid.Info{PID: 102, PPID: 1, PGID: 102, TPGID: 102, Name: "codex", Argv: []string{"codex"}, Start: "s102"})
	old := bindSession
	t.Cleanup(func() { bindSession = old })
	bindSession = func(engine string, procs []providers.ForegroundProcess) (providers.ManualSession, bool) {
		file := local
		if procs[0].PID == 101 {
			file = foreign
		}
		return providers.ManualSession{Engine: engine, ID: sid, PID: procs[0].PID, CWD: "/work/project", Transcript: file, Binding: "process-fd"}, true
	}
	rep, err := NewLiveInHomes(ix).External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if row := byID(rep)[sid]; !row.Live || row.PID != 102 || row.Transcript != local {
		t.Fatalf("foreign native home shadowed the configured conversation: %+v", row)
	}
	ix.mu.Lock()
	_, foreignTouched := ix.states[foreign]
	ix.mu.Unlock()
	if foreignTouched {
		t.Fatalf("NewLiveInHomes touched foreign transcript %q outside configured homes", foreign)
	}
	// Sidebar discovery includes both the configured and foreign record.
	sidebar := NewLive(ix)
	t.Cleanup(sidebar.Close)
	rep, err = sidebar.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{local: 102, foreign: 101}
	if len(rep.Sessions) != len(want) {
		t.Fatalf("sidebar must discover both copies: %+v", rep.Sessions)
	}
	for _, row := range rep.Sessions {
		if row.ID != sid || !row.Live || row.PID != want[row.Transcript] {
			t.Fatalf("wrong PID for sidebar source: %+v", row)
		}
		delete(want, row.Transcript)
	}
}

func TestExternalRecentlyEnded(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	recent := "22222222-0000-4000-8000-000000000001"
	old := "22222222-0000-4000-8000-000000000002"
	argo := "22222222-0000-4000-8000-000000000003"
	live := "22222222-0000-4000-8000-000000000004"
	for _, id := range []string{recent, old, argo, live} {
		liveRecord(t, claude, "/work/repo", id, "会话 "+id[len(id)-1:])
	}
	now := time.Now()
	stale := now.Add(-2 * RecentlyEnded)
	if err := os.Chtimes(filepath.Join(claude, "projects", providers.ClaudeProjectPath("/work/repo"), old+".jsonl"), stale, stale); err != nil {
		t.Fatal(err)
	}
	register(t, claude, 50, map[string]any{"sessionId": live, "procStart": "s50"})
	fakeProcesses(t, procid.Info{PID: 50, PPID: 1, PGID: 50, Name: "claude", Start: "s50"})
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Any Argo owner, even an ended one, keeps its conversation out of the
	// ended rows: it is in Argo's own history.
	rep, err := src.External(context.Background(), []providers.ArgoSession{{Engine: "claude", ID: argo}}, now)
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rep)
	if len(got) != 2 {
		t.Fatalf("sessions: %+v", rep.Sessions)
	}
	if e := got[recent]; e.Live || e.Evidence != "transcript" || e.Title != "会话 1" {
		t.Fatalf("ended row: %+v", e)
	}
	if !got[live].Live || rep.Sessions[0].ID != live {
		t.Fatalf("live row must come first, once: %+v", rep.Sessions)
	}
}

func TestExternalRecordKeepsIndexedFile(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	path := liveRecord(t, claude, "/work/repo", sidBusy, "original")
	register(t, claude, 101, map[string]any{"sessionId": sidBusy, "procStart": "s101"})
	fakeProcesses(t, procid.Info{PID: 101, Name: "claude", Start: "s101"})
	var cold ExternalReport
	rep, err := src.External(t.Context(), nil, time.Now(), func(r ExternalReport) { cold = r })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	liveRecord(t, claude, "/work/repo", sidBusy, "replacement")
	for name, report := range map[string]ExternalReport{"loaded": rep, "merged": cold.EnrichFrom(rep)} {
		sess, ok := byID(report)[sidBusy].RecordCandidate()
		if !ok || sess.Transcript != path {
			t.Fatalf("%s lost the proven record", name)
		}
		if _, err := sess.ReadPage(t.Context(), 0, PageMessages); !errors.Is(err, ErrSourceChanged) {
			t.Errorf("%s accepted a replacement file: %v", name, err)
		}
	}
}

func TestExternalRegistryProjectCollision(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	cwd, other := filepath.Join(home, "a/b/repo"), filepath.Join(home, "a-b/repo")
	if providers.ClaudeProjectPath(cwd) != providers.ClaudeProjectPath(other) {
		t.Fatal("fixture needs a project-path collision")
	}
	liveRecord(t, claude, other, sidBusy, "foreign")
	register(t, claude, 101, map[string]any{"sessionId": sidBusy, "procStart": "s101", "cwd": cwd})
	fakeProcesses(t, procid.Info{PID: 101, PGID: 101, TPGID: 101, Name: "claude", Start: "s101"})
	old := processEnv
	t.Cleanup(func() { processEnv = old })
	processEnv = func(int, string, ...string) (map[string]string, bool) {
		return map[string]string{"HC_TERMINAL_ID": "t7"}, true
	}
	for range 2 {
		rep, err := src.External(t.Context(), nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		e := byID(rep)[sidBusy]
		if !e.Live || e.CWD != cwd || e.Title != "" || e.Transcript != "" {
			t.Fatalf("registry picked another project's record: %+v", e)
		}
	}
	src.SetArgoHCTerminal(func(id, dir string, pid int) bool { return id == "t7" && dir == cwd })
	rep, err := src.External(t.Context(), nil, time.Now())
	if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Live || rep.Sessions[0].CWD != other {
		t.Errorf("workspace hid a different project with the same encoded path: %d rows, %v", len(rep.Sessions), err)
	}
}

func TestExternalSameIDInTwoProjects(t *testing.T) {
	ix, home, _ := newIndex(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	config, a, b := filepath.Join(home, ".claude"), t.TempDir(), t.TempDir()
	first := liveRecord(t, config, a, sidBusy, "managed")
	second := liveRecord(t, config, b, sidBusy, "manual")
	// The managed wrapper launched from B but resumed the record in A.
	m := model.Manifest{ID: store.NewID(), CWD: b, Created: time.Now().Add(-time.Hour),
		Profile: model.Profile{Engine: "claude"}, RootSessionID: sidBusy, Transcript: first}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	owned, err := providers.ArgoSessions()
	if err != nil || len(owned) != 1 || owned[0].Active {
		t.Fatalf("expected one inactive owner: %+v, %v", owned, err)
	}
	table := fakeProcesses(t, procid.Info{PID: 101, Name: "claude", Start: "s101"})
	register(t, config, 101, map[string]any{"sessionId": sidBusy, "cwd": b, "procStart": "s101"})
	src := NewLive(ix)
	defer src.Close()
	for _, live := range []bool{true, false} {
		rep, err := src.External(t.Context(), owned, time.Now())
		row := byID(rep)[sidBusy]
		if err != nil || row.Live != live || row.Transcript != second || row.EndedAt.IsZero() != live {
			t.Errorf("other project's owner hid manual record, live=%t rows=%d err=%v", live, len(rep.Sessions), err)
		}
		delete(table, 101)
	}
}

func TestExternalSameIDInTwoHomes(t *testing.T) {
	ix, home, _ := newIndex(t)
	first := filepath.Join(home, ".claude")
	second := filepath.Join(home, "second")
	ix.AddHome("claude", second)
	now := time.Now()
	paths := map[string]string{
		first:  liveRecord(t, first, "/work/repo", sidBusy, "first home"),
		second: liveRecord(t, second, "/work/repo", sidBusy, "second home"),
	}
	register(t, first, 101, map[string]any{"sessionId": sidBusy, "procStart": "s101"})
	register(t, second, 102, map[string]any{"sessionId": sidBusy, "procStart": "s102"})
	procs := fakeProcesses(t,
		procid.Info{PID: 101, Name: "claude", Start: "s101"},
		procid.Info{PID: 102, Name: "claude", Start: "s102"},
	)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	check := func(rep ExternalReport, firstLive bool) {
		t.Helper()
		if len(rep.Sessions) != 2 {
			t.Fatalf("want both homes for the shared ID, got %+v", rep.Sessions)
		}
		wantTitles := map[string]string{first: "first home", second: "second home"}
		if !firstLive {
			wantTitles[first] = "renamed at exit"
		}
		for _, row := range rep.Sessions {
			if row.ID != sidBusy || row.Transcript != paths[row.Home] || row.Title != wantTitles[row.Home] || row.Live != (row.Home == second || firstLive) {
				t.Fatalf("row crossed its home: %+v", row)
			}
			delete(wantTitles, row.Home)
		}
	}
	ctx := context.Background()
	rep, err := src.External(ctx, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	check(rep, true) // both transcripts were enriched from cold reads
	appendFile(t, paths[first], `{"type":"custom-title","sessionId":"`+sidBusy+`","customTitle":"renamed at exit"}`+"\n")
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	delete(procs, 101)
	now = now.Add(time.Second)
	rep, err = src.External(ctx, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	check(rep, false)
	for _, row := range rep.Sessions {
		if row.Home == first && !row.EndedAt.Equal(now) {
			t.Fatalf("first home lost its observed exit: %+v", row)
		}
	}
	owned := []providers.ArgoSession{{Engine: "claude", ID: sidBusy, Home: first, Active: true}}
	rep, err = src.External(ctx, owned, now.Add(time.Second))
	if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Home != second || !rep.Sessions[0].Live {
		t.Fatalf("known owner hid another home: %+v, %v", rep.Sessions, err)
	}
	unknownWrapper := []providers.ArgoSession{{Engine: "claude", ID: sidBusy, CWD: "/work/repo", Active: true, UnknownHome: true}}
	rep, err = src.External(ctx, unknownWrapper, now.Add(time.Second))
	if err != nil || len(rep.Sessions) != 2 {
		t.Fatalf("undeclared wrapper owner hid sessions in other homes: %+v, %v", rep.Sessions, err)
	}
	legacyOwner := []providers.ArgoSession{{Engine: "claude", ID: sidBusy, Active: true}}
	rep, err = src.External(ctx, legacyOwner, now.Add(time.Second))
	if err != nil || len(rep.Sessions) != 0 {
		t.Fatalf("legacy owner without a home applies to both copies: %+v, %v", rep.Sessions, err)
	}
}

// Both processes inherit the same default HOME. The descriptors, not the
// process environment, identify which copy is held by which process.
func TestCodexOpenRolloutOwnerByHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	ix, home, _ := newIndex(t)
	cwd := t.TempDir()
	const id = "019a5f00-0000-7000-8000-000000000123"
	first, second := filepath.Join(home, ".codex"), t.TempDir()
	open := func(native string) int {
		t.Helper()
		path := filepath.Join(native, "sessions", "2026", "12", "15", "rollout-"+id+".jsonl")
		writeFile(t, path, `{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+cwd+`"}}`+"\n")
		cmd := codexScript(t, cwd, path)
		waitHolds(t, cmd.Process.Pid, path)
		return cmd.Process.Pid
	}
	a, b := open(first), open(second)
	onlyProcesses(t, a, b)
	alias := filepath.Join(home, "codex-alias")
	if err := os.Symlink(second, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		home       string
		skip, want int
	}{
		{first, 0, a}, {second, 0, b}, {alias, 0, b}, {t.TempDir(), 0, 0},
		{first, a, 0}, {second, a, b}, {"", b, a},
	} {
		err := providers.CheckExternalSessionExcept("codex", tc.home, id, func(pid int) bool { return pid == tc.skip })
		var owner providers.ExternalSessionError
		if tc.want == 0 && err != nil || tc.want != 0 && (!errors.As(err, &owner) || owner.PID != tc.want || owner.Evidence != "process-fd") {
			t.Errorf("rollout owner home=%q skip=%d: got %v, want PID %d", tc.home, tc.skip, err, tc.want)
		}
	}
	got := ix.LiveSessions()
	for _, native := range []string{first, second} {
		if !slices.Contains(got, LiveSession{Engine: "codex", ID: id, Home: native}) {
			t.Errorf("missing live rollout home %q in %+v", native, got)
		}
	}
}

func TestExternalCodexRolloutProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	ix, home, _ := newIndex(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".codex", "sessions", "rollout-"+sidBusy+".jsonl")
	writeFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", sidBusy, cwd))
	child := codexScript(t, cwd, path).Process.Pid
	waitHolds(t, child, path)
	parent := os.Getpid()
	fakeProcesses(t,
		procid.Info{PID: parent, Start: procid.Start(parent), Name: "codex", Argv: []string{"codex"}},
		procid.Info{PID: child, PPID: parent, Start: procid.Start(child), Name: "codex", Argv: []string{"codex"}},
	)
	check := func(want int) {
		t.Helper()
		src := NewLive(ix)
		defer src.Close()
		rep, err := src.External(t.Context(), nil, time.Now())
		row := byID(rep)[sidBusy]
		if err != nil || !row.Live || row.PID != want || row.ProcessStart != procid.Start(want) || row.Transcript != path {
			t.Errorf("rollout process = %d (live=%v), want %d: %v", row.PID, row.Live, want, err)
		}
	}
	check(child) // wrapper itself has no open record
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	check(parent) // both hold the same record
}

// Both files are busy, but neither is a unique target for terminal input.
func TestOneProcessHoldsTwoHomes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			ix, _, _ := newIndex(t)
			homes := []string{t.TempDir(), t.TempDir()}
			pid := os.Getpid()
			start := procid.Start(pid)
			fakeProcesses(t, procid.Info{PID: pid, Name: engine, Start: start, Argv: []string{engine}})
			fg := []providers.ForegroundProcess{{PID: pid, Name: engine, Start: start}}
			first := func(m providers.ManualSession) bool { return m.NativeHome() == homes[0] }
			for _, home := range homes {
				var path string
				if engine == "codex" {
					path = filepath.Join(home, "sessions", "rollout-"+sidBusy+".jsonl")
					writeFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", sidBusy, cwd))
				} else {
					path = liveRecord(t, home, cwd, sidBusy, "shared id")
				}
				file, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				if home == homes[0] {
					duplicate, err := os.Open(path)
					if err != nil {
						t.Fatal(err)
					}
					defer duplicate.Close()
					if owner, _, ok := ix.BoundSession(engine, first); !ok || owner.PID != pid {
						t.Error("duplicate descriptors made one record ambiguous")
					}
				}
			}
			if bound, ok := providers.BindManualSession(engine, fg); ok {
				t.Errorf("ambiguous descriptors selected %s for input", bound.Transcript)
			}
			if _, _, ok := ix.BoundSession(engine, first); ok {
				t.Error("selected a process with two open records")
			}
			got := ix.LiveSessions()
			for _, home := range homes {
				if !slices.Contains(got, LiveSession{Engine: engine, ID: sidBusy, Home: home}) {
					t.Errorf("missing open file in %s: %+v", home, got)
				}
				var owner providers.ExternalSessionError
				if err := providers.CheckExternalSession(engine, home, sidBusy); !errors.As(err, &owner) || owner.PID != pid {
					t.Errorf("lost owner for %s: %v", home, err)
				}
			}
			if err := providers.CheckExternalSession(engine, t.TempDir(), sidBusy); err != nil {
				t.Errorf("unrelated home blocked: %v", err)
			}
		})
	}
}

// A Claude registry can appear after we cached a descriptor from another
// home. Both sources stay occupied, but neither can identify a unique target.
func TestClaudeRegistryConflictsWithOpenHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	ix, home, _ := newIndex(t)
	a, b, cwd := filepath.Join(home, ".claude"), t.TempDir(), t.TempDir()
	ix.AddHome("claude", b)
	pathA := liveRecord(t, a, cwd, sidBusy, "registered")
	pathB := liveRecord(t, b, cwd, sidBusy, "open")
	f, err := os.Open(pathB)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command("cat")
	cmd.Dir, cmd.Env, cmd.ExtraFiles = cwd, []string{"CLAUDE_CONFIG_DIR=" + a}, []*os.File{f}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	pid := cmd.Process.Pid
	start := procid.Start(pid)
	fakeProcesses(t, procid.Info{PID: pid, Name: "claude", Start: start})
	fg := []providers.ForegroundProcess{{PID: pid, Name: "claude", Start: start}}
	cached, ok := providers.BindManualSession("claude", fg)
	if !ok || cached.Transcript != pathB || cached.ProcessStatus != "" {
		t.Fatalf("descriptor alone: %+v", cached)
	}
	session := Session{Engine: "claude", ID: sidBusy, Home: b, CWD: cwd, Transcript: pathB}
	if status, _, err := CurrentStatus(session, pid, start); err != nil || status != "" {
		t.Fatalf("descriptor without registry: %q %v", status, err)
	}
	register(t, a, pid, map[string]any{"sessionId": sidBusy, "procStart": start, "cwd": cwd})
	if status, at, err := CurrentStatus(session, pid, start); err == nil || status != "" || !at.IsZero() {
		t.Errorf("final status crossed homes: %q %v", status, err)
	}
	if ms, ok := providers.RefreshManualSessionProcess(cached); ok {
		t.Errorf("cached descriptor survived conflicting registration: %+v", ms)
	}
	if ms, ok, degraded := providers.BindManualSessionProbe("claude", fg); ok || degraded {
		t.Errorf("conflict must invalidate the binding: %+v, degraded=%v", ms, degraded)
	}
	// A second, stale process normally permits a cache retry. It cannot
	// erase the first process's positive evidence of conflicting homes.
	stale := providers.ForegroundProcess{PID: os.Getpid(), Start: "stale", Name: "claude"}
	if _, ok, degraded := providers.BindManualSessionProbe("claude", []providers.ForegroundProcess{stale}); ok || !degraded {
		t.Fatalf("stale probe = ok %v, degraded %v", ok, degraded)
	}
	if _, ok, degraded := providers.BindManualSessionProbe("claude", append(fg, stale)); ok || degraded {
		t.Errorf("stale probe masked conflict: ok %v, degraded %v", ok, degraded)
	}
	held := providers.ProcessSessions("claude", fg[0])
	status := map[string]string{}
	for _, ms := range held {
		status[ms.Transcript] = ms.ProcessStatus
	}
	if openStatus, ok := status[pathB]; len(status) != 2 || status[pathA] != "busy" || !ok || openStatus != "" {
		t.Errorf("crossed status or missing owner: %+v", held)
	}
	for _, dir := range []string{a, b} {
		var owner providers.ExternalSessionError
		if err := providers.CheckExternalSession("claude", dir, sidBusy); !errors.As(err, &owner) || owner.PID != pid {
			t.Errorf("lost owner for %s: %v", dir, err)
		}
	}
	live := NewLive(ix)
	defer live.Close()
	rep, err := live.External(t.Context(), nil, time.Now())
	if row := byID(rep)[sidBusy]; err != nil || !row.Live || row.Home != a || row.Transcript != pathA || row.Status != "busy" {
		t.Errorf("registry observation: %+v, %v", rep, err)
	}
	// Aliasing just the file leaves two distinct CLI homes.
	if err := os.Rename(pathA, pathA+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pathB, pathA); err != nil {
		t.Fatal(err)
	}
	if ms, ok := providers.BindManualSession("claude", fg); ok {
		t.Errorf("file alias hid conflicting homes: %s", ms.Transcript)
	}
	if s, ok, err := ix.Touch(t.Context(), "claude", a, pathA); ok || err != nil {
		t.Errorf("registry path read another home's title: %q, %v", s.Title, err)
	}
}

func TestTouchReadsLinkedTranscriptWithoutGrantingOwnership(t *testing.T) {
	ix, home, _ := newIndex(t)
	native := filepath.Join(home, ".claude")
	path := liveRecord(t, native, "/w", sidBusy, "linked")
	if err := os.Link(path, filepath.Join(home, "copy")); err != nil {
		t.Fatal(err)
	}
	s, ok, err := ix.Touch(t.Context(), "claude", native, path)
	if err != nil || !ok || s.Title != "linked" {
		t.Fatalf("direct read lost a regular transcript: ok=%t, err=%v", ok, err)
	}
	if _, err := LocalRecord(s); !errors.Is(err, ErrUnownedRecord) {
		t.Fatalf("shared inode granted exclusive ownership: %v", err)
	}
}

func TestClaudeRegistryOwnerByHome(t *testing.T) {
	_, home, _ := newIndex(t)
	claude, alias := filepath.Join(home, ".claude"), filepath.Join(home, "alias")
	register(t, claude, 101, map[string]any{"sessionId": sidBusy, "procStart": "s101"})
	if err := os.Symlink(claude, alias); err != nil {
		t.Fatal(err)
	}
	fakeProcesses(t, procid.Info{PID: 101, Name: "claude", Start: "s101"})
	if err := providers.CheckExternalSession("claude", t.TempDir(), sidBusy); err != nil {
		t.Fatalf("unrelated home blocked: %v", err)
	}
	for _, dir := range []string{alias, ""} {
		err := providers.CheckExternalSession("claude", dir, sidBusy)
		var owner providers.ExternalSessionError
		if !errors.As(err, &owner) || owner.PID != 101 || owner.Evidence != "claude-registry" {
			t.Errorf("registry owner for %q: %v", dir, err)
		}
	}
}

// Keep a real, private process for start, cwd and environment checks. Only
// the synthetic process table sees a CLI, and only this PID is visible.
func personaProcess(t *testing.T, cwd, homeEnv string, argv ...string) int {
	t.Helper()
	p := startPersonaProcess(t, cwd, homeEnv, argv...)
	fakeProcesses(t, p)
	return p.PID
}

func startPersonaProcess(t *testing.T, cwd, homeEnv string, argv ...string) procid.Info {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cat")
	cmd.Dir, cmd.Env = cwd, []string{homeEnv, "HC_TERMINAL_ID=t7"}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	pid := cmd.Process.Pid
	return procid.Info{PID: pid, PGID: pid, TPGID: pid, Session: pid, Name: argv[0], Start: procid.Start(pid), Argv: argv}
}

func TestExternalExplicitSessionOwners(t *testing.T) {
	ix, home, _ := newIndex(t)
	config, cwd := filepath.Join(home, ".claude"), t.TempDir()
	env := "CLAUDE_CONFIG_DIR=" + config
	liveRecord(t, config, cwd, sidIdle, "resumed")
	a := startPersonaProcess(t, cwd, env, "claude", "--resume", sidIdle)
	b := startPersonaProcess(t, cwd, env, "claude", "--session-id", sidBusy)
	time.Sleep(50 * time.Millisecond)
	if _, ok := providers.FileBirth(liveRecord(t, config, cwd, sidBusy, "new")); !ok {
		t.Skip("filesystem lacks birth times")
	}
	// The first observation can infer /clear. The next one has proof
	// that the new record belongs to a different CLI.
	src := NewLive(ix)
	defer src.Close()
	fakeProcesses(t, a)
	rep, err := src.External(t.Context(), nil, time.Now())
	if err != nil || byID(rep)[sidBusy].Evidence != "new-transcript" {
		t.Fatalf("missing initial /clear inference: %v", err)
	}
	fakeProcesses(t, a, b)
	rep, err = src.External(t.Context(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rows, live := byID(rep), ix.LiveSessions()
	for id, pid := range map[string]int{sidIdle: a.PID, sidBusy: b.PID} {
		if r := rows[id]; !r.Live || r.PID != pid || r.Evidence != "argv-session" {
			t.Errorf("wrong observed owner for %s: pid=%d via %s, want %d", id, r.PID, r.Evidence, pid)
		}
		if !slices.Contains(live, LiveSession{"claude", id, config}) {
			t.Errorf("missing live session %s", id)
		}
		if o, ok := ix.SessionOwner("claude", id, nil); !ok || o.PID != pid {
			t.Errorf("wrong busy owner for %s: %d, want %d", id, o.PID, pid)
		}
	}
	if o, ok := ix.SessionOwner("claude", sidBusy, func(pid int) bool { return pid == b.PID }); ok {
		t.Errorf("skipped live session reassigned to %d", o.PID)
	}
}

func TestPersonaExplicitSessionOwners(t *testing.T) {
	ix, home, _ := newIndex(t)
	config, cwd := filepath.Join(home, ".claude"), t.TempDir()
	env := "CLAUDE_CONFIG_DIR=" + config
	liveRecord(t, config, cwd, sidIdle, "resumed")
	a := startPersonaProcess(t, cwd, env, "claude", "--resume", sidIdle)
	b := startPersonaProcess(t, cwd, env, "claude", "--session-id", sidWaiting)
	c := startPersonaProcess(t, cwd, env, "claude", "--session-id", sidBusy)
	time.Sleep(50 * time.Millisecond) // separate file births from the process start tick
	liveRecord(t, config, cwd, sidWaiting, "second")
	time.Sleep(20 * time.Millisecond)
	if _, ok := providers.FileBirth(liveRecord(t, config, cwd, sidBusy, "third")); !ok {
		t.Skip("filesystem lacks birth times")
	}
	// C cannot have cleared to a file older than its own launch record.
	fakeProcesses(t, c)
	if owner, ok := ix.SessionOwner("claude", sidBusy, nil); !ok || owner.PID != c.PID || owner.Evidence != "argv-session" {
		t.Errorf("older transcript displaced the launch: %+v", owner)
	}
	// A can initially infer /clear. B and C later prove both new files
	// belong to their own launches, even while A's process is unchanged.
	src := NewLive(ix)
	defer src.Close()
	fakeProcesses(t, a)
	rep, err := src.External(t.Context(), nil, time.Now())
	if err != nil || byID(rep)[sidBusy].Evidence != "new-transcript" {
		t.Fatalf("missing initial /clear inference: %+v, %v", rep.Sessions, err)
	}
	fakeProcesses(t, a, b, c)
	rep, err = src.External(t.Context(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rows, live := byID(rep), ix.LiveSessions()
	for id, p := range map[string]procid.Info{sidIdle: a, sidWaiting: b, sidBusy: c} {
		r := rows[id]
		if !r.Live || r.PID != p.PID || r.Evidence != "argv-session" || !slices.Contains(live, LiveSession{"claude", id, config}) {
			t.Errorf("wrong observed owner for %s: pid=%d evidence=%s live=%+v", id, r.PID, r.Evidence, live)
		}
		if owner, ok := ix.SessionOwner("claude", id, nil); !ok || owner.PID != p.PID {
			t.Errorf("wrong busy owner for %s: %+v", id, owner)
		}
		match := func(m providers.ManualSession) bool { return m.Transcript == r.Transcript }
		if owner, m, ok := ix.BoundSession("claude", match); !ok || owner.PID != p.PID || m.ID != id {
			t.Errorf("wrong input target for %s: %+v", id, owner)
		}
	}
	if owner, ok := ix.SessionOwner("claude", sidBusy, func(pid int) bool { return pid == c.PID }); ok {
		t.Errorf("skipped peer's transcript reassigned to %d", owner.PID)
	}
}

func TestPersonaClaudeResumeUsesProcessHome(t *testing.T) {
	ix, home, _ := newIndex(t)
	cwd := filepath.Join(home, "work", "repo")
	native, other := filepath.Join(cwd, "config"), filepath.Join(home, ".claude")
	pid := personaProcess(t, cwd, "CLAUDE_CONFIG_DIR=config", "claude", "--resume", sidIdle)
	ix.AddHome("claude", native)
	// A profile copy carries the same PID, start token and native ID.
	for _, dir := range []string{native, other} {
		register(t, dir, pid, map[string]any{"sessionId": sidBusy, "procStart": procid.Start(pid), "cwd": cwd})
	}
	path := liveRecord(t, native, cwd, sidBusy, "renamed")
	liveRecord(t, other, cwd, sidBusy, "foreign")
	src := NewLive(ix)
	defer src.Close()
	rep, err := src.External(t.Context(), nil, time.Now())
	if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Transcript != path || rep.Sessions[0].Host != "Herdr (t7)" {
		t.Errorf("expected only the resumed registration, got %d rows, %v", len(rep.Sessions), err)
	}
	if got := ix.LiveSessions(); len(got) != 1 || got[0] != (LiveSession{"claude", sidBusy, native}) {
		t.Errorf("expected one live home, got %d", len(got))
	}
	if _, ok := ix.sessionOwner("claude", other, sidBusy, nil); ok {
		t.Error("copied registration claimed the other home")
	}
	if owner, ok := ix.sessionOwner("claude", native, sidBusy, nil); !ok || owner.PID != pid {
		t.Errorf("missing resumed owner: %+v", owner)
	}
	if _, ok := ix.sessionOwner("claude", "config", sidBusy, nil); ok {
		t.Error("invalid profile home matched all homes")
	}
	// The same relative override in a different checkout must not resolve
	// the process's home from the candidate's cwd.
	wrong := filepath.Join(home, "other", "repo")
	copyHome := filepath.Join(wrong, "config")
	start := procid.Start(pid)
	register(t, copyHome, pid, map[string]any{"sessionId": sidBusy, "procStart": start, "cwd": wrong})
	s := Session{Engine: "claude", ID: sidBusy, Home: copyHome, CWD: wrong}
	if status, _, err := CurrentStatus(s, pid, start); err == nil || status != "" {
		t.Errorf("copied checkout supplied status %q", status)
	}
}

func TestPersonaCodexResumeMatchesProfile(t *testing.T) {
	ix, home, _ := newIndex(t)
	other, native := filepath.Join(home, ".codex"), t.TempDir()
	cwd := filepath.Join(native, "repo")
	pid := personaProcess(t, cwd, "CODEX_HOME="+native, "fixture-cx", "-p", "work", "resume", sidBusy)
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(other, "link")
	if err := os.Symlink(cwd, link); err != nil {
		t.Fatal(err)
	}
	declared := link + "/.."
	t.Setenv("XDG_CONFIG_HOME", home)
	writeFile(t, filepath.Join(home, "loom", "config.json"), fmt.Sprintf(
		`{"profiles":[{"name":"work","engine":"codex","command":"fixture-cx","native_home":%q}]}`, declared))
	ix.AddHome("codex", declared)
	for _, dir := range []string{native, other} {
		path := filepath.Join(dir, "sessions", "2026", "12", "15", "rollout-"+sidBusy+".jsonl")
		writeFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"two","content":"follow up"}}
`, sidBusy, filepath.Join(dir, "repo")))
	}
	ctx := t.Context()
	s, ok, err := ix.Lookup(ctx, "codex", sidBusy, Selection{Engine: "codex", Home: declared})
	if err != nil || !ok || s.Home != native || s.CWD != cwd || s.RecentPrompt != "follow up" {
		t.Errorf("profile selected wrong project or latest prompt: %v", err)
	}
	writeFile(t, filepath.Join(native, "session_index.jsonl"), `{"id":"`+sidBusy+`","thread_name":"renamed"}`+"\n")
	ix.SyncNativeTitle(ctx, "codex", declared, sidBusy, "")
	src := NewLive(ix)
	defer src.Close()
	rep, err := src.External(ctx, nil, time.Now())
	if err != nil || len(rep.Sessions) != 2 {
		t.Fatalf("expected two sources, got %d, %v", len(rep.Sessions), err)
	}
	row := rep.Sessions[0]
	if !row.Live || row.PID != pid || row.CLI != "fixture-cx" || row.Host != "Herdr (t7)" || row.Home != native || row.CWD != cwd || row.Title != "renamed" {
		t.Errorf("resumed row: live=%v cli=%q host=%q title=%q", row.Live, row.CLI, row.Host, row.Title)
	}
	if owner, ok := ix.sessionOwner("codex", declared, sidBusy, nil); !ok || owner.PID != pid {
		t.Error("profile missed the resumed owner")
	}
	rep, err = src.External(ctx, []providers.ArgoSession{{Engine: "codex", ID: sidBusy, Home: declared, Active: true}}, time.Now())
	if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Home != other {
		t.Errorf("owner hid the wrong home: %v", err)
	}
	src.SetArgoHCTerminal(func(hcID, dir string, shellPID int) bool {
		return hcID == "t7" && dir == cwd && shellPID == pid
	})
	rep, err = src.External(ctx, nil, time.Now())
	if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Home != other {
		t.Errorf("workspace terminal appeared as external, got %d rows: %v", len(rep.Sessions), err)
	}
}

func TestExternalProcessListFailure(t *testing.T) {
	ix, _, _ := newIndex(t)
	old := listPIDs
	listPIDs = func() (procid.Listing, bool) { return procid.Listing{}, false }
	t.Cleanup(func() { listPIDs = old })
	src := NewLive(ix)
	t.Cleanup(src.Close)
	rep, err := src.External(context.Background(), nil, time.Now())
	if err == nil || rep.Supported || len(rep.Sessions) != 0 {
		t.Fatalf("report = %+v, %v", rep, err)
	}
}

// Touch updates one record file and nothing else: a second transcript in the
// same home stays unknown until a scan lists the directory.
func TestTouchReadsOneFileWithoutListing(t *testing.T) {
	ix, home, cache := newIndex(t)
	claude := filepath.Join(home, ".claude")
	a := liveRecord(t, claude, "/work/repo", sidBusy, "第一个")
	liveRecord(t, claude, "/work/repo", sidIdle, "第二个")
	ctx := context.Background()
	s, ok, err := ix.Touch(ctx, "claude", claude, a)
	if err != nil || !ok || s.ID != sidBusy || s.Title != "第一个" || s.Messages != 1 || s.Transcript != a {
		t.Fatalf("touch = %+v %v %v", s, ok, err)
	}
	ix.mu.Lock()
	all := ix.sessions()
	ix.mu.Unlock()
	if len(all) != 1 || all[0].ID != sidBusy {
		t.Fatalf("touch listed the directory: %+v", all)
	}

	appendFile(t, a, `{"type":"user","sessionId":"`+sidBusy+`","cwd":"/work/repo","timestamp":"2026-11-05T10:05:00Z","message":{"role":"user","content":"再看一下"}}`+"\n")
	if s, ok, _ = ix.Touch(ctx, "claude", claude, a); !ok || s.Messages != 2 {
		t.Fatalf("incremental touch = %+v %v", s, ok)
	}

	// Only the home's own record layout is accepted.
	for _, bad := range []string{
		filepath.Join(home, "elsewhere.jsonl"),
		filepath.Join(claude, "sessions", "101.jsonl"),
		filepath.Join(claude, "projects", "x", "y", "z.jsonl"),
		filepath.Join(claude, "projects", "..", "projects", "x.jsonl"),
	} {
		writeFile(t, bad, `{"type":"user","sessionId":"x","message":{"content":"hi"}}`+"\n")
		if _, ok, err := ix.Touch(ctx, "claude", claude, bad); ok || err != nil {
			t.Fatalf("touch accepted %s", bad)
		}
	}

	// The next scan persists what Touch read, even when the scan itself
	// finds nothing new: Touch has already read every record file.
	if _, ok, err := ix.Touch(ctx, "claude", claude, filepath.Join(claude, "projects", providers.ClaudeProjectPath("/work/repo"), sidIdle+".jsonl")); !ok || err != nil {
		t.Fatalf("touch second: %v %v", ok, err)
	}
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(cache, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c cacheFile
	if err := json.Unmarshal(b, &c); err != nil || c.Files[a] == nil || c.Files[a].Messages != 2 {
		t.Fatalf("cache after scan: %v %+v", err, c.Files[a])
	}
}

func TestRecordHome(t *testing.T) {
	for _, tc := range []struct{ engine, path, want string }{
		{"claude", "/h/.claude/projects/-w/x.jsonl", "/h/.claude"},
		{"claude", "/h/.claude/x.jsonl", ""},
		{"codex", "/h/.codex/sessions/2026/11/05/rollout-x.jsonl", "/h/.codex"},
		{"codex", "/h/.codex/archived_sessions/rollout-x.jsonl", ""},
		{"codex", "", ""},
	} {
		if got := recordHome(tc.engine, tc.path); got != tc.want {
			t.Errorf("recordHome(%s, %s) = %q, want %q", tc.engine, tc.path, got, tc.want)
		}
	}
}

// Between full listings a round reads only the pids allocated since the round
// before last; a wrap of the pid space brings the full listing back.
func TestLiveListsOnlyNewPIDs(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	table := map[int]procid.Info{}
	put := func(pid int, sid string) {
		table[pid] = procid.Info{PID: pid, PPID: 1, PGID: pid, Name: "claude", UID: uint32(os.Getuid()), Start: fmt.Sprintf("s%d", pid)}
		if sid != "" {
			register(t, claude, pid, map[string]any{"sessionId": sid, "procStart": fmt.Sprintf("s%d", pid)})
		}
	}
	cursor, full, above := 0, 0, []int{}
	oldList, oldIn, oldLast, oldRead, oldExists := listPIDs, listPIDsIn, lastPID, readProcess, exists
	t.Cleanup(func() {
		listPIDs, listPIDsIn, lastPID, readProcess, exists = oldList, oldIn, oldLast, oldRead, oldExists
	})
	exists = func(pid int) bool { _, ok := table[pid]; return ok }
	listPIDs = func() (procid.Listing, bool) {
		full++
		l := procid.Listing{Step: 258}
		for pid := range table {
			l.PIDs = append(l.PIDs, pid)
		}
		return l, true
	}
	listPIDsIn = func(min, max int, step int64) ([]int, bool) {
		above = append(above, min, max)
		var out []int
		for pid := range table {
			if pid > min && pid <= max {
				out = append(out, pid)
			}
		}
		return out, step == 258
	}
	lastPID = func() (int, bool) { return cursor, true }
	readProcess = func(pid int, _ func(procid.Info) bool) (procid.Info, bool) {
		p, ok := table[pid]
		return p, ok
	}
	src := NewLive(ix)
	t.Cleanup(src.Close)
	now := time.Now()
	round := func() map[string]External {
		t.Helper()
		now = now.Add(5 * time.Second)
		rep, err := src.External(context.Background(), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		return byID(rep)
	}

	// Pids chosen off the rotation's turn in the rounds that check them.
	put(101, sidBusy)
	cursor = 101
	round() // first: full
	cursor = 111
	round() // no cursor from the round before last yet: full
	if full != 2 || len(above) != 0 {
		t.Fatalf("full=%d above=%v", full, above)
	}
	// A CLI that started since: found by reading only from the cursor of
	// the round before last (101) to the current one (131).
	put(121, sidIdle)
	cursor = 131
	if got := round(); !got[sidIdle].Live || !got[sidBusy].Live {
		t.Fatalf("new CLI missed: %+v", got)
	}
	if full != 2 || len(above) != 2 || above[0] != 101 || above[1] != 131 {
		t.Fatalf("full=%d above=%v", full, above)
	}
	// A registered CLI stops being live at once; its exit stays available
	// for the new recently-ended observation window.
	delete(table, 101)
	if got := round(); got[sidBusy].Live || got[sidBusy].EndedAt.IsZero() || !got[sidIdle].Live {
		t.Fatalf("CLI exit did not retain the observed transition: %+v", got)
	}
	// The pid space wrapped: new pids are low again, and only a full
	// listing sees them.
	put(5, sidWaiting)
	cursor = 6
	if got := round(); !got[sidWaiting].Live || full != 3 {
		t.Fatalf("after wrap: full=%d %+v", full, got)
	}

	// A known process that exec'd into an agent CLI after its young window
	// is seen on its turn of the rotation.
	table[7] = procid.Info{PID: 7, PPID: 1, PGID: 7, Name: "bash", UID: uint32(os.Getuid()), Start: "s7"}
	cursor = 8
	for i := 0; i < 3; i++ {
		round()
	}
	table[7] = procid.Info{PID: 7, PPID: 1, PGID: 7, TPGID: 7, Name: "claude", UID: uint32(os.Getuid()), Start: "s7"}
	seen := -1
	for i := 0; i < procRotation && seen < 0; i++ {
		rep, err := src.External(context.Background(), nil, now.Add(time.Duration(i+1)*5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Unbound["claude"] == 1 {
			seen = i
		}
	}
	if seen < 0 {
		t.Fatalf("exec'd CLI not seen within %d rounds", procRotation)
	}
}

// A live row's entry comes from the index: a file it does not hold yet is
// read once, later changes arrive with the index's scans and are looked up
// on the file's turn of the record rotation. The file's mtime moves Updated
// every round.
func TestLiveTakesRecordsFromTheIndex(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	path := liveRecord(t, claude, "/work/repo", sidBusy, "第一版")
	register(t, claude, 60, map[string]any{"sessionId": sidBusy, "procStart": "s60"})
	fakeProcesses(t, procid.Info{PID: 60, PPID: 1, PGID: 60, Name: "claude", Start: "s60"})
	now := time.Now()
	row := func() External {
		t.Helper()
		now = now.Add(5 * time.Second)
		rep, err := src.External(context.Background(), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		return byID(rep)[sidBusy]
	}
	// Never scanned: the first round reads the file itself.
	first := row()
	if first.Title != "第一版" {
		t.Fatalf("first round: %+v", first)
	}
	appendFile(t, path, `{"type":"custom-title","sessionId":"`+sidBusy+`","customTitle":"改名了"}`+"\n")
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	// Without a scan no round reads the new bytes.
	for i := 0; i < recordRotation; i++ {
		if e := row(); e.Title != "第一版" || !e.Updated.Equal(later) {
			t.Fatalf("round %d before a scan: %+v", i, e)
		}
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	// After it, the file's turn picks the new title up.
	seen := false
	for i := 0; i < recordRotation && !seen; i++ {
		e := row()
		seen = e.Title == "改名了"
		if seen && !e.Updated.Equal(first.Updated) {
			t.Errorf("scanned rename changed live activity time from %v to %v", first.Updated, e.Updated)
		}
	}
	if !seen {
		t.Fatalf("scanned title not looked up within %d rounds", recordRotation)
	}
}

// A round does not wait for a running scan.
func TestLiveDoesNotWaitForAScan(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	liveRecord(t, claude, "/work/repo", sidBusy, "第一版")
	register(t, claude, 60, map[string]any{"sessionId": sidBusy, "procStart": "s60"})
	fakeProcesses(t, procid.Info{PID: 60, PPID: 1, PGID: 60, Name: "claude", Start: "s60"})
	gate := ix.scanSlot()
	<-gate // a scan holds the index
	type result struct {
		rep ExternalReport
		err error
	}
	done := make(chan result, 1)
	go func() {
		rep, err := src.External(context.Background(), nil, time.Now())
		done <- result{rep, err}
	}()
	var rep ExternalReport
	var err error
	select {
	case r := <-done:
		rep, err = r.rep, r.err
	case <-time.After(2 * time.Second):
		gate <- struct{}{} // let the stuck round finish
		<-done
		t.Fatal("the round waited for the scan")
	}
	gate <- struct{}{}
	// The live row is there, without a title until the index is free.
	if e := byID(rep)[sidBusy]; err != nil || !e.Live || e.Title != "" {
		t.Fatalf("row during a scan: %+v %v", e, err)
	}
	if rep, _ = src.External(context.Background(), nil, time.Now()); byID(rep)[sidBusy].Title != "第一版" {
		t.Fatalf("row after the scan: %+v", rep.Sessions)
	}
}

// A CLI tree's binding is reused while its processes are the same, and redone
// on its turn of the rotation or when the tree changes.
func TestLiveRebindsOnRotationOrChange(t *testing.T) {
	ix, _, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	id := "019a5f00-0000-7000-8000-0000000000aa"
	table := fakeProcesses(t, procid.Info{PID: 61, PPID: 1, PGID: 61, Name: "codex", Start: "s61"})
	calls := 0
	old := bindSession
	bindSession = func(engine string, procs []providers.ForegroundProcess) (providers.ManualSession, bool) {
		calls++
		return providers.ManualSession{Engine: engine, ID: id, PID: procs[0].PID, Binding: "process-fd"}, true
	}
	t.Cleanup(func() { bindSession = old })
	now := time.Now()
	for i := 0; i <= recordRotation; i++ {
		rep, err := src.External(context.Background(), nil, now.Add(time.Duration(i)*5*time.Second))
		if err != nil || !byID(rep)[id].Live {
			t.Fatalf("round %d: %+v %v", i, rep, err)
		}
	}
	// The first round binds; of the next recordRotation, only the tree's
	// turn does.
	if calls != 2 {
		t.Fatalf("binds over %d rounds = %d, want 2", recordRotation+1, calls)
	}
	// The tree changes (a child process joins): bound again.
	table[62] = procid.Info{PID: 62, PPID: 61, PGID: 61, Name: "codex", UID: uint32(os.Getuid()), Start: "s62"}
	calls = 0
	if _, err := src.External(context.Background(), nil, now.Add(time.Hour)); err != nil || calls != 1 {
		t.Fatalf("changed tree not re-bound: calls=%d %v", calls, err)
	}
}

// Young is measured from the process's start: an old process seen for the
// first time is not re-read every round, a new one is.
func TestLiveReReadsOnlyYoungProcesses(t *testing.T) {
	ix, _, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	table := fakeProcesses(t,
		procid.Info{PID: 49, PPID: 1, PGID: 49, Name: "bash", Start: "old"},
		procid.Info{PID: 73, PPID: 1, PGID: 73, Name: "bash", Start: "new"},
	)
	now := time.Now()
	old := startedAt
	startedAt = func(start string) (time.Time, bool) {
		switch start {
		case "old":
			return now.Add(-time.Hour), true
		case "new":
			return now, true
		}
		return time.Time{}, false
	}
	// Another user's process: only its pid and uid are read.
	table[85] = procid.Info{PID: 85, UID: uint32(os.Getuid()) + 1}
	t.Cleanup(func() { startedAt = old })
	reads := map[int]int{}
	read := readProcess
	readProcess = func(pid int, f func(procid.Info) bool) (procid.Info, bool) {
		reads[pid]++
		return read(pid, f)
	}
	for i := 0; i < 2; i++ {
		if _, err := src.External(context.Background(), nil, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	// 49, 73 and 85 are off the rotation's turn in round 2 (49%24=1 is
	// round 1's turn, when all are first read anyway).
	if reads[49] != 1 || reads[73] != 2 || reads[85] != 1 {
		t.Fatalf("reads = %v", reads)
	}
	_ = table
}

// An agent CLI's argv is read when it is first seen, when its name changed
// (an exec) and on its rotation turn, not every round it is re-read.
func TestLiveReadsArgvOncePerName(t *testing.T) {
	ix, _, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	now := time.Now()
	table := fakeProcesses(t, procid.Info{PID: 50, PPID: 1, PGID: 50, Name: "bash", Argv: []string{"bash"}, Start: "s50"})
	argv := 0
	readProcess = func(pid int, f func(procid.Info) bool) (procid.Info, bool) {
		p, ok := table[pid]
		if !ok {
			return p, false
		}
		if f(p) {
			argv++
		} else {
			p.Argv = nil
		}
		return p, true
	}
	// Young: re-read every round for procYoung.
	old := startedAt
	startedAt = func(string) (time.Time, bool) { return now, true }
	t.Cleanup(func() { startedAt = old })
	round := func() {
		t.Helper()
		now = now.Add(time.Second)
		if _, err := src.External(context.Background(), nil, now); err != nil {
			t.Fatal(err)
		}
	}
	// Four rounds: the first reads it, the second is its turn (50%24 == 2),
	// the third and fourth reuse the argv.
	for i := 0; i < 4; i++ {
		round()
	}
	if argv != 2 || src.procs[50].info.Argv == nil {
		t.Fatalf("argv reads = %d, proc = %+v", argv, src.procs[50])
	}
	// The shell exec's the CLI: same pid and start, a new name.
	table[50] = procid.Info{PID: 50, PPID: 1, PGID: 50, Name: "codex", Argv: []string{"codex", "resume"}, UID: uint32(os.Getuid()), Start: "s50"}
	round()
	if argv != 3 || len(src.procs[50].info.Argv) != 2 || src.procs[50].engine != "codex" {
		t.Fatalf("exec'd CLI's argv not read: %d %+v", argv, src.procs[50])
	}
	p := table[50]
	p.Start, p.Argv = "new", []string{"codex", "resume", sidReused}
	table[50] = p
	round()
	if !slices.Equal(src.procs[50].info.Argv, p.Argv) {
		t.Fatalf("new process reused stale resume arguments: %q", src.procs[50].info.Argv)
	}
}

// A CLI's open descriptor names the resolved file; the index resolves a
// symlinked home the same way (homes dedupe), so the transcript is one entry,
// read once.
func TestExternalCodexUnderASymlinkedHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process listing is Linux-only")
	}
	_, _, cache := newIndex(t)
	base := t.TempDir()
	real := filepath.Join(base, "data", "u")
	link := filepath.Join(base, "home-u")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	id := "019a5f00-0000-7000-8000-000000000002"
	rel := filepath.Join("sessions", "2026", "11", "05", "rollout-"+id+".jsonl")
	writeFile(t, filepath.Join(real, ".codex", rel), ""+
		`{"timestamp":"2026-11-05T10:00:00Z","type":"session_meta","payload":{"id":"`+id+`","cwd":"`+cwd+`"}}`+"\n"+
		`{"timestamp":"2026-11-05T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"经由链接"}]}}`+"\n")
	ix := New(Options{ClaudeHomes: []string{filepath.Join(link, ".claude")}, CodexHomes: []string{filepath.Join(link, ".codex")}, CacheDir: cache})
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	cmd := codexScript(t, cwd, filepath.Join(link, ".codex", rel))
	waitHolds(t, cmd.Process.Pid, filepath.Join(real, ".codex", rel))
	onlyProcesses(t, cmd.Process.Pid)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s := byID(rep)[id]
	if !s.Live || s.Title != "经由链接" || s.Transcript != filepath.Join(real, ".codex", rel) || s.Home != filepath.Join(real, ".codex") {
		t.Fatalf("row: %+v", s)
	}
	ix.mu.Lock()
	n := len(ix.states)
	ix.mu.Unlock()
	if n != 1 {
		t.Fatalf("index entries = %d, want the one transcript once", n)
	}
}

// A registry file is read again when its size or mtime changed, or on its
// turn of the record rotation.
func TestLiveRereadsChangedRegistryFiles(t *testing.T) {
	ix, home, _ := newIndex(t)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	claude := filepath.Join(home, ".claude")
	register(t, claude, 62, map[string]any{"sessionId": sidBusy, "procStart": "s62", "status": "busy"})
	fakeProcesses(t, procid.Info{PID: 62, PPID: 1, PGID: 62, Name: "claude", Start: "s62"})
	status := func() string {
		t.Helper()
		rep, err := src.External(context.Background(), nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return byID(rep)[sidBusy].Status
	}
	if got := status(); got != "busy" {
		t.Fatalf("status = %q", got)
	}
	path := filepath.Join(claude, "sessions", "62.json")
	// Make the next round not the file's turn, so only the change reads it.
	src.round++
	for src.turn(path) {
		src.round++
	}
	src.round--
	register(t, claude, 62, map[string]any{"sessionId": sidBusy, "procStart": "s62", "status": "waiting", "waitingFor": "permission prompt"})
	if got := status(); got != "waiting" {
		t.Fatalf("rewritten file not read: %q", got)
	}
	// A rewrite of the same size within one mtime tick: the cached entry
	// stands until the file's turn.
	info, _ := os.Stat(path)
	register(t, claude, 62, map[string]any{"sessionId": sidBusy, "procStart": "s62", "status": "waitinG", "waitingFor": "permission prompt"})
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	stale := 0
	for ; stale < recordRotation && status() == "waiting"; stale++ {
	}
	// "waitinG" is not a status Claude knows: the file now counts as
	// unrecognized, and the row is gone.
	if stale == recordRotation {
		t.Fatalf("same-size rewrite not read within %d rounds", recordRotation)
	}
	if stale == 0 && !src.turn(path) {
		t.Fatal("unchanged file read off its turn")
	}
}

// A CLI loomd itself started is Argo's: a task runner's, a run wrapper's, or
// serve's own management command. One that such a CLI started in turn is not.
func TestExternalSkipsCLIsLoomdStarted(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	register(t, claude, 82, map[string]any{"sessionId": sidBusy, "procStart": "s82"})
	register(t, claude, 91, map[string]any{"sessionId": sidIdle, "procStart": "s91"})
	register(t, claude, 93, map[string]any{"sessionId": sidWaiting, "procStart": "s93", "entrypoint": "sdk-cli"})
	fakeProcesses(t,
		procid.Info{PID: 70, PPID: 1, PGID: 70, Name: "argo", Argv: []string{"/opt/argo", "serve"}, Start: "s70"},
		procid.Info{PID: 71, PPID: 70, PGID: 71, Name: "claude", Argv: []string{"claude", "agents", "--json"}, Start: "s71"},
		procid.Info{PID: 80, PPID: 1, PGID: 80, Name: "argo", Argv: []string{"/opt/argo", "task", "_run", "t1"}, Start: "s80"},
		procid.Info{PID: 81, PPID: 80, PGID: 81, Name: "bash", Argv: []string{"bash", "/x/dscc"}, Start: "s81"},
		procid.Info{PID: 82, PPID: 81, PGID: 81, Name: "claude", Argv: []string{"claude", "-p"}, Start: "s82"},
		procid.Info{PID: 89, PPID: 1, PGID: 89, Name: "argo", Argv: []string{"/opt/argo", "ptyd"}, Start: "s89"},
		procid.Info{PID: 90, PPID: 89, PGID: 90, Session: 90, Name: "argo", Argv: []string{"/opt/argo", "_agent"}, Start: "s90"},
		procid.Info{PID: 91, PPID: 90, PGID: 90, Session: 90, Name: "claude", Argv: []string{"claude"}, Start: "s91"},
		procid.Info{PID: 92, PPID: 91, PGID: 92, Session: 90, Name: "bash", Argv: []string{"bash", "-c", "x"}, Start: "s92"},
		procid.Info{PID: 93, PPID: 92, PGID: 92, Session: 90, Name: "claude", Argv: []string{"claude", "-p"}, Start: "s93"},
	)
	src := NewLive(ix)
	t.Cleanup(src.Close)
	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rep)
	if len(got) != 1 || !got[sidWaiting].Live || rep.Unbound != nil {
		t.Fatalf("sessions: %+v unbound: %v", rep.Sessions, rep.Unbound)
	}
}

// SessionOwner ties a session to a live CLI by Claude's registry (with its
// start identity), wherever that CLI runs, and says where that is: an Argo
// terminal (with its shell, for a jump), a process loomd started, another application, an orphan whose terminal or wrapper is gone, or elsewhere.
func TestSessionOwnerFromTheRegistry(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	sid := func(n int) string { return fmt.Sprintf("33333333-0000-4000-8000-%012d", n) }
	for _, pid := range []int{41, 42, 44, 45, 47, 51, 61} {
		register(t, claude, pid, map[string]any{"sessionId": sid(pid), "procStart": fmt.Sprintf("s%d", pid)})
	}
	register(t, claude, 43, map[string]any{"sessionId": sid(43), "procStart": "old"})
	fakeProcesses(t,
		procid.Info{PID: 30, PPID: 1, PGID: 30, Name: "external-editor", Start: "s30"},
		procid.Info{PID: 31, PPID: 30, PGID: 31, Name: "bash", Start: "s31"},
		procid.Info{PID: 41, PPID: 31, PGID: 41, Name: "claude", Start: "s41"},
		// An Argo terminal: its foreground CLI and a background job.
		procid.Info{PID: 10, PPID: 1, PGID: 10, Name: "argo", Argv: []string{"argo", "ptyd"}, Start: "s10"},
		procid.Info{PID: 11, PPID: 10, PGID: 11, Session: 11, TPGID: 42, Name: "bash", Start: "s11"},
		procid.Info{PID: 42, PPID: 11, PGID: 42, Session: 11, TPGID: 42, Name: "claude", Start: "s42"},
		procid.Info{PID: 45, PPID: 11, PGID: 45, Session: 11, TPGID: 42, Name: "claude", Start: "s45"},
		// The registered pid now belongs to another process.
		procid.Info{PID: 43, PPID: 1, PGID: 43, Name: "claude", Start: "new"},
		// Its wrapper was killed; init, or the user's systemd, adopted the CLI.
		procid.Info{PID: 44, PPID: 1, PGID: 44, Name: "claude", Start: "s44"},
		procid.Info{PID: 46, PPID: 1, PGID: 46, Name: "systemd", Start: "s46"},
		procid.Info{PID: 47, PPID: 46, PGID: 47, Name: "claude", Start: "s47"},
		// A task runner's CLI.
		procid.Info{PID: 50, PPID: 1, PGID: 50, Name: "argo", Argv: []string{"argo", "task", "_run", "t1"}, Start: "s50"},
		procid.Info{PID: 51, PPID: 50, PGID: 50, Name: "claude", Start: "s51"},
		// A plain terminal elsewhere (tmux).
		procid.Info{PID: 60, PPID: 1, PGID: 60, Name: "tmux: server", Start: "s60"},
		procid.Info{PID: 61, PPID: 60, PGID: 61, Name: "claude", Start: "s61"},
	)
	for _, tc := range []struct {
		engine, id string
		want       Owner
		ok         bool
	}{
		{"claude", sid(41), Owner{PID: 41, Start: "s41", Evidence: "claude-registry", Where: providers.OwnerExternal}, true},
		{"claude", sid(42), Owner{PID: 42, Start: "s42", Evidence: "claude-registry", Where: providers.OwnerArgoTerminal, Shell: 11}, true},
		{"claude", sid(45), Owner{PID: 45, Start: "s45", Evidence: "claude-registry", Where: providers.OwnerArgoTerminal, Shell: 11}, true},
		{"claude", sid(44), Owner{PID: 44, Start: "s44", Evidence: "claude-registry", Where: providers.OwnerOrphan}, true},
		{"claude", sid(47), Owner{PID: 47, Start: "s47", Evidence: "claude-registry", Where: providers.OwnerOrphan}, true},
		{"claude", sid(51), Owner{PID: 51, Start: "s51", Evidence: "claude-registry", Where: providers.OwnerArgo}, true},
		{"claude", sid(61), Owner{PID: 61, Start: "s61", Evidence: "claude-registry", Where: providers.OwnerExternal}, true},
		{"claude", sid(43), Owner{}, false},
		{"codex", sid(41), Owner{}, false},
		{"claude", sid(99), Owner{}, false},
	} {
		if got, ok := ix.SessionOwner(tc.engine, tc.id, nil); ok != tc.ok || got != tc.want {
			t.Errorf("SessionOwner(%s, %s) = %+v %v, want %+v %v", tc.engine, tc.id, got, ok, tc.want, tc.ok)
		}
	}
	// BG186-01: a registered CLI the caller is about to end is passed over.
	if got, ok := ix.SessionOwner("claude", sid(42), func(pid int) bool { return pid == 42 }); ok {
		t.Errorf("skipped registered CLI: %+v", got)
	}
}

// Without a registry entry, the CLI's own evidence binds it: a Codex rollout
// it holds open, a Claude --resume id in its argv.
func TestSessionOwnerFromProcessEvidence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process listing is Linux-only")
	}
	ix, home, _ := newIndex(t)
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	codexID := "019a5f00-0000-7000-8000-000000000003"
	rollout := filepath.Join(home, ".codex", "sessions", "2026", "11", "06", "rollout-"+codexID+".jsonl")
	writeFile(t, rollout, `{"type":"session_meta","payload":{"id":"`+codexID+`","cwd":"`+cwd+`"}}`+"\n")
	codex := codexScript(t, cwd, rollout)
	waitHolds(t, codex.Process.Pid, rollout)

	liveRecord(t, filepath.Join(home, ".claude"), cwd, sidBusy, "在终端里")
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf 'ready\\n'\nsleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	claude := exec.Command(bin, "--resume", sidBusy)
	claude.Dir = cwd
	ready, err := claude.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := claude.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { claude.Process.Kill(); claude.Wait() })
	// onlyProcesses freezes the process table. Fork has completed when Start
	// returns; the shell's ready event proves its argv was installed by exec.
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("fake Claude not ready: %q %v", line, err)
	}
	onlyProcesses(t, codex.Process.Pid, claude.Process.Pid)

	if got, ok := ix.SessionOwner("codex", codexID, nil); !ok || got.PID != codex.Process.Pid || got.Evidence != "process-fd" {
		t.Fatalf("codex owner = %+v %v", got, ok)
	}
	if got, ok := ix.SessionOwner("claude", sidBusy, nil); !ok || got.PID != claude.Process.Pid || got.Evidence != "argv-session" {
		t.Fatalf("claude owner = %+v %v", got, ok)
	}
	if _, ok := ix.SessionOwner("codex", "019a5f00-0000-7000-8000-0000000000ff", nil); ok {
		t.Fatal("an unknown session has an owner")
	}
	// BG186-01: the processes a takeover is about to end are passed over.
	for _, p := range []*exec.Cmd{codex, claude} {
		skip := func(pid int) bool { return pid == p.Process.Pid }
		for engine, id := range map[string]string{"codex": codexID, "claude": sidBusy} {
			got, ok := ix.SessionOwner(engine, id, skip)
			if held := (engine == "codex") != (p == codex); ok != held || (ok && skip(got.PID)) {
				t.Fatalf("skip %d: %s owner = %+v %v", p.Process.Pid, engine, got, ok)
			}
		}
	}
}

// BG199-01: CLIs nested under a CLI of the same engine (two Argo terminals
// whose ptyd runs inside a Claude Code session) are one agent tree. Passing
// over one terminal's CLI keeps the other's: the owner is the member that
// carries the session, never the tree's top.
func TestSessionOwnerInANestedTree(t *testing.T) {
	ix, _, _ := newIndex(t)
	const id = "44444444-0000-4000-8000-000000000001"
	fakeProcesses(t,
		procid.Info{PID: 10, PPID: 1, PGID: 10, Name: "claude", Argv: []string{"claude", "--resume", "44444444-0000-4000-8000-0000000000ff"}, Start: "s10"},
		procid.Info{PID: 11, PPID: 10, PGID: 11, Name: "bash", Start: "s11"},
		procid.Info{PID: 12, PPID: 11, PGID: 12, Name: "claude", Argv: []string{"claude", "--session-id", id}, Start: "s12"},
		procid.Info{PID: 13, PPID: 10, PGID: 13, Name: "bash", Start: "s13"},
		procid.Info{PID: 14, PPID: 13, PGID: 14, Name: "claude", Argv: []string{"claude", "--session-id", id}, Start: "s14"},
	)
	// The CLI's own argv binds it; a list of several processes is what a
	// caller must not need for the owner's pid.
	old := processSessions
	processSessions = func(engine string, proc providers.ForegroundProcess) []providers.ManualSession {
		if engine != "claude" {
			t.Errorf("bind %s %+v", engine, proc)
			return nil
		}
		if a := proc.Argv; len(a) == 3 && a[1] == "--session-id" {
			return []providers.ManualSession{{Engine: engine, ID: a[2], Binding: "argv-session"}}
		}
		return nil
	}
	t.Cleanup(func() { processSessions = old })
	ours := func(pid int) bool { return pid == 11 || pid == 12 }
	if _, _, ok := ix.BoundSession("claude", func(m providers.ManualSession) bool { return m.ID == id }); ok {
		t.Error("selected one of two independent owners for input")
	}
	for _, tc := range []struct {
		name string
		skip func(int) bool
		want int
	}{
		{"nothing passed over", nil, 12},
		{"this terminal passed over", ours, 14},
		{"both passed over", func(pid int) bool { return pid >= 11 }, 0},
	} {
		got, ok := ix.SessionOwner("claude", id, tc.skip)
		if ok != (tc.want != 0) || got.PID != tc.want || (ok && got.Evidence != "argv-session") {
			t.Errorf("%s: owner %+v %v, want pid %d", tc.name, got, ok, tc.want)
		}
	}
}

// FT113-01: a live row names the CLI it runs under, from argv only: the
// wrapper script that is its parent, else the known CLI its --settings path
// names, else its own CLI; an ended row has no process and keeps the engine.
func TestExternalNamesTheCLI(t *testing.T) {
	ix, home, _ := newIndex(t)
	config := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	writeFile(t, filepath.Join(config, "loom", "config.json"), `{"profiles":[`+
		`{"name":"My CC","engine":"claude","command":"mycc"},`+
		`{"name":"Trae CC","engine":"claude","command":"trae-cc"},`+
		`{"name":"My Codex","engine":"codex","command":"mycodex"}]}`)
	claude := filepath.Join(home, ".claude")
	sid := func(n int) string { return fmt.Sprintf("44444444-0000-4000-8000-%012d", n) }
	shell := procid.Info{PID: 90, PPID: 1, PGID: 90, Name: "zsh", Argv: []string{"-zsh"}, Start: "s90"}
	procs := []procid.Info{shell,
		{PID: 100, PPID: 90, PGID: 100, Session: 90, Name: "bash", Argv: []string{"bash", "/home/u/.local/bin/mycc", "--resume"}, Start: "s100"},
		{PID: 107, PPID: 90, PGID: 107, Name: "bash", Argv: []string{"bash", "/home/u/.local/bin/mycodex"}, Start: "s107"},
		{PID: 108, PPID: 107, PGID: 107, Name: "codex", Argv: []string{"codex"}, Start: "s108"},
	}
	for _, tc := range []struct {
		pid    int
		parent int
		argv   []string
		want   string
	}{
		{101, 100, []string{"claude", "--settings", "/tmp/x.json"}, "mycc"},                          // wrapper still its parent
		{102, 90, []string{"claude", "--settings", "/run/user/1001/mycc/settings.Ab3.json"}, "mycc"}, // exec'd wrapper, settings dir
		{103, 90, []string{"claude", "--settings=/tmp/trae-cc.settings.json"}, "trae-cc"},            // = form, hyphenated name
		{104, 90, []string{"claude", "--settings", "/home/u/notes/s.json"}, "claude"},                // a path naming no CLI
		{105, 90, []string{"claude"}, "claude"},                                                      // typed by hand
		{109, 107, []string{"claude"}, "claude"},                                                     // parent is another engine's wrapper
	} {
		procs = append(procs, procid.Info{PID: tc.pid, PPID: tc.parent, PGID: tc.pid, Name: "claude", Argv: tc.argv, Start: fmt.Sprintf("s%d", tc.pid)})
		register(t, claude, tc.pid, map[string]any{"sessionId": sid(tc.pid), "procStart": fmt.Sprintf("s%d", tc.pid)})
	}
	fakeProcesses(t, procs...)
	old := bindSession
	bindSession = func(engine string, fg []providers.ForegroundProcess) (providers.ManualSession, bool) {
		if engine != "codex" || len(fg) != 2 || fg[0].PID != 107 {
			t.Errorf("bind %s %+v", engine, fg)
		}
		return providers.ManualSession{Engine: "codex", ID: sid(107), PID: 107, Binding: "process-fd"}, true
	}
	t.Cleanup(func() { bindSession = old })
	ended := sid(200)
	liveRecord(t, claude, "/work/repo", ended, "结束了")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	src := NewLive(ix)
	t.Cleanup(src.Close)
	rep, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rep)
	for id, want := range map[string]string{sid(101): "mycc", sid(102): "mycc", sid(103): "trae-cc", sid(104): "claude", sid(105): "claude", sid(109): "claude", sid(107): "mycodex", ended: "claude"} {
		if got[id].CLI != want {
			t.Errorf("%s: cli %q, want %q (%+v)", id, got[id].CLI, want, got[id])
		}
	}
	nested := procid.Info{PID: 110, PPID: 100, Session: 110, Name: "claude"}
	if cli := newProcTable(procs).cliOf(nested, "claude", providers.NewProcessClassifier()); cli != "claude" {
		t.Errorf("nested CLI inherited wrapper name %q", cli)
	}
}

// coldRecordReader holds one cold record read until the test releases it or
// its context ends. It uses the Index's existing recordReader seam.
type coldRecordReader struct {
	ctx     context.Context
	file    *os.File
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *coldRecordReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.release:
		return r.file.Read(p)
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
}

// A registry proves the row and its waiting state before the title's cold
// transcript read finishes. The first publication must contain that real row;
// enrichment follows it, and cancellation still returns and permits a retry.
func TestExternalPublishesProvenRowsBeforeColdEnrichment(t *testing.T) {
	for _, cancelCold := range []bool{false, true} {
		t.Run(map[bool]string{false: "publish then enrich", true: "cancel and retry"}[cancelCold], func(t *testing.T) {
			ix, home, _ := newIndex(t)
			claude := filepath.Join(home, ".claude")
			cwd := "/work/repo"
			liveRecord(t, claude, cwd, sidWaiting, "完整标题")
			register(t, claude, 101, map[string]any{"sessionId": sidWaiting, "procStart": "s101", "status": "waiting", "waitingFor": "permission prompt"})
			fakeProcesses(t, procid.Info{PID: 101, PPID: 1, PGID: 101, Session: 101, Name: "claude", Start: "s101"})

			ctx, cancel := context.WithCancel(context.Background())
			started, release := make(chan struct{}), make(chan struct{})
			oldReader := recordReader
			recordReader = func(f *os.File) io.Reader {
				return &coldRecordReader{ctx: ctx, file: f, started: started, release: release}
			}
			var unblockOnce sync.Once
			unblock := func() { unblockOnce.Do(func() { close(release) }) }

			src := NewLive(ix)
			t.Cleanup(func() {
				unblock()
				cancel()
				src.Close()
				recordReader = oldReader
			})
			first := make(chan ExternalReport, 1)
			type result struct {
				rep ExternalReport
				err error
			}
			done := make(chan result, 1)
			go func() {
				rep, err := src.External(ctx, nil, time.Now(), func(rep ExternalReport) { first <- rep })
				done <- result{rep, err}
			}()
			var initial ExternalReport
			select {
			case initial = <-first:
			case <-time.After(time.Second):
				unblock()
				got := <-done
				t.Fatalf("no real first frame while cold read was blocked (final error %v)", got.err)
			}
			if len(initial.Sessions) != 1 || initial.Sessions[0].ID != sidWaiting || initial.Sessions[0].Status != "waiting" || initial.Sessions[0].Title != "" {
				t.Fatalf("first frame lost the proven waiting row: %+v", initial.Sessions)
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("cold enrichment did not start")
			}
			if os.Getenv("LOOM_TEST_COLD_ASSERTION_FAILURE") == "1" {
				// The cleanup regression runs this original assertion against
				// a changed fixture while the actual cold reader is blocked.
				register(t, claude, 101, map[string]any{"sessionId": sidWaiting, "procStart": "s101", "status": "busy"})
			}
			// The cold read is still blocked. Another observation must not
			// wait for Live.mu or start a second reader for the same path.
			secondDone := make(chan result, 1)
			go func() {
				rep, err := src.External(context.Background(), nil, time.Now())
				secondDone <- result{rep, err}
			}()
			select {
			case second := <-secondDone:
				if second.err != nil || len(second.rep.Sessions) != 1 || second.rep.Sessions[0].Status != "waiting" {
					t.Fatalf("concurrent observation lost the proven row: %+v %v", second.rep.Sessions, second.err)
				}
			case <-time.After(time.Second):
				unblock()
				<-done
				<-secondDone
				t.Fatal("concurrent observation waited for the cold read")
			}
			if cancelCold {
				cancel()
				var got result
				select {
				case got = <-done:
				case <-time.After(time.Second):
					t.Fatal("cold read did not return after cancellation")
				}
				// Index.update keeps the previous published entry on a cancelled
				// read. The contract here is prompt return and a later complete
				// retry, not a new error from the existing Touch API.
				t.Logf("cancelled cold read returned err=%v", got.err)
				recordReader = oldReader
				got.rep, got.err = src.External(context.Background(), nil, time.Now())
				if got.err != nil || len(got.rep.Sessions) != 1 || got.rep.Sessions[0].Title != "完整标题" || got.rep.Sessions[0].Status != "waiting" {
					t.Fatalf("retry did not complete the same waiting row: %+v %v", got.rep.Sessions, got.err)
				}
				return
			}
			unblock()
			got := <-done
			if got.err != nil || len(got.rep.Sessions) != 1 || got.rep.Sessions[0].Title != "完整标题" || got.rep.Sessions[0].Status != "waiting" {
				t.Fatalf("enrichment did not preserve the waiting row: %+v %v", got.rep.Sessions, got.err)
			}
			if initial.Sessions[0].Title != "" {
				t.Fatal("cold enrichment mutated the published snapshot")
			}
		})
	}
}

func TestExternalColdTouchSourceChangedContinuesAndRetries(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	cwd := "/work/repo"
	pathChanging := liveRecord(t, claude, cwd, sidBusy, "变化中会话")
	liveRecord(t, claude, cwd, sidWaiting, "稳定会话")
	register(t, claude, 101, map[string]any{"sessionId": sidBusy, "procStart": "s101", "status": "busy"})
	register(t, claude, 102, map[string]any{"sessionId": sidWaiting, "procStart": "s102", "status": "waiting"})
	fakeProcesses(t,
		procid.Info{PID: 101, PPID: 1, PGID: 101, Session: 101, Name: "claude", Start: "s101"},
		procid.Info{PID: 102, PPID: 1, PGID: 102, Session: 102, Name: "claude", Start: "s102"},
	)

	oldReader := recordReader
	mutatedOnce := false
	recordReader = func(f *os.File) io.Reader {
		if !mutatedOnce && f.Name() == pathChanging {
			mutatedOnce = true
			// Simulate mid-scan file rewrite/truncation so window.N != 0 triggers ErrSourceChanged.
			return io.LimitReader(f, 1)
		}
		return f
	}
	t.Cleanup(func() { recordReader = oldReader })

	src := NewLive(ix)
	t.Cleanup(src.Close)

	rep1, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatalf("transient ErrSourceChanged in one live transcript aborted External: %v", err)
	}
	got1 := byID(rep1)
	if len(got1) != 2 {
		t.Fatalf("expected both proven live rows, got %+v", rep1.Sessions)
	}
	if got1[sidBusy].Title != "" {
		t.Fatalf("failed cold touch unexpectedly enriched title: %+v", got1[sidBusy])
	}
	if got1[sidWaiting].Title != "稳定会话" {
		t.Fatalf("sibling cold enrichment was skipped: %+v", got1[sidWaiting])
	}

	rep2, err := src.External(context.Background(), nil, time.Now())
	if err != nil {
		t.Fatalf("second External failed: %v", err)
	}
	got2 := byID(rep2)
	if got2[sidBusy].Title != "变化中会话" {
		t.Fatalf("failed cold touch did not retry on next observation: %+v", got2[sidBusy])
	}
}

func TestExternalColdAssertionCleanup(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestExternalPublishesProvenRowsBeforeColdEnrichment$/^publish_then_enrich$", "-test.count=1", "-test.timeout=5s", "-test.v")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	env, scope, err := testisolate.TrackEnv(append(os.Environ(), "LOOM_TEST_COLD_ASSERTION_FAILURE=1"), root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := scope.Close(); err != nil {
			t.Error(err)
		}
	}()
	cmd.Env = env
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("cold assertion cleanup did not return normally: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "concurrent observation lost the proven row:") || strings.Contains(string(out), "panic: test timed out") {
		t.Fatalf("child did not finish the original cold assertion failure: %s", out)
	}
}

func TestLiveCloseJoinsObservations(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	liveRecord(t, claude, "/work/repo", sidWaiting, "title")
	register(t, claude, 101, map[string]any{"sessionId": sidWaiting, "procStart": "s101", "status": "waiting"})
	fakeProcesses(t, procid.Info{PID: 101, Name: "claude", Start: "s101"})
	src := NewLive(ix)
	defer src.Close()
	gateHeld, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer func() { unblock.Do(func() { close(release) }) }()
	done := make(chan error, 1)
	go func() {
		_, err := src.External(context.Background(), nil, time.Now(), func(ExternalReport) {
			gate := ix.scanSlot()
			<-gate
			close(gateHeld)
			<-release
			gate <- struct{}{}
		})
		done <- err
	}()
	select {
	case <-gateHeld:
	case <-time.After(3 * time.Second):
		t.Fatal("observation did not reach callback")
	}
	closed := make(chan struct{})
	go func() { src.Close(); close(closed) }()
	<-src.ctx.Done()
	// A callback remains part of the observation until it actually returns.
	select {
	case <-closed:
		t.Error("Close returned before admitted observation")
	default:
	}
	unblock.Do(func() { close(release) })
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not join cancelled observation")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("observation not cancelled: %v", err)
	}
	if _, err := src.External(context.Background(), nil, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed Live admitted observation: %v", err)
	}
}

func TestLiveObservationIdentityPrecedesCallback(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	liveRecord(t, claude, "/work/repo", sidWaiting, "title")
	register(t, claude, 101, map[string]any{"sessionId": sidWaiting, "procStart": "s101", "status": "waiting"})
	fakeProcesses(t, procid.Info{PID: 101, Name: "claude", Start: "s101"})
	src := NewLive(ix)
	blocked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	published := make(chan ExternalReport, 2)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer func() { unblock(); <-done; src.Close() }()
	go func() {
		_, err := src.External(context.Background(), nil, time.Now(), func(rep ExternalReport) { close(blocked); <-release; published <- rep })
		done <- err
	}()
	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("old callback not reached")
	}
	register(t, claude, 101, map[string]any{"sessionId": sidWaiting, "procStart": "s101", "status": "idle", "statusUpdatedAt": 2000})
	newer, err := src.External(context.Background(), nil, time.Now(), func(rep ExternalReport) { published <- rep })
	if err != nil {
		t.Fatal(err)
	}
	unblock()
	b, a := <-published, <-published
	if b.Observation <= a.Observation || b.Observation != newer.Observation || b.Sessions[0].Status != "idle" || a.Sessions[0].Status != "waiting" {
		t.Fatalf("callback timing changed real observation identity: old=%+v new=%+v", a, b)
	}
}

func TestLivePreservesCancelledContextError(t *testing.T) {
	ix, _, _ := newIndex(t)
	src := NewLive(ix)
	defer src.Close()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, expire := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer expire()
	for _, ctx := range []context.Context{cancelled, expired} {
		if _, err := src.External(ctx, nil, time.Now()); !errors.Is(err, ctx.Err()) {
			t.Fatalf("context error changed: got %v want %v", err, ctx.Err())
		}
	}
}

func TestIndexLiveSessionsRegistryAndAgentTrees(t *testing.T) {
	ix, home, _ := newIndex(t)
	claudeHome := filepath.Join(home, ".claude")
	altClaude := filepath.Join(t.TempDir(), ".claude-alt")
	ix.AddHome("claude", altClaude)
	codexCustom := filepath.Join(t.TempDir(), ".codex-custom")
	ix.AddHome("codex", codexCustom)

	const (
		sidReg    = "55555555-0000-4000-8000-000000000001"
		sidStale  = "55555555-0000-4000-8000-000000000002"
		sidAlt    = "55555555-0000-4000-8000-000000000003"
		sidCodex  = "019a5f00-0000-7000-8000-000000000055"
		sidCodex2 = "019a5f00-0000-7000-8000-000000000056"
	)

	// Step A: Claude registries (valid live + mismatched ProcStart + dead PID).
	register(t, claudeHome, 201, map[string]any{"sessionId": sidReg, "procStart": "s201"})
	register(t, claudeHome, 202, map[string]any{"sessionId": sidStale, "procStart": "old-start"})
	register(t, claudeHome, 203, map[string]any{"sessionId": sidStale, "procStart": "s203"})
	register(t, altClaude, 204, map[string]any{"sessionId": sidAlt, "procStart": "s204"})

	fakeProcesses(t,
		procid.Info{PID: 201, PPID: 1, PGID: 201, Name: "claude", Start: "s201"},
		procid.Info{PID: 202, PPID: 1, PGID: 202, Name: "claude", Start: "new-start"},
		procid.Info{PID: 204, PPID: 1, PGID: 204, Name: "claude", Start: "s204"},
		procid.Info{PID: 205, PPID: 1, PGID: 205, Name: "codex", Argv: []string{"codex"}, Start: "s205"},
		procid.Info{PID: 206, PPID: 1, PGID: 206, Name: "codex", Argv: []string{"codex"}, Start: "s206"},
	)

	rollout := filepath.Join(home, ".codex", "sessions", "2026", "11", "05", "rollout-"+sidCodex+".jsonl")
	oldBind := processSessions
	oldEnv := processEnv
	t.Cleanup(func() { processSessions = oldBind; processEnv = oldEnv })
	processSessions = func(engine string, proc providers.ForegroundProcess) []providers.ManualSession {
		switch proc.PID {
		case 205:
			return []providers.ManualSession{{Engine: "codex", ID: sidCodex, Transcript: rollout, Binding: "process-fd"}}
		case 206:
			return []providers.ManualSession{{Engine: "codex", ID: sidCodex2, Binding: "argv-session"}}
		}
		return nil
	}
	processEnv = func(pid int, start string, keys ...string) (map[string]string, bool) {
		if pid == 206 && start == "s206" {
			return map[string]string{"CODEX_HOME": codexCustom}, true
		}
		return nil, false
	}

	got := ix.LiveSessions()
	want := []LiveSession{
		{Engine: "claude", ID: sidReg, Home: claudeHome},
		{Engine: "claude", ID: sidAlt, Home: altClaude},
		{Engine: "codex", ID: sidCodex, Home: filepath.Join(home, ".codex")},
		{Engine: "codex", ID: sidCodex2, Home: codexCustom},
	}
	if len(got) != len(want) {
		t.Fatalf("LiveSessions() = %+v, want %+v", got, want)
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("LiveSessions() missing %+v in %+v", w, got)
		}
	}
}

func TestIndexLiveSessionsReusesPersistentLiveAndTTLCache(t *testing.T) {
	ix, home, _ := newIndex(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	ix.opts.Now = func() time.Time { return now }
	claudeHome := filepath.Join(home, ".claude")

	const (
		sid1 = "55555555-1111-4000-8000-000000000001"
		sid2 = "019a5f00-1111-7000-8000-000000000002"
	)
	register(t, claudeHome, 301, map[string]any{"sessionId": sid1, "procStart": "s301"})
	table := fakeProcesses(t,
		procid.Info{PID: 301, PPID: 1, PGID: 301, Name: "claude", Start: "s301"},
		procid.Info{PID: 302, PPID: 1, PGID: 302, Name: "codex", Argv: []string{"codex"}, Start: "s302"},
	)

	var listCalls, readCalls, bindCalls int
	baseList, baseRead := listPIDs, readProcess
	listPIDs = func() (procid.Listing, bool) {
		listCalls++
		return baseList()
	}
	readProcess = func(pid int, wantArgv func(procid.Info) bool) (procid.Info, bool) {
		readCalls++
		return baseRead(pid, wantArgv)
	}
	rollout := filepath.Join(home, ".codex", "sessions", "2026", "12", "03", "rollout-"+sid2+".jsonl")
	oldBind := processSessions
	t.Cleanup(func() { processSessions = oldBind })
	processSessions = func(engine string, proc providers.ForegroundProcess) []providers.ManualSession {
		bindCalls++
		if proc.PID == 302 {
			return []providers.ManualSession{{Engine: "codex", ID: sid2, Transcript: rollout, Binding: "process-fd"}}
		}
		return nil
	}

	got1 := ix.LiveSessions()
	if len(got1) != 2 || listCalls != 1 || bindCalls != 1 {
		t.Fatalf("first call: got=%+v listCalls=%d bindCalls=%d", got1, listCalls, bindCalls)
	}
	firstLive := ix.live
	if firstLive == nil {
		t.Fatal("expected persistent ix.live to be initialized")
	}
	// Mutating caller slice must not mutate cache.
	got1[0].ID = "mutated"

	// Within 1s TTL: returns cached clone with 0 /proc or bind calls.
	now = now.Add(500 * time.Millisecond)
	readBefore := readCalls
	got2 := ix.LiveSessions()
	if len(got2) != 2 || listCalls != 1 || readCalls != readBefore || bindCalls != 1 {
		t.Fatalf("within TTL: got=%+v listCalls=%d readCalls=%d->%d bindCalls=%d", got2, listCalls, readBefore, readCalls, bindCalls)
	}
	if !slices.Contains(got2, LiveSession{Engine: "claude", ID: sid1, Home: claudeHome}) {
		t.Fatalf("cached slice was mutated by caller: %+v", got2)
	}

	// After 1s TTL: reuses the SAME persistent ix.live, refreshes incrementally,
	// and observes exited processes cleanly.
	delete(table, 301)
	now = now.Add(time.Second)
	got3 := ix.LiveSessions()
	if ix.live != firstLive {
		t.Fatal("expected ix.LiveSessions to reuse persistent ix.live across TTL expiry")
	}
	if firstLive.round != 2 {
		t.Fatalf("persistent live round = %d, want 2", firstLive.round)
	}
	if len(got3) != 1 || got3[0].ID != sid2 {
		t.Fatalf("after PID 301 exited: got=%+v", got3)
	}

	// AddHome invalidates the 1s TTL cache immediately.
	altClaude := filepath.Join(t.TempDir(), ".claude-alt")
	ix.AddHome("claude", altClaude)
	now = now.Add(100 * time.Millisecond)
	listBefore := listCalls
	_ = ix.LiveSessions()
	if listCalls != listBefore+1 {
		t.Fatalf("AddHome did not invalidate TTL cache: listCalls %d -> %d", listBefore, listCalls)
	}

	// Across a 5-minute idle gap (well past the old 30s cutoff), ix.live stays resident.
	now = now.Add(5 * time.Minute)
	_ = ix.LiveSessions()
	if ix.live != firstLive {
		t.Fatal("expected ix.LiveSessions to keep persistent ix.live across a 5-minute gap")
	}

	// Past the 30-minute incremental window, ix.live resets cleanly.
	now = now.Add(31 * time.Minute)
	_ = ix.LiveSessions()
	if ix.live == firstLive {
		t.Fatal("expected ix.LiveSessions to reset ix.live after >30m idle window")
	}
}

func TestIndexHomesThroughParentOfLink(t *testing.T) {
	base, target := t.TempDir(), t.TempDir()
	child := filepath.Join(target, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	raw := link + "/.."
	t.Setenv("HOME", raw)
	t.Setenv("CLAUDE_CONFIG_DIR", raw+"/custom")
	t.Setenv("CODEX_HOME", raw+"/custom")
	ix := New(Options{CacheDir: t.TempDir()})
	for _, engine := range []string{"claude", "codex"} {
		ix.AddHome(engine, raw+"/declared")
		ix.AddHome(engine, filepath.Join(target, "declared"))
	}
	claude, codex := ix.Homes()
	for engine, homes := range map[string][]string{"claude": claude, "codex": codex} {
		want := []string{filepath.Join(target, "."+engine), filepath.Join(target, "custom"), filepath.Join(target, "declared")}
		if !slices.Equal(homes, want) {
			t.Errorf("%s index homes = %q, want %q", engine, homes, want)
		}
	}
}

func TestLiveOwnerHomeThroughParentOfLink(t *testing.T) {
	cwd, target := t.TempDir(), t.TempDir()
	child := filepath.Join(target, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(cwd, "link")); err != nil {
		t.Fatal(err)
	}
	old := processEnv
	t.Cleanup(func() { processEnv = old })
	p := procid.Info{PID: 206, Start: "s206"}
	for engine, key := range map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"} {
		processEnv = func(pid int, start string, keys ...string) (map[string]string, bool) {
			if pid != p.PID || start != p.Start || !slices.Contains(keys, key) {
				return nil, false
			}
			return map[string]string{key: "link/.."}, true
		}
		m := providers.ManualSession{Engine: engine, ID: "same", CWD: cwd}
		if home := resolveLiveSessionHome(m, p, nil, nil, nil); home != target {
			t.Errorf("%s live home = %q, want %q", engine, home, target)
		}
	}
}

func startProcWithFiles(t *testing.T, cwd string, env []string, files ...*os.File) (int, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cat")
	cmd.Dir, cmd.Env, cmd.ExtraFiles = cwd, env, files
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	pid := cmd.Process.Pid
	return pid, procid.Start(pid)
}

// BoundSession must accept an npm Codex wrapper (argv-session) and its native
// child holding the rollout fd as one owning CLI, matching Live.External's PID,
// while still rejecting an independent CLI on the same rollout.
func TestBoundSessionWrappedCodex(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	ix, home, _ := newIndex(t)
	codexHome := filepath.Join(home, ".codex")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "019a5f00-0000-7000-8000-000000000010"
	rollout := filepath.Join(codexHome, "sessions", "2026", "12", "17", "rollout-"+id+".jsonl")
	writeFile(t, rollout, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", id, cwd))
	f, err := os.Open(rollout)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	env := []string{"CODEX_HOME=" + codexHome, "HOME=" + home}
	wPID, wStart := startProcWithFiles(t, cwd, env)
	cPID, cStart := startProcWithFiles(t, cwd, env, f)
	oPID, oStart := startProcWithFiles(t, cwd, env, f)

	wrapper := procid.Info{PID: wPID, PPID: 1, PGID: wPID, TPGID: wPID, Session: wPID, Name: "node", Start: wStart, Argv: []string{"node", "/usr/local/bin/codex", "resume", id}}
	child := procid.Info{PID: cPID, PPID: wPID, PGID: wPID, TPGID: wPID, Session: wPID, Name: "codex", Start: cStart, Argv: []string{"/usr/local/lib/node_modules/@openai/codex/bin/codex", "resume", id}}
	other := procid.Info{PID: oPID, PPID: 1, PGID: oPID, TPGID: oPID, Session: oPID, Name: "codex", Start: oStart, Argv: []string{"codex", "resume", id}}

	// Prove both wrapper (argv-session) and child (process-fd) independently bind
	// the rollout so BoundSession exercises multi-member ownership resolution.
	wRecs := providers.ProcessSessions("codex", providers.ForegroundProcess{PID: wrapper.PID, Name: wrapper.Name, Argv: wrapper.Argv, Start: wrapper.Start})
	cRecs := providers.ProcessSessions("codex", providers.ForegroundProcess{PID: child.PID, Name: child.Name, Argv: child.Argv, Start: child.Start})
	if len(wRecs) != 1 || wRecs[0].Binding != "argv-session" || len(cRecs) != 1 || cRecs[0].Binding != "process-fd" {
		t.Fatalf("fixture must prove wrapper+child evidence: wrapper=%+v child=%+v", wRecs, cRecs)
	}

	fakeProcesses(t, wrapper, child)
	src := NewLive(ix)
	defer src.Close()
	rep, err := src.External(t.Context(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	row := byID(rep)[id]
	if !row.Live || row.PID != wrapper.PID || row.ProcessStart != wrapper.Start {
		t.Fatalf("External wrapped codex row = %+v, want pid=%d start=%s", row, wrapper.PID, wrapper.Start)
	}
	match := func(m providers.ManualSession) bool {
		return m.ID == id && paths.SameDir(m.Transcript, rollout)
	}
	owner, ms, ok := ix.BoundSession("codex", match)
	if !ok || owner.PID != row.PID || owner.Start != row.ProcessStart || ms.ID != id || ms.PID != wrapper.PID {
		t.Fatalf("BoundSession wrapped codex = (%+v, %+v, %v), want pid=%d start=%s", owner, ms, ok, row.PID, row.ProcessStart)
	}

	// An independent Codex CLI holding the same rollout makes ownership ambiguous.
	fakeProcesses(t, wrapper, child, other)
	if owner, ms, ok := ix.BoundSession("codex", match); ok {
		t.Fatalf("BoundSession selected an ambiguous owner: (%+v, %+v)", owner, ms)
	}
}

// BoundSession must skip an unregistered wrapper around a registered Claude
// child in the same process group so (1) the bound PID matches Live.External,
// (2) stale wrapper --resume argv does not claim the old session after /clear,
// and (3) a parent CLI in a different PGID than a nested registered child stays
// independently bindable.
func TestBoundSessionWrappedRegisteredClaude(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	ix, home, _ := newIndex(t)
	xdg := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	writeFile(t, filepath.Join(xdg, "loom", "config.json"), `{"profiles":[{"name":"My CC","engine":"claude","command":"mycc"}]}`)

	config := filepath.Join(home, ".claude")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldPath := liveRecord(t, config, cwd, sidIdle, "before clear")

	env := []string{"CLAUDE_CONFIG_DIR=" + config, "HOME=" + home}
	wPID, wStart := startProcWithFiles(t, cwd, env)
	cPID, cStart := startProcWithFiles(t, cwd, env)
	wrapper := procid.Info{PID: wPID, PPID: 1, PGID: wPID, TPGID: wPID, Session: wPID, Name: "bash", Start: wStart, Argv: []string{"bash", "/home/u/.local/bin/mycc", "--resume", sidIdle}}
	child := procid.Info{PID: cPID, PPID: wPID, PGID: wPID, TPGID: wPID, Session: wPID, Name: "claude", Start: cStart, Argv: []string{"claude", "--resume", sidIdle}}

	matchOld := func(m providers.ManualSession) bool { return m.ID == sidIdle && paths.SameDir(m.Transcript, oldPath) }

	// Same session: wrapper + registered child resolve to the registered child.
	register(t, config, child.PID, map[string]any{"sessionId": sidIdle, "procStart": child.Start, "cwd": cwd, "status": "idle"})
	wRecs := providers.ProcessSessions("claude", providers.ForegroundProcess{PID: wrapper.PID, Name: wrapper.Name, Argv: wrapper.Argv, Start: wrapper.Start})
	cRecs := providers.ProcessSessions("claude", providers.ForegroundProcess{PID: child.PID, Name: child.Name, Argv: child.Argv, Start: child.Start})
	if len(wRecs) != 1 || wRecs[0].Binding != "argv-session" || wRecs[0].ID != sidIdle ||
		len(cRecs) != 1 || cRecs[0].Binding != "process-session-file" || cRecs[0].ID != sidIdle {
		t.Fatalf("fixture must prove wrapper+child evidence: wrapper=%+v child=%+v", wRecs, cRecs)
	}
	fakeProcesses(t, wrapper, child)
	src := NewLive(ix)
	defer src.Close()
	rep, err := src.External(t.Context(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	row := byID(rep)[sidIdle]
	if !row.Live || row.PID != child.PID || row.ProcessStart != child.Start || row.CLI != "mycc" {
		t.Fatalf("External wrapped registered claude row = %+v, want pid=%d cli=mycc", row, child.PID)
	}
	owner, ms, ok := ix.BoundSession("claude", matchOld)
	if !ok || owner.PID != row.PID || owner.Start != row.ProcessStart || owner.Evidence != "process-session-file" || ms.ID != sidIdle || ms.PID != child.PID {
		t.Fatalf("BoundSession same session = (%+v, %+v, %v), want pid=%d", owner, ms, ok, row.PID)
	}

	// After /clear or /resume: child moves to sidBusy while wrapper retains stale
	// --resume sidIdle argv. sidBusy binds child; sidIdle has no bound owner.
	time.Sleep(50 * time.Millisecond)
	newPath := liveRecord(t, config, cwd, sidBusy, "after clear")
	matchNew := func(m providers.ManualSession) bool { return m.ID == sidBusy && paths.SameDir(m.Transcript, newPath) }
	register(t, config, child.PID, map[string]any{"sessionId": sidBusy, "procStart": child.Start, "cwd": cwd, "status": "idle"})
	rep, err = src.External(t.Context(), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rowNew := byID(rep)[sidBusy]
	if !rowNew.Live || rowNew.PID != child.PID || rowNew.ProcessStart != child.Start {
		t.Fatalf("External after /clear row = %+v, want pid=%d", rowNew, child.PID)
	}
	owner, ms, ok = ix.BoundSession("claude", matchNew)
	if !ok || owner.PID != rowNew.PID || owner.Start != rowNew.ProcessStart || ms.ID != sidBusy || ms.PID != child.PID {
		t.Fatalf("BoundSession after /clear new session = (%+v, %+v, %v), want pid=%d", owner, ms, ok, rowNew.PID)
	}
	if owner, ms, ok := ix.BoundSession("claude", matchOld); ok {
		t.Fatalf("stale wrapper argv claimed old session after /clear: (%+v, %+v)", owner, ms)
	}

	// Different PGID: an unregistered parent CLI spawning a nested registered
	// child in a separate process group must not be skipped as its wrapper.
	cwd2, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldPath2 := liveRecord(t, config, cwd2, sidIdle, "parent session")
	newPath2 := liveRecord(t, config, cwd2, sidBusy, "nested session")
	time.Sleep(20 * time.Millisecond)
	pPID, pStart := startProcWithFiles(t, cwd2, env)
	nPID, nStart := startProcWithFiles(t, cwd2, env)
	parent := procid.Info{PID: pPID, PPID: 1, PGID: pPID, TPGID: pPID, Session: pPID, Name: "claude", Start: pStart, Argv: []string{"claude", "--resume", sidIdle}}
	nested := procid.Info{PID: nPID, PPID: pPID, PGID: nPID, TPGID: pPID, Session: pPID, Name: "claude", Start: nStart, Argv: []string{"claude", "-p"}}
	register(t, config, nested.PID, map[string]any{"sessionId": sidBusy, "procStart": nested.Start, "cwd": cwd2, "status": "busy"})
	fakeProcesses(t, parent, nested)
	matchOld2 := func(m providers.ManualSession) bool { return m.ID == sidIdle && paths.SameDir(m.Transcript, oldPath2) }
	matchNew2 := func(m providers.ManualSession) bool { return m.ID == sidBusy && paths.SameDir(m.Transcript, newPath2) }
	if owner, ms, ok := ix.BoundSession("claude", matchOld2); !ok || owner.PID != parent.PID || ms.ID != sidIdle {
		t.Fatalf("BoundSession different-PGID parent = (%+v, %+v, %v), want pid=%d", owner, ms, ok, parent.PID)
	}
	if owner, ms, ok := ix.BoundSession("claude", matchNew2); !ok || owner.PID != nested.PID || ms.ID != sidBusy {
		t.Fatalf("BoundSession different-PGID nested child = (%+v, %+v, %v), want pid=%d", owner, ms, ok, nested.PID)
	}

	// Unregistered wrapper + unregistered child both inferring /clear via
	// claims.guesses resolve to the wrapper ancestor; an independent CLI breaks
	// the tie to ambiguous.
	cwd3, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveRecord(t, config, cwd3, sidIdle, "pre-clear launch")
	uwPID, uwStart := startProcWithFiles(t, cwd3, env)
	ucPID, ucStart := startProcWithFiles(t, cwd3, env)
	uoPID, uoStart := startProcWithFiles(t, cwd3, env)
	time.Sleep(50 * time.Millisecond)
	clearedPath := liveRecord(t, config, cwd3, sidWaiting, "cleared guess")
	if _, ok := providers.FileBirth(clearedPath); !ok {
		return
	}
	uWrapper := procid.Info{PID: uwPID, PPID: 1, PGID: uwPID, TPGID: uwPID, Session: uwPID, Name: "bash", Start: uwStart, Argv: []string{"bash", "/home/u/.local/bin/mycc", "--resume", sidIdle}}
	uChild := procid.Info{PID: ucPID, PPID: uwPID, PGID: uwPID, TPGID: uwPID, Session: uwPID, Name: "claude", Start: ucStart, Argv: []string{"claude", "--resume", sidIdle}}
	uOther := procid.Info{PID: uoPID, PPID: 1, PGID: uoPID, TPGID: uoPID, Session: uoPID, Name: "claude", Start: uoStart, Argv: []string{"claude", "--resume", sidIdle}}
	matchCleared := func(m providers.ManualSession) bool { return m.ID == sidWaiting && paths.SameDir(m.Transcript, clearedPath) }
	fakeProcesses(t, uWrapper, uChild)
	if owner, ms, ok := ix.BoundSession("claude", matchCleared); !ok || owner.PID != uWrapper.PID || owner.Start != uWrapper.Start || ms.Binding != "new-transcript" {
		t.Fatalf("BoundSession wrapped /clear guess = (%+v, %+v, %v), want pid=%d", owner, ms, ok, uWrapper.PID)
	}
	fakeProcesses(t, uWrapper, uChild, uOther)
	if owner, ms, ok := ix.BoundSession("claude", matchCleared); ok {
		t.Fatalf("BoundSession ambiguous /clear guess selected (%+v, %+v)", owner, ms)
	}
}

// BoundSession must keep the owning CLI across a short-lived subshell helper
// that inherits its transcript fd and argv, matching Live.External, while
// rejecting a second independent CLI on the same transcript.
func TestBoundSessionInheritedFDChildHelper(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			ix, home, _ := newIndex(t)
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			id := sidBusy
			var transcript string
			if engine == "claude" {
				transcript = liveRecord(t, filepath.Join(home, ".claude"), cwd, id, "inherited fd")
			} else {
				id = "019a5f00-0000-7000-8000-000000000011"
				transcript = filepath.Join(home, ".codex", "sessions", "2026", "12", "17", "rollout-"+id+".jsonl")
				writeFile(t, transcript, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", id, cwd))
			}
			f, err := os.Open(transcript)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			bin := filepath.Join(dir, engine)
			if err := os.WriteFile(bin, []byte("#!/bin/bash\n(printf '%s\\n' \"$BASHPID\"; read -r line <&4) &\nwait\n"), 0700); err != nil {
				t.Fatal(err)
			}
			cleanEnv := []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + home,
				"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
				"CODEX_HOME=" + filepath.Join(home, ".codex"),
			}
			start := func() (procid.Info, procid.Info) {
				t.Helper()
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(bin)
				cmd.Dir, cmd.Env, cmd.ExtraFiles = cwd, cleanEnv, []*os.File{f, reader}
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				reader.Close()
				t.Cleanup(func() { writer.Close(); cmd.Process.Kill(); cmd.Wait() })
				line, err := bufio.NewReader(stdout).ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				childPID, err := strconv.Atoi(strings.TrimSpace(line))
				if err != nil {
					t.Fatal(err)
				}
				parent, ok := procid.Stat(cmd.Process.Pid)
				if !ok {
					t.Fatalf("missing parent %d", cmd.Process.Pid)
				}
				child, ok := procid.Stat(childPID)
				if !ok {
					t.Fatalf("missing child %d", childPID)
				}
				return parent, child
			}
			parent, child := start()
			if child.PPID != parent.PID {
				t.Fatalf("fixture must prove ancestry: parent=%+v child=%+v", parent, child)
			}
			onlyProcesses(t, parent.PID, child.PID)
			src := NewLive(ix)
			defer src.Close()
			rep, err := src.External(t.Context(), nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			row := byID(rep)[id]
			if !row.Live || row.PID != parent.PID || row.ProcessStart != parent.Start {
				t.Fatalf("External inherited-fd row = %+v, want pid=%d start=%s", row, parent.PID, parent.Start)
			}
			match := func(m providers.ManualSession) bool {
				return m.ID == id && paths.SameDir(m.Transcript, transcript)
			}
			owner, ms, ok := ix.BoundSession(engine, match)
			if !ok || owner.PID != parent.PID || owner.Start != parent.Start || ms.PID != parent.PID || ms.ID != id {
				t.Fatalf("BoundSession inherited-fd = (%+v, %+v, %v), want pid=%d start=%s", owner, ms, ok, parent.PID, parent.Start)
			}

			other, _ := start()
			onlyProcesses(t, parent.PID, child.PID, other.PID)
			if owner, ms, ok := ix.BoundSession(engine, match); ok {
				t.Fatalf("BoundSession selected an ambiguous independent owner: (%+v, %+v)", owner, ms)
			}
		})
	}
}
