//go:build linux

package hostres

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// persistModule is a metrics module whose minute points are persisted to
// dir every flushEvery ticks (FT25-01).
func persistModule(t *testing.T, dir string, clk *clock) (*Module, string) {
	t.Helper()
	proc := fakeProc(t)
	baseCounters().write(t, proc)
	m := New(Options{Proc: proc, Cgroup: t.TempDir(), Sys: standardSys(t), DiskPath: t.TempDir(), LoomdPID: 100,
		Now: clk.now, CPUs: func() int { return 64 }, StateDir: dir})
	return m, proc
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(dir, "hostmetrics"))
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func TestMinutePointsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	clk := &clock{t: time.Date(2026, 11, 6, 23, 50, 0, 0, time.UTC)}
	a, proc := persistModule(t, dir, clk)
	a.load()
	c := baseCounters()
	a.tick(clk.now())
	for i := 0; i < 25; i++ { // across midnight: two day files
		clk.add(time.Minute)
		c.user += 60
		c.idle += 540
		c.write(t, proc)
		a.tick(clk.now())
	}
	a.flush() // Close does this on shutdown
	if got := files(t, dir); strings.Join(got, ",") != "2026-11-06.jsonl,2026-11-07.jsonl" {
		t.Fatalf("files %v", got)
	}
	b, _ := persistModule(t, dir, clk)
	b.load()
	got := b.history.after(time.Time{})
	if len(got) != 25 || !got[0].At.Equal(time.Date(2026, 11, 6, 23, 51, 0, 0, time.UTC)) || deref(got[24].CPU) != 10.0 {
		t.Fatalf("after restart: %d points, first %v", len(got), got[0].At)
	}
	// The restarted module keeps writing after the points it read back,
	// without writing them a second time.
	clk.add(time.Minute)
	b.tick(clk.now()) // baseline after restart: no point
	clk.add(time.Minute)
	c.user += 60
	c.idle += 540
	c.write(t, proc)
	b.tick(clk.now())
	b.flush()
	lines := 0
	for _, f := range files(t, dir) {
		body, _ := os.ReadFile(filepath.Join(dir, "hostmetrics", f))
		lines += strings.Count(string(body), "\n") - 1 // minus the header
	}
	if lines != 26 {
		t.Fatalf("%d points on disk, want 25 + 1", lines)
	}
}

// A write that fails midway is retried by the next flush; nothing is lost,
// nothing written twice, no temporary file left behind.
func TestAFailedFlushIsRetried(t *testing.T) {
	dir := t.TempDir()
	clk := &clock{t: time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)}
	m, proc := persistModule(t, dir, clk)
	m.load()
	c := baseCounters()
	m.tick(clk.now())
	step := func(n int) {
		for i := 0; i < n; i++ {
			clk.add(time.Minute)
			c.user += 60
			c.idle += 540
			c.write(t, proc)
			m.tick(clk.now())
		}
	}
	step(3)
	sub := filepath.Join(dir, "hostmetrics")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(sub, 0o500)
	if err := m.flush(); err == nil {
		t.Fatal("flush into a read-only directory succeeded")
	}
	os.Chmod(sub, 0o700)
	step(2)
	if err := m.flush(); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(sub, "2026-11-06.jsonl"))
	if n := strings.Count(string(body), "\n"); n != 1+5 {
		t.Fatalf("%d lines, want header + 5 points:\n%s", n, body)
	}
	if got := files(t, dir); len(got) != 1 {
		t.Fatalf("leftovers: %v", got)
	}
}

// The files are a cache (D68): another version's file is set aside, not
// read or deleted; a torn last line is skipped; files older than three days
// are removed, other files in the directory are not touched.
func TestTheMetricsCacheIsReadSafely(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "hostmetrics")
	os.MkdirAll(sub, 0o700)
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	point := func(at time.Time) string {
		b, _ := json.Marshal(Point{At: at, CPU: ptr(42)})
		return string(b) + "\n"
	}
	header := `{"kind":"hostmetrics","version":1}` + "\n"
	write := func(name, body string) { os.WriteFile(filepath.Join(sub, name), []byte(body), 0o600) }
	write("2026-11-06.jsonl", header+point(now.Add(-2*time.Minute))+point(now.Add(-time.Minute))+`{"at":"2026-11-06T11:59:`)
	write("2026-11-05.jsonl", `{"kind":"hostmetrics","version":99}`+"\n"+point(now.Add(-13*time.Hour)))
	write("2026-11-02.jsonl", header+point(now.Add(-4*24*time.Hour)))
	write("notes.txt", "mine")
	clk := &clock{t: now}
	m, _ := persistModule(t, dir, clk)
	warnings := m.load()
	got := m.history.after(time.Time{})
	if len(got) != 2 || deref(got[1].CPU) != 42.0 {
		t.Fatalf("points %+v", got)
	}
	names := files(t, dir)
	joined := strings.Join(names, ",")
	if strings.Contains(joined, "2026-11-02.jsonl") || !strings.Contains(joined, "notes.txt") || !strings.Contains(joined, "2026-11-05.jsonl.invalid-") || strings.Contains(joined, "2026-11-05.jsonl,") {
		t.Fatalf("files after load: %v", names)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "版本 99") {
		t.Fatalf("warnings %v", warnings)
	}
	// The next append ends the torn line first: the new point is its own
	// line and reads back.
	m.mu.Lock()
	m.history.push(Point{At: now.Add(time.Minute), CPU: ptr(7)})
	m.mu.Unlock()
	if err := m.flush(); err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Minute)
	again, _ := persistModule(t, dir, clk)
	again.load()
	if got := again.history.after(time.Time{}); len(got) != 3 || deref(got[2].CPU) != 7.0 {
		t.Fatalf("after the torn line: %+v", got)
	}
}

// Long ranges come aggregated (FT25-01): the mean of each bucket and the
// largest CPU, memory and network reading in it.
func TestMetricsAggregateByStep(t *testing.T) {
	m, proc, clk := metricsModule(t, 2000)
	clk.t = time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	m.tick(clk.now())
	c := baseCounters()
	for i := 1; i <= 10; i++ {
		clk.add(time.Minute)
		busy := uint64(60) // 10 %
		if i == 3 {
			busy = 540 // 90 % for one minute
		}
		c.user += busy
		c.idle += 600 - busy
		c.write(t, proc)
		m.tick(clk.now())
	}
	got, err := m.Metrics(time.Time{}, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 2 || got.StepSec != 300 {
		t.Fatalf("%d buckets step %d", len(got.History), got.StepSec)
	}
	first := got.History[0]
	if deref(first.CPU) != 26.0 || first.Max == nil || deref(first.Max.CPU) != 90.0 {
		t.Fatalf("bucket: mean %v max %+v", deref(first.CPU), first.Max)
	}
	if !first.At.Equal(time.Date(2026, 11, 6, 0, 5, 0, 0, time.UTC)) {
		t.Fatalf("a bucket is stamped with its end: %v", first.At)
	}
}

func TestLastByte(t *testing.T) {
	dir := t.TempDir()
	if _, empty, err := lastByte(filepath.Join(dir, "missing.jsonl")); !errors.Is(err, os.ErrNotExist) || empty {
		t.Fatalf("missing: empty=%v err=%v", empty, err)
	}
	emptyPath := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if last, empty, err := lastByte(emptyPath); err != nil || !empty || last != 0 {
		t.Fatalf("empty file: last=%q empty=%v err=%v", last, empty, err)
	}
	nlPath := filepath.Join(dir, "nl.jsonl")
	if err := os.WriteFile(nlPath, []byte("{\"a\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if last, empty, err := lastByte(nlPath); err != nil || empty || last != '\n' {
		t.Fatalf("newline file: last=%q empty=%v err=%v", last, empty, err)
	}
	tornPath := filepath.Join(dir, "torn.jsonl")
	if err := os.WriteFile(tornPath, []byte("{\"a\":1}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if last, empty, err := lastByte(tornPath); err != nil || empty || last != '}' {
		t.Fatalf("torn file: last=%q empty=%v err=%v", last, empty, err)
	}
}

// A 0-byte day file left behind by an earlier failed O_CREATE + Write (e.g.
// transient ENOSPC or crash before writing bytes) must still receive the
// storeHeader on the next flush so a subsequent restart recovers the day's
// points instead of quarantining the whole file.
func TestFlushIntoEmptyDayFileWritesHeader(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "hostmetrics")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	dayPath := filepath.Join(sub, "2026-11-06.jsonl")
	if err := os.WriteFile(dayPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	clk := &clock{t: time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)}
	m, proc := persistModule(t, dir, clk)
	c := baseCounters()
	m.tick(clk.now()) // baseline
	step := func(n int) {
		for i := 0; i < n; i++ {
			clk.add(time.Minute)
			c.user += 60
			c.idle += 540
			c.write(t, proc)
			m.tick(clk.now())
		}
	}
	step(3)
	if err := m.flush(); err != nil {
		t.Fatalf("first flush into empty day file: %v", err)
	}
	body, err := os.ReadFile(dayPath)
	if err != nil {
		t.Fatal(err)
	}
	wantHeader := `{"kind":"hostmetrics","version":1}` + "\n"
	if !strings.HasPrefix(string(body), wantHeader) {
		t.Fatalf("missing header after flushing into empty day file:\n%s", body)
	}
	if n := strings.Count(string(body), "\n"); n != 1+3 {
		t.Fatalf("%d lines after first flush, want header + 3 points:\n%s", n, body)
	}

	// A second flush appends only points without repeating the header.
	step(2)
	if err := m.flush(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	body, err = os.ReadFile(dayPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(body), "\n"); n != 1+5 {
		t.Fatalf("%d lines after second flush, want header + 5 points:\n%s", n, body)
	}

	// Restarting against the same StateDir must recover all 5 points with no
	// quarantine warnings or backup files.
	restarted, _ := persistModule(t, dir, clk)
	warnings := restarted.load()
	if len(warnings) != 0 {
		t.Fatalf("unexpected load warnings: %v", warnings)
	}
	if got := files(t, dir); strings.Join(got, ",") != "2026-11-06.jsonl" {
		t.Fatalf("files after restart: %v", got)
	}
	got := restarted.history.after(time.Time{})
	if len(got) != 5 || !got[0].At.Equal(time.Date(2026, 11, 6, 10, 1, 0, 0, time.UTC)) || deref(got[4].CPU) != 10.0 {
		t.Fatalf("recovered %d points: %+v", len(got), got)
	}
}
