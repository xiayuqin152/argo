package usagestats

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStage62RestartExpiredCacheDoesNotRewrite(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	dir := filepath.Join(claude, "projects", "-work")
	active := filepath.Join(dir, "active.jsonl")
	expired := filepath.Join(dir, "expired.jsonl")
	zeroExpired := filepath.Join(dir, "zero-expired.jsonl")
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
	writeFile(t, active, claudeRecord("a1", stamp, "/work", "m1", 10, 2, 0, 0))
	writeFile(t, expired, claudeRecord("e1", "2026-09-01T12:00:00+08:00", "/work", "m1", 1, 2, 3, 4))
	writeFile(t, zeroExpired, "")
	oldTime := time.Date(2026, 9, 1, 12, 0, 0, 0, fixedNow().Location())
	for _, path := range []string{expired, zeroExpired} {
		if err := os.Chtimes(path, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(base, "state", "usage-stats.json")
	opts := Options{
		StateFile: state,
		Location:  fixedNow().Location(),
		Now:       fixedNow,
		Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("empty usage cache")
	}

	time.Sleep(20 * time.Millisecond)
	restarted, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	scan(t, restarted)
	if restarted.dirty {
		t.Fatal("restart scan marked an unchanged expired cache dirty")
	}
	for _, path := range []string{active, expired, zeroExpired} {
		if st := restarted.files[path]; st == nil || st.Home != claude {
			t.Fatalf("restart did not backfill Home for %s: %+v", path, st)
		}
	}
	after, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) || beforeInfo.Size() != afterInfo.Size() {
		t.Fatal("restart scan rewrote the usage cache")
	}
	if err := restarted.Flush(); err != nil {
		t.Fatal(err)
	}
	flushedInfo, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	if !flushedInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("Flush rewrote an unchanged cache")
	}
	if got := restarted.Summary(7).Today; got.Input != 10 || got.Output != 2 || got.Requests != 1 {
		t.Fatalf("restart summary: %+v", got)
	}

	appendFile(t, active, claudeRecord("a2", fixedNow().Format(time.RFC3339), "/work", "m1", 5, 1, 0, 0))
	scan(t, restarted)
	if got := restarted.Summary(7).Today; got.Input != 15 || got.Requests != 2 {
		t.Fatalf("summary after append: %+v", got)
	}
	if err := restarted.Flush(); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(updated, before) {
		t.Fatal("cache was not updated after a real change")
	}
}

func TestStage62SummarySnapshotCacheGeneration(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	dir := filepath.Join(claude, "projects", "-work")
	const runSID = "aaaaaaaa-0000-0000-0000-000000000001"
	runPath := filepath.Join(dir, runSID+".jsonl")
	extPath := filepath.Join(dir, "bbbbbbbb-0000-0000-0000-000000000002.jsonl")
	now := fixedNow()
	writeFile(t, runPath, claudeRecord("r1", now.Format(time.RFC3339), "/work/proj-a", "m1", 10, 2, 0, 0))
	writeFile(t, extPath, claudeRecord("e1", now.Format(time.RFC3339), "/work/other", "m1", 5, 1, 0, 0))
	projects := []Project{{Name: "A", Roots: []string{"/work/proj-a"}}}
	runs := []Run{{ID: "run-1", Workspace: "ws", CLI: "cli-a", Engine: "claude", Sessions: []string{runSID}}}
	config := filepath.Join(base, "config.json")
	writeFile(t, config, `{}`)
	svc, err := New(Options{
		StateFile:  filepath.Join(base, "state", "usage-stats.json"),
		ConfigFile: config,
		Location:   now.Location(),
		Now:        func() time.Time { return now },
		Homes:      []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Projects:   func() ([]Project, error) { return projects, nil },
		Runs:       func() ([]Run, error) { return runs, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	scan(t, svc)

	s1 := svc.Summary(1)
	s2 := svc.Summary(1)
	if len(s1.ByModel) == 0 || len(s2.ByModel) == 0 {
		t.Fatalf("missing model rows: %+v", s1.ByModel)
	}
	if &s1.ByModel[0] != &s2.ByModel[0] {
		t.Fatal("unchanged Summary did not reuse the cached snapshot")
	}
	now = now.Add(30 * time.Second)
	s3 := svc.Summary(1)
	if &s1.ByModel[0] != &s3.ByModel[0] {
		t.Fatal("Summary cache missed within the same day")
	}
	if !s3.GeneratedAt.Equal(now.UTC()) || !s3.LastScan.Equal(s1.LastScan) {
		t.Fatalf("cached Summary did not overlay live fields: %+v", s3)
	}
	svc.mu.Lock()
	svc.scanning = true
	svc.mu.Unlock()
	s4 := svc.Summary(1)
	if !s4.Scanning || &s1.ByModel[0] != &s4.ByModel[0] {
		t.Fatal("cached Summary did not overlay scanning state")
	}
	svc.mu.Lock()
	svc.scanning = false
	svc.mu.Unlock()

	projects = []Project{{Name: "B", Roots: []string{"/work/other"}}}
	s5 := svc.Summary(1)
	foundB := false
	for _, row := range s5.ByWorkspace {
		if row.Name == "B" && row.Input == 5 {
			foundB = true
		}
	}
	if !foundB || &s1.ByModel[0] == &s5.ByModel[0] {
		t.Fatalf("Project change did not invalidate the Summary cache: %+v", s5.ByWorkspace)
	}

	runs = []Run{{ID: "run-1", Workspace: "ws", CLI: "cli-b", Engine: "claude", Sessions: []string{runSID}}}
	s6 := svc.Summary(1)
	foundB = false
	for _, row := range s6.ByCLI {
		if row.Name == "cli-b" && row.Input == 10 {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("Runs change did not invalidate the Summary cache: %+v", s6.ByCLI)
	}

	writeFile(t, config, `{"usage":{"pricing":{"m1":{"input":1}}}}`)
	s7 := svc.Summary(1)
	if !s7.Pricing.Configured || s7.Totals.Cost == nil {
		t.Fatalf("price change did not invalidate the Summary cache: %+v", s7.Pricing)
	}

	appendFile(t, extPath, claudeRecord("e2", now.Format(time.RFC3339), "/work/other", "m1", 3, 1, 0, 0))
	scan(t, svc)
	s8 := svc.Summary(1)
	if s8.Totals.Input != 18 || &s7.ByModel[0] == &s8.ByModel[0] {
		t.Fatalf("scan publication did not invalidate the Summary cache: %+v", s8.Totals)
	}

	now = now.Add(24 * time.Hour)
	s9 := svc.Summary(1)
	if s9.TodayDate == s8.TodayDate || s9.Today.Input != 0 {
		t.Fatalf("day rollover did not invalidate the Summary cache: %+v", s9)
	}
}

func TestStage62UpstreamSnapshotCacheAndTimeWindows(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	const errText = "API Error: 503 no eligible upstream account"
	var paths []string
	for i, sid := range []string{
		"aaaaaaaa-0000-0000-0000-000000000011",
		"aaaaaaaa-0000-0000-0000-000000000012",
		"aaaaaaaa-0000-0000-0000-000000000013",
	} {
		path := filepath.Join(claude, "projects", "-work", sid+".jsonl")
		stamp := now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339)
		writeFile(t, path, claudeUpstreamError("err-"+sid+"-a", stamp, "m1", errText)+claudeUpstreamError("err-"+sid+"-b", stamp, "m1", errText))
		paths = append(paths, path)
	}
	svc, err := New(Options{
		StateFile: filepath.Join(base, "state", "usage.json"),
		Location:  now.Location(),
		Now:       func() time.Time { return now },
		Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	scan(t, svc)

	status1 := svc.UpstreamStatus(1)
	status2 := svc.UpstreamStatus(1)
	if len(status1.ByModel) == 0 || &status1.ByModel[0] != &status2.ByModel[0] {
		t.Fatal("unchanged UpstreamStatus did not reuse the cached aggregate")
	}
	if status1.Errors != 6 || status1.Burst == nil {
		t.Fatalf("initial upstream status: %+v", status1)
	}
	now = now.Add(11 * time.Minute)
	status3 := svc.UpstreamStatus(1)
	if status3.Burst != nil {
		t.Fatalf("expired burst remained in UpstreamStatus: %+v", status3.Burst)
	}
	if &status1.ByModel[0] != &status3.ByModel[0] {
		t.Fatal("UpstreamStatus ranking cache missed while snapshot was unchanged")
	}
	if !status3.GeneratedAt.Equal(now.UTC()) {
		t.Fatalf("GeneratedAt not refreshed: %v", status3.GeneratedAt)
	}

	appendFile(t, paths[0], claudeUpstreamError("err-new", now.Format(time.RFC3339), "m1", errText))
	scan(t, svc)
	status4 := svc.UpstreamStatus(1)
	if status4.Errors != 7 || &status1.ByModel[0] == &status4.ByModel[0] {
		t.Fatalf("scan publication did not invalidate UpstreamStatus: errors=%d", status4.Errors)
	}
}

func TestStage62SummaryCacheRevalidatesFilesystemProbes(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	plain := filepath.Join(home, "plain")
	repoDir := filepath.Join(home, "repo-dir")
	if err := os.MkdirAll(repoDir, 0700); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(base, "claude")
	stamp := fixedNow().Format(time.RFC3339)
	writeFile(t, filepath.Join(claude, "projects", "-work", "s.jsonl"),
		claudeRecord("a", stamp, plain, "m1", 10, 0, 0, 0)+
			claudeRecord("b", stamp, repoDir, "m1", 20, 0, 0, 0))
	svc, err := New(Options{
		StateFile: filepath.Join(base, "state", "usage.json"),
		Location:  fixedNow().Location(),
		Now:       fixedNow,
		UserHome:  home,
		Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	scan(t, svc)

	byPath := func(sum Summary) map[string]OtherRank {
		rows := map[string]OtherRank{}
		for _, row := range sum.ByOther {
			rows[row.Path] = row
		}
		return rows
	}
	first := byPath(svc.Summary(1))
	if row := first[plain]; row.Repo || row.Addable || row.Input != 10 || row.Name != "~/plain" {
		t.Fatalf("initial missing dir row: %+v", row)
	}
	if row := first[repoDir]; row.Repo || !row.Addable || row.Input != 20 || row.Name != "~/repo-dir" {
		t.Fatalf("initial plain repo-dir row: %+v", row)
	}

	// Create the missing directory and initialize a git repository without
	// touching transcripts, rescanning, or advancing the fixed clock.
	if err := os.MkdirAll(plain, 0700); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, repoDir)
	second := byPath(svc.Summary(1))
	if row := second[plain]; row.Repo || !row.Addable || row.Input != 10 {
		t.Fatalf("created directory did not refresh Addable: %+v", row)
	}
	repoRow, ok := second[repoDir]
	if !ok || !repoRow.Repo || !repoRow.Addable || repoRow.Name != "repo-dir" || repoRow.Input != 20 ||
		len(repoRow.Children) != 1 || repoRow.Children[0].Path != repoDir || repoRow.Children[0].Input != 20 {
		t.Fatalf("git init did not refresh repository attribution: %+v", repoRow)
	}

	// Removing the repository directory must immediately drop both repo and Addable.
	if err := os.RemoveAll(repoDir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(plain); err != nil {
		t.Fatal(err)
	}
	third := byPath(svc.Summary(1))
	if row := third[repoDir]; row.Repo || row.Addable || row.Name != "~/repo-dir" || row.Input != 20 {
		t.Fatalf("removed repository directory kept stale state: %+v", row)
	}
	if row := third[plain]; row.Repo || row.Addable || row.Name != "~/plain" || row.Input != 10 {
		t.Fatalf("removed directory kept stale Addable: %+v", row)
	}
}

func TestStage62SummaryCacheRevalidatesProjectSymlink(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	realA := filepath.Join(home, "real-a")
	realB := filepath.Join(home, "real-b")
	link := filepath.Join(home, "ws")
	cwd := filepath.Join(realA, "sub")
	for _, dir := range []string{cwd, realB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realA, link); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(base, "claude")
	writeFile(t, filepath.Join(claude, "projects", "-work", "s.jsonl"),
		claudeRecord("a", fixedNow().Format(time.RFC3339), cwd, "m1", 10, 0, 0, 0))
	projects := []Project{{Name: "P", Roots: []string{link}}}
	svc, err := New(Options{
		StateFile: filepath.Join(base, "state", "usage.json"),
		Location:  fixedNow().Location(),
		Now:       fixedNow,
		UserHome:  home,
		Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Projects:  func() ([]Project, error) { return projects, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	scan(t, svc)

	first := svc.Summary(1)
	if len(first.ByWorkspace) != 1 || first.ByWorkspace[0].Name != "P" || first.ByWorkspace[0].Input != 10 {
		t.Fatalf("initial project attribution: %+v", first.ByWorkspace)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realB, link); err != nil {
		t.Fatal(err)
	}
	second := svc.Summary(1)
	if len(second.ByWorkspace) != 1 || second.ByWorkspace[0].Name != "其他" || second.ByWorkspace[0].Input != 10 {
		t.Fatalf("retargeted project symlink kept stale attribution: %+v", second.ByWorkspace)
	}
	if len(second.ByOther) != 1 || second.ByOther[0].Path != realA || second.ByOther[0].Input != 10 {
		t.Fatalf("retargeted project symlink did not refresh ByOther: %+v", second.ByOther)
	}
}
