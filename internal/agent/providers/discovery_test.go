package providers

// v1.21 revision: public catalog, wrapper forms, shell aliases and learned
// commands. These tests never run a wrapper and never touch a real shell.

import (
	"os"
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
	got := LoginShellCommand([]string{"my cc", "a'b", "--flag"})
	want := []string{"/bin/zsh", "-ilc", `'my cc' 'a'\''b' '--flag'`}
	if !slices.Equal(got, want) {
		t.Fatalf("shell command %q, want %q", got, want)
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
	if err := LearnStartupCommand("claude", "myagent --fast"); err != nil {
		t.Fatal(err)
	}
	list := learnedCLIs()
	if len(list) != 1 || list[0].Command != "myagent" || list[0].Engine != "claude" || list[0].Source != "usage" {
		t.Fatalf("learned %+v", list)
	}
	// Shell builtins, unknown executables and catalog commands are not learned.
	for _, line := range []string{"cd /tmp", "missing-command", "claude --resume x"} {
		if err := LearnStartupCommand("claude", line); err != nil {
			t.Fatal(err)
		}
	}
	if l := learnedCLIs(); len(l) != 1 {
		t.Fatalf("learned extra commands: %+v", l)
	}
	// A repeated use does not create another entry.
	if err := LearnStartupCommand("codex", "myagent"); err != nil {
		t.Fatal(err)
	}
	if l := learnedCLIs(); len(l) != 1 || l[0].Engine != "claude" {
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
