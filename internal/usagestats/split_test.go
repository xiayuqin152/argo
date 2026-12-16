package usagestats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// TestSplitMessageCountsEachCounterMaximum covers US-01: the kiro gateway
// writes one reply as several lines with one message.id, the first ones with
// output 0. Each counter is counted at its maximum, once, in the message's
// bucket, across an incremental read and a fork copy.
func TestSplitMessageCountsEachCounterMaximum(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	dir := filepath.Join(claude, "projects", "-work-proj-a")
	main := filepath.Join(dir, "main.jsonl")
	fork := filepath.Join(dir, "zz-fork.jsonl")
	const model = "kiro/claude-sonnet-4-5"
	k1 := claudeRecord("k1", "2026-11-02T10:00:00+08:00", "/work/proj-a", model, 10, 0, 1000, 50) +
		claudeRecord("k1", "2026-11-02T10:00:01+08:00", "/work/proj-a", model, 10, 0, 1000, 50) +
		claudeRecord("k1", "2026-11-02T10:00:02+08:00", "/work/proj-a", model, 10, 300, 1200, 50)
	// A reply that starts before local midnight stays on its first day.
	k0 := claudeRecord("k0", "2026-11-01T23:59:59+08:00", "/work/proj-a", model, 1, 0, 100, 0) +
		claudeRecord("k0", "2026-11-02T00:00:02+08:00", "/work/proj-a", model, 1, 70, 100, 0)
	// Past headBytes the scanner appends instead of rereading the file, which
	// is the path that must resume a split message.
	pad := line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": strings.Repeat("x", 2*headBytes)}})
	writeFile(t, main, pad+k0+k1)
	// The fork carries copies of the same messages; they are counted once.
	writeFile(t, fork, k1)
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	opts := Options{
		StateFile: state, Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	sum := svc.Summary(2)
	if got := sum.Today; got.Requests != 1 || got.Input != 10 || got.Output != 300 || got.CacheRead != 1200 || got.CacheWrite != 50 {
		t.Fatalf("today: %+v", got)
	}
	if got := sum.Daily[0]; got.Date != "2026-11-01" || got.Requests != 1 || got.Output != 70 || got.CacheRead != 100 {
		t.Fatalf("first day: %+v", got)
	}

	// The next reply's last line is appended after the cache was written; a
	// fresh process resumes the message and adds the increase.
	appendFile(t, main, claudeRecord("k2", "2026-11-02T11:00:00+08:00", "/work/proj-a", model, 5, 0, 500, 0))
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if st := svc2.loadCache(svc2.loc, svc2.tz)[main]; st == nil || st.Offset <= headBytes || st.Claude == nil || st.Claude.Hash != (providers.NativeUsage{Key: "k2"}).KeyHash() {
		t.Fatalf("stored state: %+v", st)
	}
	appendFile(t, main, claudeRecord("k2", "2026-11-02T11:00:03+08:00", "/work/proj-a", model, 5, 40, 600, 0))
	appendFile(t, fork, claudeRecord("k2", "2026-11-02T11:00:03+08:00", "/work/proj-a", model, 5, 40, 600, 0))
	scan(t, svc2)
	if got := svc2.Summary(1).Today; got.Requests != 2 || got.Input != 15 || got.Output != 340 || got.CacheRead != 1800 {
		t.Fatalf("after resume: %+v", got)
	}
}

// TestOldCacheRebuildsAllFiles: an index without upstream events cannot be
// reused partially; both engines are reread when the cache version changes.
func TestOldCacheRebuildsAllFiles(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "main.jsonl")
	writeFile(t, cf,
		claudeRecord("k1", "2026-11-02T10:00:00+08:00", "/work/proj-a", "kiro/claude-opus-5-5", 10, 0, 1000, 0)+
			claudeRecord("k1", "2026-11-02T10:00:01+08:00", "/work/proj-a", "kiro/claude-opus-5-5", 10, 300, 1000, 0))
	xf := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
	writeFile(t, xf,
		codexMeta("2026-11-02T10:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
			codexTokens("2026-11-02T10:00:00+08:00", 1000, 200, 100))
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	opts := Options{
		StateFile: state, Location: time.Local, Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}

	// Version 6 skipped oversized Claude rows and had cumulative-only Codex
	// cursors. Leave paths, timestamps and time zone intact so only the
	// schema upgrade triggers a rebuild of both completed files.
	c := readCacheFile(t, state)
	day := dayNumber(fixedNow(), time.Local)
	c.Version = 6
	c.Files[xf].Codex = &providers.CodexTotal{CodexCall: providers.CodexCall{Total: 1100}}
	c.Files[cf].Claude = nil
	c.Files[cf].Buckets = []aggregate{{Day: day, Model: "kiro/claude-opus-5-5", CWD: "/work/proj-a", Input: 10, CacheRead: 1000, Requests: 1}}
	c.Files[xf].Buckets = []aggregate{{Day: day, Model: "gpt-5-codex", CWD: "/work/proj-b", Input: 777777, Requests: 1}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, state, string(b))

	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc2)
	if err := svc2.Flush(); err != nil {
		t.Fatal(err)
	}
	byModel := map[string]Rank{}
	for _, r := range svc2.Summary(1).ByModel {
		byModel[r.Name] = r
	}
	if got := byModel["kiro/claude-opus-5-5"]; got.Output != 300 || got.CacheRead != 1000 || got.Requests != 1 {
		t.Fatalf("claude was not rebuilt: %+v", got)
	}
	if got := byModel["gpt-5-codex"]; got.Input != 800 {
		t.Fatalf("codex was not rebuilt: %+v", got)
	}
	after := readCacheFile(t, state)
	if after.Version != cacheVersion || after.Files[cf].Claude == nil || after.Files[cf].Claude.Hash != (providers.NativeUsage{Key: "k1"}).KeyHash() {
		t.Fatalf("upgraded index: version %d claude %+v", after.Version, after.Files[cf].Claude)
	}
}

// TestWorkspaceRankMatchesSymlinkedRoot covers US-02: the Project root is
// saved through a symlink (/home/u → /srv/data/home/u) while Claude records the
// resolved cwd. The usage belongs to the Project, not to 其他.
func TestWorkspaceRankMatchesSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "srv", "data", "home", "u", "ws")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "home-u")
	if err := os.Symlink(filepath.Dir(real), alias); err != nil {
		t.Fatal(err)
	}
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	writeFile(t, filepath.Join(claude, "projects", "-ws", "s.jsonl"),
		claudeRecord("a", "2026-11-02T10:00:00+08:00", filepath.Join(real, "repo"), "m1", 100, 10, 0, 0)+
			claudeRecord("b", "2026-11-02T10:01:00+08:00", filepath.Join(alias, "ws"), "m1", 1, 0, 0, 0))
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
		Projects: func() ([]Project, error) {
			return []Project{{Name: "工作区", Roots: []string{filepath.Join(alias, "ws")}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	ranks := svc.Summary(1).ByWorkspace
	if len(ranks) != 1 || ranks[0].Name != "工作区" || ranks[0].Input != 101 {
		t.Fatalf("by workspace: %+v", ranks)
	}
}

// TestZoneChangeRecutsDays covers US-07: the day a call counts toward follows
// the user's zone. Switching zones rebuilds the index in the background
// (readers see scanning, not 0); a zone alias with the same offsets keeps it.
func TestZoneChangeRecutsDays(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	prc, err := time.LoadLocation("PRC")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	// 01:00 in Shanghai on 11-02 is 17:00Z on 11-01.
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"),
		claudeRecord("early", "2026-11-02T01:00:00+08:00", "/w", "m1", 100, 0, 0, 0))
	state := filepath.Join(t.TempDir(), "usage-stats.json")
	opts := Options{
		StateFile: state, Location: shanghai, Timezone: "Asia/Shanghai", Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if sum := svc.Summary(2); sum.Timezone != "Asia/Shanghai" || sum.Today.Input != 100 {
		t.Fatalf("Shanghai: %s today %+v", sum.Timezone, sum.Today)
	}

	svc.SetLocation("PRC", prc)
	if sum := svc.Summary(1); sum.Scanning || sum.Timezone != "PRC" || sum.Today.Input != 100 {
		t.Fatalf("alias rebuilt: %+v", sum)
	}

	svc.SetLocation("UTC", time.UTC)
	if sum := svc.Summary(1); !sum.Scanning || sum.Today.Requests != 0 {
		t.Fatalf("while rebuilding: scanning %v today %+v", sum.Scanning, sum.Today)
	}
	scan(t, svc)
	sum := svc.Summary(2)
	if sum.Timezone != "UTC" || sum.Today.Input != 0 || sum.Daily[0].Date != "2026-11-01" || sum.Daily[0].Input != 100 {
		t.Fatalf("UTC: %s daily %+v", sum.Timezone, sum.Daily)
	}
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	if c := readCacheFile(t, state); c.TZ != "UTC" {
		t.Fatalf("stored zone %q", c.TZ)
	}

	// A process in Shanghai never reuses the UTC-cut index.
	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := svc2.loadCache(shanghai, "Asia/Shanghai"); len(got) != 0 {
		t.Fatalf("UTC index reused in Shanghai: %d files", len(got))
	}
	scan(t, svc2)
	if got := svc2.Summary(1).Today; got.Input != 100 {
		t.Fatalf("Shanghai after restart: %+v", got)
	}
}

// TestZoneChangeDuringScanIsNotPublished covers US-07: a zone change that
// lands while a scan is reading must not publish that scan's days (cut in the
// old zone under the new name); the scan restarts in the new zone.
func TestZoneChangeDuringScanIsNotPublished(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	// 01:00 in Shanghai on 11-02 is 17:00Z on 11-01.
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"),
		claudeRecord("early", "2026-11-02T01:00:00+08:00", "/w", "m1", 100, 0, 0, 0))
	var svc *Service
	armed := true
	svc, err = New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: shanghai, Timezone: "Asia/Shanghai",
		// The scan reads the clock after it took its zone: switch zones there.
		Now: func() time.Time {
			if armed && svc != nil && svc.scanning {
				armed = false
				svc.SetLocation("UTC", time.UTC)
			}
			return fixedNow()
		},
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if armed {
		t.Fatal("the zone was not switched during the scan")
	}
	sum := svc.Summary(2)
	if sum.Scanning || sum.Timezone != "UTC" || sum.Daily[0].Date != "2026-11-01" || sum.Daily[0].Input != 100 || sum.Today.Input != 0 {
		t.Fatalf("published: scanning %v %s daily %+v", sum.Scanning, sum.Timezone, sum.Daily)
	}
}

// TestRangeWithinRoots covers US-09: the review filtered to one workspace
// counts only usage whose cwd is inside that workspace's roots, in either
// spelling of a symlinked root; nil roots is the whole machine.
func TestRangeWithinRoots(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "srvdata", "ws")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "home-ws")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"),
		claudeRecord("in", "2026-11-02T10:00:00+08:00", filepath.Join(real, "repo"), "m1", 100, 0, 0, 0)+
			claudeRecord("out", "2026-11-02T10:01:00+08:00", filepath.Join(base, "elsewhere"), "m1", 7, 0, 0, 0))
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	from, to := fixedNow().Add(-12*time.Hour), fixedNow()
	for _, tc := range []struct {
		name  string
		roots []string
		want  int64
	}{
		{"machine", nil, 107},
		{"saved through the symlink", []string{alias}, 100},
		{"no root matches", []string{filepath.Join(base, "none")}, 0},
	} {
		if got := svc.RangeWithin(from, to, tc.roots).Totals.Input; got != tc.want {
			t.Errorf("%s: input %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestClaudeInterleavedSplitAcrossScans(t *testing.T) {
	home := t.TempDir()
	main := filepath.Join(home, "projects", "-w", sid+".jsonl")
	const first = "2026-11-01T23:59:59+08:00"
	const later = "2026-11-02T00:00:01+08:00"
	pad := line(map[string]string{"type": "user", "text": strings.Repeat("x", headBytes)})
	a := claudeRecord("a", first, "/work/proj-a", "A", 3, 0, 5, 1)
	b := claudeRecord("b", later, "/work/proj-b", "B", 4, 2, 6, 3)
	writeFile(t, main, pad+a+b)
	s := newTestService(t, home, t.TempDir(), "")
	scan(t, s)
	if u, err := s.SessionUsage("claude", home, "", sid); err != nil || u.Output != 2 || u.Requests != 2 {
		t.Fatalf("initial session = %+v, %v", u, err)
	}
	check := func(s *Service, output int64) {
		t.Helper()
		scan(t, s)
		sum := s.Summary(2)
		yesterday := Bucket{Input: 3, Output: output, CacheRead: 5, CacheWrite: 2, Requests: 1, Total: 10 + output}
		today := Bucket{Input: 4, Output: 2, CacheRead: 6, CacheWrite: 3, Requests: 1, Total: 15}
		if sum.Daily[0].Bucket != yesterday || sum.Today != today || len(sum.Warnings) != 0 {
			t.Fatalf("split attribution = %+v, warnings %v", sum.Daily, sum.Warnings)
		}
		st := s.files[main]
		if len(st.IDs) != 2 || len(st.Buckets) != 2 || st.Buckets[0].Model != "A" || st.Buckets[0].CWD != "/work/proj-a" {
			t.Fatalf("split moved buckets or duplicated an ID: %+v", st)
		}
		if u, err := s.SessionUsage("claude", home, "", sid); err != nil || u.Bucket != sum.Totals {
			t.Fatalf("session = %+v, %v, history = %+v", u, err, sum.Totals)
		}
	}
	// The scanner resumed b. Both new lines of a belong to its original bucket.
	tail := claudeRecord("a", later, "/work/proj-b", "B", 1, 7, 3, 2)
	appendFile(t, main, tail+a+b)
	info, err := os.Stat(main)
	if err != nil || classify(main, s.files[main], info, time.Time{}) != actionAppend {
		t.Fatal("fixture must exercise an append")
	}
	check(s, 7)
	s.Close()
	if st := readCacheFile(t, s.statePath).Files[main]; st == nil || st.Offset != info.Size() {
		t.Fatalf("split cursor not persisted: %+v", st)
	}
	// Recover b from disk and supplement a again. Replays do not add requests.
	restarted, err := New(s.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	appendFile(t, main, tail+claudeRecord("a", later, "/work/proj-b", "B", 0, 9, 0, 0))
	check(restarted, 9)
	appendFile(t, main, tail)
	check(restarted, 9)
}
