package usagestats

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// titleFixture is n ended runs, each with one Claude session transcript.
func titleFixture(t *testing.T, n int) (claude, codex string, runs []Run) {
	t.Helper()
	base := t.TempDir()
	claude, codex = filepath.Join(base, "claude"), filepath.Join(base, "codex")
	for i := 0; i < n; i++ {
		sid := fmt.Sprintf("%08x-0000-0000-0000-000000000000", i)
		path := filepath.Join(claude, "projects", "-w", sid+".jsonl")
		writeFile(t, path, claudeRecord(fmt.Sprintf("m%d", i), "2026-11-02T10:00:00+08:00", "/w", "m1", 1, 0, 0, 0))
		runs = append(runs, Run{ID: fmt.Sprintf("run-%03d", i), CLI: "dscc", Engine: "claude", Sessions: []string{sid}, Transcript: path})
	}
	return claude, codex, runs
}

// blockingTitles is a slow title source: each call waits for release and
// records how many ran at once.
type blockingTitles struct {
	release            chan struct{}
	mu                 sync.Mutex
	calls, now, maxNow int
}

func (b *blockingTitles) title(run string) string {
	b.mu.Lock()
	b.calls++
	b.now++
	b.maxNow = max(b.maxNow, b.now)
	b.mu.Unlock()
	<-b.release
	b.mu.Lock()
	b.now--
	b.mu.Unlock()
	if run == "run-007" {
		return "" // unreadable run: keeps its fallback name
	}
	return "标题 " + run
}

func (b *blockingTitles) count() int { b.mu.Lock(); defer b.mu.Unlock(); return b.calls }

func titleService(t *testing.T, state, claude, codex string, runs []Run, src func(string) string) *Service {
	t.Helper()
	svc, err := New(Options{
		StateFile: state, Location: fixedNow().Location(), Now: fixedNow,
		Homes:      []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
		Runs:       func() ([]Run, error) { return runs, nil },
		AgentTitle: src,
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func agentNames(sum Summary) map[string]string {
	out := map[string]string{}
	for _, r := range sum.ByAgent {
		out[r.Run] = r.Name
	}
	return out
}

func summaryWithin(t *testing.T, svc *Service) Summary {
	t.Helper()
	done := make(chan Summary, 1)
	go func() { done <- svc.Summary(1) }()
	select {
	case sum := <-done:
		return sum
	case <-time.After(10 * time.Second): // a guard against waiting on titles, not a timing assert
		t.Fatal("Summary waited for Agent titles")
		return Summary{}
	}
}

func waitTitles(t *testing.T, svc *Service) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !svc.titles.idle() {
		if time.Now().After(deadline) {
			t.Fatal("title workers never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestAgentTitlesResolveInBackground covers BG101-01: naming the 按 Agent
// rows never parses a run's transcript in the summary itself. 210 ended
// runs get their id at once, at most titleWorkers resolve in the background,
// and the names are kept on disk until a transcript changes.
func TestAgentTitlesResolveInBackground(t *testing.T) {
	claude, codex, runs := titleFixture(t, 210)
	runs[3].Title = "手动改名" // a manual rename needs no lookup
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	src := &blockingTitles{release: make(chan struct{})}
	svc := titleService(t, state, claude, codex, runs, src.title)
	scan(t, svc)

	names := agentNames(summaryWithin(t, svc))
	if len(names) != 210 || names["run-003"] != "手动改名" || names["run-010"] != "run-010" {
		t.Fatalf("first summary names: %d rows, run-003 %q, run-010 %q", len(names), names["run-003"], names["run-010"])
	}
	close(src.release)
	waitTitles(t, svc)
	if src.count() != 209 || src.maxNow > titleWorkers {
		t.Fatalf("calls %d (want 209), at once %d (limit %d)", src.count(), src.maxNow, titleWorkers)
	}
	names = agentNames(summaryWithin(t, svc))
	if names["run-010"] != "标题 run-010" || names["run-007"] != "run-007" || names["run-003"] != "手动改名" {
		t.Fatalf("resolved names: %q %q %q", names["run-010"], names["run-007"], names["run-003"])
	}
	waitTitles(t, svc)
	if src.count() != 209 {
		t.Fatalf("unchanged transcripts were resolved again: %d calls", src.count())
	}

	// A new process reads the names from disk. Only the run whose
	// transcript grew is resolved again; meanwhile it keeps its old name.
	appendFile(t, runs[10].Transcript, claudeRecord("m10b", "2026-11-02T10:05:00+08:00", "/w", "m1", 1, 0, 0, 0))
	again := &blockingTitles{release: make(chan struct{})}
	svc2 := titleService(t, state, claude, codex, runs, again.title)
	scan(t, svc2)
	names = agentNames(summaryWithin(t, svc2))
	if names["run-010"] != "标题 run-010" || names["run-011"] != "标题 run-011" {
		t.Fatalf("names from disk: %q %q", names["run-010"], names["run-011"])
	}
	close(again.release)
	waitTitles(t, svc2)
	if again.count() != 1 {
		t.Fatalf("after one transcript changed: %d calls, want 1", again.count())
	}
}

// TestTitlesIdleOnlyAfterSave: idle includes writing usage-titles.json, so a
// second process started after idle reads every name (int44: the last worker
// stopped counting as running before its write).
func TestTitlesIdleOnlyAfterSave(t *testing.T) {
	_, _, runs := titleFixture(t, 1)
	c := newTitleCache(filepath.Join(t.TempDir(), "usage-stats.json"), func(run string) string { return "T " + run }, nil)
	writing, release := make(chan struct{}), make(chan struct{})
	c.write = func(path string, b []byte) error { close(writing); <-release; return writePrivate(path, b) }
	c.name(runs[0], runs[0].Transcript)
	<-writing
	if c.idle() {
		t.Fatal("idle while usage-titles.json was still being written")
	}
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for !c.idle() {
		if time.Now().After(deadline) {
			t.Fatal("never idle after the write")
		}
		time.Sleep(time.Millisecond)
	}
	if got, _ := readTitles(c.file); got["run-000"].Title != "T run-000" {
		t.Fatalf("idle before the names were on disk: %v", got)
	}
}

// TestTitleLookedUpDuringSaveIsSaved covers BG233-01: a name a worker
// records while another worker writes usage-titles.json stays dirty and
// fresh. "idle": the recording worker ends during the write, so only the
// writer can save it and idle() must wait for that. "purge": a purge lands
// between the two writes and must not drop the name.
func TestTitleLookedUpDuringSaveIsSaved(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "purge"}[purge], func(t *testing.T) {
			_, _, runs := titleFixture(t, 3)
			gate := make(chan struct{})
			c := newTitleCache(filepath.Join(t.TempDir(), "usage-stats.json"), func(run string) string {
				switch run {
				case "run-000":
					return "看 https://code.example.org/x"
				case "run-002":
					<-gate
				}
				return "T " + run
			}, nil)
			writing, release := make(chan struct{}), make(chan struct{})
			first := true
			c.write = func(path string, b []byte) error {
				if first {
					first = false
					close(writing)
					<-release
				}
				return writePrivate(path, b)
			}
			waitFor := func(what string, done func() bool) {
				deadline := time.Now().Add(10 * time.Second)
				for !done() {
					if time.Now().After(deadline) {
						t.Fatal(what)
					}
					time.Sleep(time.Millisecond)
				}
			}
			c.name(runs[0], runs[0].Transcript)
			<-writing // the first save holds run-000 only
			c.name(runs[1], runs[1].Transcript)
			if purge {
				c.name(runs[2], runs[2].Transcript) // the second worker waits here after run-001
				waitFor("run-001 was never looked up", func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					_, ok := c.entries["run-001"]
					return ok
				})
			} else {
				waitFor("the second worker never ended", func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.running == 1 && len(c.entries) == 2
				})
			}
			close(release)
			if purge {
				waitFor("the first save never landed", func() bool { got, _ := readTitles(c.file); return len(got) > 0 })
				if n, err := PurgeTitles(c.file, func(title string) bool { return strings.Contains(title, "code.example.org") }); err != nil || n != 1 {
					t.Fatalf("purge: %d %v", n, err)
				}
			}
			close(gate)
			quiet(t, c)
			got, _ := readTitles(c.file)
			_, kept := got["run-000"]
			if !c.idle() || kept == purge || got["run-001"].Title != "T run-001" {
				t.Fatalf("after the writes: idle %v, file %v", c.idle(), got)
			}
		})
	}
}

// TestTitleCacheWriteFailureRetries: usage-titles.json is external state. A
// failed write leaves no temp file and the next finished lookup writes again.
func TestTitleCacheWriteFailureRetries(t *testing.T) {
	claude, codex, runs := titleFixture(t, 2)
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	svc := titleService(t, filepath.Join(dir, "usage-stats.json"), claude, codex, runs, func(run string) string { return "T " + run })
	scan(t, svc)
	svc.Summary(1)
	quiet(t, svc.titles) // the write failed: not idle (BG221-01)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("read-only state dir got %v", entries)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	appendFile(t, runs[0].Transcript, claudeRecord("m0b", "2026-11-02T10:05:00+08:00", "/w", "m1", 1, 0, 0, 0))
	svc.Summary(1)
	waitTitles(t, svc)
	b, err := os.ReadFile(filepath.Join(dir, "usage-titles.json"))
	if err != nil || !strings.Contains(string(b), "T run-000") || !strings.Contains(string(b), "T run-001") {
		t.Fatalf("retry wrote %q (%v)", b, err)
	}
}

// TestPurgeTitlesFromAnotherProcess covers BG107-03: PurgeTitles drops the
// matching names from usage-titles.json, and a running service that still
// holds them in memory neither shows nor writes them back; it looks them up
// again.
func TestPurgeTitlesFromAnotherProcess(t *testing.T) {
	claude, codex, runs := titleFixture(t, 2)
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	round := 1
	src := func(run string) string {
		if run == "run-000" {
			return fmt.Sprintf("修 https://code.example.org/x!%d", round)
		}
		return "普通标题"
	}
	svc := titleService(t, state, claude, codex, runs, src)
	scan(t, svc)
	svc.Summary(1)
	waitTitles(t, svc)

	round = 2
	removed, err := PurgeTitles(filepath.Join(filepath.Dir(state), "usage-titles.json"), func(title string) bool { return strings.Contains(title, "code.example.org") })
	if err != nil || removed != 1 {
		t.Fatalf("purge: %d %v", removed, err)
	}
	if names := agentNames(svc.Summary(1)); names["run-000"] != "run-000" || names["run-001"] != "普通标题" {
		t.Fatalf("after purge the live cache showed %q / %q", names["run-000"], names["run-001"])
	}
	waitTitles(t, svc)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(state), "usage-titles.json"))
	if err != nil || strings.Contains(string(b), "x!1") || !strings.Contains(string(b), "x!2") || !strings.Contains(string(b), "普通标题") {
		t.Fatalf("file after the live service saved: %s (%v)", b, err)
	}
}

// FT143-03: 按 Agent rows with the same title in one workspace carry the
// sidebar's suffix (internal/nametags); the name itself is unchanged.
func TestAgentRanksTagSameTitles(t *testing.T) {
	claude, codex, runs := titleFixture(t, 4)
	started := []time.Time{
		time.Date(2026, 11, 1, 23, 41, 0, 0, time.UTC), time.Date(2026, 11, 1, 23, 52, 0, 0, time.UTC),
		time.Date(2026, 11, 1, 23, 41, 0, 0, time.UTC), time.Date(2026, 11, 1, 23, 41, 0, 0, time.UTC),
	}
	for i := range runs {
		runs[i].Title, runs[i].Workspace, runs[i].Place, runs[i].Started = "fix-card", "w1", "feat-a", started[i]
	}
	runs[2].CLI = "codex"
	runs[3].Workspace = "w2" // another workspace is no clash
	svc := titleService(t, filepath.Join(t.TempDir(), "usage-stats.json"), claude, codex, runs, func(string) string { return "" })
	scan(t, svc)
	got := map[string]string{}
	for _, r := range summaryWithin(t, svc).ByAgent {
		if r.Name != "fix-card" {
			t.Fatalf("name changed: %+v", r)
		}
		got[r.Run] = r.NameTag
	}
	clock := func(i int) string { return started[i].In(fixedNow().Location()).Format("15:04") }
	want := map[string]string{"run-000": "dscc · " + clock(0), "run-001": "dscc · " + clock(1), "run-002": "codex · " + clock(2), "run-003": ""}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tags = %v, want %v", got, want)
	}
}

// quiet waits until no lookup is queued or running (saved or not).
func quiet(t *testing.T, c *titleCache) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		done := c.running == 0 && len(c.queue) == 0
		c.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("title workers never stopped")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestTitlesWriteFailureStaysDirty covers BG221-01: a failed write of
// usage-titles.json is logged once per distinct error, keeps the names
// dirty (idle() does not claim they are saved), and the next summary
// writes them.
func TestTitlesWriteFailureStaysDirty(t *testing.T) {
	_, _, runs := titleFixture(t, 2)
	c := newTitleCache(filepath.Join(t.TempDir(), "usage-stats.json"), func(run string) string { return "T " + run }, nil)
	var logged []string
	c.logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	fail := true
	c.write = func(path string, b []byte) error {
		if fail {
			return os.ErrPermission
		}
		return writePrivate(path, b)
	}
	c.name(runs[0], runs[0].Transcript)
	quiet(t, c)
	if c.idle() {
		t.Fatal("idle after a failed write")
	}
	c.name(runs[1], runs[1].Transcript) // a second failure with the same error
	quiet(t, c)
	if len(logged) != 1 || !strings.Contains(logged[0], "usage-titles.json") {
		t.Fatalf("logged %q, want the error once", logged)
	}
	fail = false
	c.name(runs[0], runs[0].Transcript) // nothing to look up: the summary retries the write
	quiet(t, c)
	got, _ := readTitles(c.file)
	if !c.idle() || got["run-000"].Title != "T run-000" || got["run-001"].Title != "T run-001" {
		t.Fatalf("after the retry: idle %v, file %v", c.idle(), got)
	}
}

// TestPurgeDuringLookupBatchIsKept covers BG123-02: a purge that lands
// while a lookup batch runs is not undone by the batch's save.
func TestPurgeDuringLookupBatchIsKept(t *testing.T) {
	_, _, runs := titleFixture(t, 2)
	gate := make(chan struct{})
	blocking := false
	c := newTitleCache(filepath.Join(t.TempDir(), "usage-stats.json"), func(run string) string {
		if blocking {
			<-gate
		}
		if run == "run-000" {
			return "看 https://code.example.org/x"
		}
		return "普通 " + run
	}, nil)
	for _, r := range runs {
		c.name(r, r.Transcript)
	}
	quiet(t, c)
	blocking = true
	appendFile(t, runs[1].Transcript, claudeRecord("m1b", "2026-11-02T10:05:00+08:00", "/w", "m1", 1, 0, 0, 0))
	for _, r := range runs {
		c.name(r, r.Transcript) // run-001 is looked up again; run-000 is held in memory
	}
	if n, err := PurgeTitles(c.file, func(title string) bool { return strings.Contains(title, "code.example.org") }); err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
	close(gate)
	quiet(t, c)
	got, _ := readTitles(c.file)
	if _, back := got["run-000"]; back || got["run-001"].Title != "普通 run-001" {
		t.Fatalf("the batch's save undid the purge: %v", got)
	}
}

// TestTitlesAreScrubbedBeforeUse covers BG123-01 on the usage path: a title
// looked up again after the purge (from a run title or a session's first
// message) goes through the same internal-link scrub before it is shown or
// saved.
func TestTitlesAreScrubbedBeforeUse(t *testing.T) {
	_, _, runs := titleFixture(t, 1)
	c := newTitleCache(filepath.Join(t.TempDir(), "usage-stats.json"), func(string) string { return "看 https://code.example.org/x" }, nil)
	c.scrub = func(s string) string {
		return strings.ReplaceAll(s, "https://code.example.org/x", "[内部链接已清理]")
	}
	c.name(runs[0], runs[0].Transcript)
	quiet(t, c)
	got, _ := readTitles(c.file)
	if got["run-000"].Title != "看 [内部链接已清理]" || c.name(runs[0], runs[0].Transcript) != "看 [内部链接已清理]" {
		t.Fatalf("scrub: file %v", got)
	}
	manual := runs[0]
	manual.Title = "改 https://code.example.org/x"
	if got := c.name(manual, manual.Transcript); got != "改 [内部链接已清理]" {
		t.Fatalf("manual title shown as %q", got)
	}
}
