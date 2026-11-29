package providers

import (
	"os"
	"path/filepath"
	"testing"
)

// cli_gaps 缺口 5: traecodex-style wrappers invoke the CLI through a variable
// set in the script (`exec "$REAL_CODEX"`) and a symlink into the official
// package. Both are read, never run; anything that would need the shell to
// decide stays unrecognised.
func TestWrapperVariableForms(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	home := filepath.Dir(f.dir)
	t.Setenv("HOME", home)
	pkg := filepath.Join(home, "opt", "lib", "node_modules", "@openai", "codex", "bin", "codex.js")
	if err := os.MkdirAll(filepath.Dir(pkg), 0700); err != nil {
		t.Fatal(err)
	}
	// The official launcher spawns a native binary this analyzer cannot see;
	// only its package path identifies it.
	if err := os.WriteFile(pkg, []byte("#!/usr/bin/env node\nrequire('child_process').spawn(process.execPath)\n"), 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "opt", "codex-real")
	if err := os.Symlink("lib/node_modules/@openai/codex/bin/codex.js", link); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	start := "touch " + marker + "\n"
	f.script("traecodex", start+`REAL_CODEX="$HOME/opt/codex-real"`+"\n"+`exec "$REAL_CODEX" -c model_provider="traex" -c model="m" "$@"`+"\n")
	f.script("defaultcodex", `BIN="${CODEX_BIN:-$HOME/opt/codex-real}"`+"\nexec \"$BIN\" \"$@\"\n")
	f.script("exportcodex", "export TOOL_DIR=~/opt\nexec \"${TOOL_DIR}/codex-real\" \"$@\"\n")
	f.script("linkcodex", "exec "+link+" \"$@\"\n")
	f.script("varclaude", "CLI=claude\nexec \"$CLI\" --settings x \"$@\"\n")
	f.script("vargemini", `GEMINI_JS="$HOME/opt/lib/node_modules/@google/gemini-cli/dist/index.js"`+"\nexec node \"$GEMINI_JS\" --model m \"$@\"\n")
	// Not decidable without running something.
	f.script("subst", "REAL=$(command -v codex-real)\nexec \"$REAL\" \"$@\"\n")
	f.script("envonly", "exec \"$SOME_CODEX_BIN\" \"$@\"\n")
	f.script("positional", "exec \"$1\" codex\n")
	f.script("conflict", "R=$HOME/opt/codex-real\nR=claude\nexec \"$R\" \"$@\"\n")
	f.script("prefix", "R=claude exec \"$R\"\n")

	got := map[string]Candidate{}
	for _, c := range ScreenCLIs(CLIDirs()) {
		got[c.Command] = c
	}
	for command, engine := range map[string]string{
		"traecodex": "codex", "defaultcodex": "codex", "exportcodex": "codex", "linkcodex": "codex",
		"varclaude": "claude", "vargemini": "other",
	} {
		if c, ok := got[command]; !ok || c.Hint != engine || c.Source != "wrapper" {
			t.Errorf("%s: %+v, want a %s wrapper", command, c, engine)
		}
	}
	for _, command := range []string{"subst", "envonly", "positional", "conflict", "prefix"} {
		if c, ok := got[command]; ok {
			t.Errorf("%s unexpectedly detected: %+v", command, c)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a wrapper was executed")
	}
}

func TestScriptVarsExpand(t *testing.T) {
	t.Setenv("HOME", "/h")
	v := newScriptVars()
	for _, line := range []string{`A=/x`, `export B="$A/b"`, `readonly -x C=${B}/c`, `D=${UNSET:-$A/d}`, `E=${A:-/no}`, `F=$(pwd)`, `G=$UNSET/g`, `H=1 run`} {
		v.assign(line)
	}
	for _, c := range []struct {
		word, want string
		ok         bool
	}{
		{"$A", "/x", true}, {"$B", "/x/b", true}, {"$C", "/x/b/c", true}, {"$D", "/x/d", true},
		{"$E", "/x", true}, {"~/bin", "/h/bin", true}, {"${HOME}/.local/bin/codex-real", "/h/.local/bin/codex-real", true},
		{"$F", "", false}, {"$G", "", false}, {"$H", "", false}, {"$1", "", false}, {"${A#x}", "", false}, {"`id`", "", false},
	} {
		got, ok := v.expand(c.word)
		if got != c.want || ok != c.ok {
			t.Errorf("%q → (%q, %v), want (%q, %v)", c.word, got, ok, c.want, c.ok)
		}
	}
}
