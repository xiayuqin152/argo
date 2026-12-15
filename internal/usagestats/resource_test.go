package usagestats

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readCacheFile(t *testing.T, path string) cacheFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c cacheFile
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRetentionSkipsExpiredFilesAndKeepsWindow(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	oldPath := filepath.Join(claude, "projects", "-work", "old.jsonl")
	// Invalid JSON proves the file was never decoded: an expired file must
	// only be stat'ed, not read.
	writeFile(t, oldPath, "this would be a corrupt transcript\n")
	oldStamp := time.Date(2026, 10, 1, 12, 0, 0, 0, fixedNow().Location())
	if err := os.Chtimes(oldPath, oldStamp, oldStamp); err != nil {
		t.Fatal(err)
	}
	boundary := filepath.Join(claude, "projects", "-work", "current.jsonl")
	writeFile(t, boundary,
		claudeRecord("edge-in", "2026-10-03T12:00:00+08:00", "/work/proj-a", "m1", 1, 0, 0, 0)+
			claudeRecord("edge-out", "2026-10-02T12:00:00+08:00", "/work/proj-a", "m1", 9, 0, 0, 0)+
			claudeRecord("today", "2026-11-02T12:00:00+08:00", "/work/proj-a", "m1", 2, 0, 0, 0),
	)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)

	if st := svc.files[oldPath]; st == nil || st.Offset != int64(len("this would be a corrupt transcript\n")) || len(st.Buckets) != 0 || len(st.IDs) != 0 {
		t.Fatalf("expired file state: %+v", st)
	}
	got := svc.Summary(31)
	if got.FirstDay != "2026-10-03" {
		t.Fatalf("first day: %s", got.FirstDay)
	}
	if got.Totals.Input != 3 || got.Today.Input != 2 {
		t.Fatalf("window totals: %+v today %+v", got.Totals, got.Today)
	}
	for _, w := range got.Warnings {
		t.Fatalf("expired file was decoded: %s", w)
	}
}

func TestCacheWriteThrottleFlushAndClose(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s.jsonl")
	writeFile(t, cf, claudeRecord("a", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 10, 0, 0, 0))
	state := filepath.Join(base, "state", "usage-stats.json")
	svc, err := New(Options{
		StateFile: state, Location: fixedNow().Location(), Now: fixedNow,
		CacheWriteInterval: time.Hour,
		Homes:              []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	first := readCacheFile(t, state)
	firstOffset := first.Files[cf].Offset
	if firstOffset == 0 {
		t.Fatal("first scan did not write the cache")
	}

	appendFile(t, cf, claudeRecord("b", "2026-11-02T11:00:00+08:00", "/work/proj-a", "m1", 20, 0, 0, 0))
	scan(t, svc)
	if got := readCacheFile(t, state).Files[cf].Offset; got != firstOffset {
		t.Fatalf("cache was rewritten inside the throttle: %d != %d", got, firstOffset)
	}
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	flushed := readCacheFile(t, state).Files[cf].Offset
	if flushed == firstOffset {
		t.Fatal("Flush did not write the new offset")
	}

	appendFile(t, cf, claudeRecord("c", "2026-11-02T12:00:00+08:00", "/work/proj-a", "m1", 30, 0, 0, 0))
	scan(t, svc)
	svc.Close()
	if got := readCacheFile(t, state).Files[cf].Offset; got == flushed {
		t.Fatal("Close did not flush the final change")
	}
}

func TestNewForkBeforeOriginalDoesNotDoubleCount(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	original := filepath.Join(claude, "projects", "-work", "b.jsonl")
	record := claudeRecord("shared", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 100, 0, 0, 0)
	writeFile(t, original, record)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 100 || got.Requests != 1 {
		t.Fatalf("original: %+v", got)
	}
	// The fork sorts before the original; stable ownership keeps the already
	// counted message with the original file instead of double counting.
	fork := filepath.Join(claude, "projects", "-work", "a.jsonl")
	writeFile(t, fork, record)
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 100 || got.Requests != 1 {
		t.Fatalf("fork doubled: %+v", got)
	}
	if st := svc.files[fork]; st == nil || len(st.Buckets) != 0 {
		t.Fatalf("duplicate fork contribution: %+v", st)
	}
	// A short append to both files must keep the owner, even though the
	// fork sorts first. Only the original may finish its split message.
	appendFile(t, fork, claudeRecord("shared", "2026-11-02T10:01:00+08:00", "/work/proj-a", "m1", 100, 99, 0, 0))
	appendFile(t, original, claudeRecord("shared", "2026-11-02T10:01:00+08:00", "/work/proj-a", "m1", 100, 40, 0, 0))
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Output != 40 {
		t.Fatalf("short append changed ownership: %+v", got)
	}
}

func TestCacheIsAggregatedNotPerEvent(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s.jsonl")
	writeFile(t, cf,
		claudeRecord("a", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 10, 0, 0, 0)+
			claudeRecord("b", "2026-11-02T11:00:00+08:00", "/work/proj-a", "m1", 20, 0, 0, 0),
	)
	state := filepath.Join(base, "state", "usage-stats.json")
	svc := newTestService(t, claude, codex, "")
	svc.statePath = state
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(`"events"`)) {
		t.Fatalf("cache still stores events: %s", b)
	}
	st := readCacheFile(t, state).Files[cf]
	if st == nil || len(st.Buckets) != 1 || st.Buckets[0].Requests != 2 || st.Buckets[0].Input != 30 || len(st.IDs) != 2 {
		t.Fatalf("aggregate: %+v", st)
	}
}

func TestUsageCachePrivateForkState(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "cc")
	dir := filepath.Join(home, "projects", "-w")
	const stamp = "2026-11-02T10:00:00+08:00"
	const msg, failure = "private-message-id", "private-upstream-id"
	body := line(map[string]any{"type": "user", "message": map[string]string{"content": "private-user-text"}}) +
		claudeRecord(msg, stamp, "/work", "A", 10, 20, 0, 0) +
		claudeUpstreamError(failure, stamp, "A", "API Error: 503 no eligible upstream account private-error-detail")
	writeFile(t, filepath.Join(dir, "a.jsonl"), body)
	writeFile(t, filepath.Join(dir, "b.jsonl"), body)
	svc := newTestService(t, home, filepath.Join(base, "codex"), "")
	scan(t, svc)
	cache, err := os.ReadFile(svc.statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{msg, failure, "private-user-text", "private-error-detail"} {
		if bytes.Contains(cache, []byte(marker)) {
			t.Errorf("raw transcript field in cache: %s", marker)
		}
	}
	for path, perm := range map[string]os.FileMode{svc.statePath: 0600, filepath.Dir(svc.statePath): 0700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != perm {
			t.Errorf("expected %o permissions: %v %v", perm, info, err)
		}
	}
}

func TestCorruptOwnershipIndexRebuilds(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "cc")
	dir := filepath.Join(home, "projects", "-w")
	owner, copy := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	const stamp = "2026-11-02T10:00:00+08:00"
	body := claudeRecord("k", stamp, "/work", "A", 10, 20, 0, 0)
	writeFile(t, owner, body)
	writeFile(t, copy, body)
	svc := newTestService(t, home, filepath.Join(base, "codex"), "")
	scan(t, svc)
	data, err := os.ReadFile(svc.statePath)
	if err != nil {
		t.Fatal(err)
	}
	// Valid JSON with a damaged copy index must not pin a now-unowned
	// message below the cached offset.
	broken := bytes.Replace(data, []byte(`"dup":"`), []byte(`"dup":"!`), 1)
	if bytes.Equal(data, broken) {
		t.Fatal("fixture has no duplicate index")
	}
	writeFile(t, svc.statePath, string(broken))
	if err := os.Remove(owner); err != nil {
		t.Fatal(err)
	}
	again, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, again)
	if got := again.Summary(1).Today; got.Input != 10 || got.Requests != 1 {
		t.Fatalf("lost call after corrupt duplicate index: %+v", got)
	}
}

func TestCacheAggregateWireCounters(t *testing.T) {
	// A bucket can sum multiple individually valid counts past 2^53.
	want := aggregate{Day: 20759, Model: "A", CWD: "/work", Input: 1<<53 + 1, Requests: 2}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got aggregate
	if err := json.Unmarshal(b, &got); err != nil || got != want {
		t.Errorf("cache counter changed on restart: %+v, %v", got, err)
	}
	for _, damaged := range []string{
		`[20759,123,"/work",1,0,0,0,1]`,
		`[20759,"A",{} ,1,0,0,0,1]`,
		`[20759,"A","/work",1.5,0,0,0,1]`,
		`[20759,"A","/work",null,0,0,0,1]`,
	} {
		if err := json.Unmarshal([]byte(damaged), &got); err == nil {
			t.Errorf("accepted corrupt aggregate %s", damaged)
		}
	}
}

func TestTranscriptDiscoveryRegularFiles(t *testing.T) {
	home := t.TempDir()
	root := TranscriptRoot("claude", home)
	if err := os.Symlink(t.TempDir(), root); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "target")
	writeFile(t, target, "{}\n")
	writeFile(t, filepath.Join(root, "a.jsonl"), "{}\n")
	if err := os.Symlink(target, filepath.Join(root, "alias.jsonl")); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(root, "pipe.jsonl")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pipe, filepath.Join(root, "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	// Opening either pipe would stall the whole scan.
	files := ListTranscriptFiles("claude", home)
	if len(files) != 2 || files[0].Path != filepath.Join(root, "a.jsonl") || files[1].Path != filepath.Join(root, "alias.jsonl") ||
		files[1].Info == nil || !files[1].Info.Mode().IsRegular() {
		t.Fatalf("regular files below linked transcript root: %+v", files)
	}
}

func TestTranscriptAtomicReplacement(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "projects", "-work", "session.jsonl")
	record := func(input int64) string {
		return claudeRecord("id", fixedNow().Format(time.RFC3339), home, "A", input, 0, 0, 0)
	}
	writeFile(t, path, record(11))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, home, t.TempDir(), "")
	defer svc.Close()
	check := func(want int64) {
		t.Helper()
		scan(t, svc)
		session, err := svc.UsageOfFiles("claude", []string{path})
		if got := svc.Summary(1).Today.Input; err != nil || got != want || session.Input != want {
			t.Errorf("replacement: summary=%d session=%d err=%v want=%d", got, session.Input, err, want)
		}
	}
	check(11)
	restarted, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	writeFile(t, path+".next", record(22))
	if err := os.Chtimes(path+".next", info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
	check(22)
	scan(t, restarted)
	if got := restarted.Summary(1).Today.Input; got != 22 {
		t.Errorf("replacement after cache restore: got %d want 22", got)
	}
}

func TestTranscriptAliasesAcrossHomes(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	dir := TranscriptRoot("codex", a)
	other := TranscriptRoot("codex", b)
	stamp := fixedNow().Format(time.RFC3339)
	data := codexTurn(stamp, base, "A") + codexTokensCumulative(stamp, 100, 10, 7, 100, 10, 7)
	original := filepath.Join(dir, "rollout-original.jsonl")
	independent := filepath.Join(other, "rollout-independent.jsonl")
	writeFile(t, original, data)
	writeFile(t, independent, data)
	alias, link := filepath.Join(other, "alias.jsonl"), filepath.Join(other, "link.jsonl")
	if err := os.Symlink(original, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, link); err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, t.TempDir(), a, "")
	defer svc.Close()
	svc.opts.Homes = append(svc.opts.Homes, Home{Engine: "codex", Path: b, Label: "B"})
	scan(t, svc)
	check := func(got Bucket) {
		t.Helper()
		if got.Requests != 2 || got.Output != 14 || got.Input != 180 || got.CacheRead != 20 {
			t.Errorf("aliases counted as independent calls: %+v", got)
		}
	}
	check(svc.Summary(1).Today)
	bill, err := svc.UsageOfFiles("codex", []string{original, alias, link, independent})
	if err != nil {
		t.Fatal(err)
	}
	check(bill.Bucket)
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	check(svc.Summary(1).Today)
}

func TestTranscriptDiscoveryUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires Unix directory permission checks")
	}
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "inaccessible")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	writeFile(t, filepath.Join(home, "projects", "other", "x.jsonl"),
		claudeRecord("x", fixedNow().Format(time.RFC3339), home, "A", 25, 0, 0, 0))
	svc := newTestService(t, home, t.TempDir(), "")
	scan(t, svc)
	if got := svc.Summary(1); got.Today.Input != 25 || !strings.Contains(strings.Join(got.Warnings, " "), "inaccessible") {
		t.Fatalf("incomplete coverage without warning: %+v, %v", got.Today, got.Warnings)
	}
}

func TestScanPreservesUnreadableOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires Unix permission checks")
	}
	home := t.TempDir()
	owner := filepath.Join(home, "projects", "z", "owner.jsonl")
	fork := filepath.Join(home, "projects", "a", "fork.jsonl")
	record := func(id string, in int64) string {
		return claudeRecord(id, fixedNow().Format(time.RFC3339), home, "A", in, 0, 0, 0)
	}
	writeFile(t, owner, record("shared", 10)+record("unique", 20))
	svc := newTestService(t, home, t.TempDir(), "")
	defer svc.Close()
	scan(t, svc)
	writeFile(t, fork, record("shared", 10)+record("added", 40))
	for _, path := range []string{filepath.Dir(owner), owner} {
		if path == owner {
			// A rewrite that needs a full read cannot relinquish the old
			// contributions until the replacement can be read.
			writeFile(t, owner, record("new", 80))
		}
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		scan(t, svc)
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
		if got := svc.Summary(1); len(got.Warnings) == 0 || got.Today.Requests != 3 || got.Today.Input != 70 {
			t.Errorf("cached owner unavailable at %s: %+v warnings=%v", path, got.Today, got.Warnings)
		}
	}
	scan(t, svc)
	if got := svc.Summary(1); len(got.Warnings) != 0 || got.Today.Input != 130 || got.Today.Requests != 3 {
		t.Errorf("readable replacement and surviving fork: %+v warnings=%v", got.Today, got.Warnings)
	}
}

func TestBoundUsageRejectsNonRegularTranscript(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "bound.jsonl")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	// Keep the fixture open so even a reader that opens a pipe cannot hang.
	peer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	svc := newTestService(t, home, t.TempDir(), "")
	if got, err := svc.UsageOfFiles("claude", []string{path}); err == nil {
		t.Errorf("bound pipe accepted as an empty transcript: %+v", got)
	}
}
