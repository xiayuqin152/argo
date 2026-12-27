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

func TestTextStamp(t *testing.T) {
	wantUTC := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	wantLocal := time.Date(2026, 11, 6, 2, 0, 0, 0, time.Local)
	wantMicro := time.Date(2026, 11, 6, 2, 0, 0, 123456000, time.Local)
	wantMicroZero := time.Date(2026, 11, 6, 2, 0, 0, 123000000, time.Local)
	wantNano := time.Date(2026, 11, 6, 2, 0, 0, 123456789, time.Local)

	good := []struct {
		line string
		want time.Time
	}{
		{"2026-11-06T02:00:00Z argo listening", wantUTC},
		{"2026-11-06T10:00:00.123456789+08:00 argo listening", wantUTC.Add(123456789 * time.Nanosecond)},
		{"2026/11/06 02:00:00 ptyd: recovered panic", wantLocal},
		{"2026/11/06 02:00:00 ", wantLocal},
		{"2026/11/06 02:00:00.123456 ptyd: micro", wantMicro},
		{"2026/11/06 02:00:00.123000 ptyd: trailing zero", wantMicroZero},
		{"2026/11/06 02:00:00.123456789 ptyd: nano", wantNano},
	}
	for _, c := range good {
		got, ok := TextStamp(c.line)
		if !ok || !got.Equal(c.want) {
			t.Errorf("TextStamp(%q) = (%v, %v), want (%v, true)", c.line, got, ok, c.want)
		}
	}

	bad := []string{
		"",
		"  goroutine 1 [running]:",
		"\t/tmp/file.go:42",
		"  2026/11/06 02:00:00 indented",
		"2026/11/06 not-a-clock",
		"2026/11/06 02:00:00no-space",
		"2026/11/06  02:00:00 double-space",
		"2026/13/99 02:00:00 invalid-date",
		"2026/11/06 02:00:00. bad-frac",
	}
	for _, line := range bad {
		if got, ok := TextStamp(line); ok {
			t.Errorf("TextStamp(%q) = (%v, true), want (_, false)", line, got)
		}
	}
}

// loomd.log and ptyd.log write one RFC 3339 startup line and then Go stdlib
// log.Printf ("2006/01/02 15:04:05 ...") lines. After the daemon outlives the
// bundle window, stdlib lines inside [since, now], rotated files containing
// only stdlib lines, and unstamped continuations split across rotation must
// all stay in the window.
func TestReadWindowStdlibLogsAndRotationContinuation(t *testing.T) {
	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	since := now.Add(-30 * time.Minute)
	rfc := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	std := func(d time.Duration) string { return now.Add(d).Local().Format("2006/01/02 15:04:05") }
	stdMicro := func(d time.Duration) string { return now.Add(d).Local().Format("2006/01/02 15:04:05.000000") }

	// (a) Single file: old RFC 3339 startup + old stdlib + in-window stdlib + continuation.
	dirA := t.TempDir()
	single := filepath.Join(dirA, "ptyd.log")
	writeLog(t, single,
		rfc(-2*time.Hour)+" ptyd 123 listening\n"+
			std(-45*time.Minute)+" old stdlib line\n"+
			"  old continuation\n"+
			std(-10*time.Minute)+" ptyd: recovered panic\n"+
			"  goroutine 7 [running]:\n"+
			stdMicro(-5*time.Minute+123456*time.Microsecond)+" ptyd: microsecond event\n",
		now)
	w, err := ReadWindow([]string{single}, since, TextStamp, MaxLogBytes)
	if err != nil {
		t.Fatal(err)
	}
	wantSingle := []string{
		std(-10*time.Minute) + " ptyd: recovered panic",
		"  goroutine 7 [running]:",
		stdMicro(-5*time.Minute+123456*time.Microsecond) + " ptyd: microsecond event",
	}
	if strings.Join(w.Lines, "|") != strings.Join(wantSingle, "|") {
		t.Fatalf("single file:\ngot  %q\nwant %q", w.Lines, wantSingle)
	}

	// (b) & (c) Rotated files containing only stdlib lines, with a stack trace
	// split across the rotation boundary between x.log.1 and x.log.
	dirB := t.TempDir()
	rot1 := filepath.Join(dirB, "loomd.log.1")
	rot0 := filepath.Join(dirB, "loomd.log")
	writeLog(t, rot1,
		std(-40*time.Minute)+" before window\n"+
			"  trace before window\n"+
			std(-12*time.Minute)+" panic: runtime error\n"+
			"  frame 1 in older file\n",
		now.Add(-10*time.Minute))
	writeLog(t, rot0,
		"  frame 2 across rotation\n"+
			std(-2*time.Minute)+" recovered and continuing\n",
		now)
	w, err = ReadWindow([]string{rot1, rot0}, since, TextStamp, MaxLogBytes)
	if err != nil {
		t.Fatal(err)
	}
	wantRot := []string{
		std(-12*time.Minute) + " panic: runtime error",
		"  frame 1 in older file",
		"  frame 2 across rotation",
		std(-2*time.Minute) + " recovered and continuing",
	}
	if strings.Join(w.Lines, "|") != strings.Join(wantRot, "|") {
		t.Fatalf("rotated files:\ngot  %q\nwant %q", w.Lines, wantRot)
	}

	// An unstamped line at the start of a newer file after an out-of-window
	// line in the older file must still be excluded.
	dirC := t.TempDir()
	oldRot := filepath.Join(dirC, "loomd.log.1")
	curRot := filepath.Join(dirC, "loomd.log")
	writeLog(t, oldRot, std(-40*time.Minute)+" old entry\n", now.Add(-10*time.Minute))
	writeLog(t, curRot, "  continuation of old entry\n"+std(-time.Minute)+" fresh entry\n", now)
	w, err = ReadWindow([]string{oldRot, curRot}, since, TextStamp, MaxLogBytes)
	if err != nil {
		t.Fatal(err)
	}
	wantDrop := []string{std(-time.Minute) + " fresh entry"}
	if strings.Join(w.Lines, "|") != strings.Join(wantDrop, "|") {
		t.Fatalf("out-of-window continuation across rotation:\ngot  %q\nwant %q", w.Lines, wantDrop)
	}
}
