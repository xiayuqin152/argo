package providers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The event lines below are what the real CLIs wrote when run against a local
// stand-in for the model service (Claude Code 2.1.289 with --output-format
// stream-json --verbose, codex-cli 0.163 with exec --json), not what a reader
// of their documentation would guess.
const (
	claudeInit = `{"type":"system","subtype":"init","cwd":"/x","session_id":"s","tools":[],"model":"m"}` + "\n"
	claudePong = claudeInit + `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"pong"}]}}` + "\n" + `{"type":"result","subtype":"success","is_error":false,"api_error_status":null,"result":"pong","terminal_reason":"completed"}` + "\n"
	codexStart = `{"type":"thread.started","thread_id":"th"}` + "\n" + `{"type":"turn.started"}` + "\n"
	codexPong  = codexStart + `{"type":"turn.completed"}` + "\n"
)

// claudeRetry is one api_retry event; status is the JSON of error_status.
func claudeRetry(attempt int, status, kind string) string {
	return fmt.Sprintf(`{"type":"system","subtype":"api_retry","attempt":%d,"max_retries":10,"retry_delay_ms":554,"error_status":%s,"error":%q}`+"\n", attempt, status, kind)
}

func codexReconnect(n int, detail string) string {
	return fmt.Sprintf(`{"type":"error","message":"Reconnecting... %d/5 (%s)"}`+"\n", n, detail)
}

// hang is a CLI that goes on after what it printed; recordPid makes its pid
// say whether the check ended it.
const hang = `sleep 30`

func recordPid(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(string(b), "#!/bin/sh\n", "#!/bin/sh\necho $$ > \"$HOME/ping-pid\"\n", 1)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestPingCLIAnswersPong(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, claudePong, "", "", 0)
	res, err := PingCLI(context.Background(), "Claude Code")
	if err != nil || !res.OK || res.Kind != PingOK || res.Reply != "pong" || res.CLI != "Claude Code" || res.Ms < 0 || res.Error != "" {
		t.Fatalf("claude pong: %+v %v", res, err)
	}
	// No tools and no session left behind, and the stream a failing endpoint
	// shows its retries in.
	if got, want := recorded(t, rec, "args", 0), "--print\n--output-format\nstream-json\n--verbose\n--permission-mode\ndontAsk\n--no-session-persistence\n--tools\n\n"; got != want {
		t.Fatalf("claude args: %q, want %q", got, want)
	}
	if !strings.Contains(recorded(t, rec, "stdin", 0), "pong") {
		t.Fatal("the prompt was not sent on stdin")
	}
	fakeCLI(t, filepath.Join(dir, "codex"), rec, codexPong, "pong", "", 0)
	res, err = PingCLI(context.Background(), "codex")
	if err != nil || !res.OK || res.Kind != PingOK || res.Reply != "pong" {
		t.Fatalf("codex pong: %+v %v", res, err)
	}
	args := argList(t, rec, 1)
	for _, want := range []string{"--ephemeral", "read-only", "-o", "--json"} {
		if !slices.Contains(args, want) {
			t.Fatalf("codex args lack %s: %q", want, args)
		}
	}
	if _, err := PingCLI(context.Background(), "no-such-cli"); err == nil {
		t.Fatal("unknown CLI pinged")
	}
}

func TestPingCodexWithSymlinkedTempDir(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked-tmp")
	if err := os.Symlink(tmp, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", link)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "codex"), rec, codexPong, "pong", "", 0)
	res, err := PingCLI(context.Background(), "codex")
	if err != nil || !res.OK || res.Reply != "pong" {
		t.Fatalf("codex pong: %+v %v", res, err)
	}
	args := argList(t, rec, 0)
	o := slices.Index(args, "-o")
	if o < 0 || o+1 >= len(args) {
		t.Fatalf("codex args lack output path: %q", args)
	}
	if got := args[o+1]; filepath.Dir(filepath.Dir(got)) != tmp || filepath.Base(got) != "reply.txt" {
		t.Fatalf("codex -o = %q, want reply.txt in a ping directory under %q", got, tmp)
	}
}

// A check says what is wrong: the CLI that does not start, the credentials,
// the service, or a request the service refused. A CLI that retries a refused
// call (Claude ten times with growing delays, Codex five times) is stopped at
// the second retry, long before it would say so itself.
func TestPingCLIKinds(t *testing.T) {
	if isolate(t) {
		return
	}
	notLoggedIn := claudeInit + `{"type":"assistant","error":"authentication_failed","is_api_error_message":true}` + "\n" +
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":null,"terminal_reason":"api_error","result":"Not logged in · Please run /login"}` + "\n"
	for _, tc := range []struct {
		name, engine, out, sleep string
		code                     int
		kind                     string
		status                   int
		text                     string // what the error must carry
		fast                     bool   // stopped by the check: the CLI would have gone on for 30 s
		limit                    time.Duration
	}{
		{name: "claude not logged in", engine: "claude", out: notLoggedIn, code: 1, kind: PingAuth, text: "/login"},
		{name: "claude 401 retries", engine: "claude", out: claudeInit + claudeRetry(1, "401", "authentication_failed") + claudeRetry(2, "401", "authentication_failed"), sleep: hang, kind: PingAuth, status: 401, text: "重试 2 次", fast: true},
		{name: "claude 429 retries", engine: "claude", out: claudeInit + claudeRetry(1, "429", "rate_limit") + claudeRetry(2, "429", "rate_limit"), sleep: hang, kind: PingUpstream, status: 429, fast: true},
		{name: "claude 503 retries", engine: "claude", out: claudeInit + claudeRetry(1, "503", "server_error") + claudeRetry(2, "503", "server_error"), sleep: hang, kind: PingUpstream, status: 503, fast: true},
		{name: "claude connection refused", engine: "claude", out: claudeInit + claudeRetry(1, "null", "unknown") + claudeRetry(2, "null", "unknown"), sleep: hang, kind: PingUpstream, text: "没有连上模型服务", fast: true},
		{name: "claude unknown model", engine: "claude", code: 1, kind: PingFailed, status: 404, text: "selected model",
			out: claudeInit + `{"type":"result","subtype":"success","is_error":true,"api_error_status":404,"terminal_reason":"api_error","result":"There's an issue with the selected model (m). It may not exist or you may not have access to it."}` + "\n"},
		{name: "claude bad request", engine: "claude", code: 1, kind: PingFailed, status: 400, text: "bad request",
			out: claudeInit + `{"type":"result","subtype":"success","is_error":true,"api_error_status":400,"terminal_reason":"api_error","result":"API Error: 400 bad request"}` + "\n"},
		{name: "claude overloaded after its retries", engine: "claude", code: 1, kind: PingUpstream, status: 529,
			out: claudeInit + `{"type":"result","subtype":"success","is_error":true,"api_error_status":529,"terminal_reason":"api_error","result":"API Error: 529 overloaded"}` + "\n"},
		{name: "codex 401 reconnects", engine: "codex", sleep: hang, kind: PingAuth, status: 401, fast: true,
			out: codexStart + codexReconnect(1, "unexpected status 401 Unauthorized: invalid x-api-key, url: http://gw.test/v1/responses") + codexReconnect(2, "unexpected status 401 Unauthorized: invalid x-api-key, url: http://gw.test/v1/responses")},
		{name: "codex 503 reconnects", engine: "codex", sleep: hang, kind: PingUpstream, status: 503, fast: true,
			out: codexStart + codexReconnect(1, "unexpected status 503 Service Unavailable: x") + codexReconnect(2, "unexpected status 503 Service Unavailable: x")},
		{name: "codex 404 reconnects", engine: "codex", sleep: hang, kind: PingFailed, status: 404, fast: true,
			out: codexStart + codexReconnect(1, "unexpected status 404 Not Found: model: nope") + codexReconnect(2, "unexpected status 404 Not Found: model: nope")},
		{name: "codex waiting for network", engine: "codex", sleep: hang, kind: PingUpstream, fast: true,
			out: codexStart + strings.Repeat(`{"type":"error","message":"Reconnecting... waiting for network (Connection failed: error sending request)"}`+"\n", 2)},
		{name: "codex 429 ends", engine: "codex", code: 1, kind: PingUpstream, status: 429, text: "429",
			out: codexStart + `{"type":"error","message":"exceeded retry limit, last status: 429 Too Many Requests"}` + "\n" + `{"type":"turn.failed","error":{"message":"exceeded retry limit, last status: 429 Too Many Requests"}}` + "\n"},
		{name: "codex key missing", engine: "codex", code: 1, kind: PingAuth, text: "FAKE_KEY",
			out: codexStart + "{\"type\":\"error\",\"message\":\"Missing environment variable: `FAKE_KEY`.\"}\n" + "{\"type\":\"turn.failed\",\"error\":{\"message\":\"Missing environment variable: `FAKE_KEY`.\"}}\n"},
		{name: "codex bad request", engine: "codex", code: 1, kind: PingFailed, text: "invalid_request_error",
			out: codexStart + `{"type":"turn.failed","error":{"message":"{\"type\": \"error\", \"error\": {\"type\": \"invalid_request_error\", \"message\": \"bad request\"}}"}}` + "\n"},
		// The CLI itself: it exits without having asked the model anything.
		{name: "claude wrapper dies", engine: "claude", out: "", code: 127, kind: PingStart, text: "exit status 127"},
		{name: "codex answers nothing and exits 0", engine: "codex", out: "", code: 0, kind: PingFailed, text: "没有回复"},
		{name: "claude hangs", engine: "claude", out: claudeInit, sleep: hang, kind: PingTimeout, text: "超时", limit: 700 * time.Millisecond},
		// One failure is not yet the answer: the CLI may still get through.
		{name: "claude one retry then hangs", engine: "claude", out: claudeInit + claudeRetry(1, "503", "server_error"), sleep: hang, kind: PingUpstream, status: 503, text: "重试 1 次", limit: 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			rec := filepath.Join(dir, "rec")
			fakeCLI(t, filepath.Join(dir, tc.engine), rec, tc.out, "", tc.sleep, tc.code)
			recordPid(t, filepath.Join(dir, tc.engine))
			limit := tc.limit
			if limit == 0 {
				limit = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			start := time.Now()
			res, err := PingCLI(ctx, map[string]string{"claude": "Claude Code", "codex": "Codex"}[tc.engine])
			if err != nil {
				t.Fatal(err)
			}
			if res.Kind != tc.kind || res.Status != tc.status || res.OK || !strings.Contains(res.Error, tc.text) {
				t.Fatalf("%+v, want kind %s status %d error containing %q", res, tc.kind, tc.status, tc.text)
			}
			if tc.fast && ctx.Err() != nil {
				t.Fatalf("the check waited for the CLI instead of stopping it: %v", time.Since(start))
			}
			if tc.sleep != "" {
				b, err := os.ReadFile(filepath.Join(dir, "ping-pid"))
				if err != nil {
					t.Fatal(err)
				}
				pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
				if err := syscall.Kill(pid, 0); err == nil {
					t.Fatalf("the CLI (pid %d) was left running", pid)
				}
			}
		})
	}
}

// A wrapper whose output is its own words (a preflight that fails) is the CLI
// not starting, and the check shows what it said.
func TestPingCLIStartFailureShowsTheWrappersWords(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "claude"), `echo "wrapper: key file missing" >&2; exit 3`)
	res, err := PingCLI(context.Background(), "Claude Code")
	if err != nil || res.Kind != PingStart || !strings.Contains(res.Error, "wrapper: key file missing") || !strings.Contains(res.Error, "exit status 3") {
		t.Fatalf("stderr: %+v %v", res, err)
	}
	taskTestScript(t, filepath.Join(dir, "claude"), `echo "wrapper: not configured"; exit 3`)
	if res, err = PingCLI(context.Background(), "Claude Code"); err != nil || res.Kind != PingStart || !strings.Contains(res.Error, "wrapper: not configured") {
		t.Fatalf("stdout: %+v %v", res, err)
	}
	// Nothing named claude anywhere: the PATH is the test's directory alone.
	if err := os.Remove(filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if res, err = PingCLI(context.Background(), "Claude Code"); err != nil || res.Kind != PingStart || !strings.Contains(res.Error, "不在 PATH") {
		t.Fatalf("not installed: %+v %v", res, err)
	}
}

// The check starts a profile the way a task does: its own arguments, its
// declared native home, and a login shell for an alias.
func TestPingCLIStartsTheProfileLikeATask(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	home := filepath.Join(dir, "native")
	inherited := filepath.Join(dir, "inherited")
	t.Setenv("CLAUDE_CONFIG_DIR", inherited)
	record := `printf '%s\n' "$CLAUDE_CONFIG_DIR" "$@" > "$HOME/started"; cat > "$HOME/prompt"; printf '%s\n' '{"type":"result","is_error":false,"result":"pong"}'`
	taskTestScript(t, filepath.Join(dir, "fake-cc"), record)
	// An alias exists only in the login shell: this one has it as a function.
	shell := taskTestScript(t, filepath.Join(dir, "login-shell"), `account=$CLAUDE_CONFIG_DIR
cat >/dev/null
echo '{"type":"result","is_error":true,"result":"RC noise"}'
export CLAUDE_CONFIG_DIR="$HOME/rc"
fake_alias() { "`+filepath.Join(dir, "fake-cc")+`" "$account" "$@"; }
eval "$2"`)
	t.Setenv("SHELL", shell)
	config := `{"profiles":[
		{"name":"Fake CC","engine":"claude","command":"fake-cc","args":["--settings","x.json"],"native_home":"` + home + `"},
		{"name":"Fake Alias","engine":"claude","command":"fake_alias","alias":true},
		{"name":"Declared Alias","engine":"claude","command":"fake_alias","alias":true,"native_home":"` + home + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := PingCLI(context.Background(), "Fake CC")
	if err != nil || !res.OK {
		t.Fatalf("profile: %+v %v", res, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "started"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	if lines[0] != home || lines[1] != "--settings" || lines[2] != "x.json" || lines[3] != "--print" {
		t.Fatalf("started with native home %q and arguments %q", lines[0], lines[1:])
	}
	for name, want := range map[string]string{"Fake Alias": filepath.Join(dir, "rc") + "\n" + inherited, "Declared Alias": home + "\n" + home} {
		if err := os.Remove(filepath.Join(dir, "started")); err != nil {
			t.Fatal(err)
		}
		if res, err := PingCLI(context.Background(), name); err != nil || !res.OK {
			t.Fatalf("alias: %+v %v", res, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "started")); err != nil || !strings.HasPrefix(string(got), want+"\n") {
			t.Errorf("ping alias home for %s: got %q, want %q, %v", name, got, want, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "prompt")); err != nil || string(got) != pingPrompt {
			t.Errorf("ping prompt for %s: got %q, %v", name, got, err)
		}
	}
}

// Only Claude and Codex answer a prompt the way the check reads it.
func TestPingCLIRefusesOtherEngines(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "other-tool"), `exit 0`)
	config := `{"profiles":[{"name":"Other","engine":"other","command":"other-tool"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PingCLI(context.Background(), "Other"); err == nil || !strings.Contains(err.Error(), "not a Claude or Codex CLI") {
		t.Fatalf("other engine: %v", err)
	}
}
