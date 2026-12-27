package restore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// A fork that has not produced its own native session yet keeps ForkSourceID
// so a restore forks from the source again instead of starting blank.
func TestResumeLaunchKeepsForkSourceUntilOwnSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	claude := model.Manifest{
		Version: 1, ID: store.NewID(), CWD: "/w", RootSessionID: "fork-own", ForkSourceID: "parent",
		Profile: model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(claude); err != nil {
		t.Fatal(err)
	}
	fresh := resumeLaunch(claude, "", "/w")
	if fresh.ForkSourceID != "parent" || fresh.Resume || fresh.CWD != "/w" || fresh.RootSessionID != "fork-own" {
		t.Fatalf("fork fresh launch manifest = %+v", fresh)
	}
	args, err := providers.LaunchArgs(fresh, "/bin/argo")
	joined := strings.Join(args, " ")
	if err != nil || !strings.Contains(joined, "--session-id fork-own ") || !strings.Contains(joined, "--resume parent --fork-session") {
		t.Fatalf("claude fork fresh: %v %q", err, args)
	}
	own := resumeLaunch(claude, "sid-own", "/w")
	if own.ForkSourceID != "" || !own.Resume || own.RootSessionID != "sid-own" {
		t.Fatalf("own-session launch manifest = %+v", own)
	}
	args, err = providers.LaunchArgs(own, "/bin/argo")
	joined = strings.Join(args, " ")
	if err != nil || !strings.Contains(joined, "--resume sid-own ") || strings.Contains(joined, "--fork-session") {
		t.Fatalf("claude own session: %v %q", err, args)
	}

	codex := model.Manifest{
		Version: 1, ID: store.NewID(), CWD: "/w", ForkSourceID: "cx-parent",
		Profile: model.Profile{Name: "Codex", Engine: "codex", Command: "codex"},
	}
	if err := store.Create(codex); err != nil {
		t.Fatal(err)
	}
	fresh = resumeLaunch(codex, "", "/w")
	if fresh.ForkSourceID != "cx-parent" || fresh.Resume {
		t.Fatalf("codex fork fresh launch manifest = %+v", fresh)
	}
	args, err = providers.LaunchArgs(fresh, "/bin/argo")
	if err != nil || len(args) < 2 || strings.Join(args[len(args)-2:], " ") != "fork cx-parent" {
		t.Fatalf("codex fork fresh: %v %q", err, args)
	}
	own = resumeLaunch(codex, "cx-own", "/w")
	if own.ForkSourceID != "" || !own.Resume || own.RootSessionID != "cx-own" {
		t.Fatalf("codex own-session launch manifest = %+v", own)
	}
	args, err = providers.LaunchArgs(own, "/bin/argo")
	if err != nil || len(args) < 2 || strings.Join(args[len(args)-2:], " ") != "resume cx-own" {
		t.Fatalf("codex own session: %v %q", err, args)
	}
}

func TestReopenForkWithoutOwnSessionKeepsForkSource(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "claude-fork")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{
		Version: 1, ID: store.NewID(), CWD: root, WorkspaceID: ws.ID, LaunchID: "old",
		ForkSourceID: "parent-sid", RootSessionID: "own-sid",
		Profile: model.Profile{Name: "Claude", Command: "claude-fork", Path: cli, Engine: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var got model.Manifest
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		got = lm
		return ptyd.Info{ID: "new-fork"}, nil
	}
	info, resumed, err := s.reopenAgent(ws, ptyd.ManifestEntry{ID: "e-fork", WS: ws.ID, CWD: root}, &agentMeta{Run: m.ID, Engine: "claude"}, 80, 24, nil)
	if err != nil || info.ID != "new-fork" || resumed {
		t.Fatalf("reopen fork: info=%+v resumed=%v err=%v", info, resumed, err)
	}
	if got.ForkSourceID != "parent-sid" || got.Resume || got.RootSessionID != "own-sid" {
		t.Fatalf("fork without own session lost its source: %+v", got)
	}
}

// A cancellation during the gap between launches stops the remaining entries
// instead of starting the next terminal.
func TestReopenGapCancellationStopsRemaining(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "fake")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	meta := func(run string) json.RawMessage {
		b, _ := json.Marshal(agentMeta{Run: run, Engine: "other"})
		return b
	}
	var entries []ptyd.ManifestEntry
	for _, tc := range []struct{ entryID, id string }{{"e1", "m1"}, {"e2", "m2"}} {
		entryID, id := tc.entryID, tc.id
		m := model.Manifest{
			Version: 1, ID: id, CWD: root, WorkspaceID: ws.ID, LaunchID: "L-" + id,
			Profile: model.Profile{Name: "Fake", Command: "fake", Path: cli, Engine: "other"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, ptyd.ManifestEntry{
			ID: entryID, WS: ws.ID, CWD: root, Agent: meta(id), Created: time.Now(),
		})
	}
	s.o.PTY = func() *ptyd.Client { return &ptyd.Client{Socket: filepath.Join(root, "absent.sock")} }
	s.o.Gap = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var launched []string
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched = append(launched, lm.ID)
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		return ptyd.Info{ID: "new-" + lm.ID}, nil
	}
	start := time.Now()
	res := s.reopen(ctx, ws, entries, 80, 24)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("reopen waited for the full gap after cancellation: %v", elapsed)
	}
	if !reflect.DeepEqual(launched, []string{"m1"}) {
		t.Fatalf("launched after cancellation = %v, want [m1]", launched)
	}
	if len(res.Restored) != 1 || res.Restored[0].From != "e1" {
		t.Fatalf("restored = %+v", res.Restored)
	}
	if len(res.Failed) != 1 || res.Failed[0].From != "e2" || res.Failed[0].Error != "请求已取消" {
		t.Fatalf("failed = %+v", res.Failed)
	}
}

// Two pending entries of one native session keep the newer run so the older
// run does not hold the session and block the newer one.
func TestRestoreDedupKeepsNewestRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	home := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mk := func(id string, created time.Time) model.Manifest {
		m := model.Manifest{
			Version: 1, ID: id, CWD: root, WorkspaceID: ws.ID, Created: created, LaunchID: "L-" + id,
			NativeHome: home, RootSessionID: "shared-session",
			Profile: model.Profile{Name: "Codex", Command: "codex", Path: cli, Engine: "codex"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	older := mk("older", now.Add(-2*time.Hour))
	newer := mk("newer", now.Add(-time.Hour))
	entry := func(id, run string, created time.Time) ptyd.ManifestEntry {
		meta, _ := json.Marshal(agentMeta{Run: run, Engine: "codex"})
		return ptyd.ManifestEntry{ID: id, WS: ws.ID, CWD: root, Agent: meta, Created: created}
	}
	s.o.PTY = func() *ptyd.Client { return &ptyd.Client{Socket: filepath.Join(root, "absent.sock")} }
	var launched []string
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched = append(launched, lm.ID)
		return ptyd.Info{ID: "new-" + lm.ID}, nil
	}
	res := s.reopen(context.Background(), ws, []ptyd.ManifestEntry{
		entry("e-older", older.ID, older.Created),
		entry("e-newer", newer.ID, newer.Created),
	}, 80, 24)
	if !reflect.DeepEqual(launched, []string{newer.ID}) {
		t.Fatalf("launched = %v, want [%s]", launched, newer.ID)
	}
	if len(res.Restored) != 1 || res.Restored[0].From != "e-newer" || res.Restored[0].ID != "new-"+newer.ID {
		t.Fatalf("restored = %+v", res.Restored)
	}
	wantSkipped := []Skipped{{From: "e-older", Reason: "duplicate", Of: "e-newer"}}
	if !reflect.DeepEqual(res.Skipped, wantSkipped) || len(res.Failed) != 0 {
		t.Fatalf("skipped = %+v failed = %+v", res.Skipped, res.Failed)
	}
	if saved, err := store.Manifest(older.ID); err != nil || saved.LaunchID != "L-"+older.ID {
		t.Fatalf("older run was reopened: %+v %v", saved, err)
	}
}

// A corrupt end_note.json of one run must not fail the whole ended listing.
func TestEndedRunsToleratesCorruptEndNote(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-good", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "b-corrupt", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, time.Hour, 1)
	f.run(t, "c-lost-corrupt", f.ws.ID, "claude", "sid-c", "", time.Hour, 0)
	// c-lost-corrupt relies on end_note.json for its ptyd_lost end.
	if err := store.Write("c-lost-corrupt", "runtime.json", model.Runtime{LaunchID: "L-c-lost-corrupt"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"b-corrupt", "c-lost-corrupt"} {
		dir, err := store.Dir(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "end_note.json"), []byte("{corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := endedRuns(f.ws.ID, nil, f.now)
	if err != nil {
		t.Fatalf("endedRuns failed on one corrupt end_note: %v", err)
	}
	want := []string{"a-good:ptyd_restart", "b-corrupt:ptyd_restart"}
	if got := runsOf(list); !reflect.DeepEqual(got, want) {
		t.Fatalf("offered = %v, want %v", got, want)
	}
	w := httptest.NewRecorder()
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `"a-good"`) || !strings.Contains(body, `"b-corrupt"`) {
		t.Fatalf("listEnded: %d %s", w.Code, body)
	}
}

// A stale launch entry of an older run must not win session deduplication,
// and run age comes from the manifest's Created time rather than the time a
// terminal was reopened.
func TestRestoreDedupIgnoresOldLaunchAndUsesManifestCreated(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		olderManifestAgo, newerManifestAgo time.Duration
		olderCurEntryAgo, olderOldEntryAgo time.Duration
		newerEntryAgo                      time.Duration
	}{
		{
			name:             "old launch with larger entry time cannot steal winner",
			olderManifestAgo: 5 * time.Hour,
			newerManifestAgo: time.Hour,
			olderCurEntryAgo: 3 * time.Hour,
			olderOldEntryAgo: 90 * time.Minute,
			newerEntryAgo:    150 * time.Minute,
		},
		{
			name:             "manifest created beats later terminal entry time",
			olderManifestAgo: 5 * time.Hour,
			newerManifestAgo: time.Hour,
			olderCurEntryAgo: 2 * time.Hour,
			olderOldEntryAgo: 30 * time.Minute,
			newerEntryAgo:    4 * time.Hour,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
			t.Setenv("HOME", t.TempDir())
			t.Setenv("PATH", testisolate.Path())
			root := t.TempDir()
			home := t.TempDir()
			s, st, _ := newTestService(t, root)
			ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
			if err != nil {
				t.Fatal(err)
			}
			cli := filepath.Join(t.TempDir(), "codex")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			mk := func(id string, created time.Time) model.Manifest {
				m := model.Manifest{
					Version: 1, ID: id, CWD: root, WorkspaceID: ws.ID, Created: created, LaunchID: "L-" + id,
					NativeHome: home, RootSessionID: "shared-session",
					Profile: model.Profile{Name: "Codex", Command: "codex", Path: cli, Engine: "codex"},
				}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			older := mk("older", now.Add(-tc.olderManifestAgo))
			newer := mk("newer", now.Add(-tc.newerManifestAgo))
			entry := func(id, run, launch string, created time.Time) ptyd.ManifestEntry {
				meta, _ := json.Marshal(agentMeta{Run: run, Launch: launch, Engine: "codex"})
				return ptyd.ManifestEntry{ID: id, WS: ws.ID, CWD: root, Agent: meta, Created: created}
			}
			s.o.PTY = func() *ptyd.Client { return &ptyd.Client{Socket: filepath.Join(root, "absent.sock")} }
			var launched []string
			s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
				launched = append(launched, lm.ID)
				return ptyd.Info{ID: "new-" + lm.ID}, nil
			}
			res := s.reopen(context.Background(), ws, []ptyd.ManifestEntry{
				entry("e-newer", newer.ID, "L-newer", now.Add(-tc.newerEntryAgo)),
				entry("e-older-prior", older.ID, "prior-older", now.Add(-tc.olderOldEntryAgo)),
				entry("e-older-cur", older.ID, "L-older", now.Add(-tc.olderCurEntryAgo)),
			}, 80, 24)
			if !reflect.DeepEqual(launched, []string{newer.ID}) {
				t.Fatalf("launched = %v, want [%s]", launched, newer.ID)
			}
			if len(res.Restored) != 1 || res.Restored[0].From != "e-newer" || res.Restored[0].ID != "new-"+newer.ID {
				t.Fatalf("restored = %+v", res.Restored)
			}
			wantSkipped := []Skipped{
				{From: "e-older-cur", Reason: "duplicate", Of: "e-newer"},
				{From: "e-older-prior", Reason: "duplicate", Of: "e-newer"},
			}
			if !reflect.DeepEqual(res.Skipped, wantSkipped) || len(res.Failed) != 0 {
				t.Fatalf("skipped = %+v failed = %+v", res.Skipped, res.Failed)
			}
			if saved, err := store.Manifest(older.ID); err != nil || saved.LaunchID != "L-"+older.ID {
				t.Fatalf("older run was reopened: %+v %v", saved, err)
			}
		})
	}
}
