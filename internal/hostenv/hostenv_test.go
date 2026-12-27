package hostenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// orcaPane is what a shell in an Orca 1.4.240 pane exports (values made up).
var orcaPane = []string{
	"ORCA_PANE_KEY=aa95f087-pane", "ORCA_AGENT_HOOK_PORT=32509", "ORCA_AGENT_HOOK_TOKEN=secret",
	"ORCA_AGENT_PANE=aa95f087-pane", "ORCA_TAB_ID=tab", "ORCA_TERMINAL_HANDLE=h",
	"ORCA_AGENT_HOOK_ENDPOINT=/x/endpoint.env", "ORCA_SOMETHING_NEWER=1",
	"ORCA_COMPUTER_SIDECAR=1", "ORCA_OPENCODE_CONFIG_DIR=/x/opencode", "ORCA_SHELL_FEATURES=all", "ORCA_WATCHER_CANARY_DIR=/x/watch",
	"HERDR_PANE_ID=hp1", "HERDR_SESSION=hs1", "HERDR_SOCKET_PATH=/tmp/herdr.sock", "HERDR_FUTURE_VAR=1",
	"TERM_PROGRAM=Orca", "TERM_PROGRAM_VERSION=1.4.240",
	"HISTFILE=/x/orca/terminal-history/c470/bash_history", "BROWSER=orca open-url --url %s",
}

// launcherRest is the rest of what the live supervisor/ptyd were started
// with: a Claude Code tool call's child set, a Codex tool call's runtime
// and Orca's AppImage runtime (TE-1, C4).
var launcherRest = []string{
	"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=parent", "CLAUDE_CODE_CHILD_SESSION=1", "CLAUDE_CODE_SESSION_ATTENDED=1",
	"CLAUDE_PID=1110616", "CLAUDE_CODE_MESSAGING_SOCKET=/run/user/1/cc-socks/1110616.sock", "CLAUDE_CODE_MESSAGING_TOKEN=t",
	"CLAUDE_CODE_ENTRYPOINT=cli", "CLAUDE_CODE_EXECPATH=/x/claude", "CLAUDE_EFFORT=high",
	"CODEX_SESSION_ID=parent", "CODEX_THREAD_ID=parent", "CODEX_TOOL_CALL_ID=parent", "CODEX_CI=1",
	"PAGER=cat", "GIT_PAGER=cat", "GH_PAGER=cat",
	"LD_LIBRARY_PATH=/srv/data/orca/releases/v1.4.240/squashfs-root/usr/lib", "ELECTRON_DISABLE_SANDBOX=1",
}

// user is what must survive, including near misses: the user's own pager,
// Argo's own TERM_PROGRAM and IDE variables, provider settings, Loom's run
// identity (providers.ChildEnvironment owns that one).
var user = []string{"HOME=/home/u", "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "TERM=xterm-256color", "HISTSIZE=1000",
	"PAGER=less", "TERM_PROGRAM=Argo", "CLAUDE_CODE_SSE_PORT=1", "CLAUDE_CODE_TASK_LIST_ID=r", "CLAUDE_CODE_MAX_CONTEXT_TOKENS=1", "CLAUDE_CODE_EFFORT_LEVEL=low",
	"ANTHROPIC_BASE_URL=http://gw", "CODEX_HOME=/x/codex", "LOOM_RUN_ID=r", "BROWSER=/x/state/bin/argo-browser"}

func TestStripKeepsOnlyTheUsersEnvironment(t *testing.T) {
	for _, e := range append(slices.Clone(orcaPane), launcherRest...) {
		if got := Strip(append(slices.Clone(user), e)); !slices.Equal(got, user) {
			t.Errorf("Strip kept %s: %q", e, got)
		}
	}
	if got := Strip(user); !slices.Equal(got, user) {
		t.Fatalf("Strip(user) = %q", got)
	}
}

func TestDropBlankRemovesOnlyBlankHostEntries(t *testing.T) {
	env := []string{"ORCA_PANE_KEY=", "TERM_PROGRAM_VERSION=", "TERM_PROGRAM=Argo", "HISTFILE=", "EMPTY_USER=", "PATH=/bin"}
	want := []string{"TERM_PROGRAM=Argo", "EMPTY_USER=", "PATH=/bin"}
	if got := DropBlank(env); !slices.Equal(got, want) {
		t.Fatalf("DropBlank = %q, want %q", got, want)
	}
}

// An older ptyd appends a request's entries after its own environment and
// exec keeps the last one per key. Run the Orca hook gates through a real
// shell over exactly that environment.
func TestOverridesDefeatOrcaHooksInAnOlderDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	daemon := append(slices.Clone(user), orcaPane...)
	daemon[0] = "HOME=" + home
	env := append(daemon, Overrides("/bin/bash", "")...)
	// The gates of ~/.claude/settings.json, ~/.orca/agent-hooks/claude-hook.sh
	// (ORCA_PANE_KEY falls back to ORCA_AGENT_PANE) and ~/.codex/hooks.json.
	script := `: "${ORCA_PANE_KEY:=${ORCA_AGENT_PANE:-}}"
if [ -n "$ORCA_AGENT_HOOK_PORT" ] && [ -n "$ORCA_AGENT_HOOK_TOKEN" ] && [ -n "$ORCA_PANE_KEY" ]; then echo claude-hook-reports; fi
if [ -n "${ORCA_PANE_KEY-}" ] && [ -n "${ORCA_AGENT_HOOK_PORT-}" ]; then echo codex-hook-reports; fi
if [ -n "${ORCA_AGENT_HOOK_ENDPOINT:-}" ] && [ -n "${ORCA_PANE_KEY:-}" ]; then echo spool-reports; fi
printf 'pane=%s tp=%s tpv=%s hist=%s browser=%s\n' "$ORCA_PANE_KEY" "$TERM_PROGRAM" "${TERM_PROGRAM_VERSION:-}" "$HISTFILE" "${BROWSER:-}"`
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := "pane= tp=Argo tpv= hist=" + filepath.Join(home, ".bash_history") + " browser=\n"
	if string(out) != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}

func TestOverridesCoverEveryKnownName(t *testing.T) {
	o := Overrides("/bin/zsh", "")
	for _, k := range slices.Concat(orcaKeys, herdrKeys, hostKeys, runtimeKeys) {
		i := slices.IndexFunc(o, func(e string) bool { return strings.HasPrefix(e, k+"=") })
		if i < 0 {
			t.Fatalf("%s is not overridden", k)
		}
		if k != "TERM_PROGRAM" && o[i] != k+"=" {
			t.Fatalf("%s = %q, want empty", k, o[i])
		}
	}
	// zsh keeps no history file unless the user's rc names one.
	if !slices.Contains(o, "HISTFILE=") || !slices.Contains(o, "TERM_PROGRAM=Argo") {
		t.Fatalf("Overrides(zsh) = %q", o)
	}
}

func TestHCBoundaryHelpers(t *testing.T) {
	in := []string{
		"PATH=/bin",
		"HC_TERMINAL_ID=t3",
		"HC_TERMINAL_SOCKET=/tmp/hc.sock",
		"HC_SCOPE=s1",
		"HC_SOCKET=/tmp/hc.sock",
		"HC_LAUNCHD_DIRECT=1",
		"ARGO_HC_SOCKET=/tmp/argo-hc.sock",
		"ARGO_HERDR_CORE_SEED=/tmp/seed",
	}
	if got := StripHC(in); !slices.Equal(got, []string{"PATH=/bin", "ARGO_HC_SOCKET=/tmp/argo-hc.sock", "ARGO_HERDR_CORE_SEED=/tmp/seed"}) {
		t.Fatalf("StripHC = %q", got)
	}
	if got := StripTaskHC(in, true); !slices.Equal(got, []string{"PATH=/bin", "ARGO_HC_SOCKET=/tmp/argo-hc.sock", "ARGO_HERDR_CORE_SEED=/tmp/seed"}) {
		t.Fatalf("StripTaskHC(full) = %q", got)
	}
	if got := StripTaskHC(in, false); !slices.Equal(got, []string{"PATH=/bin", "ARGO_HC_DISABLED=1"}) {
		t.Fatalf("StripTaskHC(non-full) = %q", got)
	}
	withDisabled := append(slices.Clone(in), "ARGO_HC_DISABLED=1")
	if got := StripTaskHC(withDisabled, true); !slices.Equal(got, []string{"PATH=/bin", "ARGO_HC_SOCKET=/tmp/argo-hc.sock", "ARGO_HERDR_CORE_SEED=/tmp/seed", "ARGO_HC_DISABLED=1"}) {
		t.Fatalf("StripTaskHC(full, operator-disabled) = %q", got)
	}
	if got := StripTaskHC(withDisabled, false); !slices.Equal(got, []string{"PATH=/bin", "ARGO_HC_DISABLED=1"}) {
		t.Fatalf("StripTaskHC(non-full, operator-disabled) = %q", got)
	}
	wantAgent := []string{
		"PATH=/bin",
		"HC_TERMINAL_ID=t3",
		"HC_TERMINAL_SOCKET=/tmp/hc.sock",
		"HC_SCOPE=s1",
		"HC_LAUNCHD_DIRECT=1",
		"ARGO_HC_SOCKET=/tmp/argo-hc.sock",
		"ARGO_HERDR_CORE_SEED=/tmp/seed",
	}
	if got := PreserveAgentHC(in); !slices.Equal(got, wantAgent) {
		t.Fatalf("PreserveAgentHC = %q, want %q", got, wantAgent)
	}
	t.Setenv("HC_TERMINAL_ID", "t9")
	t.Setenv("HC_TERMINAL_SOCKET", "/tmp/hc.sock")
	t.Setenv("HC_SOCKET", "/tmp/custom-hc.sock")
	t.Setenv("HC_SESSION", "custom")
	t.Setenv("HC_LAUNCHD_DIRECT", "1")
	t.Setenv("ARGO_HC_SOCKET", "/tmp/argo-hc.sock")
	ScrubDaemonHC()
	if _, ok := os.LookupEnv("HC_TERMINAL_ID"); ok {
		t.Fatal("HC_TERMINAL_ID survived ScrubDaemonHC")
	}
	if _, ok := os.LookupEnv("HC_TERMINAL_SOCKET"); ok {
		t.Fatal("HC_TERMINAL_SOCKET survived ScrubDaemonHC")
	}
	if os.Getenv("HC_LAUNCHD_DIRECT") != "1" || os.Getenv("ARGO_HC_SOCKET") != "/tmp/argo-hc.sock" ||
		os.Getenv("HC_SOCKET") != "/tmp/custom-hc.sock" || os.Getenv("HC_SESSION") != "custom" {
		t.Fatal("ScrubDaemonHC dropped HC_LAUNCHD_DIRECT, HC_SOCKET, HC_SESSION, or ARGO_HC_SOCKET")
	}
}

func TestScrub(t *testing.T) {
	t.Setenv("ORCA_PANE_KEY", "pane")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("GIT_PAGER", "cat")
	t.Setenv("PAGER", "less")
	Scrub()
	for _, k := range []string{"ORCA_PANE_KEY", "CLAUDECODE", "GIT_PAGER"} {
		if _, ok := os.LookupEnv(k); ok {
			t.Errorf("%s survived", k)
		}
	}
	if os.Getenv("PAGER") != "less" {
		t.Fatal("the user's PAGER removed")
	}
}

// FT64-02: Argo's BROWSER is one executable word that hands the link to
// `loomd ui url`; Overrides carries it to an older ptyd and Scrub keeps it.
func TestBrowser(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	fake := filepath.Join(dir, "it's Argo") // quoting: space and quote
	os.WriteFile(fake, []byte("#!/bin/sh\nprintf '[%s]' \"$@\" > "+log+"\n"), 0700)
	path, err := WriteBrowser(filepath.Join(dir, "bin"), fake)
	if err != nil {
		t.Fatal(err)
	}
	link := "https://example.test/a?b=1&c=%E4%B8%AD"
	if out, err := exec.Command(path, link).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if b, _ := os.ReadFile(log); string(b) != "[ui][url]["+link+"]" {
		t.Fatalf("argv %q", b)
	}
	before, _ := os.Stat(path)
	if again, err := WriteBrowser(filepath.Join(dir, "bin"), fake); err != nil || again != path {
		t.Fatal(again, err)
	}
	if after, _ := os.Stat(path); !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("an unchanged opener was rewritten")
	}
	t.Setenv("BROWSER", "orca open-url --url %s")
	if OwnBrowser() != "" {
		t.Fatal("Orca's BROWSER taken as Argo's")
	}
	t.Setenv("BROWSER", path)
	if OwnBrowser() != path || !slices.Contains(Overrides("/bin/bash", OwnBrowser()), "BROWSER="+path) {
		t.Fatalf("own BROWSER %q not carried", OwnBrowser())
	}
	Scrub()
	if os.Getenv("BROWSER") != path {
		t.Fatal("Scrub removed Argo's BROWSER")
	}
}

func TestBrowserUsesPrivateBinAndUniqueTemp(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	bin := filepath.Join(root, "bin")
	marker := filepath.Join(other, browserName)
	if err := os.WriteFile(marker, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, bin); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBrowser(bin, "/fixture/argo"); err == nil {
		t.Fatal("accepted a symlinked bin directory")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(marker, filepath.Join(bin, browserName+".tmp")); err != nil {
		t.Fatal(err)
	}
	path, err := WriteBrowser(bin, "/fixture/argo")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "original" {
		t.Fatalf("redirected file changed: %q, %v", b, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("opener permissions: %v, %v", info, err)
	}
	// A redirected opener is unsafe to reuse even when the bytes match.
	if err := os.Rename(path, marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(marker, path); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBrowser(bin, "/fixture/argo"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("retained a redirected opener: %v, %v", info, err)
	}
}

// BG495-01: LD_LIBRARY_PATH is launcher state only where it points into the
// launcher (an AppImage's mount, an extracted squashfs-root, $APPDIR); the
// user's own library directories stay, also beside the launcher's.
func TestLibraryPathByValue(t *testing.T) {
	orca := "/srv/data/orca/releases/v1.4.240/squashfs-root/usr/lib"
	for _, tc := range []struct{ env, want []string }{
		{[]string{"LD_LIBRARY_PATH=" + orca}, nil},
		{[]string{"LD_LIBRARY_PATH=/tmp/.mount_OrcaAbc123/usr/lib"}, nil},
		{[]string{"APPDIR=/opt/apps/Orca", "LD_LIBRARY_PATH=/opt/apps/Orca/usr/lib:/opt/apps/Orca/lib"}, nil},
		{[]string{"LD_LIBRARY_PATH=/usr/local/cuda/lib64:/opt/gcc-12/lib64"}, []string{"LD_LIBRARY_PATH=/usr/local/cuda/lib64:/opt/gcc-12/lib64"}},
		{[]string{"LD_LIBRARY_PATH=" + orca + ":/usr/local/cuda/lib64"}, []string{"LD_LIBRARY_PATH=/usr/local/cuda/lib64"}},
	} {
		got := slices.DeleteFunc(Strip(slices.Clone(tc.env)), func(e string) bool { return strings.HasPrefix(e, "APPDIR=") })
		if !slices.Equal(got, tc.want) {
			t.Errorf("Strip(%q) = %q, want %q", tc.env, got, tc.want)
		}
	}
	if !Inherited("LD_LIBRARY_PATH", orca) || Inherited("LD_LIBRARY_PATH", "/usr/local/cuda/lib64") {
		t.Fatal("Inherited by value")
	}
	// _agent and serve scrub themselves: the rc's value an Agent was given
	// survives, the launcher's part of a mixed one goes.
	t.Setenv("LD_LIBRARY_PATH", "/usr/local/cuda/lib64")
	Scrub()
	if os.Getenv("LD_LIBRARY_PATH") != "/usr/local/cuda/lib64" {
		t.Fatalf("Scrub removed the user's: %q", os.Getenv("LD_LIBRARY_PATH"))
	}
	t.Setenv("LD_LIBRARY_PATH", orca+":/usr/local/cuda/lib64")
	Scrub()
	if os.Getenv("LD_LIBRARY_PATH") != "/usr/local/cuda/lib64" {
		t.Fatalf("Scrub of a mixed value: %q", os.Getenv("LD_LIBRARY_PATH"))
	}
	// The blank an older ptyd gets (Overrides) is still dropped by a new one.
	if got := DropBlank([]string{"LD_LIBRARY_PATH=", "PATH=/bin"}); !slices.Equal(got, []string{"PATH=/bin"}) {
		t.Fatalf("DropBlank = %q", got)
	}
}
