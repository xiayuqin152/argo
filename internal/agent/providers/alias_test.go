package providers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestDashShellAliasDiscovery(t *testing.T) {
	fixtureDashShell(t)
	aliases, reason := discoverShellCLIs(nil)
	if reason != "" {
		t.Fatalf("dash alias discovery skipped: %s", reason)
	}
	assertOnlyPersonaAlias(t, aliases)
}

func TestDashShellAliasRefreshesPreFixCache(t *testing.T) {
	shell := fixtureDashShell(t)
	cache := filepath.Join(t.TempDir(), "clis.json")
	stamp, _ := shellRCStamp(shell)
	if err := writeCLICacheFile(cache, cliCache{ProbeStamp: cliProbeStamp(nil), AliasStamp: stamp + "||"}); err != nil {
		t.Fatal(err)
	}
	aliases, err := RefreshCLIs(nil, cache)
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyPersonaAlias(t, aliases)
	if err := os.WriteFile(os.Getenv("ENV"), []byte("alias next='claude'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	aliases, err = RefreshCLIs(nil, cache)
	if err != nil || len(aliases) != 1 || aliases[0].Command != "next" || aliases[0].Engine != "claude" {
		t.Fatalf("stale alias after dash ENV changed: %+v, %v", aliases, err)
	}
}

func TestDashAliasCachesFollowExpandedENV(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"home", "startup-file"} {
		t.Run(change, func(t *testing.T) {
			newCLIFixture(t)
			fixtureDashShell(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			env := "$HOME/.shrc"
			if change == "startup-file" {
				env = "${HOME}/.shrc"
			}
			t.Setenv("ENV", env)
			writeAliasFixture(t, filepath.Join(home, ".shrc"), "alias persona='claude'\n", 0600)
			checkAliasCacheChange(t, "claude", "codex", func() {
				if change == "home" {
					home = t.TempDir()
					t.Setenv("HOME", home)
				}
				writeAliasFixture(t, filepath.Join(home, ".shrc"), "alias persona='codex'\n", 0600)
			})
		})
	}
}

func TestDashDynamicENVDoesNotReuseAliasDefinitions(t *testing.T) {
	if isolate(t) {
		return
	}
	newCLIFixture(t)
	fixtureDashShell(t)
	rc := filepath.Join(t.TempDir(), "startup")
	t.Setenv("ENV", "$ARGO_TEST_RC")
	t.Setenv("ARGO_TEST_RC", rc)
	writeAliasFixture(t, rc, "alias persona='claude'\n", 0600)
	cache, err := cliCachePath()
	if err != nil {
		t.Fatal(err)
	}
	if aliases, err := RefreshCLIs(CLIDirs(), cache); err != nil || len(aliases) != 1 || aliases[0].Engine != "claude" {
		t.Fatalf("first refresh = %+v, %v", aliases, err)
	}
	if aliases := cachedCLIs(cache, aliasHints()); len(aliases) != 0 {
		t.Errorf("persisted aliases from dynamic ENV: %+v", aliases)
	}
	writeAliasFixture(t, rc, "alias persona='codex'\n", 0600)
	aliases, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyPersonaAlias(t, aliases)
}

func TestAliasCacheFollowsXDGConfigHome(t *testing.T) {
	if isolate(t) {
		return
	}
	newCLIFixture(t)
	t.Setenv("HOME", t.TempDir())
	fixtureAliasBash(t, ". \"$XDG_CONFIG_HOME/aliases\"\n")
	// Two installations share the same shell, rc file, PATH and cache.
	config := func(engine string) string {
		dir := t.TempDir()
		writeAliasFixture(t, filepath.Join(dir, "aliases"), "alias persona='"+engine+"'\n", 0600)
		return dir
	}
	first, second := config("claude"), config("codex")
	t.Setenv("XDG_CONFIG_HOME", first)
	checkAliasCacheChange(t, "claude", "codex", func() { t.Setenv("XDG_CONFIG_HOME", second) })

	link := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(second, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", link)
	checkAliasCacheChange(t, "codex", "claude", func() {
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(first, link); err != nil {
			t.Fatal(err)
		}
	})
}

func TestZshAliasCachesFollowZDOTDIR(t *testing.T) {
	if isolate(t) {
		return
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	for _, change := range []string{"directory", "startup-file"} {
		t.Run(change, func(t *testing.T) {
			newCLIFixture(t)
			// Model zsh's startup-file selection at the discovery entry point.
			shell := filepath.Join(t.TempDir(), "zsh")
			writeAliasFixture(t, shell, "#!/bin/bash\n. \"${ZDOTDIR-$HOME}/.zshrc\"\neval \"$2\"\n", 0700)
			t.Setenv("BASH_ENV", "")
			t.Setenv("SHELL", shell)
			zdir := t.TempDir()
			t.Setenv("ZDOTDIR", zdir)
			writeAliasFixture(t, filepath.Join(zdir, ".zshrc"), "alias persona='claude'\n", 0600)
			checkAliasCacheChange(t, "claude", "codex", func() {
				if change == "directory" {
					zdir = t.TempDir()
					t.Setenv("ZDOTDIR", zdir)
				}
				writeAliasFixture(t, filepath.Join(zdir, ".zshrc"), "alias persona='codex'\n", 0600)
			})
		})
	}
}

func checkAliasCacheChange(t *testing.T, beforeEngine, afterEngine string, change func()) {
	t.Helper()
	cache, err := cliCachePath()
	if err != nil {
		t.Fatal(err)
	}
	DetectCLIsNow()
	before := cachedDetectedCLIs(aliasHints())
	if len(before) != 1 || before[0].Command != "persona" || !before[0].Alias || before[0].Engine != beforeEngine {
		t.Fatalf("first scan = %+v", before)
	}
	change()
	if stale := cachedDetectedCLIs(aliasHints()); len(stale) != 0 {
		t.Errorf("stale alias in catalog snapshot: %+v", stale)
	}
	if stale := cachedCLIs(cache, aliasHints()); len(stale) != 0 {
		t.Errorf("stale alias on disk: %+v", stale)
	}
	after, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil || len(after) != 1 || after[0].Command != "persona" || !after[0].Alias || after[0].Engine != afterEngine {
		t.Fatalf("refreshed alias = %+v, %v; before = %+v", after, err, before)
	}
}

func fixtureDashShell(t *testing.T) string {
	t.Helper()
	const dash = "/bin/dash"
	if _, err := os.Stat(dash); err != nil {
		t.Skipf("dash unavailable: %v", err)
	}
	dir := t.TempDir()
	shell := filepath.Join(dir, "dash")
	startup := filepath.Join(dir, "startup")
	// Exercise dash's interactive ENV without loading system login profiles.
	writeAliasFixture(t, shell, "#!/bin/sh\nexec "+dash+" -ic \"$2\"\n", 0755)
	writeAliasFixture(t, startup, `
export fixture_environment=codex
printf '%s\n' "startup_assignment='codex'" "alias startup_alias='codex'"
export -p
alias persona='codex'
alias unrelated='echo words
embedded_assignment=codex
'
`, 0600)
	t.Setenv("HOME", dir)
	t.Setenv("SHELL", shell)
	t.Setenv("ENV", startup)
	return shell
}

func assertOnlyPersonaAlias(t *testing.T, aliases []CLI) {
	t.Helper()
	if len(aliases) != 1 || aliases[0].Command != "persona" || aliases[0].Engine != "codex" ||
		!aliases[0].Available || !aliases[0].Alias || aliases[0].Source != "alias" {
		t.Fatalf("want only persona as a codex alias, got %+v", aliases)
	}
}

// Read just the synthetic rc file, including in a detached test runner.
func fixtureAliasBash(t *testing.T, rc string) string {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	shell := filepath.Join(t.TempDir(), "bash")
	writeAliasFixture(t, shell, `#!/bin/sh
test "$1" = -ilc || exit 2
exec /bin/bash --noprofile --norc -ilc '. "$HOME/.bashrc"
'"$2"
`, 0700)
	t.Setenv("SHELL", shell)
	path := filepath.Join(os.Getenv("HOME"), ".bashrc")
	writeAliasFixture(t, path, rc, 0600)
	return path
}

func TestConfiguredCommandAndMissingAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.script("persona", "echo file\n") // manually configured, no agent signature
	f.script("claude", "echo \"$1\"\n")
	rc := fixtureAliasBash(t, "alias persona='command claude from-shell'\n")
	RescanCLIs()
	name, engine := "Command", "codex"
	if err := EditProfile("add", "persona", ProfileEdit{Name: &name, Engine: &engine}); err != nil {
		t.Fatal(err)
	}
	if p, err := TaskProfile("persona"); err != nil || p.Name != name || p.Alias || p.Path != filepath.Join(f.dir, "persona") {
		t.Fatalf("configured command took over the shell alias: %+v, %v", p, err)
	}
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	const file = `{"name":"Command","engine":"codex","command":"persona"}`
	writeAliasFixture(t, config, `{"profiles":[{"name":"Shell","engine":"claude","command":"persona","alias":true},`+file+`]}`, 0600)
	if err := EditProfile("hide", "persona", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	shell, err := TaskProfile("Shell")
	if err != nil || shell.Hidden || !Available(shell) {
		t.Fatalf("missing defined alias: %+v, %v", shell, err)
	}
	if got, err := BackgroundLogs(t.Context(), shell, "job"); err != nil || string(got) != "from-shell\n" {
		t.Fatalf("alias ran %q, %v", got, err)
	}
	// The launch must be safe even before discovery notices the change.
	writeAliasFixture(t, rc, "", 0600)
	if _, err := BackgroundLogs(t.Context(), shell, "job"); err == nil || !strings.Contains(err.Error(), "persona") || len(f.runs()) != 1 {
		t.Fatalf("missing alias fell through to the executable: %v, %v", f.runs(), err)
	}
	RescanCLIs()
	list, err := CachedCatalog()
	if err != nil || len(list) < 2 || !list[0].Alias || list[0].Available || Available(list[0].Profile) || !list[1].Available || !list[1].Hidden {
		t.Fatalf("missing alias or file availability: %+v, %v", list, err)
	}
	// A configured engine also supports functions opaque to script scanning.
	writeAliasFixture(t, rc, "persona() { echo from-function; }\n", 0600)
	RescanCLIs()
	if out, err := BackgroundLogs(t.Context(), shell, "job"); err != nil || string(out) != "from-function\n" || !Available(shell) {
		t.Fatalf("configured function ran %q, %v", out, err)
	}
}

func TestLoginShellCommandExpandsAliasFromPrivateRC(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(home, "args.log")
	marker := filepath.Join(home, "injected")
	writeAliasFixture(t, filepath.Join(bin, "fixture-cli"), "#!/bin/sh\nprintf '%s\\n' \"$CLAUDE_CONFIG_DIR\" \"$@\" > \"$ALIAS_TEST_LOG\"\n", 0755)
	loginHome := filepath.Join(home, "login-home")
	t.Setenv("HOME", home)
	fixtureAliasBash(t, "alias fixture-ld="+filepath.Join(bin, "fixture-cli")+"\nexport CLAUDE_CONFIG_DIR="+shellQuote(loginHome)+"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ALIAS_TEST_LOG", log)

	args := []string{"two words", "quote'$(touch " + marker + ")"}
	declared := filepath.Join(home, "Claude's home")
	for _, tc := range []struct{ profileHome, fork, want string }{{"", "", loginHome}, {declared, "", declared}, {"", "parent", declared}} {
		m := model.Manifest{NativeHome: declared, ForkSourceID: tc.fork, Profile: model.Profile{Engine: "claude", Command: "fixture-ld", Alias: true, NativeHome: tc.profileHome}}
		out, err := runAliasLoginShell(t, LoginShellCommand(append([]string{"fixture-ld"}, args...), AgentHomeEnvironment(nil, m)...))
		if err != nil {
			t.Fatalf("login shell did not expand alias: %v\n%s", err, out)
		}
		got, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if want := tc.want + "\n" + strings.Join(args, "\n") + "\n"; string(got) != want {
			t.Fatalf("alias home and arguments = %q, want %q", got, want)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("alias argument was evaluated as shell syntax: %v", err)
	}
}

func TestBashDiscoversOnlyLoginDefinitions(t *testing.T) {
	if isolate(t) {
		return
	}
	fixtureAliasBash(t, `
printf '%s\n' "alias startup='codex'" "rogue ()" "{" "codex" "}"
alias multiline='echo test
alias embedded=codex
'
alias persona='codex'
worker () { command claude "$@"; }
shadow () { codex; }
alias shadow='echo skip'
`)
	aliases, reason := discoverShellCLIs(nil)
	if reason != "" || len(aliases) != 2 || aliases[0].Command != "persona" || aliases[0].Engine != "codex" ||
		aliases[1].Command != "worker" || aliases[1].Engine != "claude" {
		t.Fatalf("unexpected bash CLI definitions: %+v, %s", aliases, reason)
	}
}

func TestIncompleteAliasListingIsNotCached(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	shell := filepath.Join(dir, "dash")
	t.Setenv("SHELL", shell)
	writeAliasFixture(t, shell, "#!/bin/sh\n"+printShellDefinitionBoundary+"; echo persona=codex; "+printShellDefinitionBoundary+"\n", 0700)
	if defs, reason := discoverShellCLIsCached(shell, "", nil, true, nil); reason == "" || len(defs) != 0 {
		t.Fatalf("accepted incomplete alias listing: %+v, %s", defs, reason)
	}
	writeAliasFixture(t, shell, "#!/bin/sh\n"+printShellDefinitionBoundary+"; echo persona=codex; "+printShellDefinitionBoundary+"; "+printShellDefinitionBoundary+"\n", 0700)
	old := aliasOutput
	aliasOutput = 2 * len(shellDefinitionBoundary)
	defer func() { aliasOutput = old }()
	if defs, reason := discoverShellCLIsCached(shell, "", nil, true, nil); reason == "" || len(defs) != 0 {
		t.Fatalf("accepted oversized alias listing: %+v, %s", defs, reason)
	}
}

func TestLoginShellCommandDoesNotEvaluateUnsafeCommandNames(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	fixtureAliasBash(t, "")
	marker := filepath.Join(home, "injected")
	commands := []string{
		"fixture-ld; touch " + marker,
		"$(touch " + marker + ")",
		"fixture-ld' ; touch " + marker + " ; #",
		"fixture-ld\ntouch " + marker,
	}
	for _, command := range commands {
		out, err := runAliasLoginShell(t, LoginShellCommand([]string{command}))
		if err == nil {
			t.Fatalf("unsafe command name %q succeeded unexpectedly: %s", command, out)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("unsafe command name %q executed shell syntax: %v", command, statErr)
		}
	}
}

func TestLoginShellCommandFishQuoting(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("SHELL", "/usr/bin/fish")

	args := []string{
		"mycc",
		`a\\b`,
		`trailing\`,
		`x\' ; touch /tmp/pwn ; \'y`,
		`a'b`,
		"two words",
	}
	envEntry := `CLAUDE_CONFIG_DIR=/tmp/O'Brien\cfg\\1`
	dir := `/tmp/work's\dir\\end\`

	got := LoginShellCommand(args, envEntry)
	if len(got) != 3 || got[0] != "/usr/bin/fish" || got[1] != "-ilc" {
		t.Fatalf("LoginShellCommand header = %q", got)
	}
	wantEnv := `export 'CLAUDE_CONFIG_DIR=/tmp/O\'Brien\\cfg\\\\1' || exit 1`
	if !strings.Contains(got[2], wantEnv+"\n") {
		t.Fatalf("fish env export mismatch:\ngot:  %q\nwant substring: %q", got[2], wantEnv)
	}
	wantCall := `mycc 'a\\\\b' 'trailing\\' 'x\\\' ; touch /tmp/pwn ; \\\'y' 'a\'b' 'two words'`
	if !strings.HasSuffix(got[2], "\n"+wantCall) {
		t.Fatalf("fish invocation mismatch:\ngot:  %q\nwant suffix: %q", got[2], wantCall)
	}

	gotIn := LoginShellCommandIn(dir, args, envEntry)
	wantCD := `builtin cd '/tmp/work\'s\\dir\\\\end\\' || exit 1` + "\n"
	if !strings.HasPrefix(gotIn[2], wantCD) {
		t.Fatalf("fish LoginShellCommandIn cd mismatch:\ngot:  %q\nwant prefix: %q", gotIn[2], wantCD)
	}

	// Verify POSIX shells keep POSIX single-quoting unchanged.
	t.Setenv("SHELL", "/bin/bash")
	gotBash := LoginShellCommandIn(dir, []string{"mycc", `a\\b`, `trailing\`, `a'b`}, envEntry)
	wantBashCD := `command cd '/tmp/work'\''s\dir\\end\' || exit 1` + "\n"
	if !strings.HasPrefix(gotBash[2], wantBashCD) {
		t.Fatalf("bash LoginShellCommandIn cd mismatch:\ngot:  %q\nwant prefix: %q", gotBash[2], wantBashCD)
	}
	wantBashCall := `mycc 'a\\b' 'trailing\' 'a'\''b'`
	if !strings.HasSuffix(gotBash[2], "\n"+wantBashCall) {
		t.Fatalf("bash invocation mismatch:\ngot:  %q\nwant suffix: %q", gotBash[2], wantBashCall)
	}

	t.Run("exec_with_fish", func(t *testing.T) {
		fishPath, err := exec.LookPath("fish")
		if err != nil {
			t.Skipf("fish unavailable: %v", err)
		}
		home := t.TempDir()
		xdg := filepath.Join(home, "xdg")
		fishCfgDir := filepath.Join(xdg, "fish")
		workDir := filepath.Join(home, `work's\dir\`)
		if err := os.MkdirAll(fishCfgDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(workDir, 0700); err != nil {
			t.Fatal(err)
		}
		logFile := filepath.Join(home, "fish-args.log")
		marker := filepath.Join(home, "injected")
		cfg := "function mycc\n" +
			"    printf '%s\\0' \"$PWD\" \"$CLAUDE_CONFIG_DIR\" $argv > " + shellQuoteFor(fishPath, logFile) + "\n" +
			"end\n"
		writeAliasFixture(t, filepath.Join(fishCfgDir, "config.fish"), cfg, 0600)

		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("SHELL", fishPath)

		testArgs := []string{
			`a\\b`,
			`trailing\`,
			`x\' ; touch ` + marker + ` ; \'y`,
			`a'b`,
			"two words",
		}
		wantHome := filepath.Join(home, `O'Brien\cfg\\1`)
		out, err := runAliasLoginShell(t, LoginShellCommandIn(workDir, append([]string{"mycc"}, testArgs...), "CLAUDE_CONFIG_DIR="+wantHome))
		if err != nil {
			t.Fatalf("fish login shell failed: %v\n%s", err, out)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("fish argument broke out of single quotes and executed shell syntax: %v", statErr)
		}
		raw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		realWorkDir, err := filepath.EvalSymlinks(workDir)
		if err != nil {
			realWorkDir = workDir
		}
		want := strings.Join(append([]string{realWorkDir, wantHome}, testArgs...), "\x00") + "\x00"
		if string(raw) != want {
			t.Fatalf("fish verbatim round-trip mismatch:\ngot:  %q\nwant: %q", string(raw), want)
		}
	})
}

func runAliasLoginShell(t *testing.T, argv []string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("login shell did not finish before its deadline: %v\n%s", ctx.Err(), out)
	}
	return out, err
}

func writeAliasFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
