package providers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/paths"
	"loom/internal/procid"
)

// A shell CLI's short-lived command substitutions inherit its transcript fd
// and argv. They must not replace the owning CLI's process identity; two
// independent CLIs on the same native conversation remain ambiguous.
func TestManualSessionKeepsOwningProcessAcrossInheritedDescriptors(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			cwd, dir := t.TempDir(), t.TempDir()
			id := "11111111-2222-4333-8444-555555555555"
			path := filepath.Join(dir, "native.jsonl")
			if engine == "claude" {
				writeLines(t, path, object{"sessionId": id, "cwd": cwd, "type": "ai-title", "aiTitle": "fixture"})
			} else {
				writeLines(t, path, object{"type": "session_meta", "payload": object{"id": id, "cwd": cwd}})
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			bin := filepath.Join(dir, engine)
			if err := os.WriteFile(bin, []byte("#!/bin/bash\n(printf '%s\\n' \"$BASHPID\"; read -r line <&4) &\nwait\n"), 0700); err != nil {
				t.Fatal(err)
			}
			start := func() (ForegroundProcess, ForegroundProcess) {
				t.Helper()
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(bin)
				cmd.Dir, cmd.ExtraFiles = cwd, []*os.File{f, reader}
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
				child, err := strconv.Atoi(strings.TrimSpace(line))
				if err != nil {
					t.Fatal(err)
				}
				observed := func(pid int) ForegroundProcess {
					t.Helper()
					p, ok := procid.Stat(pid)
					if !ok {
						t.Fatalf("missing fixture process %d", pid)
					}
					return ForegroundProcess{PID: pid, PPID: p.PPID, Start: p.Start, Name: p.Name, Argv: procid.Args(pid)}
				}
				return observed(cmd.Process.Pid), observed(child)
			}
			parent, child := start()
			if child.PPID != parent.PID {
				t.Fatalf("fixture must prove ancestry: parent=%+v child=%+v", parent, child)
			}
			for _, procs := range [][]ForegroundProcess{{parent, child}, {child, parent}} {
				s, ok := DetectManualSession(engine, procs)
				if !ok || s.ID != id || s.PID != parent.PID || s.ProcessStart != parent.Start {
					t.Fatalf("inherited descriptor replaced the owner: %+v, %v (parent %d child %d)", s, ok, parent.PID, child.PID)
				}
				if s, ok := BindManualSession(engine, procs); !ok || s.PID != parent.PID {
					t.Fatalf("read-only binding selected the helper: %+v, %v", s, ok)
				}
			}
			other, _ := start()
			if s, ok := DetectManualSession(engine, []ForegroundProcess{parent, other}); ok {
				t.Fatalf("independent owners of one native id must be ambiguous: %+v", s)
			}
		})
	}
}

func TestDetectManualClaudeSessionFromProcessRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	// The observed CLI uses a different config directory from loomd.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd, config := t.TempDir(), t.TempDir()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+config)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	start := procid.Start(pid)
	a, b := "11111111-2222-4333-8444-555555555555", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	procs := []ForegroundProcess{{PID: pid, Start: start, Name: "claude", Argv: []string{"claude"}}}
	manualConfigTranscript(t, config, cwd, a, "live-record-title", "live-record-model")
	path := filepath.Join(config, "sessions", fmt.Sprint(pid)+".json")
	record := map[string]any{"pid": pid, "procStart": claudeRecordStart(t, pid), "sessionId": a, "cwd": cwd, "kind": "interactive", "status": "idle", "startedAt": time.Now().UnixMilli(), "version": "2.1.289"}
	save := func() {
		t.Helper()
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save()
	s, ok := DetectManualSession("claude", procs)
	if !ok || s.ID != a || s.PID != pid || s.ProcessStart != start || s.Binding != "process-session-file" || !paths.SameDir(s.CWD, cwd) ||
		s.Title != "live-record-title" || s.Usage.Model != "live-record-model" || s.ProcessStatus != "idle" {
		t.Fatalf("CLI without session argv/fd must bind its own registry: %+v %v", s, ok)
	}
	// Process status ("busy"|"idle") and statusUpdatedAt/updatedAt are decoded.
	busyAt := time.Date(2026, 11, 30, 12, 34, 56, 789000000, time.UTC)
	record["status"] = "busy"
	record["statusUpdatedAt"] = busyAt.UnixMilli()
	save()
	if s, ok := BindManualSession("claude", procs); !ok || s.ProcessStatus != "busy" || !s.ProcessStatusAt.Equal(busyAt) {
		t.Fatalf("busy status with statusUpdatedAt: %+v %v", s, ok)
	}
	delete(record, "statusUpdatedAt")
	updatedAt := time.Date(2026, 11, 30, 12, 35, 10, 0, time.UTC)
	record["status"] = "idle"
	record["updatedAt"] = updatedAt.Format(time.RFC3339)
	save()
	if s, ok := BindManualSession("claude", procs); !ok || s.ProcessStatus != "idle" || !s.ProcessStatusAt.Equal(updatedAt) {
		t.Fatalf("idle status with updatedAt RFC3339: %+v %v", s, ok)
	}
	delete(record, "updatedAt")
	record["status"] = "idle"
	// A registry update, as /clear or /resume does, overrides stale launch argv.
	record["sessionId"] = b
	save()
	procs[0].Argv = []string{"claude", "--session-id", a}
	if s, ok := BindManualSession("claude", procs); !ok || s.ID != b || s.Binding != "process-session-file" {
		t.Fatalf("current registry must override stale argv: %+v %v", s, ok)
	}
	procs[0].Argv = []string{"claude"}
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"procStart", "another-process-incarnation"}, {"pid", pid + 1}, {"cwd", t.TempDir()}, {"sessionId", ""},
	} {
		t.Run(tc.key, func(t *testing.T) {
			old := record[tc.key]
			record[tc.key] = tc.value
			save()
			if s, ok := DetectManualSession("claude", procs); ok {
				t.Fatalf("invalid %s record became evidence: %+v", tc.key, s)
			}
			record[tc.key] = old
		})
	}
	save()
	procs[0].Start = "different-incarnation"
	if s, ok := DetectManualSession("claude", procs); ok {
		t.Fatalf("stale process observation became evidence: %+v", s)
	}
	procs[0].Start = start
	if err := os.WriteFile(path, []byte(`{"pid":`), 0600); err != nil {
		t.Fatal(err)
	}
	if s, ok := DetectManualSession("claude", procs); ok {
		t.Fatalf("partial record became evidence: %+v", s)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if s, ok := DetectManualSession("claude", procs); ok {
		t.Fatalf("missing record became evidence: %+v", s)
	}
}

func TestManualClaudeProcessRecordUsesProcessHome(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // daemon's configuration is unrelated
	cwd, home := t.TempDir(), t.TempDir()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = cwd
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "CLAUDE_CONFIG_DIR=") && !strings.HasPrefix(entry, "HOME=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+home)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid, session := cmd.Process.Pid, "11111111-2222-4333-8444-555555555555"
	path := filepath.Join(home, ".claude", "sessions", fmt.Sprint(pid)+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"pid": pid, "procStart": claudeRecordStart(t, pid), "sessionId": session, "cwd": cwd})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	procs := []ForegroundProcess{{PID: pid, Start: procid.Start(pid), Name: "claude", Argv: []string{"claude"}}}
	if s, ok := BindManualSession("claude", procs); !ok || s.ID != session || s.Binding != "process-session-file" {
		t.Fatalf("default config must use the child's HOME: %+v %v", s, ok)
	}
}

func TestManualClaudeProcessRecordAndDescriptorMustAgree(t *testing.T) {
	if isolate(t) {
		return
	}
	cwd, config := t.TempDir(), t.TempDir()
	const a, b = "11111111-2222-4333-8444-555555555555", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	path := manualTranscript(t, config, cwd, a)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command("sleep", "30")
	alias := filepath.Join(t.TempDir(), "config")
	if err := os.Symlink(config, alias); err != nil {
		t.Fatal(err)
	}
	cmd.Dir, cmd.Env, cmd.ExtraFiles = cwd, append(os.Environ(), "CLAUDE_CONFIG_DIR="+alias), []*os.File{f}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	procs := []ForegroundProcess{{PID: pid, Start: procid.Start(pid), Name: "claude", Argv: []string{"claude", "--session-id", b}}}
	recordPath := filepath.Join(config, "sessions", fmt.Sprint(pid)+".json")
	if err := os.MkdirAll(filepath.Dir(recordPath), 0700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, b} {
		data, _ := json.Marshal(map[string]any{"pid": pid, "procStart": claudeRecordStart(t, pid), "sessionId": id, "cwd": cwd})
		if err := os.WriteFile(recordPath, data, 0600); err != nil {
			t.Fatal(err)
		}
		s, ok := DetectManualSession("claude", procs)
		if id == a && (!ok || s.ID != a || s.Binding != "process-fd") {
			t.Fatalf("matching live evidence must override stale argv: %+v %v", s, ok)
		}
		if id == b && ok {
			t.Fatalf("conflicting live evidence must not select either session: %+v", s)
		}
	}
}

// Produce the actual native record format. On Darwin use the same ps output
// Claude records, independently of the kernel-to-format conversion under test.
func claudeRecordStart(t *testing.T, pid int) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return procid.Start(pid)
	}
	cmd := exec.Command("/bin/ps", "-o", "lstart=", "-p", fmt.Sprint(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestInterpreterClassification(t *testing.T) {
	t.Parallel()
	c := ProcessClassifier{commands: map[string]string{"claude": "claude", "codex": "codex"}}
	for _, tc := range []struct {
		name string
		kind interpreterKind
	}{
		{"node", interpreterNode}, {"nodejs", interpreterNode}, {" /usr/bin/NodeJS.EXE ", interpreterNode},
		{"python", interpreterPython}, {"python3", interpreterPython}, {"/usr/bin/python3.13", interpreterPython},
		{"bash", interpreterShell}, {"dash", interpreterShell}, {"sh", interpreterShell}, {"zsh", interpreterShell}, {"ksh", interpreterShell},
		{"python-wrapper", interpreterUnknown}, {"python3-config", interpreterUnknown}, {"node-helper", interpreterUnknown}, {"vim", interpreterUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyInterpreter(tc.name); got != tc.kind {
				t.Fatalf("interpreter kind = %v, want %v", got, tc.kind)
			}
			want := tc.kind != interpreterUnknown
			if isInterpreterProcess(tc.name) != want || c.MayBeAgent(tc.name) != want {
				t.Fatalf("interpreter prefilter disagrees with parser for %q", tc.name)
			}
		})
	}
	for _, name := range []string{"node", "nodejs", "/usr/bin/nodejs", "/usr/bin/nodejs.exe"} {
		p := ForegroundProcess{Name: filepath.Base(name), Argv: []string{name, "--require", "tsx", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}}
		if got, _ := c.Engine(p); got != "claude" {
			t.Errorf("%s official entrypoint = %q, want claude", name, got)
		}
		p.Argv = []string{name, "-e", "console.log('claude')", "/tmp/claude"}
		if got, _ := c.Engine(p); got != "" {
			t.Errorf("%s inline data identified as %q", name, got)
		}
	}
}

func TestUnmanagedNodejsProcess(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("nodejs")
	if err != nil {
		t.Skip("nodejs not installed")
	}
	path := filepath.Join(t.TempDir(), "node_modules", "@anthropic-ai", "claude-code", "cli.js")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("setInterval(() => {}, 1000);"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	var info procid.Info
	for end := time.Now().Add(time.Second); ; {
		var ok bool
		info, ok = procid.Stat(cmd.Process.Pid)
		if ok && len(info.Argv) > 1 && info.Argv[1] == path {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("nodejs process not observed: %+v", info)
		}
		time.Sleep(time.Millisecond)
	}
	p := ForegroundProcess{PID: info.PID, PPID: info.PPID, Name: info.Name, Argv: info.Argv, Start: info.Start}
	c := NewProcessClassifier()
	engine, _ := c.Engine(p)
	t.Logf("comm=%q argv0=%q MayBeAgent=%v engine=%q", info.Name, info.Argv[0], c.MayBeAgent(info.Name), engine)
	if engine != "claude" || !c.MayBeAgent(info.Name) {
		t.Fatal("nodejs official Claude entrypoint was not recognised")
	}
}

func TestUnmanagedProcessEngineFollowsWrapperChain(t *testing.T) {
	t.Parallel()
	// The real user chain: shell -> node wrapper -> codex-native. The job's
	// leader is node and its argv[1] is codex-real (excluded as a helper), so
	// only the deeper native process identifies the engine.
	procs := []ForegroundProcess{
		{PID: 10, Name: "node", Argv: []string{"node", "/home/u/.local/bin/codex-real", "--no-daemon"}},
		{PID: 11, Name: "codex", Argv: []string{"/home/u/.nvm/bin/codex", "--no-daemon"}},
	}
	if engine, process := UnmanagedProcessEngine(procs); engine != "codex" || process != "codex" {
		t.Fatalf("wrapper chain = %q %q", engine, process)
	}

	// A shell wrapper whose own name is not an agent: its child is.
	procs = []ForegroundProcess{
		{PID: 20, Name: "run-agent", Argv: []string{"/bin/sh", "/home/u/bin/run-agent"}},
		{PID: 21, Name: "claude", Argv: []string{"claude", "--resume", "x"}},
	}
	if engine, _ := UnmanagedProcessEngine(procs); engine != "claude" {
		t.Fatalf("shell wrapper = %q", engine)
	}
}

// ~/.local/bin/trae-claude is a symlink to the wrapper traecc: the CLI list
// shows the file once, but a terminal that runs either name is the same Agent,
// also while the wrapper script is still the foreground process (before its
// claude child exists).
func TestUnmanagedProcessEngineRecognisesSymlinkAliases(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.nodeScript("claude", `console.log("2.1.0 (Claude Code)")`+"\n")
	f.script("traecc", "exec claude \"$@\"\n")
	f.script("traecodex", "exec codex \"$@\"\n")
	for alias, target := range map[string]string{"trae-claude": "traecc", "trae-codex": "traecodex"} {
		if err := os.Symlink(filepath.Join(f.dir, target), filepath.Join(f.dir, alias)); err != nil {
			t.Fatal(err)
		}
	}
	DetectCLIsNow()

	for _, c := range []struct{ name, engine string }{
		{"traecc", "claude"}, {"trae-claude", "claude"}, {"traecodex", "codex"}, {"trae-codex", "codex"},
	} {
		if got := UnmanagedEngine(c.name); got != c.engine {
			t.Errorf("UnmanagedEngine(%s) = %q, want %q", c.name, got, c.engine)
		}
		// The wrapper script as the shell started it: bash <path of the name typed>.
		procs := []ForegroundProcess{{PID: 7, Name: "bash", Argv: []string{"bash", filepath.Join(f.dir, c.name)}}}
		if engine, process := UnmanagedProcessEngine(procs); engine != c.engine || process != c.name {
			t.Errorf("UnmanagedProcessEngine(%s) = %q %q", c.name, engine, process)
		}
		classifier := NewProcessClassifier()
		if !classifier.Known(c.name, c.engine) {
			t.Errorf("classifier does not know %s as %s", c.name, c.engine)
		}
		if engine, process := classifier.Engine(procs[0]); engine != c.engine || process != c.name {
			t.Errorf("classifier(%s) = %q %q", c.name, engine, process)
		}
	}
	// A symlink that is not an agent stays unknown.
	if got := UnmanagedEngine("ls-alias"); got != "" {
		t.Errorf("unrelated name = %q", got)
	}
}

func TestUnmanagedProcessEngineRejectsNonIdentityArguments(t *testing.T) {
	t.Parallel()
	// An interpreter's prompt text can name another agent; it is not argv[0]
	// and not the script entrypoint, so it must never become an identity.
	procs := []ForegroundProcess{
		{PID: 1, Name: "node", Argv: []string{"node", "-e", "compare opencode vs claude"}},
	}
	if engine, process := UnmanagedProcessEngine(procs); engine != "" || process != "" {
		t.Fatalf("prompt text identified %q %q", engine, process)
	}
	// Only the interpreter's real script/module argument is an entrypoint;
	// a data path after it is not an engine.
	for _, argv := range [][]string{
		{"python3", "/tmp/helper.py", "/tmp/claude"},
		{"node", "/tmp/helper.js", "--config", "/tmp/claude"},
		{"node", "/opt/node_modules/@openai/codex/node_modules/helper/bin/utility.js"},
		{"node", "/opt/node_modules/@anthropic-ai/claude-code/node_modules/helper/cli.js"},
		{"bash", "/tmp/helper.sh", "/tmp/claude"},
		{"sh", "-c", "claude"},
		{"python3", "-c", "print('claude')"},
		{"node", "-e", "console.log('claude')"},
		// Real option arities: the value is not the script.
		{"python3", "-W", "/tmp/claude", "/tmp/helper.py"},
		{"python3", "-X", "dev", "/tmp/helper.py", "/tmp/claude"},
		{"node", "--icu-data-dir", "/tmp/claude", "/tmp/helper.js"},
		{"node", "--icu-data-dir=/tmp/claude", "/tmp/helper.js"},
		// Unknown options have unprovable value boundaries: do not guess that
		// the next non-flag token is the script.
		{"node", "--unknown-option", "/tmp/claude", "/tmp/helper.js"},
		{"python3", "--unknown-option", "/tmp/claude", "/tmp/helper.py"},
		{"bash", "--unknown-option", "/tmp/claude", "/tmp/helper.sh"},
	} {
		procs = []ForegroundProcess{{PID: 2, Name: filepath.Base(argv[0]), Argv: argv}}
		if engine, process := UnmanagedProcessEngine(procs); engine != "" || process != "" {
			t.Fatalf("%v identified %q %q", argv, engine, process)
		}
	}
	// The real entrypoint still identifies the CLI, including python -m,
	// known options with separated/attached values, combined flags and `--`.
	for _, tc := range []struct {
		argv   []string
		engine string
	}{
		{[]string{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}, "claude"},
		{[]string{"node", "/opt/node_modules/@anthropic-ai/claude-code/node_modules/@openai/codex/bin/codex.js"}, "codex"},
		{[]string{"python3", "-m", "codex"}, "codex"},
		{[]string{"python3", "-W", "ignore", "-m", "codex"}, "codex"},
		{[]string{"node", "-r", "tsx", "/opt/tools/claude"}, "claude"},
		{[]string{"node", "--require=tsx", "/opt/tools/claude"}, "claude"},
		{[]string{"node", "--require=", "/opt/tools/claude"}, "claude"},
		{[]string{"node", "--icu-data-dir", "/tmp/x", "/opt/tools/claude"}, "claude"},
		{[]string{"node", "--", "/opt/tools/claude"}, "claude"},
		{[]string{"node", "--inspect", "/opt/tools/claude"}, "claude"},
		{[]string{"bash", "-eu", "/opt/tools/claude"}, "claude"},
		{[]string{"bash", "-o", "pipefail", "/opt/tools/claude"}, "claude"},
		{[]string{"bash", "--noprofile", "/opt/tools/claude", "--flag"}, "claude"},
	} {
		procs = []ForegroundProcess{{PID: 3, Name: filepath.Base(tc.argv[0]), Argv: tc.argv}}
		if engine, _ := UnmanagedProcessEngine(procs); engine != tc.engine {
			t.Fatalf("%v = %q, want %q", tc.argv, engine, tc.engine)
		}
	}
}

func TestManualUsageAndTitleFromCLIRecords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	claude := filepath.Join(dir, "claude.jsonl")
	writeLines(t, claude,
		object{"type": "user", "sessionId": "s1", "cwd": dir, "message": object{"content": "hi"}},
		object{"type": "assistant", "sessionId": "s1", "cwd": dir, "timestamp": "2026-11-01T00:00:01Z",
			"message": object{"usage": object{"input_tokens": 10.0, "cache_creation_input_tokens": 20.0, "cache_read_input_tokens": 30.0, "output_tokens": 5.0}}},
		object{"type": "ai-title", "sessionId": "s1", "aiTitle": "手动 Claude"},
	)
	if u, ok := manualUsage("claude", claude); !ok || u.Context != 60 || u.Compactions != 0 || u.CompactionNote != "" {
		t.Fatalf("claude usage = %+v %v", u, ok)
	}
	if title := manualClaudeTitle(claude); title != "手动 Claude" {
		t.Fatalf("claude title = %q", title)
	}
	// A later summary record must not overwrite the user's custom title.
	renamed := filepath.Join(dir, "renamed.jsonl")
	writeLines(t, renamed,
		object{"type": "ai-title", "sessionId": "s3", "cwd": dir, "aiTitle": "AI 标题"},
		object{"type": "custom-title", "sessionId": "s3", "cwd": dir, "customTitle": "用户命名"},
		object{"type": "summary", "sessionId": "s3", "cwd": dir, "summary": "摘要标题"},
	)
	if title := manualClaudeTitle(renamed); title != "用户命名" {
		t.Fatalf("title precedence = %q, want custom-title", title)
	}
	// A custom title can be anywhere in an existing long conversation, well
	// outside both the head and the latest usage tail.
	long := filepath.Join(dir, "long.jsonl")
	padding := object{"type": "progress", "data": strings.Repeat("x", int(manualTailBytes)+1)}
	longTitle := "保留早期自定义中文标题并随原生更新完整显示 👩‍💻"
	writeLines(t, long, padding,
		object{"type": "custom-title", "customTitle": longTitle}, padding,
		object{"type": "system", "subtype": "compact_boundary"},
		object{"type": "ai-title", "aiTitle": "后来的 AI 标题"},
		object{"type": "summary", "summary": "后来的摘要"})
	if title := manualClaudeTitle(long); title != longTitle {
		t.Fatalf("long transcript lost custom title: %q", title)
	}
	if u, _ := manualUsage("claude", long); u.Compactions != 1 {
		t.Fatalf("shared metadata pass compactions: %d", u.Compactions)
	}
	appendRecord := func(record object) {
		t.Helper()
		f, err := os.OpenFile(long, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := json.NewEncoder(f).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	appendRecord(object{"type": "ai-title", "aiTitle": "再次更新 AI 标题"})
	if title := manualClaudeTitle(long); title != longTitle {
		t.Fatalf("append overwrote earlier custom title: %q", title)
	}
	if u, _ := manualUsage("claude", long); u.Compactions != 1 {
		t.Fatalf("append recounted old compactions: %d", u.Compactions)
	}
	appendRecord(object{"type": "custom-title", "customTitle": "新的原生自定义标题"})
	if title := manualClaudeTitle(long); title != "新的原生自定义标题" {
		t.Fatalf("appended custom title not followed: %q", title)
	}
	// Replacing a transcript must also discard the old title state.
	writeLines(t, long, object{"type": "ai-title", "aiTitle": "替换后的标题"})
	for i := 0; i < 2; i++ {
		if title := manualClaudeTitle(long); title == "替换后的标题" {
			break
		} else if i == 1 {
			t.Fatalf("replaced transcript kept stale title: %q", title)
		}
	}
	if u, _ := manualUsage("claude", long); u.Compactions != 0 {
		t.Fatalf("replaced transcript kept old compactions: %d", u.Compactions)
	}
	// No accounting record: unknown, not zero.
	bare := filepath.Join(dir, "bare.jsonl")
	writeLines(t, bare, object{"type": "user", "sessionId": "s2", "cwd": dir, "message": object{"content": "hi"}})
	if u, ok := manualUsage("claude", bare); ok || u.Context != 0 {
		t.Fatalf("bare usage = %+v %v", u, ok)
	}

	codex := filepath.Join(dir, "codex.jsonl")
	writeLines(t, codex,
		object{"type": "session_meta", "payload": object{"id": "c1", "cwd": dir}},
		object{"type": "event_msg", "timestamp": "2026-11-01T00:00:01Z", "payload": object{"type": "token_count",
			"info": object{"last_token_usage": object{"total_tokens": 1234.0}, "model_context_window": 8000.0}}},
	)
	if u, ok := manualUsage("codex", codex); !ok || u.Context != 1234 || u.Window != 8000 {
		t.Fatalf("codex usage = %+v %v", u, ok)
	}
}

func TestManualClaudeTitleSource(t *testing.T) {
	t.Parallel()
	raw := "1101 | 修复 | 同形标题"
	for _, tc := range []struct {
		name, kind, field string
		manual            bool
	}{
		{name: "custom-title", kind: "custom-title", field: "customTitle", manual: true},
		{name: "ai-title", kind: "ai-title", field: "aiTitle"},
		{name: "summary", kind: "summary", field: "summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "title.jsonl")
			writeLines(t, path, object{"type": tc.kind, tc.field: raw})
			entry := manualAnalysis("claude", path)
			if entry.title != raw || entry.titleManual != tc.manual {
				t.Fatalf("title=%q manual=%v, want %q manual=%v", entry.title, entry.titleManual, raw, tc.manual)
			}
		})
	}
}

func TestManualTitleReader(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "bounded.jsonl")
	writeLines(t, path,
		object{"type": "ai-title", "aiTitle": "AI 标题"},
		object{"type": "system", "subtype": "compact_boundary"},
		object{"type": "custom-title", "customTitle": "用户的原生标题"},
		object{"type": "summary", "summary": "后来的摘要"})
	r := &manualTitleReader{file: jsonlFile{path: path, maxOffset: 1}}
	_, _, count, _ := r.read()
	if count.Known {
		t.Fatal("a bounded prefix was reported as the complete metadata")
	}
	var title string
	for i := 0; i < 4 && !count.Known; i++ {
		title, _, count, _ = r.read()
	}
	if !count.Known || count.Count != 1 || title != "用户的原生标题" {
		t.Fatalf("bounded scan: title=%q compactions=%+v", title, count)
	}
	if title, _, count, err := r.read(); err != nil || !count.Known || count.Count != 1 || title != "用户的原生标题" {
		t.Fatalf("unchanged scan recounted history: %q %+v %v", title, count, err)
	}
	appendText := func(text string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	appendText(`{"type":"custom-title","customTitle":"新的完整标题"`)
	if title, _, _, _ := r.read(); title != "用户的原生标题" {
		t.Fatalf("partial title was consumed: %q", title)
	}
	appendText("}\n")
	if title, _, count, err := r.read(); err != nil || title != "新的完整标题" || count.Count != 1 {
		t.Fatalf("completed appended title: %q %+v %v", title, count, err)
	}
	// Several windows can request this same previously uncached transcript
	// together. They share one metadata offset and never double-count it.
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			e := manualAnalysis("claude", path)
			if e.title != "新的完整标题" || e.usage.Compactions != 1 {
				t.Errorf("concurrent metadata: title=%q compactions=%d", e.title, e.usage.Compactions)
			}
		}()
	}
	close(start)
	wg.Wait()
}

func TestDetectManualClaudeSessionFromArgv(t *testing.T) {
	if isolate(t) {
		return
	}
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	cwd := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"
	path := filepath.Join(config, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	writeLines(t, path,
		object{"type": "user", "sessionId": id, "cwd": cwd, "message": object{"content": "hi"}},
		object{"type": "assistant", "sessionId": id, "cwd": cwd, "timestamp": "2026-11-01T00:00:01Z",
			"message": object{"usage": object{"input_tokens": 10.0, "output_tokens": 5.0}}},
		object{"type": "custom-title", "sessionId": id, "customTitle": "DSCC 任务"},
	)
	procs := []ForegroundProcess{{PID: manualConfigProcess(t, cwd, config, ""), Name: "claude", CWD: cwd,
		Argv: []string{"claude", "--session-id", id}}}
	s, ok := DetectManualSession("claude", procs)
	if !ok || s.ID != id || s.Binding != "argv-session" || s.Title != "DSCC 任务" || !s.HasUsage || s.Usage.Context != 10 {
		t.Fatalf("argv session = %+v %v", s, ok)
	}
	// A Bash tool `cd` inside Claude Code updates virtual shell cwd on tail
	// records while the CLI process's OS cwd remains the launch directory.
	subdir := filepath.Join(cwd, "repos", "sub")
	if err := os.MkdirAll(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	writeLines(t, path,
		object{"type": "user", "sessionId": id, "cwd": cwd, "message": object{"content": "hi"}},
		object{"type": "custom-title", "sessionId": id, "customTitle": "DSCC 任务"},
		object{"type": "assistant", "sessionId": id, "cwd": subdir, "timestamp": "2026-11-01T00:00:02Z",
			"message": object{"usage": object{"input_tokens": 25.0, "output_tokens": 5.0}}},
	)
	s2, ok := DetectManualSession("claude", procs)
	if !ok || s2.ID != id || s2.Transcript != path {
		t.Fatalf("after bash cd in tail: session = %+v %v, want transcript %q", s2, ok, path)
	}
}

func TestDetectManualSessionDoesNotGuessFromDirectory(t *testing.T) {
	if isolate(t) {
		return
	}
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	cwd := t.TempDir()
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	// A brand-new record in exactly this cwd must not be bound to a CLI that
	// passed no session id and holds no transcript descriptor.
	writeLines(t, filepath.Join(config, "projects", ClaudeProjectPath(cwd), id+".jsonl"),
		object{"type": "user", "sessionId": id, "cwd": cwd, "message": object{"content": "hi"}})
	procs := []ForegroundProcess{{PID: 1 << 30, Name: "claude", CWD: cwd, Argv: []string{"claude"}}}
	if s, ok := DetectManualSession("claude", procs); ok {
		t.Fatalf("bound without evidence: %+v", s)
	}
}

func TestDetectManualCodexSessionFromProcessFD(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := t.TempDir()
	id := "01a191b3-fd10-7ea1-8ee9-e6ed6176714c"
	path := filepath.Join(home, "sessions", "2026", "11", "01", "rollout-"+id+".jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": id, "cwd": cwd}},
		object{"type": "event_msg", "timestamp": "2026-11-01T00:00:01Z", "payload": object{"type": "token_count",
			"info": object{"last_token_usage": object{"total_tokens": 4321.0}, "model_context_window": 258400.0}}},
	)
	mustWrite(t, filepath.Join(home, "session_index.jsonl"),
		`{"id":"`+id+`","thread_name":"手动 Codex"}`+"\n")
	// The test process's own open descriptor stands in for the CLI holding its
	// rollout file; processFDs reads the same /proc entry the daemon would.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// The cache and transcript are keyed by path, so a fresh cwd avoids any
	// earlier test's cached entry for this file.
	procs := []ForegroundProcess{{PID: os.Getpid(), Name: "codex", CWD: cwd}}
	s, ok := DetectManualSession("codex", procs)
	if !ok || s.ID != id || s.Binding != "process-fd" || s.Title != "手动 Codex" || !s.HasUsage || s.Usage.Context != 4321 {
		t.Fatalf("codex fd session = %+v %v", s, ok)
	}

	// A second, different root rollout makes the binding ambiguous (Codex can
	// have several sessions open during compaction); no session is guessed.
	second := filepath.Join(home, "sessions", "2026", "11", "01", "rollout-second.jsonl")
	writeLines(t, second, object{"type": "session_meta", "payload": object{"id": "second-id", "cwd": cwd}})
	f2, err := os.OpenFile(second, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if s, ok := DetectManualSession("codex", procs); ok {
		t.Fatalf("ambiguous codex sessions bound: %+v", s)
	}
}

func TestManualCodexSameIDInDifferentHomes(t *testing.T) {
	if isolate(t) {
		return
	}
	cwd := t.TempDir()
	a := filepath.Join(t.TempDir(), "sessions", "rollout-same.jsonl")
	b := filepath.Join(t.TempDir(), "sessions", "rollout-same.jsonl")
	for _, path := range []string{a, b} {
		writeLines(t, path, object{"type": "session_meta", "payload": object{"id": "same", "cwd": cwd}})
	}
	alias := filepath.Join(t.TempDir(), "alias.jsonl")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	prev := observeProcessFDs
	t.Cleanup(func() { observeProcessFDs = prev })
	procs := []ForegroundProcess{{PID: 42, Name: "codex", Start: "fixture"}}
	for _, files := range [][]string{{a, b}, {b, a}, {a, a}, {alias, a}, {a, alias}} {
		observeProcessFDs = func(int) (string, string, []string, bool, bool) {
			return "fixture", cwd, files, true, true
		}
		s, ok := BindManualSession("codex", procs)
		if ok != sameFile(files[0], files[1]) || ok && s.Transcript != paths.Canonical(a) {
			t.Fatalf("files %q: bound %q, ok=%v", files, s.Transcript, ok)
		}
	}
}

func TestDetectManualSessionRejectsChangedStartIdentity(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := t.TempDir()
	// The process is alive and holds a rollout file, but the recorded start
	// token does not match this incarnation. No evidence may be associated.
	path := filepath.Join(home, "sessions", "2026", "11", "02", "rollout-wrong.jsonl")
	writeLines(t, path, object{"type": "session_meta", "payload": object{"id": "wrong-id", "cwd": cwd}})
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	procs := []ForegroundProcess{{PID: os.Getpid(), Name: "codex", CWD: cwd, Start: "not-this-process"}}
	if s, ok := DetectManualSession("codex", procs); ok {
		t.Fatalf("bound across a changed start identity: %+v", s)
	}
}

// A process started after the transcripts it will not own, so file birth times
// separate "existed before" from "created by this CLI".
func startedProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

func manualTranscript(t *testing.T, config, cwd, id string) string {
	t.Helper()
	path := filepath.Join(config, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	writeLines(t, path, object{"type": "user", "sessionId": id, "cwd": cwd, "message": object{"content": "hi"}})
	return path
}

// Audit #7: `--resume SRC --fork-session` is a new session, not SRC.
func TestManualClaudeForkSessionIsNotBoundToItsSource(t *testing.T) {
	if isolate(t) {
		return
	}
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	cwd := t.TempDir()
	const src, forked = "11111111-aaaa-4aaa-8aaa-111111111111", "22222222-bbbb-4bbb-8bbb-222222222222"
	manualTranscript(t, config, cwd, src)
	time.Sleep(50 * time.Millisecond)
	pid := startedProcess(t)
	time.Sleep(50 * time.Millisecond)
	procs := []ForegroundProcess{{PID: pid, Name: "claude", CWD: cwd, Argv: []string{"claude", "--resume", src, "--fork-session"}}}
	if s, ok := DetectManualSession("claude", procs); ok {
		t.Fatalf("a fork was bound before it has a session: %+v", s)
	}
	manualTranscript(t, config, cwd, forked)
	s, ok := DetectManualSession("claude", procs)
	if !ok || s.ID != forked || s.Binding != "new-transcript" {
		t.Fatalf("fork session = %+v %v", s, ok)
	}
	// A later Bash cd updates tail cwd; head cwd still proves the forked session.
	forkedPath := filepath.Join(config, "projects", ClaudeProjectPath(cwd), forked+".jsonl")
	writeLines(t, forkedPath,
		object{"type": "user", "sessionId": src, "cwd": cwd, "message": object{"content": "forked start"}},
		object{"type": "user", "sessionId": forked, "cwd": filepath.Join(cwd, "repos", "sub"), "message": object{"content": "after cd"}},
	)
	if s, ok := DetectManualSession("claude", procs); !ok || s.ID != forked || s.Binding != "new-transcript" {
		t.Fatalf("fork session after cd = %+v %v", s, ok)
	}
	// without --fork-session the same argv is the source's own session
	procs[0].Argv = []string{"claude", "--resume", src}
	if s, ok := DetectManualSession("claude", procs); !ok || s.ID != forked {
		t.Fatalf("resume after a newer session = %+v %v", s, ok)
	}
}

func TestManualClaudeArgvIdMustMatchTheTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	cwd := t.TempDir()
	const id, other = "11111111-aaaa-4aaa-8aaa-111111111111", "33333333-cccc-4ccc-8ccc-333333333333"
	path := filepath.Join(config, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	writeLines(t, path, object{"type": "user", "sessionId": other, "cwd": cwd, "message": object{"content": "hi"}})
	procs := []ForegroundProcess{{PID: startedProcess(t), Name: "claude", CWD: cwd, Argv: []string{"claude", "--resume", id}}}
	if s, ok := DetectManualSession("claude", procs); ok {
		t.Fatalf("bound to a transcript of another session: %+v", s)
	}
}

func TestManualClaudeClearRequiresLaunch(t *testing.T) {
	config, cwd := t.TempDir(), t.TempDir()
	pid := manualConfigProcess(t, cwd, config, "")
	const launch = "11111111-aaaa-4aaa-8aaa-111111111111"
	procs := []ForegroundProcess{{PID: pid, Name: "claude", CWD: cwd, Argv: []string{"claude", "--session-id", launch}}}
	time.Sleep(50 * time.Millisecond) // separate the process start tick from file birth
	manualTranscript(t, config, cwd, "22222222-bbbb-4bbb-8bbb-222222222222")
	if m, ok := BindManualSession("claude", procs); ok {
		t.Errorf("bound %s before the launch transcript existed", m.ID)
	}
	time.Sleep(50 * time.Millisecond)
	manualTranscript(t, config, cwd, launch)
	if m, ok := BindManualSession("claude", procs); !ok || m.ID != launch || m.Binding != "argv-session" {
		t.Errorf("an older transcript displaced the launch, got %s via %s", m.ID, m.Binding)
	}
}

// A /clear in a manual Claude moves it to a new session.
func TestManualClaudeFollowsClearToTheNewSession(t *testing.T) {
	if isolate(t) {
		return
	}
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	cwd := t.TempDir()
	const first, second = "11111111-aaaa-4aaa-8aaa-111111111111", "44444444-dddd-4ddd-8ddd-444444444444"
	manualTranscript(t, config, cwd, first)
	pid := startedProcess(t)
	procs := []ForegroundProcess{{PID: pid, Name: "claude", CWD: cwd, Argv: []string{"claude", "--session-id", first}}}
	if s, ok := DetectManualSession("claude", procs); !ok || s.ID != first || s.Binding != "argv-session" {
		t.Fatalf("before /clear = %+v %v", s, ok)
	}
	time.Sleep(50 * time.Millisecond)
	manualTranscript(t, config, cwd, second)
	if s, ok := DetectManualSession("claude", procs); !ok || s.ID != second || s.Binding != "new-transcript" {
		t.Fatalf("after /clear = %+v %v", s, ok)
	}
	// A later Bash cd inside the post-/clear session keeps it bound via head cwd.
	secondPath := filepath.Join(config, "projects", ClaudeProjectPath(cwd), second+".jsonl")
	writeLines(t, secondPath,
		object{"type": "user", "sessionId": second, "cwd": cwd, "message": object{"content": "after clear"}},
		object{"type": "user", "sessionId": second, "cwd": filepath.Join(cwd, "repos", "sub"), "message": object{"content": "after cd"}},
	)
	if s, ok := DetectManualSession("claude", procs); !ok || s.ID != second || s.Binding != "new-transcript" {
		t.Fatalf("after /clear + cd = %+v %v", s, ok)
	}
	// Starting a managed reviewer in the same cwd creates a second native
	// transcript too. Proven ownership excludes it from /clear discovery.
	if s, ok := DetectManualSession("claude", procs, ArgoSession{Engine: "claude", ID: second, Home: config}); !ok || s.ID != first || s.Binding != "argv-session" {
		t.Fatalf("reviewer transcript stole author: %+v %v", s, ok)
	}
}

func manualConfigTranscript(t *testing.T, config, cwd, id, title, model string) {
	t.Helper()
	path := filepath.Join(config, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	writeLines(t, path,
		object{"type": "user", "sessionId": id, "cwd": cwd, "message": object{"content": "synthetic fixture"}},
		object{"type": "assistant", "sessionId": id, "cwd": cwd, "message": object{"id": "message-" + id, "model": model, "usage": object{"input_tokens": 10, "output_tokens": 2}}},
		object{"type": "custom-title", "sessionId": id, "customTitle": title},
	)
}

func manualConfigProcess(t *testing.T, cwd, config, home string) int {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = cwd
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "CLAUDE_CONFIG_DIR=") && !strings.HasPrefix(entry, "HOME=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	if config != "" {
		cmd.Env = append(cmd.Env, "CLAUDE_CONFIG_DIR="+config)
	}
	if home != "" {
		cmd.Env = append(cmd.Env, "HOME="+home)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

func TestManualClaudeArgvUsesObservedProcessConfig(t *testing.T) {
	if isolate(t) {
		return
	}
	daemonConfig := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", daemonConfig)
	cwd, childConfig := t.TempDir(), t.TempDir()
	const id = "11111111-2222-4333-8444-555555555555"
	manualConfigTranscript(t, daemonConfig, cwd, id, "daemon-wrong-title", "daemon-wrong-model")
	manualConfigTranscript(t, childConfig, cwd, id, "child-title", "child-model")
	pid := manualConfigProcess(t, cwd, childConfig, "")
	procs := []ForegroundProcess{{PID: pid, Name: "claude", CWD: cwd, Argv: []string{"claude", "--session-id", id}}}
	s, ok := DetectManualSession("claude", procs)
	if !ok || s.ID != id || s.Binding != "argv-session" || s.Title != "child-title" || s.Usage.Model != "child-model" || !s.HasUsage {
		t.Fatalf("argv must use only the observed process config: %+v %v", s, ok)
	}
}

func TestManualClaudeClearUsesObservedProcessConfig(t *testing.T) {
	if isolate(t) {
		return
	}
	daemonConfig := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", daemonConfig)
	cwd, childConfig := t.TempDir(), t.TempDir()
	const first, second = "11111111-aaaa-4aaa-8aaa-111111111111", "44444444-dddd-4ddd-8ddd-444444444444"
	manualConfigTranscript(t, daemonConfig, cwd, first, "daemon-stale-title", "daemon-stale-model")
	manualConfigTranscript(t, childConfig, cwd, first, "child-first-title", "child-first-model")
	time.Sleep(50 * time.Millisecond)
	pid := manualConfigProcess(t, cwd, childConfig, "")
	procs := []ForegroundProcess{{PID: pid, Name: "claude", CWD: cwd, Argv: []string{"claude", "--session-id", first}}}
	before, ok := DetectManualSession("claude", procs)
	if !ok || before.ID != first || before.Binding != "argv-session" || before.Title != "child-first-title" || before.Usage.Model != "child-first-model" {
		t.Fatalf("before /clear must use the child config: %+v %v", before, ok)
	}
	time.Sleep(50 * time.Millisecond)
	manualConfigTranscript(t, childConfig, cwd, second, "child-second-title", "child-second-model")
	after, ok := DetectManualSession("claude", procs)
	if !ok || after.ID != second || after.Binding != "new-transcript" || after.Title != "child-second-title" || after.Usage.Model != "child-second-model" {
		t.Fatalf("after /clear must follow only the child config: %+v %v", after, ok)
	}
}

func TestManualClaudeArgvUsesDefaultProcessHome(t *testing.T) {
	if isolate(t) {
		return
	}
	daemonConfig := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", daemonConfig)
	cwd, childHome := t.TempDir(), t.TempDir()
	const id = "11111111-2222-4333-8444-555555555555"
	manualConfigTranscript(t, daemonConfig, cwd, id, "daemon-wrong-title", "daemon-wrong-model")
	manualConfigTranscript(t, filepath.Join(childHome, ".claude"), cwd, id, "child-default-title", "child-default-model")
	pid := manualConfigProcess(t, cwd, "", childHome)
	procs := []ForegroundProcess{{PID: pid, Name: "claude", CWD: cwd, Argv: []string{"claude", "--session-id", id}}}
	s, ok := DetectManualSession("claude", procs)
	if !ok || s.ID != id || s.Binding != "argv-session" || s.Title != "child-default-title" || s.Usage.Model != "child-default-model" {
		t.Fatalf("default config must remain the child HOME/.claude: %+v %v", s, ok)
	}
}

func TestProcessClassifierCacheInvalidationAndPrecedence(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("LOOM_CLI_PATH", filepath.Join(base, "bin"))
	t.Setenv("PATH", filepath.Join(base, "bin"))

	cfgPath, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	// Configured profile overrides catalog default ("claude" -> "codex") and adds custom wrapper.
	writeCfg := func(profiles []model.Profile) {
		t.Helper()
		b, err := json.Marshal(map[string]any{"profiles": profiles})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg([]model.Profile{
		{Name: "Override Claude", Command: "claude", Engine: "codex"},
		{Name: "Custom Wrap", Command: "aaaa-wrap", Engine: "claude"},
	})

	c1 := NewProcessClassifier()
	if got := c1.engine("claude"); got != "codex" {
		t.Fatalf("configured profile did not override catalog default: got %q, want codex", got)
	}
	if got := c1.engine("aaaa-wrap"); got != "claude" {
		t.Fatalf("configured custom wrapper: got %q, want claude", got)
	}
	if got := c1.engine("codex"); got != "codex" {
		t.Fatalf("catalog default codex: got %q, want codex", got)
	}
	for _, bad := range []string{"", "   ", ".", "/"} {
		if got := c1.engine(bad); got != "" {
			t.Fatalf("engine(%q) = %q, want empty", bad, got)
		}
		if got := UnmanagedEngine(bad); got != "" {
			t.Fatalf("UnmanagedEngine(%q) = %q, want empty", bad, got)
		}
	}
	if got := UnmanagedEngine("aaaa-wrap"); got != "claude" {
		t.Fatalf("UnmanagedEngine(aaaa-wrap) = %q, want claude", got)
	}

	// Second call hits cache and returns the same immutable map.
	c2 := NewProcessClassifier()
	if reflect.ValueOf(c1.commands).Pointer() != reflect.ValueOf(c2.commands).Pointer() {
		t.Fatal("second NewProcessClassifier did not hit classifierCache")
	}

	// Same-inode, same-size, same-mtime edit invalidates via taskMetaStamp ctime.
	// Sleep past one coarse kernel timer tick so ctime advances deterministically.
	time.Sleep(15 * time.Millisecond)
	before, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.ReplaceAll(raw, []byte(`"aaaa-wrap"`), []byte(`"bbbb-wrap"`))
	if bytes.Equal(raw, updated) || len(updated) != len(raw) {
		t.Fatal("fixture did not make a same-size config edit")
	}
	if err := os.WriteFile(cfgPath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cfgPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	c3 := NewProcessClassifier()
	if c3.engine("aaaa-wrap") != "" || c3.engine("bbbb-wrap") != "claude" {
		t.Fatalf("in-place config edit not observed: aaaa=%q bbbb=%q", c3.engine("aaaa-wrap"), c3.engine("bbbb-wrap"))
	}

	// Deleting config.json invalidates and restores catalog defaults.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	c4 := NewProcessClassifier()
	if c4.engine("claude") != "claude" || c4.engine("bbbb-wrap") != "" {
		t.Fatalf("config delete not observed: claude=%q bbbb=%q", c4.engine("claude"), c4.engine("bbbb-wrap"))
	}

	// Changing detected CLIs' Links invalidates classifierCache via classifierCLIEqual.
	cachePath, err := cliCachePath()
	if err != nil {
		t.Fatal(err)
	}
	key := cliDetectionKey(CLIDirs(), cachePath, aliasHints())
	detector.Lock()
	detector.key = key
	detector.clis = []CLI{{Name: "Wrap", Command: "wrap-cli", Engine: "claude", Links: []string{"link-one"}}}
	detector.Unlock()
	c5 := NewProcessClassifier()
	if c5.engine("link-one") != "claude" {
		t.Fatalf("detected link-one = %q, want claude", c5.engine("link-one"))
	}
	detector.Lock()
	detector.clis = []CLI{{Name: "Wrap", Command: "wrap-cli", Engine: "claude", Links: []string{"link-two"}}}
	detector.Unlock()
	c6 := NewProcessClassifier()
	if c6.engine("link-one") != "" || c6.engine("link-two") != "claude" {
		t.Fatalf("Links change not observed: link-one=%q link-two=%q", c6.engine("link-one"), c6.engine("link-two"))
	}

	// Changing PATH invalidates cache.
	t.Setenv("PATH", filepath.Join(base, "other-bin"))
	c7 := NewProcessClassifier()
	if reflect.ValueOf(c6.commands).Pointer() == reflect.ValueOf(c7.commands).Pointer() {
		t.Fatal("PATH change did not invalidate classifierCache")
	}
}

func TestManualUsageDeltaAndCodexAtomicity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Claude: delta append, unterminated trailing line, and in-place O_TRUNC rewrite-larger.
	claudePath := filepath.Join(dir, "claude-delta.jsonl")
	writeLines(t, claudePath,
		object{"type": "user", "sessionId": "s1", "cwd": dir, "message": object{"content": "hi"}},
		object{"type": "assistant", "timestamp": "2026-11-01T00:00:01Z",
			"message": object{"model": "claude-opus-4", "usage": object{"input_tokens": 100.0, "output_tokens": 10.0}}},
	)
	u, ok := manualUsage("claude", claudePath)
	if !ok || u.Model != "claude-opus-4" || u.Context != 100 {
		t.Fatalf("initial claude usage = %+v %v", u, ok)
	}
	appendText := func(path, text string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(text); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Non-usage + synthetic lines must keep prior model & context.
	appendText(claudePath, `{"type":"progress","data":"tick"}`+"\n"+
		`{"type":"assistant","timestamp":"2026-11-01T00:00:02Z","message":{"model":"<synthetic>","usage":{"input_tokens":0}}}`+"\n")
	if u, ok := manualUsage("claude", claudePath); !ok || u.Model != "claude-opus-4" || u.Context != 100 {
		t.Fatalf("delta non-usage/synthetic lost prior state: %+v %v", u, ok)
	}
	// Unterminated partial line at EOF must not advance usageOffset past the last '\n'.
	appendText(claudePath, `{"type":"assistant","timestamp":"2026-11-01T00:00:03Z","message":{"model":"claude-sonnet-4","usage":{"input_tokens":250`)
	if u, ok := manualUsage("claude", claudePath); !ok || u.Model != "claude-opus-4" || u.Context != 100 {
		t.Fatalf("unterminated line corrupted usage: %+v %v", u, ok)
	}
	// Finishing the line completes the record on the next delta read.
	appendText(claudePath, `}}}`+"\n")
	if u, ok := manualUsage("claude", claudePath); !ok || u.Model != "claude-sonnet-4" || u.Context != 250 {
		t.Fatalf("completed partial line = %+v %v, want sonnet/250", u, ok)
	}
	// In-place O_TRUNC rewrite-larger on the SAME inode: anchor mismatch forces fallback.
	beforeInfo, err := os.Stat(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := `{"type":"user","sessionId":"s1","cwd":"` + dir + `","padding":"` + strings.Repeat("p", 512) + `"}` + "\n" +
		`{"type":"assistant","timestamp":"2026-11-01T00:00:04Z","message":{"model":"claude-haiku-4","usage":{"input_tokens":999}}}` + "\n"
	if err := os.WriteFile(claudePath, []byte(rewritten), 0600); err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(claudePath)
	if err != nil || !os.SameFile(beforeInfo, afterInfo) || afterInfo.Size() <= beforeInfo.Size() {
		t.Fatalf("fixture did not rewrite larger on same inode: before=%d after=%d", beforeInfo.Size(), afterInfo.Size())
	}
	if u, ok := manualUsage("claude", claudePath); !ok || u.Model != "claude-haiku-4" || u.Context != 999 {
		t.Fatalf("same-inode O_TRUNC rewrite-larger = %+v %v, want haiku/999", u, ok)
	}

	// Codex: *float64 zero-vs-null semantics and atomic Telemetry+Cache clearing.
	codexPath := filepath.Join(dir, "codex-delta.jsonl")
	writeLines(t, codexPath,
		object{"type": "session_meta", "payload": object{"id": "c-atom", "cwd": dir}},
		object{"type": "turn_context", "payload": object{"model": "gpt-5"}},
		object{"type": "event_msg", "timestamp": "2026-11-01T00:00:01Z", "payload": object{
			"type": "token_count",
			"info": object{
				"last_token_usage":     object{"total_tokens": 500.0},
				"model_context_window": 128000.0,
				"total_token_usage":    object{"input_tokens": 1000.0, "cached_input_tokens": 600.0, "output_tokens": 100.0},
			},
		}},
	)
	u1, ok1 := manualUsage("codex", codexPath)
	if !ok1 || u1.Model != "gpt-5" || u1.Context != 500 || u1.Window != 128000 || u1.Telemetry == nil || u1.Cache == nil || u1.Cache.HitRatio != 0.6 {
		t.Fatalf("initial codex usage = %+v %v", u1, ok1)
	}
	prevTelemetry := *u1.Telemetry
	prevCache := *u1.Cache

	// Append newer token_count with total_tokens=0 (explicit 0), null window (absent),
	// and total_token_usage lacking cached_input_tokens (must clear Cache to nil!).
	appendText(codexPath, `{"type":"event_msg","timestamp":"2026-11-01T00:00:02Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":0},"model_context_window":null,"total_token_usage":{"input_tokens":2000,"output_tokens":200}}}}`+"\n")
	u2, ok2 := manualUsage("codex", codexPath)
	if !ok2 || u2.Context != 0 || u2.Window != 128000 || u2.Telemetry == nil || u2.Telemetry.InputTokens != 2000 || u2.Cache != nil {
		t.Fatalf("codex delta atomic clear = %+v %v", u2, ok2)
	}
	// Earlier snapshot pointers must not have been mutated in place.
	if *u1.Telemetry != prevTelemetry || *u1.Cache != prevCache {
		t.Fatal("delta update mutated previous Telemetry/Cache structs in place")
	}

	// Explicit cached_input_tokens: 0 sets Cache with Observed=true and HitRatio=0.
	appendText(codexPath, `{"type":"event_msg","timestamp":"2026-11-01T00:00:03Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3000,"cached_input_tokens":0,"output_tokens":300}}}}`+"\n")
	u3, ok3 := manualUsage("codex", codexPath)
	if !ok3 || u3.Cache == nil || !u3.Cache.Observed || u3.Cache.HitRatio != 0 {
		t.Fatalf("explicit cached_input_tokens=0 = %+v %v", u3, ok3)
	}
}

func TestClaudeTranscriptCWDsProbesAndFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pad := strings.Repeat("x", 10<<10)

	// 1. Small file (< 16 KiB).
	small := filepath.Join(dir, "small.jsonl")
	writeLines(t, small,
		object{"type": "user", "sessionId": "s-small", "cwd": "/head"},
		object{"type": "assistant", "cwd": "/tail"},
	)
	if id, head, tail, ok := claudeTranscriptCWDs(small); !ok || id != "s-small" || head != "/head" || tail != "/tail" {
		t.Fatalf("small = id=%q head=%q tail=%q ok=%v", id, head, tail, ok)
	}

	// 2. Large file (> 512 KiB) with id/headCWD beyond 16 KiB (within 256 KiB) and tailCWD in last 16 KiB.
	midHead := filepath.Join(dir, "mid-head.jsonl")
	var b strings.Builder
	for range 3 { // 30 KiB padding before sessionId/cwd
		b.WriteString(`{"type":"progress","data":"` + pad + `"}` + "\n")
	}
	b.WriteString(`{"type":"user","sessionId":"s-mid","cwd":"/head-mid"}` + "\n")
	for range 55 { // > 550 KiB body
		b.WriteString(`{"type":"progress","data":"` + pad + `"}` + "\n")
	}
	b.WriteString(`{"type":"assistant","cwd":"/tail-mid"}` + "\n")
	if err := os.WriteFile(midHead, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if id, head, tail, ok := claudeTranscriptCWDs(midHead); !ok || id != "s-mid" || head != "/head-mid" || tail != "/tail-mid" {
		t.Fatalf("midHead = id=%q head=%q tail=%q ok=%v", id, head, tail, ok)
	}

	// 3. Large file (> 512 KiB) where tail 256 KiB has NO cwd at all, while head
	// has a second cwd past 16 KiB (at ~40 KiB, within 256 KiB): fallback must
	// reverse-scan full 256 KiB head and return the later head cwd as tailCWD.
	noTailCWD := filepath.Join(dir, "no-tail-cwd.jsonl")
	b.Reset()
	b.WriteString(`{"type":"user","sessionId":"s-fallback","cwd":"/head-initial"}` + "\n")
	for range 3 { // push second cwd past 16 KiB probe
		b.WriteString(`{"type":"progress","data":"` + pad + `"}` + "\n")
	}
	b.WriteString(`{"type":"assistant","cwd":"/head-later"}` + "\n")
	for range 55 { // > 550 KiB without any cwd
		b.WriteString(`{"type":"progress","data":"` + pad + `"}` + "\n")
	}
	if err := os.WriteFile(noTailCWD, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if id, head, tail, ok := claudeTranscriptCWDs(noTailCWD); !ok || id != "s-fallback" || head != "/head-initial" || tail != "/head-later" {
		t.Fatalf("noTailCWD fallback = id=%q head=%q tail=%q ok=%v", id, head, tail, ok)
	}

	// The new ID of a fork can be the only identity field in the tail.
	b.WriteString(`{"type":"ai-title","sessionId":"fork"}` + "\n")
	fork := filepath.Join(dir, "fork.jsonl")
	if err := os.WriteFile(fork, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if id, head, tail, ok := claudeTranscriptCWDs(fork); !ok || id != "fork" || head != "/head-initial" || tail != "/head-later" {
		t.Fatalf("fork inherited source ID: id=%q head=%q tail=%q ok=%v", id, head, tail, ok)
	}

	// The newest cwd can be in the small probe while the new ID lies
	// in the wider tail window, before a large progress event.
	b.WriteString(`{"type":"progress","data":"` + pad + pad + `"}` + "\n")
	b.WriteString(`{"type":"assistant","cwd":"/after-fork"}` + "\n")
	if err := os.WriteFile(fork, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if id, head, tail, ok := claudeTranscriptCWDs(fork); !ok || id != "fork" || head != "/head-initial" || tail != "/after-fork" {
		t.Fatalf("fork ID outside small tail: id=%q head=%q tail=%q ok=%v", id, head, tail, ok)
	}
}

func TestManualClaudeProcessRecordDerivesCanonicalTranscriptPath(t *testing.T) {
	if isolate(t) {
		return
	}
	cwd, config := t.TempDir(), t.TempDir()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+config)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	start := procid.Start(pid)
	const freshSID = "22222222-3333-4444-8555-666666666666"

	// Write sessions/<pid>.json for a fresh/post-/clear session whose .jsonl does
	// not exist on disk yet.
	sessPath := filepath.Join(config, "sessions", fmt.Sprint(pid)+".json")
	if err := os.MkdirAll(filepath.Dir(sessPath), 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"pid":       pid,
		"procStart": claudeRecordStart(t, pid),
		"sessionId": freshSID,
		"cwd":       cwd,
		"status":    "idle",
	})
	if err := os.WriteFile(sessPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	procs := []ForegroundProcess{{PID: pid, Start: start, Name: "claude", Argv: []string{"claude"}}}
	s, ok := BindManualSession("claude", procs)
	wantPath := ClaudeTranscriptPath(config, cwd, freshSID)
	if !ok || s.ID != freshSID || s.Binding != "process-session-file" || s.Transcript != wantPath {
		t.Fatalf("fresh process-session-file must derive canonical path: got %+v ok=%v wantPath=%q", s, ok, wantPath)
	}
	if _, err := os.Stat(s.Transcript); !os.IsNotExist(err) {
		t.Fatalf("derived path should not yet exist on disk: %v", err)
	}

	// Contrast: argv-session without sessions/<pid>.json still requires an
	// existing verified transcript file on disk.
	if err := os.Remove(sessPath); err != nil {
		t.Fatal(err)
	}
	procs[0].Argv = []string{"claude", "--session-id", freshSID}
	if got, ok := BindManualSession("claude", procs); ok {
		t.Fatalf("argv-session with missing transcript must stay unbound: %+v", got)
	}
}

func TestManualSessionEffortExtraction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	claudePath := filepath.Join(dir, "claude-effort.jsonl")
	writeLines(t, claudePath,
		object{"type": "assistant", "timestamp": "2026-12-08T01:00:00Z", "effort": "high", "message": object{"model": "claude-sonnet-5-5", "usage": object{"input_tokens": 100}}},
	)
	cs := EnrichManualSession(ManualSession{Engine: "claude", ID: "c1", Transcript: claudePath}, true)
	if cs.Effort != "high" || cs.Usage.Model != "claude-sonnet-5-5" {
		t.Fatalf("initial claude effort = %q model = %q", cs.Effort, cs.Usage.Model)
	}
	f, err := os.OpenFile(claudePath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"system","subtype":"local_command","timestamp":"2026-12-08T01:01:00Z","content":"<local-command-stdout>Set effort level to max</local-command-stdout>"}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	cs = EnrichManualSession(ManualSession{Engine: "claude", ID: "c1", Transcript: claudePath}, true)
	if cs.Effort != "max" {
		t.Fatalf("delta claude effort = %q, want max", cs.Effort)
	}

	codexPath := filepath.Join(dir, "codex-effort.jsonl")
	writeLines(t, codexPath,
		object{"type": "turn_context", "timestamp": "2026-12-08T02:00:00Z", "payload": object{"model": "gpt-6.1-sol", "reasoning_effort": "medium"}},
		object{"type": "event_msg", "timestamp": "2026-12-08T02:00:01Z", "payload": object{"type": "token_count", "info": object{"last_token_usage": object{"total_tokens": 120}, "model_context_window": 128000}}},
	)
	xs := EnrichManualSession(ManualSession{Engine: "codex", ID: "x1", Transcript: codexPath}, true)
	if xs.Effort != "medium" || xs.Usage.Model != "gpt-6.1-sol" {
		t.Fatalf("initial codex effort = %q model = %q", xs.Effort, xs.Usage.Model)
	}
	xf, err := os.OpenFile(codexPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := xf.WriteString(`{"type":"event_msg","timestamp":"2026-12-08T02:01:00Z","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-astra","effort":"xhigh"}}}` + "\n"); err != nil {
		xf.Close()
		t.Fatal(err)
	}
	xf.Close()
	xs = EnrichManualSession(ManualSession{Engine: "codex", ID: "x1", Transcript: codexPath}, true)
	if xs.Effort != "xhigh" || xs.Usage.Model != "gpt-6-astra" {
		t.Fatalf("delta codex effort = %q model = %q", xs.Effort, xs.Usage.Model)
	}

	// Cold-read regression: effort set earlier in the tail must not be dropped
	// when a newer assistant / model-only record already fills model + context.
	claudeColdPath := filepath.Join(dir, "claude-effort-cold.jsonl")
	writeLines(t, claudeColdPath,
		object{"type": "system", "subtype": "local_command", "timestamp": "2026-12-08T03:00:00Z", "content": "<local-command-stdout>Set effort level to max</local-command-stdout>"},
		object{"type": "assistant", "timestamp": "2026-12-08T03:00:05Z", "message": object{"model": "claude-opus-5-5", "usage": object{"input_tokens": 200}}},
	)
	csCold := EnrichManualSession(ManualSession{Engine: "claude", ID: "c-cold", Transcript: claudeColdPath}, true)
	if csCold.Effort != "max" || csCold.Usage.Model != "claude-opus-5-5" {
		t.Fatalf("cold claude effort = %q model = %q, want max / claude-opus-5-5", csCold.Effort, csCold.Usage.Model)
	}

	codexColdPath := filepath.Join(dir, "codex-effort-cold.jsonl")
	writeLines(t, codexColdPath,
		object{"type": "turn_context", "timestamp": "2026-12-08T03:00:00Z", "payload": object{"model": "gpt-6.1-sol", "reasoning_effort": "high"}},
		object{"type": "event_msg", "timestamp": "2026-12-08T03:00:01Z", "payload": object{"type": "thread_settings_applied", "thread_settings": object{"model": "gpt-6-astra"}}},
		object{"type": "event_msg", "timestamp": "2026-12-08T03:00:02Z", "payload": object{"type": "token_count", "info": object{"last_token_usage": object{"total_tokens": 120}, "model_context_window": 128000, "total_token_usage": object{"input_tokens": 120}}}},
	)
	xsCold := EnrichManualSession(ManualSession{Engine: "codex", ID: "x-cold", Transcript: codexColdPath}, true)
	if xsCold.Effort != "high" || xsCold.Usage.Model != "gpt-6-astra" {
		t.Fatalf("cold codex effort = %q model = %q, want high / gpt-6-astra", xsCold.Effort, xsCold.Usage.Model)
	}
}

func TestManualClaudeRegistryDoesNotReopenRejectedRecords(t *testing.T) {
	if isolate(t) {
		return
	}
	const id = "11111111-2222-4333-8444-555555555555"
	root, config := t.TempDir(), t.TempDir()
	cwd := filepath.Join(root, "a", "b", "repo")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	pid := manualConfigProcess(t, cwd, config, "")
	writeLines(t, filepath.Join(config, "sessions", fmt.Sprint(pid)+".json"),
		object{"pid": pid, "procStart": claudeRecordStart(t, pid), "sessionId": id, "cwd": cwd})
	procs := []ForegroundProcess{{PID: pid, Start: procid.Start(pid), Name: "claude"}}
	expected := filepath.Join(config, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	check := func(want string) {
		t.Helper()
		s, ok := DetectManualSession("claude", procs)
		if !ok || s.ID != id || s.Binding != "process-session-file" || s.Transcript != want || s.Title == "foreign" {
			t.Fatalf("registration bound %+v, ok=%t, want path %q", s, ok, want)
		}
	}
	write := func(dir, actualID string) {
		writeLines(t, filepath.Join(config, "projects", ClaudeProjectPath(dir), id+".jsonl"),
			object{"type": "user", "sessionId": actualID, "cwd": dir},
			object{"type": "custom-title", "sessionId": actualID, "customTitle": "foreign"})
	}
	write(filepath.Join(root, "other", "repo"), id)
	check(expected) // the registered transcript has not been created
	writeLines(t, expected, object{"type": "system", "subtype": "local_command", "content": "<local-command-stdout>Set model to Sonnet</local-command-stdout>"})
	check(expected)
	writeLines(t, expected, object{"type": "system", "subtype": "local_command", "sessionId": "different"})
	check("")
	writeLines(t, expected, object{"type": "assistant", "message": object{"role": "assistant"}, "cwd": root})
	check("")
	writeLines(t, expected, object{"type": "user", "message": object{"content": "unidentified"}})
	check("")
	collision := filepath.Join(root, "a-b", "repo")
	if ClaudeProjectPath(collision) != ClaudeProjectPath(cwd) {
		t.Fatal("fixture needs colliding project paths")
	}
	write(collision, id)
	check("")
	write(cwd, "another-id")
	check("")
	manualTranscript(t, config, cwd, id)
	check(expected)
}

func TestManualClaudeDescriptorsDisagreeWithRegistration(t *testing.T) {
	if isolate(t) {
		return
	}
	const id = "11111111-2222-4333-8444-555555555555"
	cwd, config := t.TempDir(), t.TempDir()
	a := manualTranscript(t, config, cwd, id)
	b := manualTranscript(t, t.TempDir(), cwd, id)
	alias := filepath.Join(t.TempDir(), "alias.jsonl")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	pid := manualConfigProcess(t, cwd, config, "")
	start := procid.Start(pid)
	writeLines(t, filepath.Join(config, "sessions", fmt.Sprint(pid)+".json"),
		object{"pid": pid, "procStart": claudeRecordStart(t, pid), "sessionId": id, "cwd": cwd})
	old := observeProcessFDs
	t.Cleanup(func() { observeProcessFDs = old })
	procs := []ForegroundProcess{{PID: pid, Start: start, Name: "claude"}}
	for _, files := range [][]string{{a, alias}, {alias, a}, {a, b}, {b, a}, {b}} {
		observeProcessFDs = func(int) (string, string, []string, bool, bool) {
			return start, cwd, files, true, true
		}
		s, ok, degraded := BindManualSessionProbe("claude", procs)
		if degraded || ok != (len(files) == 2 && sameFile(files[0], files[1])) || ok && !sameFile(s.Transcript, a) {
			t.Fatalf("files %q bound %q, ok=%t degraded=%t", files, s.Transcript, ok, degraded)
		}
	}
}

func TestManualCodexArgvRequiresUniqueRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	const id = "11111111-2222-4333-8444-555555555555"
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	rollout := func(day, recordID, dir string) string {
		path := filepath.Join(home, "sessions", "2026", "12", day, "rollout-"+id+".jsonl")
		writeLines(t, path, native("session_meta", object{"id": recordID, "cwd": dir}, 1))
		return path
	}
	a := rollout("01", id, cwd)
	rollout("02", id, cwd)
	pid := manualConfigProcess(t, cwd, "", home)
	procs := []ForegroundProcess{{PID: pid, Start: procid.Start(pid), Name: "codex", Argv: []string{"codex", "resume", id}}}
	if s, ok := BindManualSession("codex", procs); ok {
		t.Fatalf("chose a copy without file evidence: %+v", s)
	}
	rollout("02", id, t.TempDir())
	rollout("03", "wrong-id", cwd)
	if s, ok := BindManualSession("codex", procs); !ok || s.Binding != "argv-session" || !sameFile(a, s.Transcript) {
		t.Fatalf("unique matching root = %+v, %v", s, ok)
	}
}

func TestNativeTranscriptCWDThroughParentOfLink(t *testing.T) {
	home, local, other := t.TempDir(), t.TempDir(), t.TempDir()
	child := filepath.Join(other, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(local, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	cwd := link + "/.."
	const id = "original"
	claude := filepath.Join(home, "projects", ClaudeProjectPath(local), id+".jsonl")
	writeLines(t, claude, object{"sessionId": id, "cwd": cwd, "type": "user"})
	codex := Binding{SessionID: id, Transcript: filepath.Join(home, "sessions", "rollout-"+id+".jsonl")}
	writeLines(t, codex.Transcript, native("session_meta", object{"id": id, "cwd": cwd}, 1))
	for dir, want := range map[string]bool{local: false, other: true} {
		if got := verifyClaudeTranscript(claude, id, dir); got != want {
			t.Errorf("Claude used lexical cwd: matched %s = %t, want %t", dir, got, want)
		}
		if got := CodexRootBinding(home, dir, codex).SessionID == id; got != want {
			t.Errorf("Codex used lexical cwd: matched %s = %t, want %t", dir, got, want)
		}
	}
}

func TestManualProcessHomeThroughParentOfLink(t *testing.T) {
	if isolate(t) {
		return
	}
	const id = "11111111-2222-4333-8444-555555555555"
	cwd, target := t.TempDir(), t.TempDir()
	child := filepath.Join(target, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(cwd, "link")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cwd, target} {
		home := filepath.Join(dir, "config")
		manualConfigTranscript(t, home, cwd, id, "title", "model")
		writeLines(t, filepath.Join(home, "sessions", "2026", "12", "01", "rollout-"+id+".jsonl"),
			native("session_meta", object{"id": id, "cwd": cwd}, 1))
	}
	for _, spelling := range []string{"link/../config", cwd + "/link/../config"} {
		t.Setenv("CODEX_HOME", spelling)
		pid := manualConfigProcess(t, cwd, spelling, cwd)
		for _, engine := range []string{"claude", "codex"} {
			flag := "--resume"
			if engine == "codex" {
				flag = "resume"
			}
			p := ForegroundProcess{PID: pid, Start: procid.Start(pid), Name: engine, Argv: []string{engine, flag, id}}
			s, ok := BindManualSession(engine, []ForegroundProcess{p})
			if !ok || s.ID != id || !paths.SameDir(s.NativeHome(), filepath.Join(target, "config")) {
				t.Errorf("%s bound a different home for %q: %q, ok=%t", engine, spelling, s.Transcript, ok)
			}
		}
	}
}

func TestManualClaudeEnrichmentIgnoresSidechainAPIErrorAndSynthetic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rootAt := time.Date(2026, 12, 18, 10, 0, 1, 0, time.UTC)

	rootRecords := []any{
		object{"type": "user", "sessionId": "c-root", "cwd": dir, "timestamp": "2026-12-18T10:00:00Z", "message": object{"role": "user", "content": "implement fix"}},
		object{"type": "ai-title", "timestamp": "2026-12-18T10:00:00.5Z", "aiTitle": "Root AI Title"},
		object{"type": "assistant", "timestamp": rootAt.Format(time.RFC3339Nano), "effort": "high",
			"message": object{"role": "assistant", "model": "claude-opus-4-6",
				"usage": object{"input_tokens": 100000.0, "cache_creation_input_tokens": 20000.0, "cache_read_input_tokens": 40000.0}}},
	}
	poisonRecords := []any{
		// (a) sidechain and parent_tool_use_id assistant & local_command records
		object{"type": "assistant", "isSidechain": true, "timestamp": "2026-12-18T10:00:02Z", "effort": "low",
			"message": object{"role": "assistant", "model": "claude-haiku-4-5", "usage": object{"input_tokens": 4000.0}}},
		object{"type": "assistant", "parent_tool_use_id": "toolu_1", "timestamp": "2026-12-18T10:00:03Z", "effort": "medium",
			"message": object{"role": "assistant", "model": "claude-sonnet-4-6", "usage": object{"input_tokens": 8000.0}}},
		object{"type": "system", "subtype": "local_command", "isSidechain": true, "timestamp": "2026-12-18T10:00:04Z",
			"content": "<local-command-stdout>Set effort level to low</local-command-stdout>"},
		object{"type": "user", "parent_tool_use_id": "toolu_1", "timestamp": "2026-12-18T10:00:05Z",
			"message": object{"role": "user", "content": "<local-command-stdout>Set effort level to low</local-command-stdout>"}},
		// (b) isApiErrorMessage:true records (both <synthetic> and non-synthetic model)
		object{"type": "assistant", "isApiErrorMessage": true, "timestamp": "2026-12-18T10:00:06Z", "effort": "low",
			"message": object{"role": "assistant", "model": "<synthetic>", "usage": object{"input_tokens": 111.0}}},
		object{"type": "assistant", "isApiErrorMessage": true, "timestamp": "2026-12-18T10:00:07Z", "effort": "low",
			"message": object{"role": "assistant", "model": "claude-sonnet-4-6", "usage": object{"input_tokens": 222.0}}},
		// (c) non-error model:"<synthetic>" record with non-zero usage and effort
		object{"type": "assistant", "timestamp": "2026-12-18T10:00:08Z", "effort": "low",
			"message": object{"role": "assistant", "model": "<synthetic>", "usage": object{"input_tokens": 333.0}}},
		// (d) sidechain custom-title, ai-title, and summary records
		object{"type": "custom-title", "isSidechain": true, "timestamp": "2026-12-18T10:00:09Z", "customTitle": "Sidechain Custom"},
		object{"type": "ai-title", "parent_tool_use_id": "toolu_1", "timestamp": "2026-12-18T10:00:10Z", "aiTitle": "Subagent AI"},
		object{"type": "summary", "isSidechain": true, "timestamp": "2026-12-18T10:00:11Z", "summary": "Sidechain Summary"},
		// (e) sidechain system/compact_boundary records
		object{"type": "system", "subtype": "compact_boundary", "isSidechain": true, "timestamp": "2026-12-18T10:00:12Z"},
		object{"type": "system", "subtype": "compact_boundary", "parent_tool_use_id": "toolu_1", "timestamp": "2026-12-18T10:00:13Z"},
	}

	assertUnpoisoned := func(t *testing.T, label string, s ManualSession) {
		t.Helper()
		if !s.HasUsage || s.Usage.Model != "claude-opus-4-6" || s.Usage.Context != 160000 || !s.Usage.At.Equal(rootAt) ||
			s.Effort != "high" || s.Usage.Compactions != 0 || s.Title != "Root AI Title" || s.TitleManual {
			t.Fatalf("%s poisoned: model=%q context=%d at=%v effort=%q compactions=%d title=%q manual=%t hasUsage=%t",
				label, s.Usage.Model, s.Usage.Context, s.Usage.At, s.Effort, s.Usage.Compactions, s.Title, s.TitleManual, s.HasUsage)
		}
	}

	// Cold read with all poison records already present.
	coldPath := filepath.Join(dir, "cold.jsonl")
	all := append(append([]any{}, rootRecords...), poisonRecords...)
	writeLines(t, coldPath, all...)
	cold := EnrichManualSession(ManualSession{Engine: "claude", ID: "c-cold", Transcript: coldPath}, true)
	assertUnpoisoned(t, "cold EnrichManualSession", cold)

	rawAll, err := os.ReadFile(coldPath)
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := usageFromRecords("claude", rawAll); !ok || u.Model != "claude-opus-4-6" || u.Context != 160000 || !u.At.Equal(rootAt) {
		t.Fatalf("usageFromRecords poisoned: %+v ok=%t", u, ok)
	}
	if got := manualClaudeTitle(coldPath); got != "Root AI Title" {
		t.Fatalf("manualClaudeTitle = %q, want %q", got, "Root AI Title")
	}

	// Incremental delta append: read clean root first, then append poison records.
	deltaPath := filepath.Join(dir, "delta.jsonl")
	writeLines(t, deltaPath, rootRecords...)
	initial := EnrichManualSession(ManualSession{Engine: "claude", ID: "c-delta", Transcript: deltaPath}, true)
	assertUnpoisoned(t, "initial delta EnrichManualSession", initial)

	f, err := os.OpenFile(deltaPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, rec := range poisonRecords {
		if err := enc.Encode(rec); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	afterDelta := EnrichManualSession(ManualSession{Engine: "claude", ID: "c-delta", Transcript: deltaPath}, true)
	assertUnpoisoned(t, "after-append EnrichManualSession", afterDelta)

	// A genuine root custom-title and root compact_boundary appended later still apply.
	f, err = os.OpenFile(deltaPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	enc = json.NewEncoder(f)
	for _, rec := range []any{
		object{"type": "custom-title", "timestamp": "2026-12-18T10:00:14Z", "customTitle": "Root Manual Title"},
		object{"type": "system", "subtype": "compact_boundary", "timestamp": "2026-12-18T10:00:15Z"},
	} {
		if err := enc.Encode(rec); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	final := EnrichManualSession(ManualSession{Engine: "claude", ID: "c-delta", Transcript: deltaPath}, true)
	if final.Title != "Root Manual Title" || !final.TitleManual || final.Usage.Compactions != 1 ||
		final.Usage.Model != "claude-opus-4-6" || final.Usage.Context != 160000 || final.Effort != "high" {
		t.Fatalf("final root update = %+v", final)
	}
}
