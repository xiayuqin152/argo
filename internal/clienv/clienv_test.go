package clienv

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// tools makes dir hold an executable file for each name.
func tools(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func write(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rig is a Claude home, a login shell whose PATH holds a Go toolchain and a
// bin directory, and a settings.json that writes PATH with a literal $PATH.
type rig struct {
	home, goBin, bin string
	in               Input
	file             string
}

func newRig(t *testing.T, settings string) rig {
	t.Helper()
	root := t.TempDir()
	r := rig{home: filepath.Join(root, "claude"), goBin: filepath.Join(root, "go", "bin"), bin: filepath.Join(root, "bin")}
	tools(t, r.goBin, "go", "gofmt")
	tools(t, r.bin, "git", "node")
	r.file = filepath.Join(r.home, "settings.json")
	write(t, r.file, strings.ReplaceAll(settings, "@BIN@", r.bin), 0o600)
	r.in = Input{ClaudeHomes: []string{r.home}, Login: []string{"HOME=" + root, "PATH=" + r.goBin + ":" + r.bin, "GOPATH=" + root + "/gopath"}}
	return r
}

const userSettings = `{
  "model": "opus",
  "env": {
    "ANTHROPIC_AUTH_TOKEN": "sk-secret-token-1",
    "PATH": "@BIN@:$PATH",
    "TMPDIR": "$HOME/tmp",
    "PLAIN": "value"
  },
  "permissions": {"allow": ["Bash(ls:*)"]}
}
`

func TestScanReportsKeysAndWhatPATHLoses(t *testing.T) {
	r := newRig(t, userSettings)
	rep := Scan(r.in)
	if rep.Checked != 1 || len(rep.Files) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	f := rep.Files[0]
	if f.Path != r.file || f.Scope != "user" || !slices.Equal(f.Keys, []string{"PATH", "TMPDIR"}) {
		t.Fatalf("file = %+v", f)
	}
	// git and node are in the literal PATH's @BIN@; go and gofmt are not.
	if f.PATH == nil || !slices.Equal(f.PATH.Tools, []string{"go", "gofmt"}) || !slices.Equal(f.PATH.Missing, []string{r.goBin}) {
		t.Fatalf("pathLoss = %+v", f.PATH)
	}
	if !f.Fixable {
		t.Fatalf("a user PATH with $PATH is fixable: %+v", f)
	}
	b, _ := json.Marshal(rep)
	for _, secret := range []string{"sk-secret-token-1", "opus", "PLAIN"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("report leaks %q: %s", secret, b)
		}
	}
}

func TestScanSeesOnlyExpansionSyntax(t *testing.T) {
	r := newRig(t, `{"env": {"A": "sk-ab$cd", "B": "price$5", "C": "/x:~/bin", "D": "~", "E": "a~b", "F": "${HOME}/x", "G": "$(date)", "H": "plain", "I": 3, "J": "$"}}`)
	rep := Scan(r.in)
	if len(rep.Files) != 1 || !slices.Equal(rep.Files[0].Keys, []string{"A", "C", "D", "F", "G"}) {
		t.Fatalf("keys = %+v (a $ before a letter, $(, ${ and a ~ that starts the value or an entry are references)", rep.Files)
	}
}

func TestScanProjectFilesAndLimits(t *testing.T) {
	r := newRig(t, `{"env": {"FOO": "plain"}}`)
	var dirs []string
	for i := 0; i < MaxProjectFiles+3; i++ {
		d := filepath.Join(t.TempDir(), "p")
		write(t, filepath.Join(d, ".claude", "settings.local.json"), `{"env": {"HOME2": "$HOME/x"}}`, 0o644)
		dirs = append(dirs, d)
	}
	write(t, filepath.Join(dirs[0], ".claude", "settings.json"), `{"env": {"PATH": "/a:$PATH"}}`, 0o644)
	r.in.ProjectDirs = dirs
	rep := Scan(r.in)
	if rep.Checked != 1+MaxProjectFiles+3+1 || len(rep.Files) != MaxProjectFiles || rep.Omitted != 4 {
		t.Fatalf("checked=%d files=%d omitted=%d", rep.Checked, len(rep.Files), rep.Omitted)
	}
	for _, f := range rep.Files {
		if f.Scope != "project" || f.Fixable {
			t.Fatalf("project files are reported, never fixed: %+v", f)
		}
	}
	if f := rep.Files[0]; f.Path != filepath.Join(dirs[0], ".claude", "settings.json") || f.PATH == nil || !slices.Contains(f.PATH.Tools, "go") {
		t.Fatalf("first project file = %+v", f)
	}
}

func TestScanFilesNotUsableAndMissing(t *testing.T) {
	r := newRig(t, `{"env": {"PATH": "/x:$PATH"}}`)
	d := t.TempDir()
	write(t, filepath.Join(d, ".claude", "settings.json"), "{\n  // comment\n  \"env\": {}\n}", 0o644)
	write(t, filepath.Join(d, ".claude", "settings.local.json"), "   \n", 0o644)
	r.in.ProjectDirs = []string{d, filepath.Join(d, "missing")}
	rep := Scan(r.in)
	if len(rep.Unread) != 1 || rep.Unread[0].Path != filepath.Join(d, ".claude", "settings.json") || !strings.Contains(rep.Unread[0].Reason, "忽略") {
		t.Fatalf("unread = %+v", rep.Unread)
	}
	if rep.Checked != 2 {
		t.Fatalf("checked = %d: the user file and the empty local file were read", rep.Checked)
	}
}

func TestScanSameFileOnceAndWithoutLogin(t *testing.T) {
	r := newRig(t, `{"env": {"PATH": "/x:$PATH"}}`)
	link := filepath.Join(t.TempDir(), "again")
	if err := os.Symlink(r.home, link); err != nil {
		t.Fatal(err)
	}
	r.in.ClaudeHomes = append(r.in.ClaudeHomes, link)
	r.in.ProjectDirs = []string{filepath.Dir(r.home)} // not a project root: .claude is missing
	r.in.Login = nil
	rep := Scan(r.in)
	if rep.Checked != 1 || len(rep.Files) != 1 {
		t.Fatalf("a home reached twice is one file: %+v", rep)
	}
	f := rep.Files[0]
	if f.PATH != nil || f.Fixable || f.Why == "" {
		t.Fatalf("without the login shell nothing is compared or fixed: %+v", f)
	}
}

func TestPlanDiffShowsOnlyPATH(t *testing.T) {
	r := newRig(t, userSettings)
	p, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	want := r.bin + ":" + r.goBin + ":" + r.bin
	if !strings.Contains(p.Diff, `-  "PATH": "`+r.bin+`:$PATH"`) || !strings.Contains(p.Diff, `+  "PATH": "`+want+`"`) {
		t.Fatalf("diff = %s", p.Diff)
	}
	for _, other := range []string{"sk-secret-token-1", "TMPDIR", "opus"} {
		if strings.Contains(p.Diff, other) {
			t.Fatalf("diff shows another value %q: %s", other, p.Diff)
		}
	}
	if read(t, r.file) != strings.ReplaceAll(userSettings, "@BIN@", r.bin) {
		t.Fatal("a preview wrote the file")
	}
}

func TestApplyChangesOnlyThePATHLiteral(t *testing.T) {
	r := newRig(t, userSettings)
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
		t.Fatalf("mode = %v: settings keep their permission bits", info.Mode())
	}
	if info, _ := os.Stat(res.Backup); info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %v", info.Mode())
	}
	if rep := Scan(r.in); len(rep.Files) != 1 || !slices.Equal(rep.Files[0].Keys, []string{"TMPDIR"}) {
		t.Fatalf("PATH is clean now, TMPDIR is only reported: %+v", rep.Files)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(after), &doc); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
}

// An editor may change unrelated settings after Apply has prepared its new
// bytes and backup. Change the file at the real replacement boundary, then
// call the real file writer, without filesystem timing or process signals.
func TestApplyConcurrentChange(t *testing.T) {
	r := newRig(t, userSettings)
	p, err := prepare(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	newer := strings.Replace(read(t, r.file), `"model": "opus"`, `"model": "user-new-model"`, 1)
	if _, err := p.apply(func(path string, data, expected []byte, mode os.FileMode) error {
		// Backup now exists, reproducing the editor write from the original
		// cross-process probe between backup creation and target rename.
		if got := read(t, r.file+".bak"); got != string(p.data) {
			t.Fatal("replacement began before the backup completed")
		}
		write(t, r.file, newer, 0o600)
		return replaceFile(path, data, expected, mode)
	}); !errors.Is(err, ErrStale) {
		t.Fatalf("concurrent change must return ErrStale: %v", err)
	}
	if got := read(t, r.file); got != newer {
		t.Fatal("PATH repair overwrote the editor's newer settings")
	}
	if files, err := filepath.Glob(filepath.Join(r.home, ".settings.json.tmp-*")); err != nil || len(files) != 0 {
		t.Fatalf("temporary files left after stale write: %v %v", files, err)
	}
	if files, err := filepath.Glob(r.file + ".bak*"); err != nil || len(files) != 0 {
		t.Fatalf("stale attempt kept a backup of unreplaced settings: %v %v", files, err)
	}
	// A fresh preview can apply, and backs up the version actually replaced.
	plan, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Apply(r.in, r.file, plan.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if read(t, res.Backup) != newer || !strings.Contains(read(t, r.file), `"model": "user-new-model"`) {
		t.Fatal("backup or replacement lost the editor's version")
	}
}

func TestApplyConcurrentRemoval(t *testing.T) {
	r := newRig(t, userSettings)
	p, err := prepare(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.apply(func(path string, data, expected []byte, mode os.FileMode) error {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return replaceFile(path, data, expected, mode)
	})
	if !errors.Is(err, ErrStale) {
		t.Fatalf("concurrent removal must return ErrStale: %v", err)
	}
	if _, err := os.Stat(r.file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed file was recreated: %v", err)
	}
}

func TestApplyKeepsFormattingOfEverythingElse(t *testing.T) {
	for name, text := range map[string]string{
		"minified":                              `{"env":{"A":"x","PATH":"@BIN@:$PATH","TOKEN":"sk-1"},"model":"opus"}`,
		"tabs and crlf":                         "{\r\n\t\"env\": {\r\n\t\t\"PATH\" :\t\"@BIN@:${PATH}\"\r\n\t}\r\n}\r\n",
		"no trailing newline, unicode, escapes": "{\n \"note\": \"caf\\u00e9 <b> & \\\"q\\\"\",\n \"env\": {\n  \"PATH\": \"@BIN@:$PATH\"\n }\n}",
		"PATH elsewhere":                        `{"PATH": "top:$PATH", "hooks": {"env": {"PATH": "nested:$PATH"}}, "env": {"PATH": "@BIN@:$PATH"}}`,
		"duplicate key":                         `{"env": {"PATH": "first:$PATH", "PATH": "@BIN@:$PATH"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, text)
			before := read(t, r.file)
			p, err := PlanFix(r.in, r.file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(r.in, r.file, p.Revision); err != nil {
				t.Fatal(err)
			}
			after := read(t, r.file)
			// Cut the one literal out of both: everything around it is identical.
			i := strings.LastIndex(before, `"`+r.bin)
			j := i + strings.Index(before[i:], "PATH") + len("PATH")
			j += strings.Index(before[j:], `"`) + 1 // closing quote of the literal
			if !strings.HasPrefix(after, before[:i]) || !strings.HasSuffix(after, before[j:]) {
				t.Fatalf("bytes around the literal changed:\nbefore %q\nafter  %q", before, after)
			}
			if strings.Contains(after[i:len(after)-len(before[j:])], "$PATH") || !strings.Contains(after, r.goBin) {
				t.Fatalf("PATH not expanded: %q", after)
			}
		})
	}
}

func TestApplyResolvesSymlinkedSettings(t *testing.T) {
	r := newRig(t, userSettings)
	real := filepath.Join(t.TempDir(), "dotfiles", "claude-settings.json")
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
	if got := read(t, real); got == before || !strings.Contains(got, r.goBin) {
		t.Fatalf("the file behind the link was not fixed: %s", got)
	}
	if res.Backup != r.file+".bak" || read(t, res.Backup) != before {
		t.Fatalf("the backup goes beside the link the user knows: %+v", res)
	}
	if info, _ := os.Stat(real); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", info.Mode())
	}
	if _, err := os.Stat(real + ".bak"); err == nil {
		t.Fatal("a backup was written into the dotfiles directory")
	}
}

func TestApplyRefusesAStalePreview(t *testing.T) {
	r := newRig(t, userSettings)
	p, err := PlanFix(r.in, r.file)
	if err != nil {
		t.Fatal(err)
	}
	// Claude Code (or the user) rewrote the file after the preview.
	changed := strings.Replace(read(t, r.file), `"model": "opus"`, `"model": "sonnet"`, 1)
	write(t, r.file, changed, 0o600)
	if _, err := Apply(r.in, r.file, p.Revision); !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale", err)
	}
	if read(t, r.file) != changed {
		t.Fatal("a stale confirmation wrote the file")
	}
	if _, err := os.Stat(r.file + ".bak"); err == nil {
		t.Fatal("a stale confirmation left a backup")
	}
	// The login shell's PATH changed: the diff the user saw is not what would be written.
	p, _ = PlanFix(r.in, r.file)
	r.in.Login = []string{"HOME=/h", "PATH=/other"}
	if _, err := Apply(r.in, r.file, p.Revision); !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale after the login PATH changed", err)
	}
}

func TestApplyKeepsEarlierBackups(t *testing.T) {
	r := newRig(t, userSettings)
	write(t, r.file+".bak", "older backup", 0o600)
	p, _ := PlanFix(r.in, r.file)
	res, err := Apply(r.in, r.file, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if read(t, r.file+".bak") != "older backup" {
		t.Fatal("an existing .bak was overwritten")
	}
	if !strings.HasPrefix(res.Backup, r.file+".bak-") || !strings.Contains(read(t, res.Backup), `"PATH": "`+r.bin+`:$PATH"`) {
		t.Fatalf("backup = %+v", res)
	}
}

func TestPlanRefusals(t *testing.T) {
	r := newRig(t, userSettings)
	other := filepath.Join(t.TempDir(), "settings.json")
	write(t, other, `{"env": {"PATH": "/x:$PATH"}}`, 0o600)
	for name, c := range map[string]struct {
		in   Input
		file string
		want string
	}{
		"a file that is no Claude home's settings.json": {r.in, other, "用户设置目录"},
		"a project file": {Input{ClaudeHomes: r.in.ClaudeHomes, ProjectDirs: []string{filepath.Dir(other)}, Login: r.in.Login}, filepath.Join(filepath.Dir(other), ".claude", "settings.json"), "用户设置目录"},
		"no login shell": {Input{ClaudeHomes: r.in.ClaudeHomes}, r.file, "登录 shell"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PlanFix(c.in, c.file); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	write(t, r.file, `{"env": {"PATH": "$NOPE/bin:$PATH"}}`, 0o600)
	if _, err := PlanFix(r.in, r.file); err == nil || !strings.Contains(err.Error(), "NOPE") {
		t.Fatalf("a variable the login shell lacks must be named, not guessed: %v", err)
	}
	write(t, r.file, `{"env": {"PATH": "${PATH:-/usr/bin}:/x"}}`, 0o600)
	if _, err := PlanFix(r.in, r.file); err == nil || !strings.Contains(err.Error(), "无法自动展开") {
		t.Fatalf("shell default syntax must not be guessed: %v", err)
	}
	write(t, r.file, `{"env": {"PATH": "/usr/bin"}}`, 0o600)
	if _, err := PlanFix(r.in, r.file); err == nil || !strings.Contains(err.Error(), "不需要修复") {
		t.Fatalf("a literal PATH is not touched: %v", err)
	}
	write(t, r.file, `{"env": {"PATH": 5}}`, 0o600)
	if _, err := PlanFix(r.in, r.file); err == nil {
		t.Fatal("a non-string PATH is not touched")
	}
}

func TestExpandTildeAndVariables(t *testing.T) {
	login := map[string]string{"HOME": "/home/u", "PATH": "/a:/b", "GOPATH": "/g", "EMPTY": ""}
	for in, want := range map[string]string{
		"/x:$PATH":              "/x:/a:/b",
		"${PATH}:/x":            "/a:/b:/x",
		"~/bin:$GOPATH/bin:/y":  "/home/u/bin:/g/bin:/y",
		"~":                     "/home/u",
		"$HOME/.local/bin:/x~y": "/home/u/.local/bin:/x~y",
	} {
		got, err := expand(in, login)
		if err != nil || got != want {
			t.Errorf("expand(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"$(echo /x):/y", "${A:-b}", "$NOPE/bin", "$EMPTY/bin:/x"} {
		if got, err := expand(in, login); err == nil {
			t.Errorf("expand(%q) = %q, want an error", in, got)
		}
	}
}

func TestLocateReturnsTheLiteral(t *testing.T) {
	data := []byte("{\n \"a\": \"\\\"env\\\"\", \"env\": {\"x\": 1, \"PATH\" :  \"p\\u0041:$PATH\" , \"y\": \"z\"}}")
	start, end, value, err := locate(data, "env", "PATH")
	if err != nil || string(data[start:end]) != `"p\u0041:$PATH"` || value != "pA:$PATH" {
		t.Fatalf("[%d:%d] %q, %q, %v", start, end, data[start:end], value, err)
	}
	for _, bad := range []string{`[]`, `{"env": 3}`, `{"env": {"PATH": 3}}`, `{"env": {}}`, `{}`, `{"env": {"PATH": "x"}`} {
		if _, _, _, err := locate([]byte(bad), "env", "PATH"); err == nil {
			t.Errorf("locate(%s) found a literal", bad)
		}
	}
}

func TestScanBoundsUnreadProjectFilesToo(t *testing.T) {
	r := newRig(t, `{"env": {}}`)
	for i := 0; i < MaxProjectFiles+5; i++ {
		d := filepath.Join(t.TempDir(), "p")
		write(t, filepath.Join(d, ".claude", "settings.json"), "{ // not JSON", 0o644)
		r.in.ProjectDirs = append(r.in.ProjectDirs, d)
	}
	rep := Scan(r.in)
	if len(rep.Unread) != MaxProjectFiles || rep.Omitted != 5 {
		t.Fatalf("unread=%d omitted=%d", len(rep.Unread), rep.Omitted)
	}
}

func TestScanPathLossCacheIsolationJSONAndDuplicateTools(t *testing.T) {
	r := newRig(t, `{"env": {"PATH": "@BIN@:$PATH"}}`)
	extraBin := filepath.Join(t.TempDir(), "extra")
	tools(t, extraBin, "customcli")
	r.in.Login = []string{"HOME=" + t.TempDir(), "PATH=" + r.goBin + ":" + r.bin + ":" + extraBin}
	r.in.Tools = []string{"go", "customcli", "customcli", "git"}

	// Two projects sharing the same effective absolute PATH (r.bin) via different
	// unexpanded suffixes, plus two projects whose effective PATH finds every
	// login tool (so Tools and Missing are empty non-nil slices).
	p1 := filepath.Join(t.TempDir(), "p1")
	p2 := filepath.Join(t.TempDir(), "p2")
	p3 := filepath.Join(t.TempDir(), "p3")
	p4 := filepath.Join(t.TempDir(), "p4")
	write(t, filepath.Join(p1, ".claude", "settings.json"), `{"env": {"PATH": "`+r.bin+`:~/rel:$PATH"}}`, 0o644)
	write(t, filepath.Join(p2, ".claude", "settings.json"), `{"env": {"PATH": "`+r.bin+`:$PATH"}}`, 0o644)
	allBins := r.goBin + ":" + r.bin + ":" + extraBin
	write(t, filepath.Join(p3, ".claude", "settings.json"), `{"env": {"PATH": "`+allBins+`:$PATH"}}`, 0o644)
	write(t, filepath.Join(p4, ".claude", "settings.json"), `{"env": {"PATH": "`+allBins+`:~/x:$PATH"}}`, 0o644)
	r.in.ProjectDirs = []string{p1, p2, p3, p4}

	rep := Scan(r.in)
	if len(rep.Files) != 5 {
		t.Fatalf("files = %d, want 5: %+v", len(rep.Files), rep.Files)
	}
	wantTools := []string{"go", "gofmt", "customcli"}
	wantMissing := []string{r.goBin, extraBin}
	for _, idx := range []int{0, 1, 2} {
		loss := rep.Files[idx].PATH
		if loss == nil || !slices.Equal(loss.Tools, wantTools) || !slices.Equal(loss.Missing, wantMissing) {
			t.Fatalf("file[%d] pathLoss = %+v, want tools=%v missing=%v", idx, loss, wantTools, wantMissing)
		}
	}
	// Distinct File entries sharing a cached effective PATH must not alias.
	if rep.Files[0].PATH == rep.Files[1].PATH || rep.Files[1].PATH == rep.Files[2].PATH {
		t.Fatalf("cached *PathLoss pointer aliased across files")
	}
	rep.Files[0].PATH.Tools[0] = "mutated"
	rep.Files[0].PATH.Missing[0] = "/mutated"
	if rep.Files[1].PATH.Tools[0] != "go" || rep.Files[1].PATH.Missing[0] != r.goBin {
		t.Fatalf("mutating file[0].PATH affected file[1].PATH: %+v", rep.Files[1].PATH)
	}

	// Empty PathLoss slices must remain non-nil so JSON encodes [] (not null),
	// both on cache miss (p3) and cache hit (p4).
	for _, idx := range []int{3, 4} {
		loss := rep.Files[idx].PATH
		if loss == nil || loss.Tools == nil || loss.Missing == nil || len(loss.Tools) != 0 || len(loss.Missing) != 0 {
			t.Fatalf("file[%d] empty pathLoss = %#v", idx, loss)
		}
		b, err := json.Marshal(loss)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != `{"tools":[],"missing":[]}` {
			t.Fatalf("file[%d] pathLoss json = %s, want {\"tools\":[],\"missing\":[]}", idx, b)
		}
	}
}

func TestScanSymlinkDedupReadableAndUnreadable(t *testing.T) {
	r := newRig(t, `{"env": {"PATH": "@BIN@:$PATH"}}`)
	// Symlink listed before real home still deduplicates to one finding.
	linkHome := filepath.Join(t.TempDir(), "link-home")
	if err := os.Symlink(r.home, linkHome); err != nil {
		t.Fatal(err)
	}
	r.in.ClaudeHomes = []string{linkHome, r.home}

	// Unreadable (directory) settings.json reached via two project paths
	// (real and symlink) must deduplicate to a single Unread entry.
	pReal := filepath.Join(t.TempDir(), "proj-real")
	dirAsFile := filepath.Join(pReal, ".claude", "settings.json")
	if err := os.MkdirAll(dirAsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	pLink := filepath.Join(t.TempDir(), "proj-link")
	if err := os.Symlink(pReal, pLink); err != nil {
		t.Fatal(err)
	}

	// Unreadable chmod-0000 file reached via real path and symlink (when non-root).
	wantUnread := 1
	r.in.ProjectDirs = []string{pReal, pLink}
	if os.Geteuid() != 0 {
		pNoPerm := filepath.Join(t.TempDir(), "proj-noperm")
		noPermFile := filepath.Join(pNoPerm, ".claude", "settings.json")
		write(t, noPermFile, `{"env": {"PATH": "/x:$PATH"}}`, 0o000)
		t.Cleanup(func() { _ = os.Chmod(noPermFile, 0o600) })
		pNoPermLink := filepath.Join(t.TempDir(), "proj-noperm-link")
		if err := os.Symlink(pNoPerm, pNoPermLink); err != nil {
			t.Fatal(err)
		}
		r.in.ProjectDirs = append(r.in.ProjectDirs, pNoPerm, pNoPermLink)
		wantUnread = 2
	}

	rep := Scan(r.in)
	if rep.Checked != 1 || len(rep.Files) != 1 {
		t.Fatalf("readable symlink dedup failed: checked=%d files=%d", rep.Checked, len(rep.Files))
	}
	if len(rep.Unread) != wantUnread {
		t.Fatalf("unreadable symlink dedup failed: unread=%+v, want %d", rep.Unread, wantUnread)
	}
}

func TestScanPostMaxProjectFilesCountsCleanAndMatching(t *testing.T) {
	r := newRig(t, `{"env": {"PLAIN": "ok"}}`)
	var dirs []string
	// Fill exactly MaxProjectFiles project findings.
	for i := 0; i < MaxProjectFiles; i++ {
		d := filepath.Join(t.TempDir(), "p")
		write(t, filepath.Join(d, ".claude", "settings.json"), `{"env": {"PATH": "/a:$PATH"}}`, 0o644)
		dirs = append(dirs, d)
	}
	// Beyond MaxProjectFiles: 2 clean files (Checked++ only, Omitted unchanged),
	// 2 matching files with PATH (Checked++ and Omitted++), 1 unreadable file (Omitted++ only).
	for i := 0; i < 2; i++ {
		d := filepath.Join(t.TempDir(), "clean")
		write(t, filepath.Join(d, ".claude", "settings.json"), `{"env": {"PLAIN": "value"}}`, 0o644)
		dirs = append(dirs, d)
	}
	for i := 0; i < 2; i++ {
		d := filepath.Join(t.TempDir(), "over")
		write(t, filepath.Join(d, ".claude", "settings.json"), `{"env": {"PATH": "/b:$PATH", "TMP": "$HOME/t"}}`, 0o644)
		dirs = append(dirs, d)
	}
	dBad := filepath.Join(t.TempDir(), "bad")
	write(t, filepath.Join(dBad, ".claude", "settings.json"), "{invalid", 0o644)
	dirs = append(dirs, dBad)

	r.in.ProjectDirs = dirs
	rep := Scan(r.in)
	wantChecked := 1 + MaxProjectFiles + 2 + 2
	if rep.Checked != wantChecked || len(rep.Files) != MaxProjectFiles || rep.Omitted != 3 || len(rep.Unread) != 0 {
		t.Fatalf("checked=%d (want %d) files=%d (want %d) omitted=%d (want 3) unread=%d",
			rep.Checked, wantChecked, len(rep.Files), MaxProjectFiles, rep.Omitted, len(rep.Unread))
	}
}
