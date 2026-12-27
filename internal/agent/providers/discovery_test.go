package providers

// v1.21 revision: public catalog, wrapper forms, shell aliases and learned
// commands. These tests never run a wrapper and never touch a real shell.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

func TestAnalyzeWrapperBoundsReferencedExecutableRead(t *testing.T) {
	f := newCLIFixture(t)
	large := filepath.Join(f.dir, "large-native")
	file, err := os.OpenFile(large, os.O_CREATE|os.O_RDWR, 0755)
	if err != nil {
		t.Fatal(err)
	}
	if err = file.Truncate(300 << 20); err != nil {
		file.Close()
		t.Fatal(err)
	}
	file.Close()
	f.script("launcher", "exec "+large+"\n")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, ok := analyzeWrapper(filepath.Join(f.dir, "launcher"), []string{f.dir}, 0, map[string]bool{})
	runtime.ReadMemStats(&after)
	if ok {
		t.Fatal("unrecognised binary treated as an agent")
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta >= 8<<20 {
		t.Fatalf("wrapper discovery allocated %.1f MiB for a referenced 300 MiB binary; reads must be bounded", float64(delta)/(1<<20))
	}
}

// privateWrapperNames are one user's personal packaging names. The product
// catalog must not know them; wrappers are found by content instead.
var privateWrapperNames = []string{
	"gemcc", "mycc", "dscc", "altcc", "dcc", "traexcc", "trae-claude",
	"codex-alt", "traecodex", "trae-codex", "traex", "coco",
}

func TestCatalogHasNoPrivateWrapperNames(t *testing.T) {
	t.Parallel()
	for _, name := range privateWrapperNames {
		for _, spec := range agentCatalog {
			for _, c := range spec.Commands {
				if c == name {
					t.Fatalf("private wrapper %q is in the public catalog", name)
				}
			}
			if spec.ID == name {
				t.Fatalf("private wrapper %q is a catalog id", name)
			}
			for _, p := range spec.Packages {
				if strings.Contains(p, name) {
					t.Fatalf("private wrapper %q appears in package %q", name, p)
				}
			}
		}
		if _, _, _, ok := knownCLI(name); ok {
			t.Fatalf("knownCLI still special-cases %q", name)
		}
	}
}

func TestAgentPackageSpec(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, token, want string
	}{
		{"codex-package", "@openai/codex", "codex"},
		{"claude-package", "@anthropic-ai/claude-code", "claude"},
		{"unscoped-package", "opencode-ai", "opencode"},
		{"codex-entry", "/opt/node_modules/@openai/codex/bin/codex.js", "codex"},
		{"claude-entry", "/opt/node_modules/@anthropic-ai/claude-code/cli.js", "claude"},
		{"gemini-entry", "/opt/node_modules/@google/gemini-cli/dist/index.js", "gemini"},
		{"relative-entry", "node_modules/@openai/codex/bin/codex.js", "codex"},
		{"package-root", "/opt/node_modules/@openai/codex", "codex"},
		{"unpacked-entry", "/opt/@openai/codex/bin/codex.js", "codex"},
		{"package-prefix", "/opt/node_modules/@openai/codex-extra/bin/utility", ""},
		{"nested-platform-utility", "/opt/node_modules/@openai/codex/node_modules/@openai/codex-linux-x64/vendor/x86_64-unknown-linux-musl/codex-path/rg", ""},
		{"nested-unscoped-utility", "/opt/node_modules/@anthropic-ai/claude-code/node_modules/helper/bin/utility.js", ""},
		{"nested-official-entry", "/opt/node_modules/@anthropic-ai/claude-code/node_modules/@openai/codex/bin/codex.js", "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, ok := agentPackageSpec(tc.token)
			if ok != (tc.want != "") || spec.ID != tc.want {
				t.Fatalf("agentPackageSpec(%q) = %q, %v; want %q", tc.token, spec.ID, ok, tc.want)
			}
		})
	}
}

func TestWrapperNestedPackageUtility(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	root := filepath.Join(t.TempDir(), "node_modules", "@openai", "codex")
	marker := filepath.Join(t.TempDir(), "executed")
	body := "#!/bin/sh\nprintf executed > '" + marker + "'\n"
	utility := guardScript(t, filepath.Join(root, "node_modules", "@openai", "codex-linux-x64", "vendor", "x86_64-unknown-linux-musl", "codex-path", "rg"), body)
	entry := guardScript(t, filepath.Join(root, "bin", "codex.js"), body)
	native := guardScript(t, filepath.Join(root, "node_modules", "@openai", "codex-linux-x64", "vendor", "codex"), body)
	f.script("rg", "exec '"+utility+"' \"$@\"\n")
	f.script("search", "exec '"+utility+"' \"$@\"\n")
	f.script("node-search", "exec node '"+utility+"' \"$@\"\n")
	f.script("official-entry", "exec '"+entry+"' \"$@\"\n")
	f.script("native-agent", "exec '"+native+"' \"$@\"\n")
	got := map[string]string{}
	for _, c := range ScreenCLIs(CLIDirs()) {
		got[c.Command] = c.Hint
	}
	for _, name := range []string{"rg", "search", "node-search"} {
		if engine, ok := got[name]; ok {
			t.Errorf("nested dependency utility %s detected as %q", name, engine)
		}
	}
	for _, name := range []string{"official-entry", "native-agent"} {
		if got[name] != "codex" {
			t.Errorf("official CLI %s = %q, want codex", name, got[name])
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("screening executed a fixture: %v", err)
	}
}

func TestWrapperForms(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	marker := filepath.Join(t.TempDir(), "ran")
	start := "touch " + marker + "\n"
	f.script("direct", `claude "$@"`+"\n")
	f.script("semicolon", `echo start; claude "$@"`+"\n")
	f.script("npxcc", "exec npx @anthropic-ai/claude-code \"$@\"\n")
	f.script("pnpmcc", "exec pnpm dlx @anthropic-ai/claude-code \"$@\"\n")
	f.script("bunxcc", "exec bunx @openai/codex \"$@\"\n")
	f.script("nodecodex", "exec node /opt/node_modules/@openai/codex/bin/codex.js \"$@\"\n")
	f.script("opencode-npx", "exec npx opencode-ai \"$@\"\n")
	f.script("outer", start+"exec inner \"$@\"\n")
	f.script("inner", start+"exec gemini \"$@\"\n")
	f.script("too-deep-0", "exec too-deep-1 \"$@\"\n")
	f.script("too-deep-1", "exec too-deep-2 \"$@\"\n")
	f.script("too-deep-2", "exec too-deep-3 \"$@\"\n")
	f.script("too-deep-3", "exec claude \"$@\"\n")
	f.script("not-an-agent", "# mentions claude and @anthropic-ai/claude-code\necho claude codex\n")
	f.script("notexec", "claude \"$@\"\n")
	os.Chmod(filepath.Join(f.dir, "notexec"), 0644)

	got := map[string]string{}
	for _, c := range ScreenCLIs(CLIDirs()) {
		got[c.Command] = c.Hint
	}
	want := map[string]string{
		"direct": "claude", "semicolon": "claude", "npxcc": "claude", "pnpmcc": "claude", "bunxcc": "codex",
		"nodecodex": "codex", "opencode-npx": "other", "outer": "other",
	}
	for command, engine := range want {
		if got[command] != engine {
			t.Fatalf("%s: hint %q, want %q (all %v)", command, got[command], engine, got)
		}
	}
	// Two wrappers are read; a third hop is not guessed, and non-agent text
	// or a non-executable file is never a candidate.
	for _, command := range []string{"too-deep-0", "not-an-agent", "notexec"} {
		if _, ok := got[command]; ok {
			t.Fatalf("%s unexpectedly detected", command)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a wrapper was executed")
	}
}

func TestShellAliasDiscovery(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.shell(`printf '%s\n' "alias cc='claude --model x'" "alias myop='opencode'" "alias ls='ls --color'" "cc2 () " "{ " "  exec claude \"fresh\"" "}"`)
	aliases, reason := discoverShellCLIs(CLIDirs())
	if reason != "" {
		t.Fatalf("alias discovery skipped: %s", reason)
	}
	got := map[string]string{}
	for _, c := range aliases {
		got[c.Command] = c.Engine
		if !c.Alias || c.Source != "alias" {
			t.Fatalf("%s: %+v", c.Command, c)
		}
	}
	if got["cc"] != "claude" || got["cc2"] != "claude" || got["myop"] != "other" {
		t.Fatalf("aliases %v", got)
	}
	if _, ok := got["ls"]; ok {
		t.Fatal("an unrelated alias was listed")
	}
}

func TestAliasAndExecutableWithSameCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.script("claude", "echo from-file\n")
	f.shell(`printf '%s\n' "alias claude='codex'"`)
	RescanCLIs()
	for _, read := range []func() ([]ProfileInfo, error){Catalog, CachedCatalog} {
		list, err := read()
		if err != nil || len(list) != 2 || list[0].Alias || !list[1].Alias || list[1].Engine != "codex" ||
			list[0].Command != "claude" || list[1].Command != "claude" || list[0].Name == list[1].Name {
			t.Errorf("same-name shell alias or executable lost: %+v, %v", list, err)
			continue
		}
		profiles := ProfilesFromCatalog(list)
		if p, ok := MatchProfile("claude", profiles); !ok || p.Alias || p.Path != filepath.Join(f.dir, "claude") {
			t.Errorf("bare command no longer selects the executable: %+v", p)
		}
		if p, ok := MatchProfile(list[1].Name, profiles); !ok || !p.Alias || p.Command != "claude" {
			t.Errorf("cannot select the shell alias by name: %+v", p)
		}
	}
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	writeAliasFixture(t, config, `{"profiles":[
		{"name":"Shell","command":"claude","engine":"codex","alias":true},
		{"name":"File","command":"claude","engine":"claude"}
	]}`, 0600)
	if got := UnmanagedEngine("claude"); got != "claude" {
		t.Errorf("process classifier treated the executable as its shell alias: %q", got)
	}
	alias, err := TaskProfile("Shell")
	if err != nil || !alias.Alias || alias.Path != "" || CheckTaskProfile(alias, f.dir, AutonomyReadonly) == nil {
		t.Errorf("explicit alias became a file or bypassed the permission check: %+v, %v", alias, err)
	}
	if path, err := Executable(alias); err == nil {
		t.Errorf("alias was resolved to another profile's file %q", path)
	}
	for _, key := range []string{"File", "claude"} {
		p, err := TaskProfile(key)
		if err != nil || p.Alias || p.Name != "File" || p.Path != filepath.Join(f.dir, "claude") {
			t.Errorf("file profile %s swallowed by alias: %+v, %v", key, p, err)
		}
	}
	if err := SetFallbackModels("claude", []string{"backup"}); err != nil {
		t.Errorf("file fallback was routed to the Codex alias: %v", err)
	}
	entries, err := ConfiguredProfiles()
	if err != nil || len(entries) != 2 || len(entries[0].FallbackModels) != 0 || !slices.Equal(entries[1].FallbackModels, []string{"backup"}) {
		t.Errorf("fallback edit must affect only the executable: %+v, %v", entries, err)
	}
}

func TestAliasAndLearnedExecutableWithSameCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.script("persona", "echo from-file\n")
	f.shell(`printf '%s\n' "alias persona='codex'"`)
	path := filepath.Join(f.dir, "persona")
	// The shell expanded persona to codex. Even an argument containing
	// the exact file path is not an observation of that executable.
	if err := LearnStartupCommand("codex", "persona", ForegroundProcess{Argv: []string{"node", "/fixture/codex.js", path}}); err != nil {
		t.Fatal(err)
	}
	if got := learnedCLIs(nil, nil); len(got) != 0 {
		t.Fatalf("learned an unrelated file from the shell alias: %+v", got)
	}
	usage, file, err := readUsage()
	if err != nil {
		t.Fatal(err)
	}
	usage.Commands["persona"] = usageEntry{Engine: "codex", Last: time.Now()}
	if err := writeUsage(file, usage); err != nil {
		t.Fatal(err)
	}
	cache, err := cliCachePath()
	if err != nil {
		t.Fatal(err)
	}
	if list, err := RefreshCLIs(CLIDirs(), cache); err != nil || len(list) != 1 || !list[0].Alias {
		t.Fatalf("legacy usage shadowed the alias: %+v, %v", list, err)
	}
	if err := LearnStartupCommand("claude", "persona", ForegroundProcess{Argv: []string{"/bin/sh", path}}); err != nil {
		t.Fatal(err)
	}
	fresh, err := RefreshCLIs(CLIDirs(), cache)
	if err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string][]CLI{"fresh": fresh, "cached": cachedCLIs(cache, aliasHints())} {
		if len(list) != 2 || list[0].Source != "usage" || list[0].Engine != "claude" ||
			!list[1].Alias || list[1].Engine != "codex" || list[0].Name == list[1].Name {
			t.Errorf("%s catalog merged learned file and shell alias: %+v", name, list)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if list := cachedCLIs(cache, aliasHints()); len(list) != 1 || !list[0].Alias || list[0].Name != "persona" {
		t.Errorf("stale usage hides the remaining shell alias: %+v", list)
	}
	f.script("persona", "echo unrelated-replacement\n")
	if list := cachedCLIs(cache, aliasHints()); len(list) != 1 || !list[0].Alias {
		t.Errorf("replacement file inherited the previous usage: %+v", list)
	}
}

func TestAliasOverrideSurvivesMissingFile(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.shell(`printf '%s\n' "alias persona='claude'"`)
	RescanCLIs()
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	// Older configs edited an alias by command alone.
	writeAliasFixture(t, config, `{"profiles":[{"command":"persona","args":["legacy"]}]}`, 0600)
	list, err := Catalog()
	if err != nil || len(list) != 1 || !list[0].Alias || !slices.Equal(list[0].Args, []string{"legacy"}) {
		t.Fatalf("lost legacy alias-only override: %+v, %v", list, err)
	}
	name, engine := "Shell Persona", "claude"
	if err := EditProfile("set", "persona", ProfileEdit{Name: &name, Engine: &engine}); err != nil {
		t.Fatal(err)
	}
	p, err := TaskProfile(name)
	if err != nil || !p.Alias || p.Name != name || !slices.Equal(p.Args, []string{"legacy"}) {
		t.Fatalf("renaming legacy alias changed its launch kind: %+v, %v", p, err)
	}
	// When both overrides exist, the hidden file must not consume the alias,
	// even when it comes first and the matching file has been uninstalled.
	writeAliasFixture(t, config, `{"profiles":[
		{"command":"persona","hidden":true,"args":["file"]},
		{"command":"persona","alias":true,"args":["shell"]}
	]}`, 0600)
	RescanCLIs()
	list, err = Catalog()
	if err != nil || len(list) != 1 || !list[0].Alias || list[0].Hidden || !slices.Equal(list[0].Args, []string{"shell"}) {
		t.Errorf("file override consumed the shell alias: %+v, %v", list, err)
	}
	args := []string{"shell-edited"}
	if err := EditProfile("set", "persona", ProfileEdit{Args: &args}); err != nil {
		t.Fatal(err)
	}
	entries, err := ConfiguredProfiles()
	if err != nil || len(entries) != 2 || !slices.Equal(entries[0].Args, []string{"file"}) || !slices.Equal(entries[1].Args, args) {
		t.Errorf("editing the remaining alias changed the file: %+v, %v", entries, err)
	}
}

func TestHiddenAliasDoesNotHideReplacementFile(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.shell(`printf '%s\n' "alias persona='claude'"`)
	RescanCLIs()
	if err := EditProfile("hide", "persona", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	f.shell("exit 0")
	f.script("persona", "exec codex \"$@\"\n")
	RescanCLIs()
	list, err := Catalog()
	if err != nil || len(list) != 1 || list[0].Alias || list[0].Hidden || list[0].Engine != "codex" {
		t.Fatalf("missing hidden alias swallowed replacement file: %+v, %v", list, err)
	}
	args := []string{"--model", "only-file"}
	if err := EditProfile("set", "persona", ProfileEdit{Args: &args}); err != nil {
		t.Fatal(err)
	}
	f.shell(`printf '%s\n' "alias persona='claude'"`)
	RescanCLIs()
	list, err = Catalog()
	if err != nil || len(list) != 2 {
		t.Fatalf("cannot rediscover both CLI entries: %+v, %v", list, err)
	}
	for _, p := range list {
		if p.Alias && (!p.Hidden || len(p.Args) != 0) || !p.Alias && (p.Hidden || !slices.Equal(p.Args, args)) {
			t.Errorf("editing the replacement file changed the hidden alias: %+v", p)
		}
	}
	if err := SetModels("persona", []string{"file-model"}); err != nil {
		t.Fatal(err)
	}
	if err := EditProfile("hide", "persona", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	if err := EditProfile("show", "persona", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	entries, err := ConfiguredProfiles()
	if err != nil || len(entries) != 2 || !entries[0].Alias || !entries[0].Hidden || entries[1].Hidden ||
		!slices.Equal(entries[1].Args, args) || !slices.Equal(entries[1].Models, []string{"file-model"}) || len(entries[0].Models) != 0 {
		t.Errorf("file hide/show lost unrelated settings: %+v, %v", entries, err)
	}
}

func TestShellAliasTimeoutDoesNotBlockOtherSources(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.nodeScript("claude", `console.log("2.1.0 (Claude Code)")`+"\n")
	finished := filepath.Join(t.TempDir(), "shell-finished")
	t.Setenv("ALIAS_TEST_FINISHED", finished)
	f.shell(`sleep 30; printf done > "$ALIAS_TEST_FINISHED"`)
	old := aliasTimeout
	aliasTimeout = 150 * time.Millisecond
	defer func() { aliasTimeout = old }()
	clis, err := RefreshCLIs(CLIDirs(), mustCachePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, reason := discoverShellCLIs(CLIDirs()); !strings.Contains(reason, "超时") {
		t.Fatalf("timeout was not reported: %q", reason)
	}
	if _, err := os.Stat(finished); !os.IsNotExist(err) {
		t.Fatalf("the shell ran to completion instead of being cancelled: %v", err)
	}
	var found bool
	for _, c := range clis {
		if c.Command == "claude" {
			found = true
		}
	}
	if !found {
		t.Fatalf("PATH detection was lost after the alias timeout: %+v", clis)
	}
}

func mustCachePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(os.Getenv("XDG_CACHE_HOME"), "loom", "clis.json")
}

func TestLoginShellCommandQuotesArguments(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("SHELL", "/bin/zsh")
	got := LoginShellCommand([]string{"mycc", "two words", "a'b", "--flag"})
	if len(got) != 3 || got[0] != "/bin/zsh" || got[1] != "-ilc" || !strings.HasSuffix(got[2], `mycc 'two words' 'a'\''b' '--flag'`) {
		t.Fatalf("shell command lost its quoting: %q", got)
	}
}

func TestLearnedStartupCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(bin))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	script := filepath.Join(bin, "myagent")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	before := NewProcessClassifier()
	job := ForegroundProcess{Argv: []string{"/bin/sh", script, "--fast"}}
	if err := LearnStartupCommand("claude", "myagent --fast", job); err != nil {
		t.Fatal(err)
	}
	// Takeover checks the foreground wrapper before a background CLI
	// discovery pass may have run. Previous snapshots must stay immutable.
	if before.Known("myagent", "claude") || !NewProcessClassifier().Known("myagent", "claude") {
		t.Fatal("learned wrapper missing from the next process classification")
	}
	list := learnedCLIs(nil, nil)
	if len(list) != 1 || list[0].Command != "myagent" || list[0].Engine != "claude" || list[0].Source != "usage" {
		t.Fatalf("learned %+v", list)
	}
	// Shell builtins, unknown executables and catalog commands are not learned.
	for _, line := range []string{"cd /tmp", "missing-command", "claude --resume x"} {
		if err := LearnStartupCommand("claude", line, job); err != nil {
			t.Fatal(err)
		}
	}
	if l := learnedCLIs(nil, nil); len(l) != 1 {
		t.Fatalf("learned extra commands: %+v", l)
	}
	// A repeated use does not create another entry.
	if err := LearnStartupCommand("codex", "myagent", job); err != nil {
		t.Fatal(err)
	}
	if l := learnedCLIs(nil, nil); len(l) != 1 || l[0].Engine != "claude" {
		t.Fatalf("repeated use changed the record: %+v", l)
	}
}

func TestEditProfileHideShowAdd(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.standardSet()
	DetectCLIsNow()
	if err := EditProfile("hide", "opencode", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	list, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var hidden bool
	for _, p := range list {
		if p.Command == "opencode" {
			hidden = p.Hidden
		}
	}
	if !hidden {
		t.Fatal("hide did not apply to the detected CLI")
	}
	if err := EditProfile("show", "opencode", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	list, _ = Catalog()
	for _, p := range list {
		if p.Command == "opencode" && p.Hidden {
			t.Fatal("show did not restore the CLI")
		}
	}
	name, engine, args := "My Agent", "other", []string{"--x"}
	if err := EditProfile("add", "my-manual", ProfileEdit{Name: &name, Engine: &engine, Args: &args}); err != nil {
		t.Fatal(err)
	}
	list, _ = Catalog()
	var added bool
	for _, p := range list {
		if p.Command == "my-manual" {
			added = p.Name == "My Agent" && p.Engine == "other" && p.Source == "config" && slices.Equal(p.Args, []string{"--x"})
		}
	}
	if !added {
		t.Fatalf("manual add missing: %+v", list)
	}
	detectedName := "Detected rename"
	if err := EditProfile("set", "opencode", ProfileEdit{Name: &detectedName}); err != nil {
		t.Fatal(err)
	}
	list, err = Catalog()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range list {
		if p.Command == "opencode" {
			found = p.Name == detectedName && p.Engine == "other"
		}
	}
	if !found {
		t.Fatalf("partial edit of detected CLI: %+v", list)
	}

}

func TestRescanWithMissingHiddenCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		command, source string
		args            []string
	}{
		{command: "aider", source: "path"},
		{command: "fixture-agent", source: "alias", args: []string{"--fixture"}},
	} {
		t.Run(tc.source, func(t *testing.T) {
			f := newCLIFixture(t)
			f.script("codex", "echo launched\n")
			setPresent := func(present bool) {
				t.Helper()
				if tc.source == "alias" {
					if present {
						f.shell(`printf '%s\n' "alias fixture-agent='codex'"`)
					} else {
						f.shell("exit 0")
					}
				} else if present {
					f.script(tc.command, "exit 0\n")
				} else if err := os.Remove(filepath.Join(f.dir, tc.command)); err != nil {
					t.Fatal(err)
				}
				RescanCLIs()
			}
			setPresent(true)
			if err := EditProfile("hide", tc.command, ProfileEdit{}); err != nil {
				t.Fatal(err)
			}
			if tc.args != nil {
				if err := EditProfile("set", tc.command, ProfileEdit{Args: &tc.args}); err != nil {
					t.Fatal(err)
				}
			}
			config, err := ConfigPath()
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			checkHidden := func() {
				t.Helper()
				list, err := Catalog()
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(list, func(p ProfileInfo) bool { return p.Command == tc.command })
				if i < 0 {
					t.Fatalf("detected %s missing from catalog: %+v", tc.command, list)
				}
				if p := list[i]; !p.Hidden || !p.Available || p.Source != tc.source || p.Alias != (tc.source == "alias") || !slices.Equal(p.Args, tc.args) {
					t.Fatalf("hidden profile lost its settings or discovery metadata: %+v", p)
				}
			}
			checkHidden()

			setPresent(false)
			list, err := Catalog()
			if err != nil {
				t.Fatalf("catalog after removing %s: %v", tc.command, err)
			}
			if slices.ContainsFunc(list, func(p ProfileInfo) bool { return p.Command == tc.command }) {
				t.Fatalf("missing %s still listed: %+v", tc.command, list)
			}
			profile, err := TaskProfile("codex")
			if err != nil {
				t.Fatal(err)
			}
			executable, err := Executable(profile)
			if err != nil || executable != filepath.Join(f.dir, "codex") {
				t.Fatalf("remaining CLI resolved to %q: %v", executable, err)
			}
			if out, err := exec.Command(executable).Output(); err != nil || string(out) != "launched\n" {
				t.Fatalf("remaining fixture CLI did not launch: %q, %v", out, err)
			}

			setPresent(true)
			checkHidden()
			after, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatalf("rescanning rewrote the profile config: before %s, after %s", before, after)
			}
		})
	}
}
