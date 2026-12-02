package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// claudeBash is one Bash call and its result in Claude stream-json.
func claudeBash(id, command string, isError, background bool) string {
	input := map[string]any{"command": command}
	if background {
		input["run_in_background"] = true
	}
	use, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": input}}}})
	result, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": isError, "content": "x"}}}})
	return string(use) + "\n" + string(result) + "\n"
}

func streamFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// crosscheckOf checks cmds against the stream as a task working in
// testWorkdir would.
const testWorkdir = "/repo"

func crosscheckOf(t *testing.T, path, engine string, cmds ...string) []string {
	t.Helper()
	return crosscheckIn(t, path, engine, testWorkdir, cmds...)
}

func crosscheckIn(t *testing.T, path, engine, workdir string, cmds ...string) []string {
	t.Helper()
	stream, err := readStream(path, engine, "")
	if err != nil {
		t.Fatal(err)
	}
	r := &TaskReport{}
	for _, c := range cmds {
		r.Verified = append(r.Verified, VerifiedStep{Cmd: c, OK: true})
	}
	var found []string
	for _, x := range crosscheckVerified(r, stream.Tools, workdir) {
		found = append(found, x.Found)
	}
	return found
}

// The real CLIs' streams (stream_probe.py: Claude Code 2.1.289 and
// codex-cli 0.163.0-alpha.5 running `true`, `sh -c "exit 3"` and
// `cd /tmp && echo hi`) give the same answers for both engines; the cd is
// into the task's own directory here. Mutations: drop the -lc unwrap in
// codexScript, or the cd strip in normalizeVerifiedCmd → red.
func TestCrosscheckRealStreams(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		path := filepath.Join("testdata", "crosscheck-"+engine+".jsonl")
		got := crosscheckIn(t, path, engine, "/tmp", "true", `sh -c "exit 3"`, "echo hi", "  cd /tmp && echo hi ", "go test ./...")
		want := []string{CrossOK, CrossFailed, CrossOK, CrossOK, CrossMissing}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: %v, want %v", engine, got, want)
		}
	}
	stream, _ := readStream(filepath.Join("testdata", "crosscheck-codex.jsonl"), "codex", "")
	if x := crosscheckVerified(&TaskReport{Verified: []VerifiedStep{{Cmd: `sh -c "exit 3"`}}}, stream.Tools, "/tmp")[0]; x.ExitCode == nil || *x.ExitCode != 3 {
		t.Errorf("codex exit code: %+v", x)
	}
}

// A rejected session cannot supply a command or complete an earlier command.
// Keep the trusted prefix, and never reopen the boundary on a session switchback.
func TestCrosscheckSessionBoundary(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			session := func(id string) string {
				if engine == "claude" {
					return jsonLines(t, object{"type": "system", "session_id": id})
				}
				return jsonLines(t, object{"type": "thread.started", "thread_id": id})
			}
			command := func(name string, failed bool) string {
				if engine == "claude" {
					return claudeBash(name, "printf "+name, failed, false)
				}
				code := 0
				if failed {
					code = 1
				}
				return jsonLines(t, object{"type": "item.completed", "item": object{"type": "command_execution", "id": name, "command": "printf " + name, "status": "completed", "exit_code": code}})
			}
			raw := session("trusted") + command("kept", false) + command("failed", true)
			split := strings.Split(claudeBash("split", "printf split", false, false), "\n")
			if engine == "claude" {
				raw += split[0] + "\n" // trusted start, no trusted result
			}
			raw += session("foreign")
			if engine == "claude" {
				raw += split[1] + "\n" // cannot complete the trusted command
			}
			raw += command("foreign", false) + command("failed", false)
			raw += session("trusted") + command("returned", false)
			if engine == "claude" {
				raw += jsonLines(t, object{"type": "result", "session_id": "trusted", "is_error": true, "result": "native failure retained"})
			} else {
				raw += jsonLines(t, object{"type": "turn.failed", "error": object{"message": "native failure retained"}})
			}
			path := streamFile(t, raw)
			stream, err := readStream(path, engine, "trusted")
			if err != nil || !stream.source.invalid || !stream.IsError || !strings.Contains(strings.Join(stream.Errors, " "), "native failure retained") {
				t.Fatalf("source/failure boundary: %+v %v", stream, err)
			}
			r := &TaskReport{Verified: []VerifiedStep{{Cmd: "printf kept"}, {Cmd: "printf failed"}, {Cmd: "printf foreign"}, {Cmd: "printf returned"}}}
			want := []string{CrossOK, CrossFailed, CrossMissing, CrossMissing}
			if engine == "claude" {
				r.Verified = append(r.Verified, VerifiedStep{Cmd: "printf split"})
				want = append(want, CrossUnknown)
			}
			for i, got := range crosscheckVerified(r, stream.Tools, testWorkdir) {
				if got.Found != want[i] {
					t.Errorf("%s: %s, want %s", got.Cmd, got.Found, want[i])
				}
			}
			// The persisted task's session is authoritative from the first record.
			foreign, err := readStream(path, engine, "another-task-session")
			if err != nil || !foreign.source.invalid || foreign.Tools.Tools != 0 {
				t.Fatalf("initial foreign session supplied command evidence: %+v %v", foreign, err)
			}
		})
	}
}

// Child records cannot establish root identity or supply root command evidence.
// A matching root result still completes the root command after child traffic.
func TestCrosscheckChildSource(t *testing.T) {
	command := func(session, parent, text string, failed bool) []object {
		var events []object
		for _, line := range strings.Split(strings.TrimSpace(claudeBash("shared", text, failed, false)), "\n") {
			var event object
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			event["session_id"], event["parent_tool_use_id"] = session, parent
			events = append(events, event)
		}
		return events
	}
	root := command("trusted", "", "printf root", false)
	failed := command("trusted", "", "printf root", true)
	child := command("child-session", "child-agent", "printf child", false)
	sameSessionChild := command("trusted", "child-agent", "printf child", false)
	for _, tc := range []struct {
		name   string
		events []object
		want   string
		tools  int
	}{
		{"root-result-completes-root", root, CrossOK, 2},
		{"child-same-session-result-cannot-complete-root", []object{root[0], sameSessionChild[1]}, CrossUnknown, 1},
		{"root-result-after-child", []object{root[0], child[1], root[1]}, CrossOK, 2},
		{"root-failure-survives-child", []object{root[0], failed[1], child[1]}, CrossFailed, 2},
		{"child-call-cannot-shadow-root", []object{root[0], child[0], failed[1], child[1]}, CrossFailed, 2},
		{"child-first-cannot-set-root-session", []object{child[0], child[1], root[0], root[1]}, CrossOK, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw strings.Builder
			for _, event := range tc.events {
				raw.WriteString(jsonLines(t, event))
			}
			stream, err := readStream(streamFile(t, raw.String()), "claude", "")
			if err != nil || stream.source.invalid || stream.Session != "trusted" {
				t.Fatalf("child poisoned root identity: %+v %v", stream, err)
			}
			if stream.Tools.Tools != tc.tools || len(stream.Tools.Commands) != 1 {
				t.Fatalf("child supplied root tool evidence: %+v", stream.Tools)
			}
			report := &TaskReport{Verified: []VerifiedStep{{Cmd: "printf root"}, {Cmd: "printf child"}}}
			got := crosscheckVerified(report, stream.Tools, testWorkdir)
			if got[0].Found != tc.want || got[1].Found != CrossMissing {
				t.Fatalf("crosscheck: %+v, want root=%s child=missing", got, tc.want)
			}
		})
	}
}

// One focused case per matching rule. Mutations: take the first run instead
// of the last, drop the wrapper suffix match, treat a piped or chained run
// as its own result, or call an empty stream's claims missing → red.
func TestCrosscheckMatchingRules(t *testing.T) {
	for _, c := range []struct {
		name, stream, cmd, want string
	}{
		{"last run decides", claudeBash("a", "go test ./x", true, false) + claudeBash("b", "go test ./x", false, false), "go test ./x", CrossOK},
		{"a later failure counts", claudeBash("a", "go test ./x", false, false) + claudeBash("b", "go test ./x", true, false), "go test ./x", CrossFailed},
		{"wrapper keeps the status", claudeBash("a", "nice -n 10 /tmp/sandbox.sh /tmp/d -- go test ./x", true, false), "go test ./x", CrossFailed},
		{"the report may carry the cd", claudeBash("a", "go test ./x", false, false), "cd /repo && go test ./x", CrossOK},
		{"2>&1 is the same command", claudeBash("a", "go vet ./... 2>&1", false, false), "go vet ./...", CrossOK},
		{"piped is unknown", claudeBash("a", "go test ./x 2>&1 | tail -5", false, false), "go test ./x", CrossUnknown},
		{"mixed operators are unknown", claudeBash("a", "go build ./... && go test ./x || true", false, false), "go test ./x", CrossUnknown},
		{"quoted | is not a pipe", claudeBash("a", `grep 'a|go test ./x' f`, false, false), "go test ./x", CrossMissing},
		{"background is unknown", claudeBash("a", "go test ./x", false, true), "go test ./x", CrossUnknown},
		{"another command is missing", claudeBash("a", "go build ./...", false, false), "go test ./...", CrossMissing},
		{"a prefix of a longer command is missing", claudeBash("a", "go test ./x -run TestA", false, false), "go test ./x", CrossMissing},
		{"no tool records is unknown", `{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}` + "\n", "go test ./x", CrossUnknown},
		// BG33-02: structure and exit status decide, never a bare suffix.
		{"echo only prints it", claudeBash("a", "echo go test ./x", false, false), "go test ./x", CrossMissing},
		{"|| that succeeded may have skipped it", claudeBash("a", "go build ./... || go test ./x", false, false), "go test ./x", CrossUnknown},
		{"|| that failed ran it and it failed", claudeBash("a", "go build ./... || go test ./x", true, false), "go test ./x", CrossFailed},
		{"&& that succeeded ran it", claudeBash("a", "go build ./... && go test ./x", false, false), "go test ./x", CrossOK},
		{"&& that failed may have skipped it", claudeBash("a", "go build ./... && go test ./x", true, false), "go test ./x", CrossUnknown},
		{"&& after it, line succeeded", claudeBash("a", "go test ./x && echo done", false, false), "go test ./x", CrossOK},
		{"&& after it, line failed: either may have", claudeBash("a", "go test ./x && make deploy", true, false), "go test ./x", CrossUnknown},
		{"; ending in it, succeeded", claudeBash("a", "go vet ./...; go test ./x", false, false), "go test ./x", CrossOK},
		{"; after it hides its status", claudeBash("a", "go test ./x; true", false, false), "go test ./x", CrossUnknown},
		{"redirected output keeps the status", claudeBash("a", "go test ./x > out.log 2>&1", true, false), "go test ./x", CrossFailed},
		{"env and timeout keep the status", claudeBash("a", "GOFLAGS=-count=1 timeout 600 go test ./x", true, false), "go test ./x", CrossFailed},
		{"sh -c runs its script", claudeBash("a", `bash -c 'cd /repo && go test ./x'`, true, false), "go test ./x", CrossFailed},
		{"a subshell hides the status", claudeBash("a", "(go test ./x)", false, false), "go test ./x", CrossUnknown},
		// BG55-01: a line that redefines the command, or runs it in another
		// directory, proves nothing about the report (the task is in /repo).
		{"alias first", claudeBash("a", "alias go=true; go test ./x", false, false), "go test ./x", CrossUnknown},
		{"function first", claudeBash("a", "go() { :; }; go test ./x", false, false), "go test ./x", CrossUnknown},
		{"function keyword", claudeBash("a", "function go { :; }; go test ./x", false, false), "go test ./x", CrossUnknown},
		{"eval", claudeBash("a", `eval "go() { :; }"; go test ./x`, false, false), "go test ./x", CrossUnknown},
		{"cd elsewhere", claudeBash("a", "cd /tmp/empty && go test ./x", false, false), "go test ./x", CrossUnknown},
		{"cd elsewhere mid-line", claudeBash("a", "go build ./... && cd /tmp && go test ./x", false, false), "go test ./x", CrossUnknown},
		{"relative cd elsewhere", claudeBash("a", "cd sub && go test ./x", false, false), "go test ./x", CrossUnknown},
		{"cd into the task directory is transparent", claudeBash("a", "cd /repo/ && go test ./x", true, false), "go test ./x", CrossFailed},
		{"quoted parens are no group", claudeBash("a", "go test -run 'Test(A|B)' ./x", false, false), "go test -run 'Test(A|B)' ./x", CrossOK},
		{"quoted parens in a chain are no group", claudeBash("a", "go vet ./... && go test -run 'Test(A|B)' ./x", false, false), "go test -run 'Test(A|B)' ./x", CrossOK},
		{"an unknown prefix is another command", claudeBash("a", "make -C go test ./x", false, false), "go test ./x", CrossMissing},
		{"glob and multibyte text match literally", claudeBash("a", "go test ./x -run 'Test[AB]*' # 测试", false, false), "go test ./x -run 'Test[AB]*' # 测试", CrossOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := crosscheckOf(t, streamFile(t, c.stream), "claude", c.cmd); len(got) != 1 || got[0] != c.want {
				t.Fatalf("%v, want %s", got, c.want)
			}
		})
	}
}

// Codex: an argv-array command and a failed status without an exit code.
// Mutation: ignore status → red.
func TestCrosscheckCodexWithoutExitCode(t *testing.T) {
	stream := `{"type":"item.completed","item":{"type":"command_execution","command":["bash","-lc","make b"],"status":"failed"}}
`
	if got := crosscheckOf(t, streamFile(t, stream), "codex", "make b"); strings.Join(got, ",") != "failed" {
		t.Fatalf("%v", got)
	}
}

// Only ✓ claims the process contradicts count.
func TestCrosscheckMismatches(t *testing.T) {
	r := &TaskReport{Verified: []VerifiedStep{{Cmd: "a", OK: true}, {Cmd: "b", OK: true}, {Cmd: "c", OK: true}, {Cmd: "d", OK: false}, {Cmd: "e", OK: true}}}
	cross := []VerifiedCrosscheck{{Found: CrossOK}, {Found: CrossFailed}, {Found: CrossMissing}, {Found: CrossMissing}, {Found: CrossUnknown}}
	if n := CrosscheckMismatches(r, cross); n != 2 {
		t.Fatalf("mismatches %d", n)
	}
}

// The task directory and the cd target compare through symlinks (/home vs
// /srv/data on this host, /tmp vs /private/tmp on macOS). Mutation: compare
// cleaned paths only → red.
func TestCrosscheckCdThroughSymlink(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	stream := streamFile(t, claudeBash("a", "cd "+real+" && go test ./x", true, false))
	if got := crosscheckIn(t, stream, "claude", link, "go test ./x"); len(got) != 1 || got[0] != CrossFailed {
		t.Fatalf("%v", got)
	}
}

// The task's end crosschecks against the task's own directory (BG55-01): a
// leading `cd <workdir> &&` through a symlink is transparent there.
// Mutation: pass "" instead of t.Workdir in finishTask → red.
func TestFinishTaskCrosschecksInItsWorkdir(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "cdx", CLI: "dscc", Engine: "claude", ProtocolVersion: TaskProtocolVersion, Status: TaskRunning, Workdir: link,
		Report: &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "go test ./x", OK: true}}}}
	dir := writeTaskFixture(t, meta, "p")
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(claudeBash("a", "cd "+real+" && go test ./x", true, false)+`{"type":"result","is_error":false,"result":"done"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	finishTask(&meta, nil)
	if len(meta.Crosscheck) != 1 || meta.Crosscheck[0].Found != CrossFailed {
		t.Fatalf("crosscheck %+v", meta.Crosscheck)
	}
}

func TestCrosscheckDuplicateBackgroundID(t *testing.T) {
	t.Parallel()
	// First command with ID "dup" is background; a second non-background command
	// with the same ID must NOT overwrite the -1 background sentinel.
	var tools streamTools
	tools.apply(object{
		"type": "assistant",
		"message": object{"content": []any{
			object{"type": "tool_use", "id": "dup", "name": "Bash", "input": object{"command": "sleep 30", "run_in_background": true}},
		}},
	}, "claude")
	tools.apply(object{
		"type": "assistant",
		"message": object{"content": []any{
			object{"type": "tool_use", "id": "dup", "name": "Bash", "input": object{"command": "go test ./bg"}},
		}},
	}, "claude")
	tools.apply(object{
		"type": "user",
		"message": object{"content": []any{
			object{"type": "tool_result", "tool_use_id": "dup", "is_error": false},
		}},
	}, "claude")
	if tools.Commands[0].Done || tools.Commands[1].Done {
		t.Fatalf("background sentinel overwritten: %+v", tools.Commands)
	}
	report := &TaskReport{Verified: []VerifiedStep{{Cmd: "go test ./bg", OK: true}}}
	got := crosscheckVerified(report, tools, testWorkdir)
	if len(got) != 1 || got[0].Found != CrossUnknown {
		t.Fatalf("expected CrossUnknown for shadowed background ID, got %+v", got)
	}

	// Non-background duplicate ID updates the latest entry.
	tools.apply(object{
		"type": "assistant",
		"message": object{"content": []any{
			object{"type": "tool_use", "id": "fg", "name": "Bash", "input": object{"command": "go test ./first"}},
		}},
	}, "claude")
	tools.apply(object{
		"type": "assistant",
		"message": object{"content": []any{
			object{"type": "tool_use", "id": "fg", "name": "Bash", "input": object{"command": "go test ./second"}},
		}},
	}, "claude")
	tools.apply(object{
		"type": "user",
		"message": object{"content": []any{
			object{"type": "tool_result", "tool_use_id": "fg", "is_error": false},
		}},
	}, "claude")
	if tools.Commands[2].Done || !tools.Commands[3].Done || tools.Commands[3].Failed {
		t.Fatalf("expected latest fg command to be done: %+v", tools.Commands[2:4])
	}
}

func TestCrosscheckNestedShellWholeLine(t *testing.T) {
	t.Parallel()
	nested := `sh -c "bash -c 'cd /repo && go test ./x'"`
	for _, tc := range []struct {
		name, want, expect string
	}{
		{"outer whole line", nested, CrossFailed},
		{"middle whole line", `bash -c 'cd /repo && go test ./x'`, CrossFailed},
		{"inner whole line", `cd /repo && go test ./x`, CrossFailed},
		{"unwrapped command", `go test ./x`, CrossFailed},
		{"unrelated command", `go test ./y`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchRun(nested, CrossFailed, tc.want, "/repo"); got != tc.expect {
				t.Fatalf("matchRun(%q) = %q, want %q", tc.want, got, tc.expect)
			}
		})
	}
	// Also test via crosscheckVerified reusing parsedRun across multiple verified items.
	tools := streamTools{
		Tools: 2,
		Commands: model.Commands{
			{ID: "1", Command: nested, Done: true, Failed: true},
		},
	}
	report := &TaskReport{Verified: []VerifiedStep{
		{Cmd: `go test ./y`, OK: true},
		{Cmd: `bash -c 'cd /repo && go test ./x'`, OK: true},
		{Cmd: `go test ./x`, OK: true},
	}}
	got := crosscheckVerified(report, tools, "/repo")
	want := []string{CrossMissing, CrossFailed, CrossFailed}
	for i := range want {
		if got[i].Found != want[i] {
			t.Fatalf("item %d (%q): got %q, want %q", i, report.Verified[i].Cmd, got[i].Found, want[i])
		}
	}
}

func TestCrosscheckSameDirAndWorkdirMatcher(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	otherDir := filepath.Join(base, "other")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	// Relative path equal to a relative workdir must NOT shortcut to true.
	if sameDir("foo", "foo") {
		t.Fatal("relative dir == relative workdir must not shortcut to true")
	}
	// Symlink + ".." must resolve through symlink (not filepath.Clean).
	subLink := filepath.Join(realDir, "to-other")
	if err := os.Symlink(otherDir, subLink); err != nil {
		t.Fatal(err)
	}
	// realDir/to-other/.. resolves to base (parent of otherDir), NOT realDir!
	if sameDir(subLink+"/..", realDir) {
		t.Fatal("symlink/.. must not shortcut via filepath.Clean")
	}
	if !sameDir(realDir, realDir) || !sameDir(link, realDir) || !sameDir(".", realDir) {
		t.Fatal("expected realDir, symlink, and '.' to match realDir")
	}
	// Cached workdirMatcher matches identically across repeated calls.
	m := workdirMatcher{workdir: link}
	for range 3 {
		if !m.same(link) || !m.same(realDir) || !m.same(".") || m.same(otherDir) {
			t.Fatal("workdirMatcher returned inconsistent result")
		}
	}
}

func BenchmarkCrosscheckVerified(b *testing.B) {
	workdir := b.TempDir()
	var cmds model.Commands
	for i := range 100 {
		cmds = append(cmds, model.Command{
			ID:      fmt.Sprintf("c-%d", i),
			Command: fmt.Sprintf("cd %s && GOFLAGS=-count=1 timeout 60 go test ./pkg%d > out.log 2>&1", workdir, i),
			Done:    true,
			Failed:  false,
		})
	}
	tools := streamTools{Commands: cmds, Tools: len(cmds) * 2}
	report := &TaskReport{}
	for i := range 20 {
		report.Verified = append(report.Verified, VerifiedStep{
			Cmd: fmt.Sprintf("go test ./pkg%d", i*5),
			OK:  true,
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got := crosscheckVerified(report, tools, workdir)
		if len(got) != 20 || got[0].Found != CrossOK {
			b.Fatalf("unexpected crosscheck: %+v", got)
		}
	}
}
