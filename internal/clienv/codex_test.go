package clienv

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// codexRig is a Codex home, a login shell whose PATH holds a Go toolchain and a
// bin directory, and a config.toml whose shell_environment_policy.set writes
// PATH with a literal $PATH.
type codexRig struct {
	home, goBin, bin string
	in               Input
	file             string
}

func newCodexRig(t *testing.T, config string) codexRig {
	t.Helper()
	root := t.TempDir()
	r := codexRig{home: filepath.Join(root, "codex"), goBin: filepath.Join(root, "go", "bin"), bin: filepath.Join(root, "bin")}
	tools(t, r.goBin, "go", "gofmt")
	tools(t, r.bin, "git", "node")
	r.file = filepath.Join(r.home, "config.toml")
	write(t, r.file, strings.ReplaceAll(config, "@BIN@", r.bin), 0o600)
	r.in = Input{CodexHomes: []string{r.home}, Login: []string{"HOME=" + root, "PATH=" + r.goBin + ":" + r.bin, "GOPATH=" + root + "/gopath"}}
	return r
}

const codexConfig = `# my codex
model = "gpt-5"

[model_providers.gateway]
name = "gateway"
experimental_bearer_token = "sk-secret-token-2"

[shell_environment_policy]
inherit = "all"   # keep it
set = { PATH = "@BIN@:$PATH", TMPDIR = "$HOME/tmp", PLAIN = "value" }

[projects."/work/repo"]
trust_level = "trusted"
`

func TestScanCodexReportsKeysAndWhatPATHLoses(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	rep := Scan(r.in)
	if rep.Checked != 1 || len(rep.Files) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	f := rep.Files[0]
	if f.Path != r.file || f.Tool != ToolCodex || f.Scope != "user" || !slices.Equal(f.Keys, []string{"PATH", "TMPDIR"}) {
		t.Fatalf("file = %+v", f)
	}
	if f.PATH == nil || !slices.Equal(f.PATH.Tools, []string{"go", "gofmt"}) || !slices.Equal(f.PATH.Missing, []string{r.goBin}) || !f.Fixable {
		t.Fatalf("pathLoss = %+v fixable=%v", f.PATH, f.Fixable)
	}
	b, _ := json.Marshal(rep)
	for _, secret := range []string{"sk-secret-token-2", "gpt-5", "PLAIN", "gateway"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("report leaks %q: %s", secret, b)
		}
	}
}

// Only shell_environment_policy.set is read: the same keys elsewhere in the
// file, in other tables or as other kinds of value, are not env strings.
func TestScanCodexReadsOnlyThePolicysSet(t *testing.T) {
	for name, text := range map[string]string{
		"a PATH key of the policy itself":      "[shell_environment_policy]\nPATH = \"/a:$PATH\"\n",
		"another table named set":              "[other]\nset = { PATH = \"/a:$PATH\" }\n[mcp_servers.x.env]\nPATH = \"/a:$PATH\"\n",
		"an array table named like the policy": "[[shell_environment_policy]]\nset = { PATH = \"/a:$PATH\" }\n",
		"not a string":                         "[shell_environment_policy]\nset = { PATH = 5, HOME2 = [\"$HOME\"] }\n",
		"filters and inherit only":             "[shell_environment_policy]\ninherit = \"none\"\ninclude_only = [\"$PATH\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			r := newCodexRig(t, text)
			if rep := Scan(r.in); len(rep.Files) != 0 || rep.Checked != 1 {
				t.Fatalf("report = %+v", rep)
			}
		})
	}
}

func TestScanCodexSeesEveryWayToWriteTheTable(t *testing.T) {
	for name, text := range map[string]string{
		"inline table":      "[shell_environment_policy]\nset = { PATH = \"/a:$PATH\", B = 'x' }\n",
		"set sub-table":     "[shell_environment_policy.set]\nPATH = \"/a:$PATH\"\n",
		"dotted keys":       "[shell_environment_policy]\nset.PATH = \"/a:$PATH\"\n",
		"top-level dotted":  "shell_environment_policy.set.PATH = \"/a:$PATH\"\n",
		"quoted keys":       "[\"shell_environment_policy\"]\n\"set\" = { \"PATH\" = \"/a:$PATH\" }\n",
		"literal string":    "[shell_environment_policy.set]\nPATH = '/a:$PATH'\n",
		"multi-line string": "[shell_environment_policy.set]\nPATH = \"\"\"/a:$PATH\"\"\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			r := newCodexRig(t, text)
			rep := Scan(r.in)
			if len(rep.Files) != 1 || !slices.Equal(rep.Files[0].Keys, []string{"PATH"}) || !rep.Files[0].Fixable {
				t.Fatalf("report = %+v", rep)
			}
		})
	}
}

func TestScanCodexProjectFilesAndUnreadable(t *testing.T) {
	r := newCodexRig(t, "model = \"x\"\n")
	d := t.TempDir()
	write(t, filepath.Join(d, ".codex", "config.toml"), "[shell_environment_policy]\nset = { PATH = \"/a:$PATH\" }\n", 0o644)
	bad := t.TempDir()
	write(t, filepath.Join(bad, ".codex", "config.toml"), "[shell_environment_policy\n", 0o644)
	r.in.ProjectDirs = []string{d, bad}
	rep := Scan(r.in)
	if len(rep.Files) != 1 || rep.Files[0].Scope != "project" || rep.Files[0].Tool != ToolCodex || rep.Files[0].Fixable || rep.Files[0].PATH == nil {
		t.Fatalf("a project file is reported, never fixed: %+v", rep.Files)
	}
	if len(rep.Unread) != 1 || rep.Unread[0].Path != filepath.Join(bad, ".codex", "config.toml") || !strings.Contains(rep.Unread[0].Reason, "TOML") {
		t.Fatalf("unread = %+v", rep.Unread)
	}
}

func TestScanReportsBothCLIs(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	claude := filepath.Join(filepath.Dir(r.home), "claude")
	write(t, filepath.Join(claude, "settings.json"), `{"env": {"PATH": "/x:$PATH"}}`, 0o600)
	r.in.ClaudeHomes = []string{claude}
	rep := Scan(r.in)
	var tools []string
	for _, f := range rep.Files {
		tools = append(tools, f.Tool)
	}
	if rep.Checked != 2 || !slices.Equal(tools, []string{ToolClaude, ToolCodex}) {
		t.Fatalf("report = %+v", rep)
	}
}

func TestPlanCodexDiffShowsOnlyPATH(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	p, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	want := r.bin + ":" + r.goBin + ":" + r.bin
	if p.Tool != ToolCodex || p.Key != "PATH" || !strings.Contains(p.Diff, `-  PATH = "`+r.bin+`:$PATH"`) || !strings.Contains(p.Diff, `+  PATH = "`+want+`"`) {
		t.Fatalf("plan = %+v", p)
	}
	for _, other := range []string{"sk-secret-token-2", "TMPDIR", "gpt-5"} {
		if strings.Contains(p.Diff, other) {
			t.Fatalf("diff shows another value %q: %s", other, p.Diff)
		}
	}
	if read(t, r.file) != strings.ReplaceAll(codexConfig, "@BIN@", r.bin) {
		t.Fatal("a preview wrote the file")
	}
}

func TestApplyCodexChangesOnlyThePATHLiteral(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	before := read(t, r.file)
	p, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Apply(r.in, r.file, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	after := read(t, r.file)
	want := strings.Replace(before, `"`+r.bin+`:$PATH"`, `"`+r.bin+":"+r.goBin+":"+r.bin+`"`, 1)
	if after != want {
		t.Fatalf("after:\n%s\nwant:\n%s", after, want)
	}
	if res.Backup != r.file+".bak" || read(t, res.Backup) != before {
		t.Fatalf("backup = %+v", res)
	}
	if info, _ := os.Stat(r.file); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v: the config keeps its permission bits", info.Mode())
	}
	if rep := Scan(r.in); len(rep.Files) != 1 || !slices.Equal(rep.Files[0].Keys, []string{"TMPDIR"}) {
		t.Fatalf("PATH is clean now, TMPDIR is only reported: %+v", rep.Files)
	}
}

// Whichever way the file writes the value, everything around the one literal
// stays byte for byte, and the result is the old document with PATH replaced.
func TestApplyCodexKeepsEverythingElse(t *testing.T) {
	for name, c := range map[string]struct{ text, literal string }{
		"inline table":        {"[shell_environment_policy]\nset = { A = \"x\", PATH = \"@BIN@:$PATH\", B = 'y' } # tail\n", `"@BIN@:$PATH"`},
		"set sub-table":       {"# head\n[shell_environment_policy.set]\nA = 1\nPATH   =   \"@BIN@:${PATH}\"   # why\nB = 'y'\n", `"@BIN@:${PATH}"`},
		"dotted keys":         {"[shell_environment_policy]\nset.A = \"x\"\nset.PATH = \"@BIN@:$PATH\"\n", `"@BIN@:$PATH"`},
		"literal string":      {"[shell_environment_policy.set]\nPATH = '@BIN@:$PATH'\n", `'@BIN@:$PATH'`},
		"multi-line string":   {"[shell_environment_policy.set]\nPATH = \"\"\"\n@BIN@:$PATH\"\"\"\nB = 2\n", "\"\"\"\n@BIN@:$PATH\"\"\""},
		"crlf":                {"[shell_environment_policy]\r\nset = { PATH = \"@BIN@:$PATH\" }\r\nmodel = \"x\"\r\n", `"@BIN@:$PATH"`},
		"no trailing newline": {"[shell_environment_policy.set]\nPATH = \"@BIN@:$PATH\"", `"@BIN@:$PATH"`},
		"other PATH keys":     {"[other]\nPATH = \"top:$PATH\"\n[shell_environment_policy.set]\nPATH = \"@BIN@:$PATH\"\n[mcp_servers.x.env]\nPATH = \"mcp:$PATH\"\n", `"@BIN@:$PATH"`},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCodexRig(t, c.text)
			before := read(t, r.file)
			p, err := PlanFix(r.in, r.file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(r.in, r.file, p.Revision); err != nil {
				t.Fatal(err)
			}
			after := read(t, r.file)
			literal := strings.ReplaceAll(c.literal, "@BIN@", r.bin)
			i := strings.Index(before, literal)
			if i < 0 || !strings.HasPrefix(after, before[:i]) || !strings.HasSuffix(after, before[i+len(literal):]) {
				t.Fatalf("bytes around the literal changed:\nbefore %q\nafter  %q", before, after)
			}
			var doc struct {
				Policy struct{ Set map[string]any } `toml:"shell_environment_policy"`
				Other  map[string]any               `toml:"other"`
			}
			if err := toml.Unmarshal([]byte(after), &doc); err != nil {
				t.Fatalf("result is not TOML: %v", err)
			}
			if doc.Policy.Set["PATH"] != r.bin+":"+r.goBin+":"+r.bin {
				t.Fatalf("PATH = %v\n%s", doc.Policy.Set["PATH"], after)
			}
			if name == "other PATH keys" && doc.Other["PATH"] != "top:$PATH" {
				t.Fatalf("another table's PATH changed: %v", doc.Other)
			}
		})
	}
}

func TestApplyCodexResolvesSymlinkedConfig(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	real := filepath.Join(t.TempDir(), "dotfiles", "codex.toml")
	write(t, real, read(t, r.file), 0o640)
	os.Remove(r.file)
	if err := os.Symlink(real, r.file); err != nil {
		t.Fatal(err)
	}
	before := read(t, real)
	p, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Apply(r.in, r.file, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Lstat(r.file); info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced by a regular file")
	}
	if got := read(t, real); got == before || !strings.Contains(got, r.goBin) || res.Backup != r.file+".bak" || read(t, res.Backup) != before {
		t.Fatalf("real file %q, result %+v", got, res)
	}
}

func TestApplyCodexRefusesAStalePreview(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	p, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(read(t, r.file), `model = "gpt-5"`, `model = "o3"`, 1)
	write(t, r.file, changed, 0o600)
	if _, err := Apply(r.in, r.file, p.Revision); !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale", err)
	}
	if read(t, r.file) != changed {
		t.Fatal("a stale confirmation wrote the file")
	}
}

func TestPlanCodexRefusals(t *testing.T) {
	r := newCodexRig(t, codexConfig)
	other := filepath.Join(t.TempDir(), "config.toml")
	write(t, other, codexConfig, 0o600)
	project := filepath.Join(filepath.Dir(other), ".codex", "config.toml")
	write(t, project, "[shell_environment_policy.set]\nPATH = \"/x:$PATH\"\n", 0o600)
	for name, c := range map[string]struct {
		in   Input
		file string
		want string
	}{
		"a config.toml outside every Codex home": {r.in, other, "用户设置目录"},
		"a project file":                         {Input{CodexHomes: r.in.CodexHomes, ProjectDirs: []string{filepath.Dir(filepath.Dir(project))}, Login: r.in.Login}, project, "用户设置目录"},
		"a Claude home does not own config.toml": {Input{ClaudeHomes: r.in.CodexHomes, Login: r.in.Login}, r.file, "用户设置目录"},
		"no login shell":                         {Input{CodexHomes: r.in.CodexHomes}, r.file, "登录 shell"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PlanFix(c.in, c.file); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	for text, want := range map[string]string{
		"[shell_environment_policy.set]\nPATH = \"$NOPE/bin:$PATH\"\n":      "NOPE",
		"[shell_environment_policy.set]\nPATH = \"${PATH:-/usr/bin}:/x\"\n": "无法自动展开",
		"[shell_environment_policy.set]\nPATH = \"/usr/bin\"\n":             "不需要修复",
		"[shell_environment_policy.set]\nPATH = 5\n":                        "没有找到",
		"[shell_environment_policy.set]\nOTHER = \"$HOME\"\n":               "没有找到",
		"[shell_environment_policy\n":                                       "TOML",
		"[shell_environment_policy.set]\nPATH = \"a\"\nPATH = \"b\"\n":      "TOML",
	} {
		write(t, r.file, text, 0o600)
		if _, err := PlanFix(r.in, r.file); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: err = %v, want %q", text, err, want)
		}
	}
}

func TestEncodeTOMLRoundTrips(t *testing.T) {
	for _, s := range []string{"/a:/b", `a"b\c`, "tab\there", "line\nbreak\r", "\x1b[0m\x7f\x00", "café 中文 🚀", "", "'single'"} {
		lit, err := encodeTOML(s)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct{ V string }
		if err := toml.Unmarshal([]byte("V = "+string(lit)), &doc); err != nil || doc.V != s {
			t.Errorf("%q → %s → %q, %v", s, lit, doc.V, err)
		}
	}
}

func TestLocateTOMLReturnsTheLiteral(t *testing.T) {
	data := []byte("a = \"x\"\n[shell_environment_policy]\nset = { Q = 1, PATH = 'p:$PATH' , Z = \"z\" }\n")
	start, end, value, err := locateTOML(data, "shell_environment_policy", "set", "PATH")
	if err != nil || string(data[start:end]) != `'p:$PATH'` || value != "p:$PATH" {
		t.Fatalf("[%d:%d] %q, %q, %v", start, end, data[start:end], value, err)
	}
	for _, bad := range []string{"", "a = 1\n", "[shell_environment_policy]\nset = { PATH = 3 }\n", "[[shell_environment_policy]]\nset = { PATH = \"x\" }\n", "[shell_environment_policy\n",
		// An array table ends the policy table: its keys are not the policy's.
		"[shell_environment_policy]\ninherit = \"all\"\n[[other]]\nset = { PATH = \"x\" }\n"} {
		if _, _, _, err := locateTOML([]byte(bad), "shell_environment_policy", "set", "PATH"); err == nil {
			t.Errorf("locateTOML(%q) found a literal", bad)
		}
	}
}

// A literal that was located wrongly must not be written: the check parses
// both files and wants nothing but the one value to differ.
func TestOnlyChangedRefusesAnyOtherDifference(t *testing.T) {
	f := formats[1]
	path := []string{"shell_environment_policy", "set", "PATH"}
	data := []byte("model = \"x\"\n[shell_environment_policy.set]\nPATH = \"/a:$PATH\"\n")
	good := []byte("model = \"x\"\n[shell_environment_policy.set]\nPATH = \"/a:/b\"\n")
	if err := onlyChanged(f, data, good, path, "/a:/b"); err != nil {
		t.Fatalf("the right replacement is refused: %v", err)
	}
	for name, bad := range map[string][]byte{
		"another key changed": []byte("model = \"y\"\n[shell_environment_policy.set]\nPATH = \"/a:/b\"\n"),
		"the value is wrong":  []byte("model = \"x\"\n[shell_environment_policy.set]\nPATH = \"/a:/c\"\n"),
		"not TOML any more":   []byte("model = \"x\"\n[shell_environment_policy.set]\nPATH = /a:/b\n"),
		"a key was cut off":   []byte("[shell_environment_policy.set]\nPATH = \"/a:/b\"\n"),
		"the table was lost":  []byte("model = \"x\"\n"),
	} {
		if err := onlyChanged(f, data, bad, path, "/a:/b"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
