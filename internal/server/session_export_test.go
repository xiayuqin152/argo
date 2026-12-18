package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

func TestExportSharedAnswerPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	prefix := strings.Repeat("sentence ", 1500)
	row := func(id string) string {
		return `{"type":"assistant","uuid":"` + id + `","message":{"content":"` + prefix + ` ` + id + ` token=SECRETVALUE42"}}`
	}
	for _, end := range []string{"\n", ""} {
		write(t, path, row("one")+"\n"+row("two")+end)
		w := httptest.NewRecorder()
		new(Server).writeExport(w, httptest.NewRequest(http.MethodGet, "/", nil), exportView{Engine: "claude"}, sessions.Session{Engine: "claude", Transcript: path})
		var v exportView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusOK || !v.Masked || len(v.Turns) != 1 || len(v.Turns[0].Items) != 2 {
			t.Errorf("end=%q export status=%d masked=%v turns=%d err=%v", end, w.Code, v.Masked, len(v.Turns), err)
			continue
		}
		for i, id := range []string{"one", "two"} {
			if got := v.Turns[0].Items[i].Text; got != prefix+" "+id+" token=***" {
				t.Errorf("end=%q wrong full answer for %s: %q", end, id, got[max(0, len(got)-20):])
			}
		}
	}
}

func TestManualShellExportAfterCLIExit(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, action, id, m, _ := savedLaunchFixture(t, engine)
			home := t.TempDir()
			path := filepath.Join(home, strings.TrimPrefix(m.Transcript, m.NativeHome))
			data, err := os.ReadFile(m.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			write(t, path, strings.ReplaceAll(string(data), "saved launch", "manual copy"))
			s.sessions.AddHome(engine, home)
			// Keep the shell alive while a foreground CLI switches from A to
			// B in the same process, then exits. Only its open record changes.
			bin := filepath.Join(t.TempDir(), engine)
			writeExec(t, bin, `#!/bin/sh
exec 3<"$1"
read -r line
exec 3<"$2"
read -r line
`)
			cmd := exec.Command("/bin/sh", "-c", `"$1" "$2" "$3"; read -r finish`, "shell", bin, m.Transcript, path)
			cmd.Dir = m.CWD
			ptmx, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { ptmx.Close(); cmd.Process.Kill(); cmd.Wait() }()
			shell := ptyd.Info{ID: "manual-shell", Alive: true, CwdNow: m.CWD, PID: cmd.Process.Pid}
			observe := func(file string) providers.ManualSession {
				t.Helper()
				var ms providers.ManualSession
				eventually(t, "bound CLI record "+file, func() bool {
					_, _, _, ms, _ = s.bindUnmanagedSession(shell, false)
					return ms.ID == id && paths.SameDir(ms.Transcript, file) && ms.Identity().Valid()
				})
				return ms
			}
			next := func() {
				t.Helper()
				if _, err := ptmx.Write([]byte("\n")); err != nil {
					t.Fatal(err)
				}
			}
			first := observe(m.Transcript)
			target := localInputDestination(manualSessionSource(first), first.Transcript)
			if !target.binds(first) {
				t.Fatal("refused the original takeover target")
			}
			next()
			ms := observe(path)
			if !first.Identity().Matches(ms.Identity()) || manualSessionSource(first) == manualSessionSource(ms) {
				t.Fatal("fixture must switch homes without changing PID or native ID")
			}
			if target.binds(ms) {
				t.Fatal("the exit command for A could reach B")
			}
			live, _, state, _ := s.previousChatSource(shell, id)
			next()
			eventually(t, "CLI returned to a live shell", func() bool {
				procs := providers.ForegroundProcesses(shell.PID)
				return len(procs) == 1 && procs[0].PID == shell.PID && providers.ProcessStart(ms.PID) == ""
			})
			if live.Valid() || !state.Alive || state.Exited {
				t.Fatal("a temporary gap in foreground evidence revived cached history")
			}
			s.terminalObservations.clearManualSession(shell.ID, time.Now())
			origin, transcript, lc, run := s.previousChatSource(shell, id)
			if !origin.Matches(ms.Identity()) || !paths.SameDir(transcript, path) || run != "" || lc.Alive || !lc.Exited || !lc.Released {
				t.Fatalf("manual shell lost its read-only source: %+v %q %+v %q", origin, transcript, lc, run)
			}
			source := sessionSourceOf(origin.Engine, providers.Binding{SessionID: origin.Session, Transcript: transcript})
			r := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/export?ws="+action.WS+"&engine="+engine+"&source="+source, nil)
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			s.sessionExport(w, r)
			var got exportView
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Run != "" || got.ID != id || len(got.Turns) != 1 || got.Turns[0].Prompt != "manual copy" {
				t.Fatalf("wrong manual export: %d %s", w.Code, w.Body)
			}
			s.terminalObservations.remove(shell.ID)
			if old, _, lc, _ := s.previousChatSource(shell, id); old.Valid() || !lc.Alive {
				t.Fatal("terminal removal retained the old session")
			}
		})
	}
}

func TestReleasedShellExportUsesObservedSession(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, _, id, m, _ := savedLaunchFixture(t, engine)
			s.agents = newAgentHub(s)
			s.loadEvery.Store(int64(time.Hour))
			// The wrapper actually wrote B. Its launch directory A contains a
			// different copy of the same ID.
			body, err := os.ReadFile(m.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), strings.TrimPrefix(m.Transcript, m.NativeHome))
			write(t, path, strings.ReplaceAll(string(body), "saved launch", "observed token=SECRETVALUE42"))
			b := providers.Binding{SessionID: id, Transcript: path}
			if err := store.Write(m.ID, "binding.json", b); err != nil {
				t.Fatal(err)
			}
			now, code := time.Now().UTC(), 0
			if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Started: m.Created, Exited: &now, ExitCode: &code, EndReason: model.EndExit}); err != nil {
				t.Fatal(err)
			}
			meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: engine})
			shell := ptyd.Info{ID: "shell", Alive: true, WS: m.WorkspaceID, EndedAgent: meta}
			if got := s.activeAgentsFromTerminals(t.Context(), []ptyd.Info{shell})[m.ID]; got.ID != shell.ID || agentOf(got) != nil {
				t.Fatalf("released shell lost its read-only history: %+v", got)
			}
			// Keep the final snapshot loaded as it is on a released card.
			if _, file, err := s.agents.exportSource(m.ID); err != nil || file != path {
				t.Fatalf("released snapshot source = %q, %v", file, err)
			}
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: store.UUID()}); err != nil {
				t.Fatal(err)
			}
			v, file, err := s.agents.exportSource(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.writeExport(w, httptest.NewRequest(http.MethodGet, "/api/agents/"+m.ID+"/export", nil), v, sessions.Session{Engine: v.Engine, Transcript: file})
			var got exportView
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Run != m.ID || got.ID != id || got.Engine != engine ||
				!got.Masked || len(got.Turns) != 1 || got.Turns[0].Prompt != "observed token=***" {
				t.Fatalf("export mixed the snapshot and binding: %d %s", w.Code, w.Body)
			}
		})
	}
}

// FT17-02: the export of a history session is its turns split at each
// prompt, tool calls with the result the CLI recorded, the native text of
// an answer past the 12000-character entry cap, a duplicated record once,
// credentials masked before anything reaches the page.
func TestSessionExportReadsTheWholeSessionMasked(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "export")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	long := strings.Repeat("长", 12500) + "END"
	rec := func(body string) string {
		return `{"sessionId":"` + id + `","cwd":"` + root + `",` + body + "}\n"
	}
	turn2 := rec(`"type":"user","timestamp":"2026-11-06T09:00:06.000Z","uuid":"u2","message":{"role":"user","content":"第二问"}`)
	head := rec(`"type":"user","timestamp":"2026-11-06T09:00:00.000Z","uuid":"u1","message":{"role":"user","content":"排查 token=SECRETVALUE42 的问题"}`) +
		rec(`"message":{"content":[{"type":"text","text":"先跑测试"}]},"type":"assistant","timestamp":"2026-11-06T09:00:01.000Z","uuid":"a1"`) +
		rec(`"message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}}]},"type":"assistant","timestamp":"2026-11-06T09:00:02.000Z","uuid":"a2"`) +
		rec(`"type":"user","timestamp":"2026-11-06T09:00:03.000Z","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"FAIL"}]}`) +
		rec(`"message":{"content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go vet ./..."}}]},"type":"assistant","timestamp":"2026-11-06T09:00:04.000Z","uuid":"a3"`) +
		rec(`"type":"user","timestamp":"2026-11-06T09:00:04.500Z","uuid":"r2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}`) +
		rec(`"message":{"content":[{"type":"text","text":"`+long+`"}]},"type":"assistant","timestamp":"2026-11-06T09:00:05.000Z","uuid":"a4"`)
	dup := rec(`"message":{"content":[{"type":"text","text":"` + long + `"}]},"type":"assistant","timestamp":"2026-11-06T09:00:05.000Z","uuid":"a4"`)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), id+".jsonl"),
		head+dup+turn2+rec(`"message":{"content":[{"type":"text","text":"好"}]},"type":"assistant","timestamp":"2026-11-06T09:00:07.000Z","uuid":"a5"`))

	var v exportView
	e.api(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(ws), nil, &v)
	if v.Engine != "claude" || v.ID != id || !v.Masked || v.Earlier != 0 || len(v.Turns) != 2 {
		t.Fatalf("export: %+v", v)
	}
	t1, t2 := v.Turns[0], v.Turns[1]
	if t1.Prompt != "排查 token=*** 的问题" || t1.Offset != 0 || t2.Prompt != "第二问" || t2.Offset != int64(len(head)+len(dup)) {
		t.Fatalf("prompts/offsets: %q@%d %q@%d", t1.Prompt, t1.Offset, t2.Prompt, t2.Offset)
	}
	got := []string{}
	for _, it := range t1.Items {
		switch {
		case it.Tool:
			got = append(got, "tool:"+it.Text+"|"+it.Command+map[bool]string{true: " ended", false: ""}[it.Ended]+map[bool]string{true: " failed", false: ""}[it.Failed])
		case len(it.Text) > 100:
			got = append(got, it.Role+":long")
		default:
			got = append(got, it.Role+":"+it.Text)
		}
	}
	want := []string{"assistant:先跑测试", "tool:跑测试|go test ./... ended failed", "tool:检查代码|go vet ./... ended", "assistant:long"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("items:\n got %q\nwant %q", got, want)
	}
	if last := t1.Items[3].Text; last != long {
		t.Fatalf("clipped answer not restored: %d runes, tail %q", len([]rune(last)), last[len(last)-6:])
	}
	if len(t2.Items) != 1 || t2.Items[0].Text != "好" {
		t.Fatalf("turn 2: %+v", t2.Items)
	}
	if w := e.do(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(e.workspace(sessionRoot(t, e, "other"))), nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("another workspace's session: %d %s", w.Code, w.Body)
	}
}

func TestSessionExportRejectsReplacedTranscript(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, action, id, m, _ := savedLaunchFixture(t, engine)
			mux := http.NewServeMux()
			s.registerSessionAndSkillRoutes(mux)
			orig, err := os.ReadFile(m.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			foreignDir := t.TempDir()
			replaced := strings.ReplaceAll(strings.ReplaceAll(string(orig), m.CWD, foreignDir), "saved launch", "foreign replacement")
			export := func() *httptest.ResponseRecorder {
				t.Helper()
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(action.WS)+"&engine="+engine, nil)
				mux.ServeHTTP(w, req)
				return w
			}
			t.Cleanup(func() { beforeSessionExport = func(sessions.Session) {} })
			checkConflict := func(name string, mutate func(sessions.Session)) {
				t.Helper()
				write(t, m.Transcript, string(orig))
				called := false
				beforeSessionExport = func(sess sessions.Session) {
					called = true
					mutate(sess)
				}
				w := export()
				beforeSessionExport = func(sessions.Session) {}
				if !called {
					t.Fatalf("%s: export did not reach read step", name)
				}
				var errBody struct {
					Code  string `json:"code"`
					Error string `json:"error"`
				}
				if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &errBody) != nil || errBody.Code != "session_source_changed" || strings.Contains(w.Body.String(), "foreign replacement") {
					t.Fatalf("%s: status=%d body=%s", name, w.Code, w.Body.String())
				}
			}

			checkConflict("atomic replacement", func(sess sessions.Session) {
				tmp := sess.Transcript + ".new"
				write(t, tmp, replaced)
				if err := os.Rename(tmp, sess.Transcript); err != nil {
					t.Fatal(err)
				}
			})
			checkConflict("in-place rewrite", func(sess sessions.Session) {
				if err := os.WriteFile(sess.Transcript, []byte(strings.Repeat(replaced, 3)), 0600); err != nil {
					t.Fatal(err)
				}
			})

			// Live appends on the same indexed file remain exportable.
			write(t, m.Transcript, string(orig))
			appendedLine := `{"type":"user","sessionId":"` + id + `","cwd":"` + m.CWD + `","uuid":"u2","timestamp":"2026-11-15T10:00:05Z","message":{"role":"user","content":"appended turn"}}` + "\n"
			if engine == "codex" {
				appendedLine = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"appended turn"}]}}` + "\n"
			}
			beforeSessionExport = func(sess sessions.Session) {
				f, err := os.OpenFile(sess.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, werr := f.WriteString(appendedLine)
				cerr := f.Close()
				if werr != nil || cerr != nil {
					t.Fatalf("append transcript: %v %v", werr, cerr)
				}
			}
			w := export()
			beforeSessionExport = func(sessions.Session) {}
			var got exportView
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Turns) != 2 || got.Turns[0].Prompt != "saved launch" || got.Turns[1].Prompt != "appended turn" {
				t.Fatalf("live append export: status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// boundTurns keeps the newest turns that fit; the newest always stays.
func TestExportBoundKeepsTheNewestTurns(t *testing.T) {
	t.Parallel()
	turn := func(n int) exportTurn { return exportTurn{Prompt: strings.Repeat("x", n), Items: []exportItem{}} }
	for _, c := range []struct {
		sizes   []int
		max     int
		kept    int
		earlier int
	}{
		{[]int{3, 3, 3}, 9, 3, 0},
		{[]int{3, 3, 3}, 8, 2, 1},
		{[]int{3, 3, 30}, 8, 1, 2},
		{nil, 8, 0, 0},
	} {
		var in []exportTurn
		for _, n := range c.sizes {
			in = append(in, turn(n))
		}
		kept, earlier := boundTurns(in, c.max)
		if len(kept) != c.kept || earlier != c.earlier || len(kept) > 0 && len(kept[len(kept)-1].Prompt) != c.sizes[len(c.sizes)-1] {
			t.Fatalf("%v max %d: kept %d earlier %d", c.sizes, c.max, len(kept), earlier)
		}
	}
}

// The export file: masked again, never replacing a file, nothing left when
// the write fails (and a retry works), downloadable through the workspace
// scope, deleted only inside the exports directory.
func TestExportFileWriteRetryAndDelete(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "files"))
	dir, err := paths.SessionExports(ws)
	if err != nil {
		t.Fatal(err)
	}
	post := func(name, text string) (int, string) {
		w := e.do(http.MethodPost, "/api/exports", map[string]string{"ws": ws, "name": name, "text": text}, bearer)
		var out struct{ Path string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Path
	}
	listing := func() []string {
		list, _ := os.ReadDir(dir)
		var names []string
		for _, f := range list {
			names = append(names, f.Name())
		}
		return names
	}

	orig := exportSync
	exportSync = func(*os.File) error { return errors.New("disk full") }
	if code, _ := post("修复/限流", "x"); code != http.StatusInternalServerError {
		t.Fatalf("failed write: %d", code)
	}
	if left := listing(); len(left) != 0 {
		t.Fatalf("a failed write left %q", left)
	}
	exportSync = orig
	code, first := post("修复/限流", "Authorization: Bearer abcdefgh123")
	if code != http.StatusOK || first != filepath.Join(dir, "限流.md") {
		t.Fatalf("retry: %d %q", code, first)
	}
	if b, _ := os.ReadFile(first); string(b) != "Authorization: Bearer ***" {
		t.Fatalf("not masked on write: %q", b)
	}
	if _, second := post("限流.md", "二"); second != filepath.Join(dir, "限流 2.md") {
		t.Fatalf("same name: %q", second)
	}
	if b, _ := os.ReadFile(first); string(b) != "Authorization: Bearer ***" {
		t.Fatalf("first file replaced: %q", b)
	}
	if w := e.do(http.MethodGet, "/api/download?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(first), nil, bearer); w.Code != http.StatusOK || w.Body.String() != "Authorization: Bearer ***" {
		t.Fatalf("download: %d %q", w.Code, w.Body)
	}
	outside := filepath.Join(e.home, "keep.md")
	write(t, outside, "keep")
	for _, p := range []string{outside, filepath.Join(dir, "..", "keep.md")} {
		if w := e.do(http.MethodDelete, "/api/exports?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(p), nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("delete %s: %d", p, w.Code)
		}
	}
	if w := e.do(http.MethodDelete, "/api/exports?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(first), nil, bearer); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if left := listing(); len(left) != 1 || left[0] != "限流 2.md" {
		t.Fatalf("after delete: %q", left)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
}

func TestCodexSessionExportPreservesCommandAndCustomToolResults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-export.jsonl")
	lines := []string{
		`{"timestamp":"2026-11-05T18:53:16.000Z","ordinal":0,"type":"session_meta","payload":{"session_id":"codex-exp-1","id":"codex-exp-1","cwd":"/work/repo"}}`,
		// Turn 1: shell command fail + shell command pass + code-mode custom_tool_call with failed command + commandless custom_tool_call pass & fail + aborted unfinished call reusing call_id "shared_call".
		`{"timestamp":"2026-11-05T18:53:16.010Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-11-05T18:53:16.020Z","ordinal":2,"type":"response_item","payload":{"type":"message","id":"u1","role":"user","content":[{"type":"input_text","text":"run checks"}]}}`,
		// 1) Failing exec_command
		`{"timestamp":"2026-11-05T18:53:16.030Z","ordinal":3,"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"call_fail","arguments":"{\"cmd\":\"go test ./x\"}"}}`,
		`{"timestamp":"2026-11-05T18:53:16.040Z","ordinal":4,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"CommandExecution","id":"call_fail","command":["/bin/bash","-lc","go test ./x"],"status":"failed","exit_code":1,"aggregated_output":"FAIL\n"}}}`,
		`{"timestamp":"2026-11-05T18:53:16.045Z","ordinal":5,"type":"response_item","payload":{"type":"function_call_output","call_id":"call_fail","output":"Process exited with code 1\n"}}`,
		// 2) Passing exec_command
		`{"timestamp":"2026-11-05T18:53:16.050Z","ordinal":6,"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"call_ok","arguments":"{\"cmd\":\"go vet ./x\"}"}}`,
		`{"timestamp":"2026-11-05T18:53:16.060Z","ordinal":7,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"CommandExecution","id":"call_ok","command":["/bin/bash","-lc","go vet ./x"],"status":"completed","exit_code":0,"aggregated_output":""}}}`,
		`{"timestamp":"2026-11-05T18:53:16.065Z","ordinal":8,"type":"response_item","payload":{"type":"function_call_output","call_id":"call_ok","output":"Process exited with code 0\n"}}`,
		// 3) Code-mode custom_tool_call exec whose command fails while custom_tool_call_output says "Script completed"
		`{"timestamp":"2026-11-05T18:53:16.070Z","ordinal":9,"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"call_cm_fail","input":"await tools.exec_command({cmd: \"make lint\"});"}}`,
		`{"timestamp":"2026-11-05T18:53:16.080Z","ordinal":10,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"CommandExecution","id":"exec-sub-1","command":["/bin/bash","-lc","make lint"],"status":"failed","exit_code":2,"aggregated_output":"lint failed\n"}}}`,
		`{"timestamp":"2026-11-05T18:53:16.085Z","ordinal":11,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_cm_fail","output":[{"type":"input_text","text":"Script completed\nWall time 0.1 seconds\n"}]}}`,
		// 4) Commandless custom_tool_call exec succeeding via custom_tool_call_output
		`{"timestamp":"2026-11-05T18:53:16.090Z","ordinal":12,"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"call_js_ok","input":"text('ok');"}}`,
		`{"timestamp":"2026-11-05T18:53:16.095Z","ordinal":13,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_js_ok","output":[{"type":"input_text","text":"Script completed\nOutput:\nok"}]}}`,
		// 5) Commandless custom_tool_call exec failing via custom_tool_call_output
		`{"timestamp":"2026-11-05T18:53:16.100Z","ordinal":14,"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"call_js_fail","input":"throw new Error('boom');"}}`,
		`{"timestamp":"2026-11-05T18:53:16.105Z","ordinal":15,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_js_fail","output":"Script failed: Error: boom"}}`,
		// 6) Unfinished call in turn-1 aborted before completion, reusing call_id "shared_call"
		`{"timestamp":"2026-11-05T18:53:16.110Z","ordinal":16,"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"shared_call","arguments":"{\"cmd\":\"sleep 99\"}"}}`,
		`{"timestamp":"2026-11-05T18:53:16.120Z","ordinal":17,"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-1"}}`,
		// Turn 2: turn_context sets turn-2, reuses call_id "shared_call" without payload.turn_id, and finishes cleanly.
		`{"timestamp":"2026-11-05T18:53:17.000Z","ordinal":18,"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5"}}`,
		`{"timestamp":"2026-11-05T18:53:17.010Z","ordinal":19,"type":"response_item","payload":{"type":"message","id":"u2","role":"user","content":[{"type":"input_text","text":"retry"}]}}`,
		`{"timestamp":"2026-11-05T18:53:17.020Z","ordinal":20,"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"shared_call","arguments":"{\"cmd\":\"go test ./y\"}"}}`,
		`{"timestamp":"2026-11-05T18:53:17.030Z","ordinal":21,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-2","item":{"type":"CommandExecution","id":"shared_call","command":["/bin/bash","-lc","go test ./y"],"status":"completed","exit_code":0,"aggregated_output":"ok\n"}}}`,
		`{"timestamp":"2026-11-05T18:53:17.035Z","ordinal":22,"type":"response_item","payload":{"type":"function_call_output","call_id":"shared_call","output":"Process exited with code 0\n"}}`,
		`{"timestamp":"2026-11-05T18:53:17.040Z","ordinal":23,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-2","item":{"type":"AgentMessage","id":"msg_done","content":[{"type":"Text","text":"all done"}]}}}`,
		`{"timestamp":"2026-11-05T18:53:17.045Z","ordinal":24,"type":"response_item","payload":{"type":"message","id":"msg_done","role":"assistant","content":[{"type":"output_text","text":"all done"}]}}`,
		`{"timestamp":"2026-11-05T18:53:17.050Z","ordinal":25,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2"}}`,
	}
	write(t, path, strings.Join(lines, "\n")+"\n")

	w := httptest.NewRecorder()
	new(Server).writeExport(w, httptest.NewRequest(http.MethodGet, "/", nil), exportView{Engine: "codex", ID: "codex-exp-1"}, sessions.Session{Engine: "codex", Transcript: path})
	var v exportView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusOK {
		t.Fatalf("codex export failed: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if len(v.Turns) != 2 {
		t.Fatalf("turns = %d, want 2: %+v", len(v.Turns), v.Turns)
	}

	type toolWant struct {
		ended  bool
		failed bool
	}
	checkTools := func(name string, items []exportItem, want []toolWant) {
		t.Helper()
		var got []exportItem
		for _, it := range items {
			if it.Tool {
				got = append(got, it)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: got %d tool items %+v, want %d", name, len(got), got, len(want))
		}
		for i, w := range want {
			if got[i].Ended != w.ended || got[i].Failed != w.failed {
				t.Errorf("%s tool[%d] (%q cmd=%q): ended=%v failed=%v, want ended=%v failed=%v", name, i, got[i].Text, got[i].Command, got[i].Ended, got[i].Failed, w.ended, w.failed)
			}
		}
	}

	checkTools("turn1", v.Turns[0].Items, []toolWant{
		{ended: true, failed: true},   // call_fail: exec_command exit 1
		{ended: true, failed: false},  // call_ok: exec_command exit 0
		{ended: true, failed: true},   // call_cm_fail: code-mode exec with failed command
		{ended: true, failed: false},  // call_js_ok: commandless Script completed
		{ended: true, failed: true},   // call_js_fail: commandless Script failed
		{ended: false, failed: false}, // shared_call in turn-1 aborted before completion
	})
	checkTools("turn2", v.Turns[1].Items, []toolWant{
		{ended: true, failed: false}, // shared_call in turn-2 completed via turn_context attribution
	})
}

func TestSessionExportRedactsTitlesAndUntitledFirstPrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	const (
		ghpToken    = "ghp_1234567890abcdefghij1234567890"
		skProjToken = "sk-proj-1234567890abcdef1234567890"
		cnPassword  = "hunter2pass"
	)

	e := newEnv(t)
	root := sessionRoot(t, e, "title-redact")
	ws := e.workspace(root)
	writeClaude := func(id, extraLines, firstPrompt string) {
		t.Helper()
		rec := func(body string) string {
			return `{"sessionId":"` + id + `","cwd":` + strconvQuote(root) + `,` + body + "}\n"
		}
		content := extraLines +
			rec(`"type":"user","timestamp":"2026-11-06T09:00:00.000Z","uuid":"u1","message":{"role":"user","content":`+strconvQuote(firstPrompt)+`}`) +
			rec(`"type":"assistant","timestamp":"2026-11-06T09:00:01.000Z","uuid":"a1","message":{"content":[{"type":"text","text":"好的，已完成"}]}`)
		write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), id+".jsonl"), content)
	}

	// (a) CustomTitle with secret + clean turns: title must be masked and Masked=true.
	t.Run("custom title secret", func(t *testing.T) {
		id := "5f0c6a7e-7777-4000-8000-000000000101"
		extra := `{"type":"custom-title","sessionId":"` + id + `","customTitle":"部署 token=` + ghpToken + ` 密码：` + cnPassword + `"}` + "\n"
		writeClaude(id, extra, "检查服务健康状态")
		w := e.do(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(ws), nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("export status=%d body=%s", w.Code, w.Body)
		}
		body := w.Body.String()
		for _, leak := range []string{ghpToken, "ghp_123456789", cnPassword} {
			if strings.Contains(body, leak) {
				t.Fatalf("export response leaked %q: %s", leak, body)
			}
		}
		var v exportView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if !v.Masked || !strings.Contains(v.Title, "***") {
			t.Fatalf("expected masked title and Masked=true, got title=%q masked=%v", v.Title, v.Masked)
		}
	})

	// (b) NativeTitle (ai-title) with secret + clean turns.
	t.Run("native title secret", func(t *testing.T) {
		id := "5f0c6a7e-7777-4000-8000-000000000102"
		extra := `{"type":"ai-title","sessionId":"` + id + `","aiTitle":"排查 ` + skProjToken + ` 故障"}` + "\n"
		writeClaude(id, extra, "查看日志")
		w := e.do(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(ws), nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("export status=%d body=%s", w.Code, w.Body)
		}
		body := w.Body.String()
		for _, leak := range []string{skProjToken, "sk-proj-12345"} {
			if strings.Contains(body, leak) {
				t.Fatalf("export response leaked %q: %s", leak, body)
			}
		}
		var v exportView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if !v.Masked || !strings.Contains(v.Title, "***") {
			t.Fatalf("expected masked native title and Masked=true, got title=%q masked=%v", v.Title, v.Masked)
		}
	})

	// (c) run.Title with secret + clean turns.
	t.Run("run title secret", func(t *testing.T) {
		id := "5f0c6a7e-7777-4000-8000-000000000103"
		writeClaude(id, "", "查看配置")
		m := model.Manifest{
			ID:            store.NewID(),
			WorkspaceID:   ws,
			CWD:           root,
			Title:         "发布 token=" + ghpToken,
			LaunchID:      store.UUID(),
			RootSessionID: id,
			NativeHome:    filepath.Join(e.home, ".claude"),
			Created:       time.Now().UTC(),
			Profile:       model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		w := e.do(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(ws), nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("export status=%d body=%s", w.Code, w.Body)
		}
		body := w.Body.String()
		for _, leak := range []string{ghpToken, "ghp_123456789"} {
			if strings.Contains(body, leak) {
				t.Fatalf("export response leaked %q: %s", leak, body)
			}
		}
		var v exportView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v.Run != m.ID || !v.Masked || !strings.Contains(v.Title, "***") {
			t.Fatalf("expected run=%s masked title and Masked=true, got run=%q title=%q masked=%v", m.ID, v.Run, v.Title, v.Masked)
		}
	})

	// (d) Untitled session whose first prompt starts with a token: must redact before 14-grapheme clipping.
	for _, tc := range []struct {
		name   string
		id     string
		prompt string
		leaks  []string
	}{
		{
			name:   "untitled ghp prefix",
			id:     "5f0c6a7e-7777-4000-8000-000000000104",
			prompt: ghpToken + " fix auth",
			leaks:  []string{ghpToken, "ghp_123456789", "ghp_"},
		},
		{
			name:   "untitled sk-proj prefix",
			id:     "5f0c6a7e-7777-4000-8000-000000000105",
			prompt: skProjToken + " debug",
			leaks:  []string{skProjToken, "sk-proj-12345", "sk-proj-"},
		},
		{
			name:   "untitled token only",
			id:     "5f0c6a7e-7777-4000-8000-000000000106",
			prompt: ghpToken,
			leaks:  []string{ghpToken, "ghp_123456789", "ghp_"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeClaude(tc.id, "", tc.prompt)
			w := e.do(http.MethodGet, "/api/sessions/"+tc.id+"/export?ws="+url.QueryEscape(ws), nil, bearer)
			if w.Code != http.StatusOK {
				t.Fatalf("export status=%d body=%s", w.Code, w.Body)
			}
			body := w.Body.String()
			for _, leak := range tc.leaks {
				if strings.Contains(body, leak) {
					t.Fatalf("export response leaked %q: %s", leak, body)
				}
			}
			var v exportView
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
			if !v.Masked || v.Title == "" {
				t.Fatalf("expected non-empty masked title and Masked=true, got title=%q masked=%v", v.Title, v.Masked)
			}
		})
	}
}

func TestAgentExportRedactsTitlesAndUntitledFirstPrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	const (
		ghpToken    = "ghp_1234567890abcdefghij1234567890"
		skProjToken = "sk-proj-1234567890abcdef1234567890"
		cnPassword  = "hunter2pass"
	)

	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)

	makeRun := func(t *testing.T, runTitle, extraLines, firstPrompt string) string {
		t.Helper()
		sid := store.UUID()
		m := model.Manifest{
			ID:            store.NewID(),
			WorkspaceID:   ws,
			CWD:           root,
			Title:         runTitle,
			LaunchID:      store.UUID(),
			RootSessionID: sid,
			NativeHome:    filepath.Join(e.home, "native-"+sid[:8]),
			Created:       time.Now().UTC(),
			Profile:       model.Profile{Name: "Fake", Engine: "claude", Command: "fake-cc"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		transcript := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, sid)
		body := extraLines +
			`{"type":"user","sessionId":"` + sid + `","cwd":` + strconvQuote(root) + `,"uuid":"u1","message":{"role":"user","content":` + strconvQuote(firstPrompt) + `}}` + "\n" +
			`{"type":"assistant","sessionId":"` + sid + `","cwd":` + strconvQuote(root) + `,"uuid":"a1","message":{"content":[{"type":"text","text":"已完成"}]}}` + "\n"
		write(t, transcript, body)
		now, code := time.Now().UTC(), 0
		if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Started: now.Add(-time.Minute), Exited: &now, ExitCode: &code, EndReason: model.EndExit}); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
		info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh"}, EndedAgent: raw, Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.s.PTY.Kill(info.ID) })
		return m.ID
	}

	for _, tc := range []struct {
		name        string
		runTitle    string
		extraLines  string
		firstPrompt string
		leaks       []string
	}{
		{
			name:        "manifest title secret with clean turns",
			runTitle:    "部署 token=" + ghpToken,
			firstPrompt: "检查健康状态",
			leaks:       []string{ghpToken, "ghp_123456789", "ghp_"},
		},
		{
			name:        "native snap title secret with clean turns",
			extraLines:  `{"type":"custom-title","customTitle":"密码：` + cnPassword + `"}` + "\n",
			firstPrompt: "检查健康状态",
			leaks:       []string{cnPassword},
		},
		{
			name:        "untitled first prompt ghp token",
			firstPrompt: ghpToken + " fix auth",
			leaks:       []string{ghpToken, "ghp_123456789", "ghp_"},
		},
		{
			name:        "untitled first prompt sk-proj token",
			firstPrompt: skProjToken + " debug",
			leaks:       []string{skProjToken, "sk-proj-12345", "sk-proj-"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := makeRun(t, tc.runTitle, tc.extraLines, tc.firstPrompt)
			w := e.do(http.MethodGet, "/api/agents/"+runID+"/export", nil, bearer)
			if w.Code != http.StatusOK {
				t.Fatalf("agent export status=%d body=%s", w.Code, w.Body)
			}
			body := w.Body.String()
			for _, leak := range tc.leaks {
				if strings.Contains(body, leak) {
					t.Fatalf("agent export leaked %q: %s", leak, body)
				}
			}
			var v exportView
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
			if !v.Masked || v.Title == "" {
				t.Fatalf("expected non-empty masked title and Masked=true, got title=%q masked=%v", v.Title, v.Masked)
			}
		})
	}
}

func TestExportFileRedactsFilename(t *testing.T) {
	if isolate(t) {
		return
	}
	const (
		ghpToken    = "ghp_1234567890abcdefghij1234567890"
		cnPassword  = "hunter2pass"
		webhookUUID = "12345678-1234-1234-1234-1234567890ab"
	)
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "filename-redact"))
	for _, tc := range []struct {
		name  string
		raw   string
		leaks []string
	}{
		{
			name:  "github token in filename",
			raw:   "部署 token=" + ghpToken + ".md",
			leaks: []string{ghpToken, "ghp_123456789", "ghp_"},
		},
		{
			name:  "chinese password in filename",
			raw:   "密码：" + cnPassword + ".md",
			leaks: []string{cnPassword},
		},
		{
			name:  "feishu webhook url path in filename",
			raw:   "https://open.feishu.cn/open-apis/bot/v2/hook/" + webhookUUID + ".md",
			leaks: []string{webhookUUID, "12345678-1234"},
		},
		{
			name:  "token past FileNameMax boundary",
			raw:   strings.Repeat("a", 190) + " " + ghpToken + ".md",
			leaks: []string{ghpToken, "ghp_"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.do(http.MethodPost, "/api/exports", map[string]string{
				"ws":   ws,
				"name": tc.raw,
				"text": "clean export body",
			}, bearer)
			if w.Code != http.StatusOK {
				t.Fatalf("POST /api/exports status=%d body=%s", w.Code, w.Body)
			}
			var out struct{ Path string }
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Path == "" {
				t.Fatalf("decode response: %s (%v)", w.Body, err)
			}
			base := filepath.Base(out.Path)
			if !strings.HasSuffix(base, ".md") {
				t.Fatalf("expected .md filename, got %q", base)
			}
			for _, leak := range tc.leaks {
				if strings.Contains(out.Path, leak) {
					t.Fatalf("created export path %q leaked %q", out.Path, leak)
				}
			}
			dw := e.do(http.MethodGet, "/api/download?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(out.Path), nil, bearer)
			if dw.Code != http.StatusOK {
				t.Fatalf("download status=%d body=%s", dw.Code, dw.Body)
			}
			cd := dw.Header().Get("Content-Disposition")
			for _, leak := range tc.leaks {
				if strings.Contains(cd, leak) {
					t.Fatalf("Content-Disposition %q leaked %q", cd, leak)
				}
			}
		})
	}
}
