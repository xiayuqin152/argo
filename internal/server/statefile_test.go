package server

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// A2 wrote auto-continue.json without a version: it upgrades to 2 (1 added
// the version, 2 the errors switch, FT154-01) and the switch and limit read
// back; the errors switch starts off and is kept once set.
func TestA2AutoContinueSettingsUpgradeAndReadBack(t *testing.T) {
	if isolate(t) {
		return
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "loom", "auto-continue.json")
	raw := statefiletest.Install(t, "state/auto-continue.json", path)
	// Switching errors off cancels pending terminal retries: an empty wake store.
	c := &continueEngine{s: &Server{wakes: &terminalWakes{}}}
	st, err := c.settingsSnapshot()
	if err != nil || !st.Plan || st.PlanLimit != 5 {
		t.Fatalf("read back %+v %v", st, err)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 2`) {
		t.Fatalf("not upgraded: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v2-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	limit := 4
	if st, err := c.updateSettings(nil, &limit, nil); err != nil || st.PlanLimit != 4 || !st.Plan || st.Errors {
		t.Fatalf("update %+v %v", st, err)
	}
	on := true
	if _, err := c.updateSettings(nil, nil, &on); err != nil {
		t.Fatal(err)
	}
	if st, err := (&continueEngine{}).settingsSnapshot(); err != nil || !st.Errors || st.PlanLimit != 4 {
		t.Fatalf("errors switch read back %+v %v", st, err)
	}
}

// Every state-file recovery reported in the process reaches /api/health
// (the status bar's ⚠ entry), next to the startup warnings, once each.
func TestHealthWarningsIncludeStateFileRecoveries(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	w := statefile.Warning{Component: "test-kind", Reason: "newer-version", Message: "测试状态由更新版本的 Argo 写入"}
	statefile.Report(w)
	statefile.Report(w)
	e.s.StartupWarnings = append(e.s.StartupWarnings, w)
	var h struct {
		Warnings []statefile.Warning `json:"warnings"`
	}
	e.api(http.MethodGet, "/api/health", nil, &h)
	n := 0
	for _, got := range h.Warnings {
		if got == w {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("warnings %+v", h.Warnings)
	}
	statefile.Report(statefile.Warning{Component: "test-kind", Message: "另一条"})
	e.api(http.MethodGet, "/api/health", nil, &h)
	if len(h.Warnings) < 2 {
		t.Fatalf("a later recovery is missing: %+v", h.Warnings)
	}
	// A live warning (a failed idle restart, BG60-05) is read on each call.
	live := []statefile.Warning{}
	e.s.LiveWarnings = func() []statefile.Warning { return live }
	live = append(live, statefile.Warning{Component: "restart-stack", Message: "没有完成"})
	e.api(http.MethodGet, "/api/health", nil, &h)
	if got := h.Warnings[len(h.Warnings)-1]; got.Component != "restart-stack" {
		t.Fatalf("live warning missing: %+v", h.Warnings)
	}
}

// BG123-01: the hub keeps each run's manifest in memory; after the purge
// rewrote run titles it takes them back, so neither a view nor a rename
// brings the old title back.
func TestPurgedRunTitleReplacesTheCachedOne(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := "20261106-010000-aaaaaaaa"
	if err := store.Create(model.Manifest{Version: 1, ID: run, Title: "修 http://x.in/a"}); err != nil {
		t.Fatal(err)
	}
	if m, err := e.s.agents.manifest(run); err != nil || m.Title != "修 http://x.in/a" {
		t.Fatalf("cached %+v %v", m, err)
	}
	m, _ := store.Manifest(run)
	m.Title = "修 [已清理]"
	if err := store.Write(run, "manifest.json", m); err != nil { // as the purge leaves it
		t.Fatal(err)
	}
	statefile.TextRewritten()
	if m, err := e.s.agents.manifest(run); err != nil || m.Title != "修 [已清理]" {
		t.Fatalf("after the purge %+v %v", m, err)
	}
}

// BG212-02: the purge rewrites a run manifest while that run's entry is
// locked (a rename holds the same lock) and the entry takes the new file.
func TestPurgeRewritesAManifestUnderTheRunLock(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := "20261106-010000-bbbbbbbb"
	if err := store.Create(model.Manifest{Version: 1, ID: run, Title: "修 http://x.in/a"}); err != nil {
		t.Fatal(err)
	}
	ent, err := e.s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(run)
	path := filepath.Join(dir, "manifest.json")
	kind := statefile.KindOf(statefile.StateRoot, "sessions/"+run+"/manifest.json")
	if err := kind.WithTextLock(path, func() error {
		if ent.mu.TryLock() {
			ent.mu.Unlock()
			t.Error("the run lock was free during the rewrite")
		}
		m, _ := store.Manifest(run)
		m.Title = "修 [已清理]"
		return store.Write(run, "manifest.json", m)
	}); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.s.agents.manifest(run); m.Title != "修 [已清理]" {
		t.Fatalf("cached after the rewrite: %q", m.Title)
	}
}

// BG226-01: a manifest rewrite outside the hub (the restore's new launch id)
// holds the run's manifest lock, with or without a hub entry for the run: a
// rename meanwhile waits and writes its title into the new file, and a first
// read of an unloaded run waits instead of caching the old file.
func TestManifestRewriteHoldsRenameAndFirstRead(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for i, loaded := range []bool{false, true} {
		run := fmt.Sprintf("20261106-01000%d-cccccccc", i)
		if err := store.Create(model.Manifest{Version: 1, ID: run, LaunchID: "old"}); err != nil {
			t.Fatal(err)
		}
		if loaded {
			if _, err := e.s.agents.entry(run); err != nil {
				t.Fatal(err)
			}
		}
		renamed, read := make(chan error, 1), make(chan model.Manifest, 1)
		if err := e.s.WithManifest(run, func() error {
			go func() { _, _, _, err := e.s.agents.rename(run, "新名字", false); renamed <- err }()
			if !loaded {
				go func() { m, _ := e.s.agents.manifest(run); read <- m }()
			}
			time.Sleep(200 * time.Millisecond) // let both reach the lock
			if len(renamed) > 0 || len(read) > 0 {
				t.Errorf("loaded=%v: rename or first read finished inside the rewrite", loaded)
			}
			m, _ := store.Manifest(run)
			m.LaunchID = "new"
			return store.Write(run, "manifest.json", m)
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-renamed; err != nil {
			t.Fatal(err)
		}
		if !loaded {
			if m := <-read; m.LaunchID != "new" {
				t.Errorf("first read during the rewrite cached launch %q", m.LaunchID)
			}
		}
		saved, _ := store.Manifest(run)
		cached, _ := e.s.agents.manifest(run)
		if saved.LaunchID != "new" || saved.Title != "新名字" || cached.LaunchID != "new" || cached.Title != "新名字" {
			t.Errorf("loaded=%v: saved %q/%q, cached %q/%q", loaded, saved.LaunchID, saved.Title, cached.LaunchID, cached.Title)
		}
	}
}

// reloadManifests must acquire lockRun -> entry.mu before reading store.Manifest,
// so a concurrent TextRewritten cannot cache a stale pre-rewrite LaunchID and
// revert a live restart/rename/switch mutation, and must invalidate newestRunsCache.
func TestReloadManifestsHoldsRunLockAgainstConcurrentLaunchAdvance(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := "20261106-010002-dddddddd"
	if err := store.Create(model.Manifest{
		Version:       1,
		ID:            run,
		LaunchID:      "L1",
		Title:         "before",
		RootSessionID: "sess-reload-lock",
		Profile:       model.Profile{Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.agents.entry(run); err != nil {
		t.Fatal(err)
	}
	// Warm newestRunsCache before the concurrent rewrite + reload.
	if _, err := newestRunsBySessionCached(); err != nil {
		t.Fatal(err)
	}

	reloaded := make(chan struct{})
	if err := e.s.WithManifest(run, func() error {
		go func() {
			statefile.TextRewritten()
			close(reloaded)
		}()
		select {
		case <-reloaded:
			t.Error("reloadManifests completed while WithManifest held lockRun")
		case <-time.After(150 * time.Millisecond):
		}
		m, err := store.Manifest(run)
		if err != nil {
			return err
		}
		m.LaunchID = "L2"
		m.Title = "after-restart"
		return store.Write(run, "manifest.json", m)
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("reloadManifests did not complete after WithManifest released lockRun")
	}

	saved, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := e.s.agents.manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if saved.LaunchID != "L2" || cached.LaunchID != "L2" || cached.Title != "after-restart" {
		t.Fatalf("manifest reverted after concurrent reloadManifests: saved=%+v cached=%+v", saved, cached)
	}

	// Verify reloadManifests also clears newestRunsCache after an external rewrite.
	if _, err := newestRunsBySessionCached(); err != nil {
		t.Fatal(err)
	}
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	m.Title = "purged-title"
	if err := store.Write(run, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	e.s.agents.reloadManifests()
	newestRunsCache.mu.Lock()
	cacheCleared := newestRunsCache.runs == nil
	newestRunsCache.mu.Unlock()
	if !cacheCleared {
		t.Fatal("reloadManifests did not invalidate newestRunsCache")
	}
	gotCached, err := e.s.agents.manifest(run)
	if err != nil || gotCached.Title != "purged-title" {
		t.Fatalf("cached manifest after reloadManifests = %+v %v, want purged-title", gotCached, err)
	}
}

func TestReloadManifestsConcurrentWithManifestStress(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := "20261106-010003-eeeeeeee"
	if err := store.Create(model.Manifest{
		Version:  1,
		ID:       run,
		LaunchID: "0",
		Title:    "init",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.agents.entry(run); err != nil {
		t.Fatal(err)
	}

	const steps = 40
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 4)

	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				statefile.TextRewritten()
			}
		}
	}()
	go func() {
		defer wg.Done()
		maxSeen := 0
		for {
			select {
			case <-stop:
				return
			default:
				m, err := e.s.agents.manifest(run)
				if err != nil {
					errCh <- err
					return
				}
				n, err := strconv.Atoi(m.LaunchID)
				if err != nil {
					errCh <- err
					return
				}
				if n < maxSeen {
					errCh <- fmt.Errorf("cached LaunchID reverted: %d -> %d", maxSeen, n)
					return
				}
				maxSeen = n
			}
		}
	}()

	for i := 1; i <= steps; i++ {
		if err := e.s.WithManifest(run, func() error {
			m, err := store.Manifest(run)
			if err != nil {
				return err
			}
			m.LaunchID = strconv.Itoa(i)
			m.Title = fmt.Sprintf("step-%d", i)
			return store.Write(run, "manifest.json", m)
		}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	finalCached, err := e.s.agents.manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	wantLaunch := strconv.Itoa(steps)
	wantTitle := fmt.Sprintf("step-%d", steps)
	if finalCached.LaunchID != wantLaunch || finalCached.Title != wantTitle {
		t.Fatalf("final cached manifest = %+v, want LaunchID=%q Title=%q", finalCached, wantLaunch, wantTitle)
	}
}
