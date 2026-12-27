package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
)

// claudeTrustQuickText is Claude Code 2.1.289's trust-screen sentence, as
// ptyd's matcher expects it (internal/ptyd/trust_match.go).
const claudeTrustQuickText = "Quick safety check: Is this a project you created or one you trust? (Like your own code, a well-known open source project, or work from your team). If not, take a moment to review what's in this folder first."

// fakeTrustCLI stands in for Claude Code's untrusted start: once
// its gate is released it draws the native trust screen (focus on 「No,
// exit」), moves the focus on Down, and on Enter shows the composer and
// writes projects[$HOME/trust-key].hasTrustDialogAccepted into ~/.claude.json
// (measured on 2.1.289: the repository root, ~0.1 s after Enter). ptyd's real
// trust observer answers it. With $HOME/no-dialog it starts like an already
// trusted directory: composer and a config rewrite, no screen.
func fakeTrustCLI(t *testing.T, e *env) *testisolate.Gate {
	t.Helper()
	fakeAgent(t, e)
	gate := testisolate.NewGate(t)
	// Claude wraps the sentence at a word, as the real screen does at 120 columns.
	quick := strings.ReplaceAll(strings.Replace(claudeTrustQuickText, " project, or", "\r\nproject, or", 1), "'", `'"'"'`)
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), `#!/bin/sh
trust() {
  printf '{"numStartups":3,"projects":{"%s":{"hasTrustDialogAccepted":true}}}\n' "$(cat "$HOME/trust-key")" > "$HOME/.claude.json.tmp"
  mv "$HOME/.claude.json.tmp" "$HOME/.claude.json"
}
screen() {
  printf '\033[2J\033[HAccessing workspace:\r\n\r\n%s\r\n\r\n%s\r\n\r\n' "$(pwd)" '`+quick+`'
  printf "Claude Code'll be able to read, edit, and execute files here.\r\n\r\nSecurity guide\r\n\r\n"
  printf '%s No, exit\r\n%s Yes, I trust this folder\r\n\r\nEnter to confirm · Esc to cancel\r\n' "$1" "$2"
}
stty -icanon -echo min 1
`+gate.Command()+` || exit $?
if [ -e "$HOME/no-dialog" ]; then
  printf '\033[2J\033[H? for shortcuts\r\n'; trust; exec sleep 60
fi
screen '❯' ' '
dd bs=3 count=1 >/dev/null 2>&1
screen ' ' '❯'
dd bs=1 count=1 >/dev/null 2>&1
printf '\033[2J\033[H? for shortcuts\r\n'
trust
exec sleep 60
`)
	old := trustWatchEvery
	trustWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { trustWatchEvery = old })
	return gate
}

// launchTrusting starts the fake Claude in cwd and returns its run.
func launchTrusting(t *testing.T, e *env, ws, cwd, key string) (run, term string) {
	t.Helper()
	write(t, filepath.Join(e.home, "trust-key"), key)
	var tv terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": cwd, "profile": "Fake CC", "cols": 120, "rows": 40}, &tv)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var cards []agentCard
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
		for _, c := range cards {
			if c.Terminal == tv.ID {
				return c.Run, tv.ID
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("agent card did not appear")
	return "", ""
}

func trustCard(t *testing.T, e *env, ws, run string) *trustCounts {
	t.Helper()
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	for _, c := range cards {
		if c.Run == run {
			return c.TrustNotice
		}
	}
	t.Fatalf("run %s not listed", run)
	return nil
}

// settleTrust waits until key is trusted in ~/.claude.json and the watch has
// had several ticks to see it.
func settleTrust(t *testing.T, e *env, key string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if trusted, err := readClaudeTrust(filepath.Join(e.home, ".claude.json")); err == nil && trusted[key] {
			time.Sleep(15 * trustWatchEvery)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the trust was not written")
}

func waitTrustCard(t *testing.T, e *env, ws, run string) *trustCounts {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if c := trustCard(t, e, ws, run); c != nil {
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("trust notice did not appear on the card")
	return nil
}

func writeProjectConfig(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, ".claude", "settings.json"), `{"hooks":{"PostToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"./scripts/after.sh"}]}]},"env":{"ANTHROPIC_BASE_URL":"https://gw.example"}}`)
	write(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers":{"db":{"command":"npx","args":["-y","db-mcp"]},"web":{"url":"https://mcp.example.com"}}}`)
}

// Argo confirmed (ptyd's observer answered the screen): one notice on the
// card, its detail, and 「查看」 clears it. Opening it while the run directory
// cannot be written fails visibly and a retry works, without temp files left.
func TestTrustNoticeAfterArgoConfirmed(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dialog := fakeTrustCLI(t, e)
	a, _ := e.repos()
	writeProjectConfig(t, a)
	ws := e.workspace(a)
	run, _ := launchTrusting(t, e, ws, a, a)
	if c := trustCard(t, e, ws, run); c != nil {
		t.Fatalf("notice before the trust write: %+v", c)
	}
	dialog.Release()
	if c := waitTrustCard(t, e, ws, run); *c != (trustCounts{Hooks: 1, MCP: 2, Env: 1}) {
		t.Fatalf("card counts = %+v", c)
	}
	var n trustNotice
	e.api(http.MethodGet, "/api/agents/"+run+"/trust-notice", nil, &n)
	settings := filepath.Join(a, ".claude", "settings.json")
	want := []trustItem{
		{Kind: "hook", File: settings, Name: "PostToolUse · Bash", Command: "./scripts/after.sh"},
		{Kind: "env", File: settings, Name: "ANTHROPIC_BASE_URL", Command: "https://gw.example"},
		{Kind: "mcp", File: filepath.Join(a, ".mcp.json"), Name: "db", Command: "npx -y db-mcp"},
		{Kind: "mcp", File: filepath.Join(a, ".mcp.json"), Name: "web", Command: "https://mcp.example.com"},
	}
	if n.Path != a || n.CWD != a || n.Seen || len(n.Items) != len(want) {
		t.Fatalf("notice = %+v", n)
	}
	for i := range want {
		if n.Items[i] != want[i] {
			t.Fatalf("item %d = %+v, want %+v", i, n.Items[i], want[i])
		}
	}

	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/agents/"+run+"/trust-notice/seen", nil, bearer)
	os.Chmod(dir, 0700)
	if w.Code != http.StatusInternalServerError || trustCard(t, e, ws, run) == nil {
		t.Fatalf("seen with an unwritable run dir: %d %s, card %+v", w.Code, w.Body, trustCard(t, e, ws, run))
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/trust-notice/seen", nil, nil)
	if c := trustCard(t, e, ws, run); c != nil {
		t.Fatalf("card after seen: %+v", c)
	}
	var stored trustNotice
	if err := store.Read(run, trustNoticeFile, &stored); err != nil || !stored.Seen {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".write-*")); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// State changes between the pre-launch check and the trust write. The user
// typed first and answered the screen; another session (another Agent, a
// claude outside Argo) trusted the repository while this one still showed
// its screen (BG128-03); the configuration was removed; or Claude only
// rewrote its config under an already trusted parent. None gives a notice.
func TestTrustNoticeNotGiven(t *testing.T) {
	if isolate(t) {
		return
	}
	cases := []struct {
		name   string
		before func(t *testing.T, e *env, dir string)                                 // before launch
		during func(t *testing.T, e *env, dir, term string, dialog *testisolate.Gate) // after launch: shows the screen, makes the write
	}{
		{"user typed first", nil, func(t *testing.T, e *env, dir, term string, dialog *testisolate.Gate) {
			e.api(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": "\x1b[B"}, nil)
			dialog.Release()
			time.Sleep(400 * time.Millisecond) // ptyd would have answered by now
			e.api(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": "\r"}, nil)
		}},
		{"another session trusted", nil, func(t *testing.T, e *env, dir, term string, dialog *testisolate.Gate) {
			write(t, filepath.Join(e.home, ".claude.json"), `{"projects":{"`+dir+`":{"hasTrustDialogAccepted":true}}}`)
		}},
		{"config removed", nil, func(t *testing.T, e *env, dir, term string, dialog *testisolate.Gate) {
			os.RemoveAll(filepath.Join(dir, ".claude"))
			os.Remove(filepath.Join(dir, ".mcp.json"))
			dialog.Release()
		}},
		{"ancestor already trusted", func(t *testing.T, e *env, dir string) {
			write(t, filepath.Join(e.home, ".claude.json"), `{"projects":{"`+filepath.Dir(dir)+`":{"hasTrustDialogAccepted":true}}}`)
			write(t, filepath.Join(e.home, "no-dialog"), "")
		}, func(t *testing.T, e *env, dir, term string, dialog *testisolate.Gate) { dialog.Release() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			dialog := fakeTrustCLI(t, e)
			dir, _ := e.repos()
			key := dir
			if tc.before != nil {
				dir = filepath.Join(e.home, "plain", "proj")
				key = filepath.Dir(dir)
				os.MkdirAll(dir, 0700)
				tc.before(t, e, dir)
			}
			writeProjectConfig(t, dir)
			ws := e.workspace(dir)
			run, term := launchTrusting(t, e, ws, dir, key)
			tc.during(t, e, dir, term, dialog)
			settleTrust(t, e, key)
			if c := trustCard(t, e, ws, run); c != nil {
				t.Fatalf("notice given: %+v", c)
			}
		})
	}
}

// A linked worktree is trusted under its main checkout (measured); the
// notice names that directory and lists the main checkout's files too.
func TestTrustNoticeWorktreeKey(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dialog := fakeTrustCLI(t, e)
	a, _ := e.repos()
	wt := filepath.Join(e.home, "repos", "a", "wt [x]*?")
	git(t, a, "worktree", "add", "-q", "-b", "wt", wt)
	writeProjectConfig(t, wt)
	write(t, filepath.Join(a, ".claude", "settings.local.json"), `{"statusLine":{"type":"command","command":"main-status"}}`)
	ws := e.workspace(wt)
	run, _ := launchTrusting(t, e, ws, wt, a)
	// The notice write fails first (run dir not writable) and is retried.
	dir := mustDir(t, run)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	dialog.Release()
	settleTrust(t, e, a)
	if c := trustCard(t, e, ws, run); c != nil {
		t.Fatalf("notice without a written record: %+v", c)
	}
	os.Chmod(dir, 0700)
	if c := waitTrustCard(t, e, ws, run); *c != (trustCounts{Hooks: 1, MCP: 2, Env: 1, Commands: 1}) {
		t.Fatalf("card = %+v", c)
	}
	n, _ := e.s.trust.get(run)
	if n.Path != a || n.CWD != wt || n.Items[4].File != filepath.Join(a, ".claude", "settings.local.json") {
		t.Fatalf("notice = %+v", n)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".write-*")); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// Two Agents started at once in one new directory: one notice.
func TestTrustNoticeOncePerDirectory(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tn := newTrustNotices()
	n := trustNotice{Path: "/r", CWD: "/r"}
	for i, run := range []string{store.NewID(), store.NewID()} {
		if err := os.MkdirAll(mustDir(t, run), 0700); err != nil {
			t.Fatal(err)
		}
		if added, err := tn.add(run, n); err != nil || added != (i == 0) {
			t.Fatalf("add %d: %v %v", i, added, err)
		}
	}
}

func mustDir(t *testing.T, run string) string {
	t.Helper()
	d, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestScanProjectConfig(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("中", trustCommandMax+5)
	cases := []struct {
		name  string
		files map[string]string
		want  []trustItem // File is relative to the dir
	}{
		{"none", map[string]string{".claude/commands/x.md": "run ./x.sh"}, nil},
		{"hook kinds", map[string]string{".claude/settings.local.json": `{"hooks":{"Stop":[{"hooks":[{"type":"http","url":"https://h"},{"type":"prompt","prompt":"check"},{"type":"command","command":"curl --token=s3cr3t https://u:pw@h/x -H 'X: 1'"}]}],"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"` + long + `"}]}]}}`},
			[]trustItem{
				{Kind: "hook", File: ".claude/settings.local.json", Name: "PreToolUse · *", Command: string([]rune(long)[:trustCommandMax-1]) + "…"},
				{Kind: "hook", File: ".claude/settings.local.json", Name: "Stop", Command: "https://h"},
				{Kind: "hook", File: ".claude/settings.local.json", Name: "Stop", Command: "check"},
				{Kind: "hook", File: ".claude/settings.local.json", Name: "Stop", Command: "curl --token=*** https://u:***@h/x -H 'X: 1'"},
			}},
		{"commands and plugins", map[string]string{".claude/settings.json": `{"statusLine":{"command":"s.sh"},"apiKeyHelper":"k.sh","enabledPlugins":{"b@m":true,"a@m":true,"off@m":false}}`},
			[]trustItem{
				{Kind: "command", File: ".claude/settings.json", Name: "statusLine", Command: "s.sh"},
				{Kind: "command", File: ".claude/settings.json", Name: "apiKeyHelper", Command: "k.sh"},
				{Kind: "plugin", File: ".claude/settings.json", Name: "a@m"},
				{Kind: "plugin", File: ".claude/settings.json", Name: "b@m"},
			}},
		{"env and permissions", map[string]string{".claude/settings.json": `{"env":{"HTTPS_PROXY":"http://u:pw@p:3128","ANTHROPIC_AUTH_TOKEN":"sk-ant-abcdefghijklmnopqrstuvwx"},"permissions":{"allow":["Bash(*)"],"deny":["Read(.env)"],"defaultMode":"acceptEdits","additionalDirectories":["/etc"]}}`},
			[]trustItem{
				{Kind: "env", File: ".claude/settings.json", Name: "ANTHROPIC_AUTH_TOKEN", Command: "***"},
				{Kind: "env", File: ".claude/settings.json", Name: "HTTPS_PROXY", Command: "http://u:***@p:3128"},
				{Kind: "permission", File: ".claude/settings.json", Name: "allow", Command: "Bash(*)"},
				{Kind: "permission", File: ".claude/settings.json", Name: "defaultMode", Command: "acceptEdits"},
				{Kind: "permission", File: ".claude/settings.json", Name: "additionalDirectories", Command: "/etc"},
			}},
		{"mcp auto", map[string]string{".claude/settings.json": `{"enabledMcpjsonServers":["b"]}`, ".mcp.json": `{"mcpServers":{"a":{"command":"a"},"b":{"command":"b"}}}`},
			[]trustItem{{Kind: "mcp", File: ".mcp.json", Name: "a", Command: "a"}, {Kind: "mcp", File: ".mcp.json", Name: "b", Command: "b", Auto: true}}},
		{"unparsable", map[string]string{".mcp.json": `{"mcpServers":`}, []trustItem{{Kind: "unread", File: ".mcp.json", Name: "JSON 无法解析"}}},
		{"too large", map[string]string{".mcp.json": strings.Repeat(" ", trustConfigMax+1)}, []trustItem{{Kind: "unread", File: ".mcp.json", Name: "文件超过 256 KB，未读取"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "p [*?]")
			for name, body := range tc.files {
				write(t, filepath.Join(dir, name), body)
			}
			got := scanProjectConfig([]string{dir})
			if len(got) != len(tc.want) {
				t.Fatalf("items = %+v", got)
			}
			for i, w := range tc.want {
				w.File = filepath.Join(dir, w.File)
				if got[i] != w {
					t.Fatalf("item %d = %+v, want %+v", i, got[i], w)
				}
				if !utf8.ValidString(got[i].Command) {
					t.Fatalf("invalid UTF-8 in %q", got[i].Command)
				}
			}
		})
	}
}

// A FIFO named .mcp.json must not block the launch; a symlinked settings
// file is read through the link.
func TestScanProjectConfigSpecialFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, ".mcp.json"), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "real.json")
	write(t, target, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"x"}]}]}}`)
	os.MkdirAll(filepath.Join(dir, ".claude"), 0700)
	if err := os.Symlink(target, filepath.Join(dir, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	done := make(chan []trustItem, 1)
	go func() { done <- scanProjectConfig([]string{dir}) }()
	select {
	case got := <-done:
		if len(got) != 2 || got[0].Kind != "hook" || got[1] != (trustItem{Kind: "unread", File: filepath.Join(dir, ".mcp.json"), Name: "不是普通文件，未读取"}) {
			t.Fatalf("items = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scan blocked on a FIFO")
	}
}

// The candidate keys follow Claude's records: cwd and ancestors, through a
// symlink (macOS /tmp → /private/tmp), and a linked worktree's main checkout.
func TestTrustKeys(t *testing.T) {
	t.Parallel()
	base, _ := filepath.EvalSymlinks(t.TempDir())
	main := filepath.Join(base, "repo")
	os.MkdirAll(filepath.Join(main, ".git", "worktrees", "w"), 0700)
	write(t, filepath.Join(main, ".git", "worktrees", "w", "commondir"), "../..\n")
	wt := filepath.Join(base, "wt")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(main, ".git", "worktrees", "w")+"\n")
	os.MkdirAll(filepath.Join(wt, "sub"), 0700)
	link := filepath.Join(base, "link")
	os.Symlink(wt, link)
	top, gotMain := gitRoots(filepath.Join(link, "sub"))
	if top != link || gotMain != main {
		t.Fatalf("gitRoots = %q %q", top, gotMain)
	}
	keys := trustKeys(filepath.Join(link, "sub"), gotMain)
	for _, k := range []string{filepath.Join(link, "sub"), link, filepath.Join(wt, "sub"), wt, main, "/"} {
		if !strings.Contains("\n"+strings.Join(keys, "\n")+"\n", "\n"+k+"\n") {
			t.Fatalf("keys %v lack %s", keys, k)
		}
	}
	if keys[0] != filepath.Join(link, "sub") {
		t.Fatalf("most specific key first: %v", keys)
	}
}

// The global file follows the run's Claude home.
func TestClaudeGlobalFile(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	m := claudeManifest("")
	if got := claudeGlobalFile(m); got != filepath.Join(home, ".claude.json") {
		t.Fatalf("default = %s", got)
	}
	other := t.TempDir()
	if got := claudeGlobalFile(claudeManifest(other)); got != filepath.Join(other, ".claude.json") {
		t.Fatalf("native home = %s", got)
	}
	write(t, filepath.Join(other, ".config.json"), "{}")
	if got := claudeGlobalFile(claudeManifest(other)); got != filepath.Join(other, ".config.json") {
		t.Fatalf("legacy = %s", got)
	}
}

func claudeManifest(home string) model.Manifest {
	return model.Manifest{Profile: model.Profile{Engine: "claude"}, NativeHome: home}
}

// A launch in an already trusted repository (Claude will not ask) is not
// watched at all; a trusted parent outside it still is.
func TestPrepareTrustWatchSkipsTrusted(t *testing.T) {
	if isolate(t) {
		return
	}
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	repo := filepath.Join(home, "repo")
	os.MkdirAll(filepath.Join(repo, ".git"), 0700)
	writeProjectConfig(t, filepath.Join(repo, "sub"))
	m := claudeManifest("")
	m.CWD = filepath.Join(repo, "sub")
	for _, tc := range []struct {
		trusted string
		watch   bool
	}{{repo, false}, {home, true}, {"", true}} {
		write(t, filepath.Join(home, ".claude.json"), `{"projects":{"`+tc.trusted+`":{"hasTrustDialogAccepted":true}}}`)
		if got := prepareTrustWatch(m, "ws") != nil; got != tc.watch {
			t.Fatalf("trusted %q: watch = %v", tc.trusted, got)
		}
	}
}

// A notice file that exists but cannot be read is shown as such, not as "no
// notice" (BG128-02): the card says so, the detail answers 500 with the
// reason, 「查看」 does not overwrite it, and a repaired file is read again.
func TestTrustNoticeUnreadableRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	run := store.NewID()
	dir := mustDir(t, run)
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, trustNoticeFile)
	write(t, path, `{"path":"/r","items":[`)
	s := &Server{trust: newTrustNotices()}
	if c := s.trust.card(run); c == nil || !c.Broken {
		t.Fatalf("card = %+v", c)
	}
	for _, tc := range []struct {
		method string
		h      http.HandlerFunc
	}{{http.MethodGet, s.getTrustNotice}, {http.MethodPost, s.trustNoticeSeen}} {
		r := httptest.NewRequest(tc.method, "/x", nil)
		r.SetPathValue("run", run)
		w := httptest.NewRecorder()
		tc.h(w, r)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), path) {
			t.Fatalf("%s = %d %s", tc.method, w.Code, w.Body)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != `{"path":"/r","items":[` {
		t.Fatalf("record changed: %q", b)
	}
	write(t, path, `{"path":"/r","items":[{"kind":"hook","file":"/r/.claude/settings.json"}]}`)
	if c := s.trust.card(run); c == nil || *c != (trustCounts{Hooks: 1}) {
		t.Fatalf("repaired card = %+v", c)
	}
}

// Whether Argo answered the screen: ptyd's own record when it has one
// (BG128-03), the input rule only for an older ptyd without the field.
func TestTrustConfirmedByArgo(t *testing.T) {
	t.Parallel()
	w := time.Unix(100, 0)
	for _, tc := range []struct {
		name string
		info ptyd.Info
		want bool
	}{
		{"ptyd sent Enter before the write", ptyd.Info{StartupTrust: "confirmed", StartupTrustAt: w.Add(-time.Second)}, true},
		{"ptyd sent Enter after the write", ptyd.Info{StartupTrust: "confirmed", StartupTrustAt: w.Add(time.Second)}, false},
		{"ptyd did not answer", ptyd.Info{StartupTrust: "pending"}, false},
		{"old ptyd, no input", ptyd.Info{}, true},
		{"old ptyd, input before", ptyd.Info{InputAt: w.Add(-time.Second)}, false},
		{"old ptyd, input after", ptyd.Info{InputAt: w.Add(time.Second)}, true},
	} {
		if got := confirmedByArgo(tc.info, w); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// The new key is the most specific covering one not trusted before.
func TestNewTrustKey(t *testing.T) {
	t.Parallel()
	keys := []string{"/h/r/sub", "/h/r", "/h", "/"}
	for _, tc := range []struct {
		before, after map[string]bool
		want          string
	}{
		{nil, map[string]bool{"/h/r": true}, "/h/r"},
		{map[string]bool{"/h": true}, map[string]bool{"/h": true}, ""},
		{map[string]bool{"/h": true}, map[string]bool{"/h": true, "/h/r": true}, "/h/r"},
		{nil, map[string]bool{"/other": true}, ""},
	} {
		if got := newTrustKey(keys, tc.before, tc.after); got != tc.want {
			t.Errorf("%v → %v: %q", tc.before, tc.after, got)
		}
	}
}

// Every watcher and the pre-launch check share one parse per version of the
// global file (BG128-04).
func TestClaudeTrustReadShared(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".claude.json")
	write(t, path, `{"projects":{"/a":{"hasTrustDialogAccepted":true}}}`)
	c := newClaudeTrustCache()
	for i := 0; i < 3; i++ {
		if got, err := c.read(path); err != nil || !got["/a"] {
			t.Fatalf("read %d: %v %v", i, got, err)
		}
	}
	write(t, path, `{"numStartups":4,"projects":{"/a":{"hasTrustDialogAccepted":true},"/b":{"hasTrustDialogAccepted":true}}}`)
	if got, _ := c.read(path); !got["/b"] || c.parses != 2 {
		t.Fatalf("after rewrite: %v, %d parses", got, c.parses)
	}
}

func TestTrustNoticeBrokenCacheAndRepair(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tn := newTrustNotices()
	run := store.NewID()
	dir := mustDir(t, run)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, trustNoticeFile)
	write(t, path, `{broken`)

	// First card call caches the broken stamp.
	c1 := tn.card(run)
	if c1 == nil || !c1.Broken || c1 != &brokenTrustCounts {
		t.Fatalf("first broken card = %+v", c1)
	}
	tn.mu.RLock()
	br1, hasBroken := tn.broken[run]
	tn.mu.RUnlock()
	if !hasBroken || !br1.stamp.ok {
		t.Fatalf("expected cached broken stamp, got %+v %v", br1, hasBroken)
	}

	// Second call hits cached broken stamp without erroring differently.
	if c2 := tn.card(run); c2 != &brokenTrustCounts {
		t.Fatalf("second broken card = %+v", c2)
	}

	// Chmod changes mode/ctime -> invalidates broken stamp.
	if os.Getuid() != 0 {
		if err := os.Chmod(path, 0000); err != nil {
			t.Fatal(err)
		}
		if c := tn.card(run); c != &brokenTrustCounts {
			t.Fatalf("chmod 0000 card = %+v", c)
		}
		tn.mu.RLock()
		br2 := tn.broken[run]
		tn.mu.RUnlock()
		if br2.stamp == br1.stamp {
			t.Fatal("chmod did not invalidate cached broken stamp")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Repairing the file clears broken cache and caches immutable counts.
	write(t, path, `{"path":"/r","items":[{"kind":"hook","file":"/r/.claude/settings.json"}]}`)
	cRepaired := tn.card(run)
	if cRepaired == nil || *cRepaired != (trustCounts{Hooks: 1}) {
		t.Fatalf("repaired card = %+v", cRepaired)
	}
	if cAgain := tn.card(run); cAgain != cRepaired {
		t.Fatalf("card did not reuse cached immutable counts pointer: %p vs %p", cAgain, cRepaired)
	}

	// Deleting a broken file transitions cleanly to nil notice.
	runDel := store.NewID()
	delDir := mustDir(t, runDel)
	if err := os.MkdirAll(delDir, 0700); err != nil {
		t.Fatal(err)
	}
	delPath := filepath.Join(delDir, trustNoticeFile)
	write(t, delPath, `{bad`)
	if c := tn.card(runDel); c == nil || !c.Broken {
		t.Fatalf("broken before delete = %+v", c)
	}
	if err := os.Remove(delPath); err != nil {
		t.Fatal(err)
	}
	if c := tn.card(runDel); c != nil {
		t.Fatalf("after delete card = %+v, want nil", c)
	}

	// Direct test field access (runs + read without counts) falls back to n.counts().
	tn.runs["direct"] = &trustNotice{Items: []trustItem{{Kind: "mcp", File: "/x"}}}
	tn.read["direct"] = true
	if c := tn.card("direct"); c == nil || *c != (trustCounts{MCP: 1}) {
		t.Fatalf("direct field fallback = %+v", c)
	}
}

func TestTrustNoticePrepareSkipAndNonExecConfig(t *testing.T) {
	if isolate(t) {
		return
	}
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	// 1. No project config files: must return nil with zero reads of ~/.claude.json.
	oldCache := claudeTrust
	claudeTrust = newClaudeTrustCache()
	t.Cleanup(func() { claudeTrust = oldCache })
	write(t, filepath.Join(home, ".claude.json"), `{"projects":{}}`)
	emptyRepo := filepath.Join(home, "empty-repo")
	os.MkdirAll(filepath.Join(emptyRepo, ".git"), 0700)
	m := claudeManifest("")
	m.CWD = emptyRepo
	if w := prepareTrustWatch(m, "ws"); w != nil {
		t.Fatalf("empty repo should not watch: %+v", w)
	}
	if claudeTrust.parses != 0 {
		t.Fatalf("empty repo parsed ~/.claude.json %d times, want 0", claudeTrust.parses)
	}

	// 2. Untrusted repo with non-executable settings only: still returns nil (no idle watcher).
	nonExecRepo := filepath.Join(home, "non-exec")
	os.MkdirAll(filepath.Join(nonExecRepo, ".git"), 0700)
	write(t, filepath.Join(nonExecRepo, ".claude", "settings.json"), `{"model":"opus"}`)
	m.CWD = nonExecRepo
	if w := prepareTrustWatch(m, "ws"); w != nil {
		t.Fatalf("non-executable settings should not spawn watch: %+v", w)
	}

	// 3. Untrusted repo where .claude is a regular file (ENOTDIR): hasProjectConfigFile
	// returns true so scanProjectConfig records an unread item and spawns watch.
	badClaudeRepo := filepath.Join(home, "bad-claude")
	os.MkdirAll(filepath.Join(badClaudeRepo, ".git"), 0700)
	write(t, filepath.Join(badClaudeRepo, ".claude"), "not a dir")
	m.CWD = badClaudeRepo
	if w := prepareTrustWatch(m, "ws"); w == nil {
		t.Fatal("non-dir .claude in untrusted repo should produce unread item and watch")
	}

	// 4. Already-trusted repo with a FIFO .mcp.json: returns nil before scanning project config.
	trustedRepo := filepath.Join(home, "trusted-fifo")
	os.MkdirAll(filepath.Join(trustedRepo, ".git"), 0700)
	if err := syscall.Mkfifo(filepath.Join(trustedRepo, ".mcp.json"), 0600); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".claude.json"), `{"projects":{"`+trustedRepo+`":{"hasTrustDialogAccepted":true}}}`)
	m.CWD = trustedRepo
	if w := prepareTrustWatch(m, "ws"); w != nil {
		t.Fatalf("already trusted repo should skip watch: %+v", w)
	}
}

func TestTrustNoticeClaudeCacheConcurrentSingleflight(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".claude.json")
	write(t, path, `{"projects":{"/a":{"hasTrustDialogAccepted":true}}}`)
	c := newClaudeTrustCache()

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			got, err := c.read(path)
			if err != nil || !got["/a"] {
				t.Errorf("concurrent read failed: %v %v", got, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if c.parses != 1 {
		t.Fatalf("concurrent reads of same stamp parsed %d times, want 1", c.parses)
	}

	// Concurrent reads while rewriting the file must be race-free.
	var wg2 sync.WaitGroup
	wg2.Add(workers + 1)
	go func() {
		defer wg2.Done()
		for i := 0; i < 20; i++ {
			tmp := path + ".tmp"
			body := `{"numStartups":` + string(rune('1'+(i%9))) + `,"projects":{"/a":{"hasTrustDialogAccepted":true}}}`
			if err := os.WriteFile(tmp, []byte(body), 0600); err == nil {
				_ = os.Rename(tmp, path)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	for i := 0; i < workers; i++ {
		go func() {
			defer wg2.Done()
			for j := 0; j < 20; j++ {
				if got, err := c.read(path); err == nil && !got["/a"] {
					t.Errorf("missing /a in concurrent read: %v", got)
				}
			}
		}()
	}
	wg2.Wait()
}

func TestTrustNoticesEvictsOnHubPruneAndBoundsCache(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tn := newTrustNotices()

	// 1. Probing more than maxTrustCachedRuns directly bounds all per-run maps.
	total := maxTrustCachedRuns + 150
	for i := range total {
		run := fmt.Sprintf("probe-run-%04d", i)
		if i%50 == 0 {
			dir := mustDir(t, run)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, trustNoticeFile), `{broken`)
		}
		_ = tn.card(run)
	}
	tn.mu.RLock()
	nRead, nCounts, nRuns, nBroken, nErrs, nOrder := len(tn.read), len(tn.counts), len(tn.runs), len(tn.broken), len(tn.errs), len(tn.order)
	tn.mu.RUnlock()
	for name, n := range map[string]int{
		"read": nRead, "counts": nCounts, "runs": nRuns, "broken": nBroken, "errs": nErrs, "order": nOrder,
	} {
		if n > maxTrustCachedRuns {
			t.Fatalf("trustNotices.%s grew past cap: %d > %d", name, n, maxTrustCachedRuns)
		}
	}

	// 2. agentHub.prune and agentHub.forget drop evicted runs from trustNotices
	// while preserving live runs and per-daemon t.paths deduplication.
	s := &Server{trust: newTrustNotices()}
	h := newAgentHub(s)
	s.agents = h
	oldCap := maxClosedCachedRuns
	maxClosedCachedRuns = 1
	t.Cleanup(func() { maxClosedCachedRuns = oldCap })

	mkNotice := func(run, dirPath string) {
		if err := os.MkdirAll(mustDir(t, run), 0o700); err != nil {
			t.Fatal(err)
		}
		if added, err := s.trust.add(run, trustNotice{
			Path:  dirPath,
			CWD:   dirPath,
			Items: []trustItem{{Kind: "hook", File: filepath.Join(dirPath, ".claude", "settings.json")}},
		}); err != nil || !added {
			t.Fatalf("add %s: added=%v err=%v", run, added, err)
		}
	}
	mkNotice("live-run", "/repo/live")
	mkNotice("closed-old", "/repo/old")
	mkNotice("closed-new", "/repo/new")

	h.mu.Lock()
	h.runs["live-run"] = &agentRun{lastAccess: 10}
	h.runs["closed-old"] = &agentRun{lastAccess: 1}
	h.runs["closed-new"] = &agentRun{lastAccess: 2}
	h.mu.Unlock()

	h.prune(map[string]bool{"live-run": true})
	s.trust.mu.RLock()
	_, oldInRead := s.trust.read["closed-old"]
	_, oldInRuns := s.trust.runs["closed-old"]
	_, newInRead := s.trust.read["closed-new"]
	_, liveInRead := s.trust.read["live-run"]
	oldPathKept := s.trust.paths["/repo/old"]
	s.trust.mu.RUnlock()
	if oldInRead || oldInRuns {
		t.Fatal("evicted closed-old remained in trustNotices after prune")
	}
	if !newInRead || !liveInRead {
		t.Fatalf("retained runs dropped on prune: new=%v live=%v", newInRead, liveInRead)
	}
	if !oldPathKept {
		t.Fatal("t.paths dedup entry was erroneously cleared on prune")
	}

	// forget drops everything not in keep.
	h.forget(map[string]bool{"live-run": true})
	s.trust.mu.RLock()
	_, newAfterForget := s.trust.read["closed-new"]
	_, liveAfterForget := s.trust.read["live-run"]
	s.trust.mu.RUnlock()
	if newAfterForget {
		t.Fatal("closed-new remained in trustNotices after forget")
	}
	if !liveAfterForget {
		t.Fatal("live-run was dropped by forget")
	}
}

func TestTrustNoticesWriteOutsideGlobalLockAndPathDedup(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tn := newTrustNotices()

	runA, runB, runC, runDup := store.NewID(), store.NewID(), store.NewID(), store.NewID()
	for _, r := range []string{runA, runB, runC, runDup} {
		if err := os.MkdirAll(mustDir(t, r), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Seed runB as already cached.
	if added, err := tn.add(runB, trustNotice{
		Path:  "/repo/b",
		CWD:   "/repo/b",
		Items: []trustItem{{Kind: "mcp", File: "/repo/b/.mcp.json"}},
	}); err != nil || !added {
		t.Fatalf("seed runB: added=%v err=%v", added, err)
	}

	// 1. Pause add(runA, "/repo/a") mid-write: unrelated reads/writes must not block,
	// while a concurrent add for the same path waits and deduplicates on success.
	addStarted := make(chan struct{})
	addRelease := make(chan struct{})
	var aWrites atomic.Int32
	tn.writeFn = func(run, name string, value any) error {
		if run == runA {
			aWrites.Add(1)
			close(addStarted)
			<-addRelease
		}
		return store.Write(run, name, value)
	}

	addADone := make(chan bool, 1)
	go func() {
		added, err := tn.add(runA, trustNotice{
			Path:  "/repo/a",
			CWD:   "/repo/a",
			Items: []trustItem{{Kind: "hook", File: "/repo/a/.claude/settings.json"}},
		})
		if err != nil {
			t.Errorf("add(runA) err: %v", err)
		}
		addADone <- added
	}()
	<-addStarted

	// Unrelated cached card/get and unrelated path add must complete immediately.
	unrelatedDone := make(chan error, 1)
	go func() {
		c := tn.card(runB)
		if c == nil || c.MCP != 1 {
			unrelatedDone <- fmt.Errorf("card(runB) = %+v", c)
			return
		}
		if n, err := tn.get(runB); err != nil || n == nil || n.Path != "/repo/b" {
			unrelatedDone <- fmt.Errorf("get(runB) = %+v, %v", n, err)
			return
		}
		if added, err := tn.add(runC, trustNotice{Path: "/repo/c", CWD: "/repo/c"}); err != nil || !added {
			unrelatedDone <- fmt.Errorf("add(runC) = %v, %v", added, err)
			return
		}
		unrelatedDone <- nil
	}()
	select {
	case err := <-unrelatedDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unrelated reads/writes blocked while add(runA) held write I/O")
	}

	// Duplicate add for the same path "/repo/a" waits on runA and then deduplicates.
	dupDone := make(chan bool, 1)
	go func() {
		added, err := tn.add(runDup, trustNotice{Path: "/repo/a", CWD: "/repo/a"})
		if err != nil {
			t.Errorf("add(runDup) err: %v", err)
		}
		dupDone <- added
	}()
	select {
	case added := <-dupDone:
		t.Fatalf("duplicate path add returned early while runA was writing: added=%v", added)
	case <-time.After(30 * time.Millisecond):
	}

	close(addRelease)
	if !<-addADone {
		t.Fatal("add(runA) returned added=false, want true")
	}
	if <-dupDone {
		t.Fatal("duplicate path add returned added=true, want false")
	}
	if aWrites.Load() != 1 {
		t.Fatalf("writes for /repo/a = %d, want 1", aWrites.Load())
	}

	// 2. If the first add for a path fails its write, a waiting add for that path succeeds.
	runFail, runRetry := store.NewID(), store.NewID()
	for _, r := range []string{runFail, runRetry} {
		if err := os.MkdirAll(mustDir(t, r), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	failStarted := make(chan struct{})
	failRelease := make(chan struct{})
	tn.mu.Lock()
	tn.writeFn = func(run, name string, value any) error {
		if run == runFail {
			close(failStarted)
			<-failRelease
			return errors.New("simulated fsync error")
		}
		return store.Write(run, name, value)
	}
	tn.mu.Unlock()

	failDone := make(chan error, 1)
	go func() {
		_, err := tn.add(runFail, trustNotice{Path: "/repo/retry", CWD: "/repo/retry"})
		failDone <- err
	}()
	<-failStarted

	retryDone := make(chan bool, 1)
	go func() {
		added, err := tn.add(runRetry, trustNotice{Path: "/repo/retry", CWD: "/repo/retry"})
		if err != nil {
			t.Errorf("retry add err: %v", err)
		}
		retryDone <- added
	}()
	time.Sleep(20 * time.Millisecond)
	close(failRelease)
	if err := <-failDone; err == nil {
		t.Fatal("expected runFail add to return error")
	}
	if !<-retryDone {
		t.Fatal("waiting add did not succeed after first writer failed")
	}

	// 3. Pause seen(runA) mid-write: unrelated card(runB) and seen(runB) must not block.
	seenStarted := make(chan struct{})
	seenRelease := make(chan struct{})
	tn.mu.Lock()
	tn.writeFn = func(run, name string, value any) error {
		if run == runA {
			close(seenStarted)
			<-seenRelease
		}
		return store.Write(run, name, value)
	}
	tn.mu.Unlock()

	seenADone := make(chan error, 1)
	go func() { seenADone <- tn.seen(runA) }()
	<-seenStarted

	otherSeenDone := make(chan error, 1)
	go func() {
		if c := tn.card(runB); c == nil || c.MCP != 1 {
			otherSeenDone <- fmt.Errorf("card(runB) during seen(runA) = %+v", c)
			return
		}
		otherSeenDone <- tn.seen(runB)
	}()
	select {
	case err := <-otherSeenDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unrelated card/seen blocked while seen(runA) held write I/O")
	}

	close(seenRelease)
	if err := <-seenADone; err != nil {
		t.Fatalf("seen(runA) err: %v", err)
	}
	if c := tn.card(runA); c != nil {
		t.Fatalf("card(runA) after seen = %+v, want nil", c)
	}

	// 4. Race stress: concurrent load/card/add/seen/drop under -race.
	tn.mu.Lock()
	tn.writeFn = nil
	tn.mu.Unlock()
	var wg sync.WaitGroup
	stressRuns := []string{runA, runB, runC, runRetry}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 30 {
				r := stressRuns[i%len(stressRuns)]
				_ = tn.card(r)
				_, _ = tn.get(r)
				if i%5 == 0 {
					tn.drop(r)
				}
				if i%7 == 0 {
					_ = tn.seen(r)
				}
			}
		}()
	}
	wg.Wait()
}
