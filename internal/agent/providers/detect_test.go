package providers

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/paths"
	"loom/internal/testisolate"
)

// cliFixture is a PATH directory of fake CLIs. Every fake appends
// "<name> <args>|<stdin tty?>" to $FAKE_LOG when it runs.
type cliFixture struct {
	t   *testing.T
	dir string
	log string
}

func newCLIFixture(t *testing.T) *cliFixture {
	t.Helper()
	base := t.TempDir()
	f := &cliFixture{t: t, dir: filepath.Join(base, "bin"), log: filepath.Join(base, "runs.log")}
	if err := os.MkdirAll(f.dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", f.dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	// Alias discovery runs $SHELL; tests use an inert one unless they provide
	// their own fake shell.
	f.shell(`exit 0`)
	// gemcc-style wrappers exec the fake claude, never a real one.
	t.Setenv("PATH", testisolate.Path(f.dir))
	t.Setenv("FAKE_LOG", f.log)
	return f
}

// shell installs a fake login shell for alias discovery.
func (f *cliFixture) shell(body string) {
	f.t.Helper()
	path := filepath.Join(filepath.Dir(f.dir), "shell")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		f.t.Fatal(err)
	}
	f.t.Setenv("SHELL", path)
}

const logLine = `t=notty; [ -t 0 ] && t=tty; echo "$(basename "$0") $*|$t" >> "$FAKE_LOG"` + "\n"

func (f *cliFixture) script(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte("#!/bin/sh\n"+logLine+body), 0755); err != nil {
		f.t.Fatal(err)
	}
}

// nodeScript is a CLI as npm installs it (claude, codex themselves): a node
// script, the only kind of candidate detection runs.
func (f *cliFixture) nodeScript(name, js string) {
	f.t.Helper()
	body := "#!/usr/bin/env node\n" + `const fs = require('fs'), path = require('path'); fs.appendFileSync(process.env.FAKE_LOG, path.basename(process.argv[1]) + ' ' + process.argv.slice(2).join(' ') + '|' + (process.stdin.isTTY ? 'tty' : 'notty') + '\n');` + "\n" + js
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cliFixture) runs() []string {
	b, _ := os.ReadFile(f.log)
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(b)), " ", "_"))
}

func (f *cliFixture) standardSet() {
	f.nodeScript("claude", `console.log("2.1.0 (Claude Code)")`+"\n")
	f.script("codex-real", `echo "codex-cli 0.151.0"`+"\n")
	f.script("codex", `REAL_CODEX="`+f.dir+`/codex-real"`+"\n"+`exec "$REAL_CODEX" -c model_provider=x "$@"`+"\n")
	// A wrapper with an unknown name, found by its exec claude.
	f.script("mycc", "# mine\nif [ \"$1\" = --version ]; then\n  exec claude \"$@\"\nfi\nexit 7\n")
	f.script("gemcc", "exec claude \"$@\"\n")
	// A public other-engine CLI (no catalog flags needed) and a wrapper around
	// an official npm package.
	f.script("opencode", `echo "opencode 1.0"`+"\n")
	f.script("gemini", "exec node /opt/node_modules/@google/gemini-cli/dist/index.js \"$@\"\n")
	f.script("dscc", "exit 3\n") // a private name is no longer special
	// Backups, helpers and scripts that are not agents are never run.
	f.script("gemcc.bak", "exec claude \"$@\"\n")
	f.script("codex.wrapper.bak", "exec codex \"$@\"\n")
	f.script("gemcc-task", "exec claude \"$@\"\n")
	f.script("agy-real.123.old", "exec claude \"$@\"\n")
	f.script("hello", "# talks to claude and codex in comments only\necho hi\n")
	f.script("launcher", "# starts a team server\nagent=\"claude-code\"\necho started\n")
	f.script("nodecc", "# runs @anthropic-ai/claude-code from its own copy\necho \"2.1.0 (Claude Code)\"\n")
	if err := os.WriteFile(filepath.Join(f.dir, "notexec"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0644); err != nil {
		f.t.Fatal(err)
	}
	// trae-claude → mycc is the same file and is listed once.
	if err := os.Symlink(filepath.Join(f.dir, "mycc"), filepath.Join(f.dir, "aliascc")); err != nil {
		f.t.Fatal(err)
	}
}

func TestScreenCLIsReadsWithoutRunning(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.standardSet()
	var names []string
	for _, c := range ScreenCLIs(CLIDirs()) {
		names = append(names, c.Command+":"+c.Hint)
	}
	slices.Sort(names)
	want := []string{"aliascc:claude", "claude:claude", "codex:codex", "gemcc:claude", "gemini:other", "mycc:claude", "opencode:other"}
	if !slices.Equal(names, want) {
		t.Fatalf("candidates %v, want %v", names, want)
	}
	if runs := f.runs(); len(runs) != 0 {
		t.Fatalf("screening ran %v", runs)
	}
}

func TestRefreshCLIsProbesAndCaches(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.standardSet()
	f.nodeScript("claude", `
if (process.cwd() !== fs.realpathSync(process.env.HOME) || process.env.PWD !== process.env.HOME) process.exit(1)
console.log("2.1.0 (Claude Code)")
`)
	cache, _ := cliCachePath()
	clis, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]CLI{}
	var order []string
	for _, c := range clis {
		got[c.Command] = c
		order = append(order, c.Command)
	}
	if !slices.Equal(order, []string{"claude", "codex", "gemini", "opencode", "gemcc", "mycc"}) {
		t.Fatalf("order %v", order)
	}
	check := func(command, name, engine, version, source string, available bool) {
		t.Helper()
		c := got[command]
		if c.Name != name || c.Engine != engine || c.Version != version || c.Available != available || c.Path != filepath.Join(f.dir, command) || c.Source != source {
			t.Fatalf("%s: %+v", command, c)
		}
	}
	// Only claude itself (a node script) runs; wrappers are judged by their
	// content, other engines by name, and none of them has a version.
	check("claude", "Claude Code", "claude", "2.1.0 (Claude Code)", "path", true)
	check("codex", "Codex", "codex", "", "path", true)
	check("gemini", "Gemini CLI", "other", "", "wrapper", true)
	check("opencode", "OpenCode", "other", "", "path", true)
	check("gemcc", "gemcc", "claude", "", "wrapper", true)
	check("mycc", "mycc", "claude", "", "wrapper", true)

	// Never with a terminal on stdin, only with --version, only claude.
	if runs := f.runs(); !slices.Equal(runs, []string{"claude_--version|notty"}) {
		t.Fatalf("runs %v", runs)
	}
	info, err := os.Stat(cache)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("cache %v %v", info, err)
	}

	// Unchanged files are not run again; a changed one is.
	os.Remove(f.log)
	if _, err := RefreshCLIs(CLIDirs(), cache); err != nil {
		t.Fatal(err)
	}
	if runs := f.runs(); len(runs) != 0 {
		t.Fatalf("cached CLIs ran again: %v", runs)
	}
	f.nodeScript("claude", `console.log("2.2.0 (Claude Code)")`+"\n")
	f.script("traex", `echo "traex 1.5.0"`+"\n")
	clis, _ = RefreshCLIs(CLIDirs(), cache)
	if runs := f.runs(); !slices.Equal(runs, []string{"claude_--version|notty"}) {
		t.Fatalf("after change: %v", runs)
	}
	for _, c := range clis {
		if c.Command == "claude" && c.Version != "2.2.0 (Claude Code)" {
			t.Fatalf("claude: %+v", c)
		}
	}
	// The cache alone serves the list without running anything.
	os.Remove(f.log)
	if cached := cachedCLIs(cache, aliasHints()); len(cached) != len(clis) || len(f.runs()) != 0 {
		t.Fatalf("cached %+v, runs %v", cached, f.runs())
	}
}

// A symlink to a wrapper (trae-claude → traecc) is the same file: the list has
// it once, under the shorter command, and the other name stays on Links so a
// terminal that runs it is still recognised.
func TestRefreshCLIsKeepsSymlinkAliasesAsLinks(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.standardSet()
	// opencode has no wrapper signature. Its symlink only exists in the
	// detector's search directory, outside the process's PATH.
	t.Setenv("PATH", testisolate.Path())
	if err := os.Symlink("opencode", filepath.Join(f.dir, "myop")); err != nil {
		t.Fatal(err)
	}
	f.shell(`printf '%s\n' "alias aliascc='codex'" "alias myop='claude'"`)
	cache, _ := cliCachePath()
	clis, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	links := func(list []CLI) map[string][]string {
		out := map[string][]string{}
		for _, c := range list {
			if len(c.Links) > 0 {
				out[c.Command] = c.Links
			}
		}
		return out
	}
	want := map[string][]string{"mycc": {"aliascc"}, "opencode": {"myop"}}
	if got := links(clis); !reflect.DeepEqual(got, want) {
		t.Fatalf("links %v, want %v", got, want)
	}
	for _, c := range clis {
		if c.Command == "aliascc" && !c.Alias {
			t.Fatalf("the alias is listed as its own CLI: %+v", c)
		}
	}
	profiles, err := SnapshotProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := MatchProfile("aliascc", profiles); !ok || p.Alias || p.Command != "mycc" || p.Engine != "claude" {
		t.Errorf("bare symlink picked another engine: %+v", p)
	}
	if p, ok := MatchProfile("aliascc (alias)", profiles); !ok || !p.Alias || p.Engine != "codex" {
		t.Errorf("cannot select the same-name shell alias: %+v", p)
	}
	if p, ok := MatchProfile("myop", profiles); !ok || p.Alias || p.Command != "opencode" {
		t.Errorf("link to a public CLI picked the alias: %+v", p)
	}
	// The cache alone serves the same links.
	if got := links(cachedCLIs(cache, aliasHints())); !reflect.DeepEqual(got, want) {
		t.Fatalf("cached links %v, want %v", got, want)
	}
}

func TestProbeTimesOut(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.nodeScript("claude", "setTimeout(() => {}, 30000)\n")
	cache, _ := cliCachePath()
	start := time.Now()
	clis, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > probeTimeout+3*time.Second {
		t.Fatalf("took %v", took)
	}
	if len(clis) != 1 || clis[0].Available || clis[0].Engine != "claude" {
		t.Fatalf("slow claude: %+v", clis)
	}
}

// Wrappers and other engines start local services (shims, bridges) before
// they exec anything, so they are never run: only a public CLI binary or its
// npm node script is probed with --version.
func TestWrappersAndOtherEnginesAreNeverRun(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	marker := filepath.Join(t.TempDir(), "started")
	start := "touch " + marker + "\n"
	f.script("gemini", start+"exec gemini-real \"$@\"\n")
	f.script("opencode", start+"exec node /opt/opencode-ai/bin/opencode \"$@\"\n")
	f.script("cursor-agent", start+"echo cursor\n")
	f.script("amp", start+"echo amp\n")
	f.script("gemcc", start+"exec claude \"$@\"\n")
	f.script("mycodex", start+"exec /opt/codex/bin/codex \"$@\"\n")
	f.script("codex", start+"exec /opt/codex/bin/codex \"$@\"\n") // a codex that is a shell wrapper
	// Two-level chain: outer → inner → claude. Only content is read.
	f.script("outer", start+"exec inner \"$@\"\n")
	f.script("inner", start+"exec claude \"$@\"\n")
	cache, _ := cliCachePath()
	clis, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	if runs := f.runs(); len(runs) != 0 {
		t.Fatalf("ran %v", runs)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a wrapper was executed")
	}
	want := map[string]string{"gemini": "other", "opencode": "other", "cursor-agent": "other", "amp": "other", "gemcc": "claude", "mycodex": "codex", "codex": "codex", "outer": "claude", "inner": "claude"}
	for _, c := range clis {
		if want[c.Command] != c.Engine || c.Version != "" || !c.Available {
			t.Fatalf("%s: %+v", c.Command, c)
		}
		delete(want, c.Command)
	}
	if len(want) != 0 {
		t.Fatalf("missing %v", want)
	}
}

func TestCatalogAppliesConfigOverDetection(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.standardSet()
	manual := filepath.Join(t.TempDir(), "manualcodex")
	os.WriteFile(manual, []byte("#!/bin/sh\necho manual\n"), 0755)
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	os.MkdirAll(filepath.Dir(config), 0700)
	os.WriteFile(config, []byte(`{"profiles":[
		{"name":"Manual","engine":"codex","command":"`+manual+`"},
		{"name":"Gem","command":"gemcc","args":["--model","m"]},
		{"command":"`+filepath.Join(f.dir, "opencode")+`","hidden":true}
	]}`), 0600)
	cold, err := Catalog()
	WaitDetectedCLIs()
	if err != nil || len(cold) != 1 || cold[0].Name != "Manual" {
		t.Fatalf("catalog before discovery: %+v, %v", cold, err)
	}
	list, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	byName := map[string]ProfileInfo{}
	for _, p := range list {
		names = append(names, p.Name)
		byName[p.Name] = p
	}
	if !slices.Equal(names, []string{"Manual", "Gem", "OpenCode", "Claude Code", "Codex", "Gemini CLI", "mycc"}) {
		t.Fatalf("names %v", names)
	}
	if p := byName["Manual"]; p.Source != "config" || !p.Available || p.Path != manual || p.Engine != "codex" {
		t.Fatalf("manual %+v", p)
	}
	if p := byName["Gem"]; p.Source != "wrapper" || p.Engine != "claude" || p.Command != "gemcc" || !slices.Equal(p.Args, []string{"--model", "m"}) || p.Version != "" {
		t.Fatalf("gem %+v", p)
	}
	if p := byName["OpenCode"]; !p.Hidden || p.Engine != "other" || p.Source != "path" {
		t.Fatalf("opencode %+v", p)
	}
	if p, err := TaskProfile("gemcc"); err != nil || p.Name != "Gem" || p.Path != filepath.Join(f.dir, "gemcc") {
		t.Fatalf("task profile %+v %v", p, err)
	}
	if _, err := StartTaskSpec(TaskSpec{CLI: "opencode", Workdir: t.TempDir(), Prompt: "hi"}, "/example/argo"); err == nil || !strings.Contains(err.Error(), "cannot run background tasks") {
		t.Fatalf("other engine task: %v", err)
	}
	if UnmanagedEngine("mycc") != "claude" || UnmanagedEngine("opencode") != "other" || UnmanagedEngine("nonesuch") != "" {
		t.Fatal("unmanaged engines")
	}

	os.WriteFile(config, []byte(`{"profiles":[{"name":"X","command":"nothing-here"}]}`), 0600)
	if _, err := Catalog(); err == nil {
		t.Fatal("an undetected profile without engine was accepted")
	}
	os.WriteFile(config, []byte(`{"profiles":[{"name":"X","engine":"bash","command":"x"}]}`), 0600)
	if _, err := Catalog(); err == nil {
		t.Fatal("unknown engine accepted")
	}
}

func TestCLIPathThroughSymlinkParent(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.script("persona", "exec claude \"$@\"\n")
	bin := paths.Canonical(t.TempDir())
	if err := os.Mkdir(filepath.Join(bin, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.dir, "link")
	if err := os.Symlink(filepath.Join(bin, "child"), link); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(bin, "persona")
	writeAliasFixture(t, want, "#!/bin/sh\nexec codex \"$@\"\n", 0700)
	t.Setenv("PATH", link+"/..")
	t.Setenv("LOOM_CLI_PATH", link+"/..")
	DetectCLIsNow()
	p, err := TaskProfile("persona")
	if err != nil || p.Path != want || p.Engine != "codex" {
		t.Errorf("discovery selected the wrong CLI: %+v, %v", p, err)
	}
	if got, err := resolveCommand("persona"); err != nil || got != want {
		t.Errorf("PATH selected %q, want %q: %v", got, want, err)
	}
}

func TestProfilesShareDetectedExecutable(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.script("persona", "exec claude \"$@\"\n")
	// The discovery directory and the daemon's PATH can contain different
	// files. Both accounts must launch the file selected by discovery.
	other := t.TempDir()
	writeAliasFixture(t, filepath.Join(other, "persona"), "#!/bin/sh\nexit 1\n", 0700)
	t.Setenv("PATH", other)
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	writeAliasFixture(t, config, `{"profiles":[
		{"name":"First","command":"persona","engine":"claude","native_home":"/one"},
		{"name":"Second","command":"persona","engine":"claude","native_home":"/two"}
	]}`, 0600)
	t.Cleanup(WaitDetectedCLIs)
	for name, home := range map[string]string{"First": "/one", "Second": "/two"} {
		p, err := TaskProfile(name)
		if err != nil || p.Path != filepath.Join(f.dir, "persona") || p.NativeHome != home || p.Alias {
			t.Errorf("%s lost its detected file or home: %+v, %v", name, p, err)
		}
	}
}

func TestColdRecordedFileProfile(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.script("persona", "exec codex \"$@\"\n")
	alias := false
	saved := TaskMeta{CLI: "persona", Engine: "codex", Profile: "persona", ProfileAlias: &alias}
	p, err := saved.ResolveProfile()
	WaitDetectedCLIs()
	if err != nil || p.Alias || p.Path != filepath.Join(f.dir, "persona") {
		t.Fatalf("cold file restore: %+v, %v", p, err)
	}
}

func TestColdProfileMissScansOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.shell(`echo scan >> "$FAKE_LOG"; exit 1`)
	f.script("persona", "exec codex \"$@\"\n")
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	writeAliasFixture(t, config, `{"profiles":[{"command":"persona","name":"Local"}]}`, 0600)
	if _, err := TaskProfile("missing"); err == nil || len(f.runs()) != 1 {
		t.Fatalf("cold miss: %v, runs %v", err, f.runs())
	}
	f.script("missing", "exec codex \"$@\"\n")
	if p, err := TaskProfile("missing"); err != nil || p.Path != filepath.Join(f.dir, "missing") {
		t.Fatalf("installed after first scan: %+v, %v", p, err)
	}
}

func TestAliasCacheFollowsHomeTarget(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.shell(`[ . -ef "$HOME" ] && cat "$HOME/aliases"`)
	link := filepath.Join(t.TempDir(), "home")
	t.Setenv("HOME", link)
	point := func(engine string) {
		home := t.TempDir()
		writeAliasFixture(t, filepath.Join(home, "aliases"), "alias persona='"+engine+"'\n", 0600)
		if err := os.Symlink(home, link+".next"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(link+".next", link); err != nil {
			t.Fatal(err)
		}
	}
	point("claude")
	checkAliasCacheChange(t, "claude", "codex", func() { point("codex") })
}

func TestCLIListDropsPreviousHome(t *testing.T) {
	if isolate(t) {
		return
	}
	newCLIFixture(t)
	t.Setenv("LOOM_CLI_PATH", "")
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	writeAliasFixture(t, filepath.Join(bin, "persona"), "#!/bin/sh\nexec codex \"$@\"\n", 0700)
	DetectCLIsNow()
	if list := DetectedCLIs(); len(list) != 1 || list[0].Command != "persona" {
		t.Fatalf("first home: %+v", list)
	}
	t.Setenv("HOME", t.TempDir())
	defer WaitDetectedCLIs()
	if list := DetectedCLIs(); len(list) != 0 {
		t.Fatalf("previous user's CLI remained in the cold list: %+v", list)
	}
}

func TestExcludedCLINames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"codex.wrapper.bak", "traecodex.bak_20260922104739", "gemcc.bak", "agy-real", "agy-real.1.old", "codex-real", "gemcc-task", "x~", ".hidden"} {
		if !excludedCLI(name) {
			t.Errorf("%s not excluded", name)
		}
	}
	for _, name := range []string{"codex", "codex-alt", "traecodex", "trae-claude", "gemcc"} {
		if excludedCLI(name) {
			t.Errorf("%s excluded", name)
		}
	}
}

// FT8-02 「重新检测」: a CLI installed while a scan is already running (its
// directory listing done, a slow --version probe pending) is listed after
// RescanCLIs, which must not settle for the pass that began before.
func TestRescanSeesCLIInstalledDuringScan(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.nodeScript("codex", `setTimeout(() => console.log("codex-cli 0.151.0"), 500)`+"\n") // probed, slowly
	DetectedCLIs()                                                                        // starts the background pass
	time.Sleep(100 * time.Millisecond)
	f.script("opencode", `echo "opencode 1.0"`+"\n")
	RescanCLIs()
	var names []string
	for _, c := range DetectedCLIs() {
		names = append(names, c.Command)
	}
	if !slices.Contains(names, "opencode") || !slices.Contains(names, "codex") {
		t.Fatalf("after RescanCLIs: %v", names)
	}
}

func TestAliasCacheZeroSpawnsDirsReuseAndRescanForce(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	home := filepath.Dir(f.dir)
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("# stable\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Reset in-memory shellDefsCache so this test starts clean.
	shellDefsCache.mu.Lock()
	shellDefsCache.stamp = ""
	shellDefsCache.mu.Unlock()

	shellRunsFile := filepath.Join(home, "alias-shell-runs")
	aliasSourceFile := filepath.Join(home, "sourced-aliases")
	if err := os.WriteFile(aliasSourceFile, []byte("alias cc='claude --model fast'\nalias wrapalias='laterwrap'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.shell(`printf 'run\n' >> '` + shellRunsFile + `'` + "\n" + `cat '` + aliasSourceFile + `'`)

	countRuns := func() int {
		b, err := os.ReadFile(shellRunsFile)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "run")
	}
	hasCmd := func(list []CLI, cmd string) bool {
		return slices.ContainsFunc(list, func(c CLI) bool { return c.Command == cmd && c.Alias && c.Source == "alias" })
	}

	cache, err := cliCachePath()
	if err != nil {
		t.Fatal(err)
	}

	// 1. First refresh spawns shell once and caches aliases to disk.
	clis, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	if !hasCmd(clis, "cc") || hasCmd(clis, "wrapalias") {
		t.Fatalf("first refresh aliases unexpected: %+v", clis)
	}
	if n := countRuns(); n != 1 {
		t.Fatalf("first refresh spawned shell %d times, want 1", n)
	}

	// 2. Second refresh with unchanged rc files spawns ZERO shells.
	clis2, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	if !hasCmd(clis2, "cc") {
		t.Fatalf("second refresh lost cached alias: %+v", clis2)
	}
	if n := countRuns(); n != 1 {
		t.Fatalf("second refresh with unchanged rc spawned shell (%d total), want 1", n)
	}

	// 3. Read-only cachedCLIs serves cached alias with zero spawns.
	cached := cachedCLIs(cache, aliasHints())
	if !hasCmd(cached, "cc") {
		t.Fatalf("cachedCLIs did not serve alias: %+v", cached)
	}
	if n := countRuns(); n != 1 {
		t.Fatalf("cachedCLIs spawned shell (%d total), want 1", n)
	}

	// 4. Changing dirs (adding a dir containing laterwrap) invalidates disk
	// alias_stamp, but reuses in-memory shellDefinitions with ZERO shell spawns!
	dir2 := filepath.Join(home, "bin2")
	if err := os.MkdirAll(dir2, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "laterwrap"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", f.dir+string(filepath.ListSeparator)+dir2)
	clis3, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	if !hasCmd(clis3, "cc") || !hasCmd(clis3, "wrapalias") {
		t.Fatalf("dirs change did not re-evaluate cached shellDefinitions: %+v", clis3)
	}
	if n := countRuns(); n != 1 {
		t.Fatalf("dirs change spawned shell (%d total), want 1 (reused in-memory shellDefinitions)", n)
	}

	// 5. RescanCLIs() forces alias refresh even when rc files are unchanged
	// (picking up edits to sourced files).
	if err := os.WriteFile(aliasSourceFile, []byte("alias cc='claude'\nalias fresh='codex'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	RescanCLIs()
	afterRescan := DetectedCLIs()
	if !hasCmd(afterRescan, "fresh") {
		t.Fatalf("RescanCLIs did not force-refresh sourced alias: %+v", afterRescan)
	}
	if n := countRuns(); n != 2 {
		t.Fatalf("RescanCLIs shell runs = %d, want 2", n)
	}

	// 6. Relative XDG_CACHE_HOME must be rejected by cliCachePath().
	t.Setenv("XDG_CACHE_HOME", "disabled-relative-cache")
	if p, err := cliCachePath(); err == nil {
		t.Fatalf("relative XDG_CACHE_HOME accepted: %q", p)
	}
}

func TestScreenCLIsFastScreeningAndEdgeCases(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)

	// Populate 40 x 200 KiB ELF-like binaries + 20 x 200 KiB Python/Perl scripts
	// (~12 MiB total <= scriptMax). Fast screening must reject them from the
	// 512-byte stack header without reading or allocating their bodies.
	binPayload := append([]byte("\x7fELF\x02\x01\x01\x00"), bytes.Repeat([]byte{0x90}, 200<<10)...)
	for i := range 40 {
		p := filepath.Join(f.dir, fmt.Sprintf("bin-%02d", i))
		if err := os.WriteFile(p, binPayload, 0755); err != nil {
			t.Fatal(err)
		}
	}
	pyPayload := append([]byte("#!/usr/bin/env python3\n# "), bytes.Repeat([]byte("a"), 200<<10)...)
	for i := range 20 {
		p := filepath.Join(f.dir, fmt.Sprintf("py-%02d", i))
		if err := os.WriteFile(p, pyPayload, 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Edge cases:
	// 1. claude with `#!/usr/bin/env -S node` -> Native: true
	if err := os.WriteFile(filepath.Join(f.dir, "claude"), []byte("#!/usr/bin/env -S node\nconsole.log('ok')\n"), 0755); err != nil {
		t.Fatal(err)
	}
	// 2. aider (known non-shell catalog CLI) with `#!/usr/bin/env python3`
	if err := os.WriteFile(filepath.Join(f.dir, "aider"), pyPayload, 0755); err != nil {
		t.Fatal(err)
	}
	// 3. 1-line script without trailing newline
	if err := os.WriteFile(filepath.Join(f.dir, "oneline"), []byte("#!/bin/sh"), 0755); err != nil {
		t.Fatal(err)
	}
	// 4. >512-byte shebang wrapper around claude
	longShebang := "#!/bin/sh " + strings.Repeat(" ", shebangHeaderMax+32) + "\nexec claude \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.dir, "longshebang"), []byte(longShebang), 0755); err != nil {
		t.Fatal(err)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	cands := ScreenCLIs([]string{f.dir})
	runtime.ReadMemStats(&after)

	if delta := after.TotalAlloc - before.TotalAlloc; delta >= 4<<20 {
		t.Fatalf("ScreenCLIs allocated %.1f MiB across 12 MiB of binaries/python scripts; expected bounded header-only reads", float64(delta)/(1<<20))
	}

	byCmd := map[string]Candidate{}
	for _, c := range cands {
		byCmd[c.Command] = c
	}
	if c, ok := byCmd["claude"]; !ok || !c.Native || c.Hint != "claude" {
		t.Fatalf("env -S node claude = %+v (ok=%v), want Native=true Hint=claude", c, ok)
	}
	if c, ok := byCmd["aider"]; !ok || c.Native || c.Hint != "other" || c.Source != "path" {
		t.Fatalf("python aider = %+v (ok=%v), want Native=false Hint=other Source=path", c, ok)
	}
	if _, ok := byCmd["oneline"]; ok {
		t.Fatal("1-line #!/bin/sh unexpectedly detected as agent")
	}
	if c, ok := byCmd["longshebang"]; !ok || c.Hint != "claude" || c.Source != "wrapper" {
		t.Fatalf(">512B shebang wrapper = %+v (ok=%v), want Hint=claude Source=wrapper", c, ok)
	}

	// In-place overwrite invalidation: overwrite longshebang with non-wrapper
	// content without changing directory mtime, and verify ScreenCLIs sees it.
	if err := os.WriteFile(filepath.Join(f.dir, "longshebang"), []byte("#!/bin/sh\necho nothing\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cands2 := ScreenCLIs([]string{f.dir})
	if slices.ContainsFunc(cands2, func(c Candidate) bool { return c.Command == "longshebang" }) {
		t.Fatal("in-place overwrite of wrapper was not invalidated on next ScreenCLIs")
	}
}
