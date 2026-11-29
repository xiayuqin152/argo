package diag

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// The Swift shell masks its own logs with the same rules (DiagMasker); both
// read this fixture.
func TestMaskerSharedFixture(t *testing.T) {
	b, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/diag-redact.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Home  string
		Cases []struct{ Name, In, Out string }
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	m := NewMasker(fx.Home)
	for _, c := range fx.Cases {
		if got := m.Text(c.In); got != c.Out {
			t.Errorf("%s: %q → %q, want %q", c.Name, c.In, got, c.Out)
		}
	}
}

// A home reached through a symlink (/home/u → /srv/data/home/u) is masked in
// both spellings.
func TestMaskerSymlinkedHome(t *testing.T) {
	real := filepath.Join(t.TempDir(), "srv", "data", "home", "u")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "u")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got := NewMasker(link).Text(link + "/a " + real + "/b")
	if got != "~/a ~/b" {
		t.Fatalf("got %q", got)
	}
}

// A home directory with mktemp's random suffix (mixed case and digits) must
// be replaced by "~" before redact.Text judges the whole path as one key
// (diag-bundle-redact-entropy-path-falsepositive). The reordering must not
// weaken credential masking, and other random paths stay masked.
func TestMaskerRandomHomePath(t *testing.T) {
	home := filepath.Join(t.TempDir(), "loom-diagb-n7W8lQ", "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	m := NewMasker(home)
	in := "  opened " + home + "/proj\n" +
		"probe cookie: session=Zx9Qw8Er7Ty6Ui5Op4As3Df2Gh1Jk0Lm\n" +
		"Authorization: Bearer AbCdEf0123456789AbCdEf0123456789\n"
	got := m.Text(in)
	if !strings.Contains(got, "opened ~/proj") {
		t.Errorf("random home path: %q", got)
	}
	if strings.Contains(got, home) {
		t.Errorf("home survived: %q", got)
	}
	for _, want := range []string{"probe cookie: ***", "Authorization: Bearer ***"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	// The fix is the known home prefix only: an unrelated random path is
	// still a high-entropy run, never a blanket path exemption.
	other := filepath.Join(t.TempDir(), "loom-diagb-R4nd0mSuffix", "home", "proj")
	if out := m.Text("  opened " + other + "\n"); !strings.Contains(out, "***") {
		t.Errorf("unrelated random path not masked: %q", out)
	}
}

func writeLog(t *testing.T, path, body string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestReadWindow(t *testing.T) {
	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	since := now.Add(-30 * time.Minute)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	dir := t.TempDir()
	oldest := filepath.Join(dir, "x.log.2") // last written before the window: never opened
	writeLog(t, oldest, at(-2*time.Hour)+" ancient\n", now.Add(-2*time.Hour))
	if err := os.Chmod(oldest, 0); err != nil { // unreadable proves it is skipped by mtime, not read
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(oldest, 0o600) })
	writeLog(t, filepath.Join(dir, "x.log.1"),
		at(-40*time.Minute)+" before\n  trace of before\n"+at(-20*time.Minute)+" inside\n  trace of inside\n", now.Add(-15*time.Minute))
	writeLog(t, filepath.Join(dir, "x.log"), at(-time.Minute)+" newest", now)
	files := []string{oldest, filepath.Join(dir, "x.log.1"), filepath.Join(dir, "gone.log"), filepath.Join(dir, "x.log")}

	w, err := ReadWindow(files, since, TextStamp, MaxLogBytes)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{at(-20*time.Minute) + " inside", "  trace of inside", at(-time.Minute) + " newest"}
	if strings.Join(w.Lines, "|") != strings.Join(want, "|") || w.Dropped != 0 {
		t.Fatalf("lines %q dropped %d", w.Lines, w.Dropped)
	}
	// The budget keeps the newest lines.
	w, err = ReadWindow(files, since, TextStamp, len(want[2])+1)
	if err != nil || len(w.Lines) != 1 || w.Lines[0] != want[2] || w.Dropped != 2 {
		t.Fatalf("budget: %q dropped %d %v", w.Lines, w.Dropped, err)
	}
	if w, err := ReadWindow([]string{filepath.Join(dir, "none")}, since, TextStamp, 1); err != nil || !w.NoFile {
		t.Fatalf("missing log: %+v %v", w, err)
	}
}

func TestReadWindowJSONStamp(t *testing.T) {
	now := time.Now()
	p := filepath.Join(t.TempDir(), "events.jsonl")
	writeLog(t, p, `{"time":"`+now.Add(-time.Hour).UTC().Format(time.RFC3339Nano)+`","kind":"old"}`+"\n"+
		`{"time":"`+now.UTC().Format(time.RFC3339Nano)+`","kind":"crash"}`+"\n", now)
	w, err := ReadWindow([]string{p}, now.Add(-time.Minute), JSONStamp, MaxLogBytes)
	if err != nil || len(w.Lines) != 1 || !strings.Contains(w.Lines[0], `"crash"`) {
		t.Fatalf("%q %v", w.Lines, err)
	}
}

// An over-long line is cut at a character boundary, wherever the multibyte
// character falls against the cut and the reader's 64 KiB buffer.
func TestReadWindowCutsLongLinesOnACharacter(t *testing.T) {
	now := time.Now()
	stamp := now.UTC().Format(time.RFC3339) + " "
	for _, pad := range []int{0, 1, 2} {
		p := filepath.Join(t.TempDir(), "x.log")
		long := stamp + strings.Repeat("a", pad) + strings.Repeat("中", 30000) // ~90 KiB, past the 64 KiB buffer
		writeLog(t, p, long+"\n"+stamp+"next\n", now)
		w, err := ReadWindow([]string{p}, now.Add(-time.Minute), TextStamp, MaxLogBytes)
		if err != nil || len(w.Lines) != 2 || w.Cut != 1 || w.Lines[1] != stamp+"next" {
			t.Fatalf("pad %d: %d lines, cut %d, %v", pad, len(w.Lines), w.Cut, err)
		}
		if !utf8.ValidString(w.Lines[0]) || len(w.Lines[0]) > MaxLineBytes+64 || !strings.HasSuffix(w.Lines[0], "已截断）") {
			t.Fatalf("pad %d: cut line invalid or too long (%d bytes)", pad, len(w.Lines[0]))
		}
	}
}
