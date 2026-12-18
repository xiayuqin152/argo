package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestResumeQueuesUseFinalBindingInOriginalWorkspace(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			_, _, id, old, _ := savedLaunchFixture(t, engine)
			next := model.Manifest{ID: store.NewID(), Profile: old.Profile, WorkspaceID: old.WorkspaceID}
			check := func(home, session string, want ...string) {
				t.Helper()
				got, err := runsOfSession(next, home, session)
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("queue runs in %s for %s = %v, %v, want %v", home, session, got, err, want)
				}
			}
			// The fixture also has a newer copy in another workspace.
			check(old.NativeHome, id, old.ID)
			next.Transcript = old.Transcript
			if engine == "claude" {
				// Before the first hook the launch ID is only evidence for
				// Claude's project, even within a single workspace and home.
				launch := old
				launch.Transcript = ""
				if err := store.Write(old.ID, "manifest.json", launch); err != nil {
					t.Fatal(err)
				}
				check(old.NativeHome, id, old.ID)
				launch.CWD = filepath.Join(old.CWD, "nested")
				if err := os.Mkdir(launch.CWD, 0700); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(old.ID, "manifest.json", launch); err != nil {
					t.Fatal(err)
				}
				check(old.NativeHome, id)
				if err := store.Write(old.ID, "manifest.json", old); err != nil {
					t.Fatal(err)
				}
				// A worktree hook can name a nonexistent project file even
				// though Claude is still appending to the original transcript.
				synthetic := filepath.Join(old.NativeHome, "projects", "worktree", id+".jsonl")
				if err := store.Write(old.ID, "binding.json", providers.Binding{SessionID: id, Transcript: synthetic}); err != nil {
					t.Fatal(err)
				}
				check(old.NativeHome, id, old.ID)
			} else {
				// Codex can record just the rollout path after switching threads.
				if err := store.Write(old.ID, "binding.json", providers.Binding{Transcript: old.Transcript}); err != nil {
					t.Fatal(err)
				}
				check(old.NativeHome, id, old.ID)
			}
			dir, err := store.Dir(old.ID)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "binding.json"), "{")
			check(old.NativeHome, id)
			home, current := t.TempDir(), store.UUID()
			path := filepath.Join(home, "sessions", "rollout-"+current+".jsonl")
			if engine == "claude" {
				path = providers.ClaudeTranscriptPath(home, old.CWD, current)
			}
			write(t, path, "{}\n")
			if err := store.Write(old.ID, "binding.json", providers.Binding{SessionID: current, Transcript: path}); err != nil {
				t.Fatal(err)
			}
			// Launch aliases still guard ownership. Pending user input follows
			// the last bound conversation only.
			if ok, err := providers.MatchesNativeSession(old, engine, old.NativeHome, id); err != nil || !ok {
				t.Fatalf("lost launch ownership: %v %v", ok, err)
			}
			check(old.NativeHome, id)
			check(old.NativeHome, current)
			check(home, current)
			next.Transcript = path
			check(home, current, old.ID)
		})
	}
}

func TestResumeKeepsReboundPasteWithOriginalRun(t *testing.T) {
	s, old, terms, _ := queueScopeFixture(t)
	tgt, err := s.queue.targetOf(old.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	mark := pastedMarkOf(tgt)
	q, err := s.queue.get(old.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(old.ID, q)
	q.mu.Lock()
	q.doc.Items = []queueItem{{ID: "pending", Text: "pending"}}
	err = q.keepPasted(old.ID, queueItem{ID: "draft", Text: "old input", Submit: true}, mark)
	q.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	next := old
	next.ID, next.NativeHome, next.Resume = store.NewID(), t.TempDir(), true
	next.Transcript = filepath.Join(next.NativeHome, "sessions", filepath.Base(old.Transcript))
	write(t, next.Transcript, "{}\n")
	if err := store.Create(next); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(old.ID, "binding.json", providers.Binding{SessionID: next.RootSessionID, Transcript: next.Transcript}); err != nil {
		t.Fatal(err)
	}
	if err := mark.checkCurrent(old.ID); err != errWakeOrigin {
		t.Errorf("another home's composer accepted the old draft: %v", err)
	}
	// The terminal can close before a delivery poll has parked the paste.
	if n, err := s.queue.adopt(next.ID, []string{old.ID}); err != nil || n != 1 {
		t.Errorf("adopted %d items, want the pending item only: %v", n, err)
	}
	var src, dst runQueue
	if err := src.load(old.ID); err != nil {
		t.Fatal(err)
	}
	if err := dst.load(next.ID); err != nil {
		t.Fatal(err)
	}
	if len(src.doc.Items) != 1 || !src.doc.Items[0].detached() || src.doc.Items[0].Text != "old input" || src.doc.Items[0].Pasted.Path != old.Transcript ||
		len(dst.doc.Items) != 1 || dst.doc.Items[0].ID != "pending" {
		t.Fatalf("old composer moved after reload: src=%+v dst=%+v", src.doc.Items, dst.doc.Items)
	}
}

// FT16-02: resuming a closed Agent's session starts a new run. The user's
// messages still queued for the old run move to the new one (automation
// items stay where they were), the old queue says where they went, and the
// new run holds them until its CLI is ready. A failed write of the old queue
// moves nothing, so a later resume moves them once. A message pasted into
// the old CLI's input box (BG129-01) moves as an ordinary one.
func TestResumeMovesTheClosedRunsQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond})
	fakeAgent(t, e)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查登录失败", "原生标题")
	resume := func() terminalView {
		t.Helper()
		var v terminalView
		e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &v)
		if v.Agent == nil {
			t.Fatalf("resume: %+v", v)
		}
		return v
	}
	ids := func(items []queueItem) []string {
		out := []string{}
		for _, it := range items {
			out = append(out, it.ID)
		}
		return out
	}
	oldDoc := func(run string) queueDoc {
		t.Helper()
		var d queueDoc
		if err := store.Read(run, queueFileName, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}

	first := resume()
	run1 := first.Agent.Run
	e.api(http.MethodDelete, "/api/terminals/"+first.ID, nil, nil)
	if err := store.Write(run1, queueFileName, queueDoc{Items: []queueItem{
		{ID: "u1", Text: "引用 a.go#L1-2", Source: "reference", Pasted: &pastedMark{At: time.Now()}},
		{ID: "a1", Text: "CI 失败", Submit: true, Source: "automation"},
		{ID: "u2", Text: "做完跑单测", Submit: true, Source: "composer"},
	}}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour).UTC()
	if err := store.Write(run1, laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{{ID: "l1", Text: "7 点跑全量", Submit: true, Source: "composer", NotBefore: at}}}); err != nil {
		t.Fatal(err)
	}

	// The old run's directory refuses the write: the new run gets nothing.
	dir1, err := store.Dir(run1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir1, 0500); err != nil {
		t.Fatal(err)
	}
	second := resume()
	if err := os.Chmod(dir1, 0700); err != nil {
		t.Fatal(err)
	}
	if v := getQueue(t, e, second.Agent.Run); len(v.Items)+len(v.Later) != 0 {
		t.Fatalf("a failed move left items in the new run: %+v", v)
	}
	if got := ids(oldDoc(run1).Items); !reflect.DeepEqual(got, []string{"u1", "a1", "u2"}) {
		t.Fatalf("a failed move changed the old queue: %v", got)
	}

	e.api(http.MethodDelete, "/api/terminals/"+second.ID, nil, nil)
	third := resume()
	run3 := third.Agent.Run
	v := getQueue(t, e, run3)
	// BG129-01: the old CLI's input box held u1; the new one does not.
	if got := ids(v.Items); !reflect.DeepEqual(got, []string{"u1", "u2"}) || v.Items[0].Pasted != nil || !strings.Contains(v.Hold, "启动") || len(v.Later) != 1 || !v.Later[0].NotBefore.Equal(at) {
		t.Fatalf("new run's queue: %v hold %q later %+v", got, v.Hold, v.Later)
	}
	d := oldDoc(run1)
	if got := ids(d.Items); !reflect.DeepEqual(got, []string{"a1"}) || d.Moved == nil || d.Moved.Run != run3 || d.Moved.Count != 3 {
		t.Fatalf("old queue after the move: %v moved %+v", got, d.Moved)
	}

	if _, err := os.Stat(filepath.Join(dir1, laterFileName)); !os.IsNotExist(err) {
		t.Fatalf("the old run kept its scheduled file: %v", err)
	}

	// The CLI reports its start: the hold lifts and the queue rules apply.
	m3, err := store.Manifest(run3)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run3)
	t.Setenv("LOOM_LAUNCH_ID", m3.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": id, "source": "resume"})
	waitQueue(t, e, run3, func(v queueView) bool { return v.Hold != startingHold })
}

func TestResumeRunsOfSessionExcludesNewerRunsAndKeepsZeroOrEqualCreated(t *testing.T) {
	_, _, id, old, _ := savedLaunchFixture(t, "codex")
	t0 := time.Now().UTC().Truncate(time.Second)

	old.Created = t0.Add(-10 * time.Second)
	if err := store.Write(old.ID, "manifest.json", old); err != nil {
		t.Fatal(err)
	}
	makeRun := func(created time.Time) model.Manifest {
		t.Helper()
		m := old
		m.ID = store.NewID()
		m.Created = created
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	equalRun := makeRun(t0)
	targetRun := makeRun(t0)
	newerRun := makeRun(t0.Add(10 * time.Second))

	got, err := runsOfSession(targetRun, old.NativeHome, id)
	if err != nil {
		t.Fatalf("runsOfSession(targetRun): %v", err)
	}
	if !slices.Equal(got, []string{old.ID, equalRun.ID}) {
		t.Fatalf("runsOfSession(targetRun) = %v, want [%s %s] (exclude self and newer, keep older and equal)", got, old.ID, equalRun.ID)
	}

	// Zero Created keeps all sibling runs for callers/tests without timestamps.
	zeroRun := model.Manifest{ID: store.NewID(), Profile: old.Profile, WorkspaceID: old.WorkspaceID, Transcript: old.Transcript}
	gotZero, err := runsOfSession(zeroRun, old.NativeHome, id)
	if err != nil {
		t.Fatalf("runsOfSession(zeroRun): %v", err)
	}
	wantAll := []string{old.ID, equalRun.ID, targetRun.ID, newerRun.ID}
	sortedGot := slices.Clone(gotZero)
	sortedWant := slices.Clone(wantAll)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedGot, sortedWant) || gotZero[0] != old.ID || gotZero[len(gotZero)-1] != newerRun.ID {
		t.Fatalf("runsOfSession(zeroRun) = %v, want all runs oldest-first %v", gotZero, wantAll)
	}
}

func TestAdoptFromConcurrentOppositeDirectionNoDeadlockAndSelfGuard(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runA, runB := "run-a", "run-b"
	for _, id := range []string{runA, runB} {
		if err := store.Create(model.Manifest{
			Version:     1,
			ID:          id,
			Created:     time.Now().UTC(),
			WorkspaceID: "ws-1",
			Profile:     model.Profile{Name: "codex", Engine: "codex"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	h := &queueHub{runs: map[string]*runQueue{}, kickCh: make(chan string, 32)}
	qA, err := h.get(runA)
	if err != nil {
		t.Fatal(err)
	}
	defer h.release(runA, qA)
	qB, err := h.get(runB)
	if err != nil {
		t.Fatal(err)
	}
	defer h.release(runB, qB)

	// Self-adoption must short-circuit before locking to avoid self-deadlock.
	if n, err := h.adoptFrom(runA, qA, runA); err != nil || n != 0 {
		t.Fatalf("self adoptFrom = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := h.adopt(runA, []string{runA}); err != nil || n != 0 {
		t.Fatalf("self adopt = (%d, %v), want (0, nil)", n, err)
	}

	// Stress opposite-direction concurrent adoptFrom(A, qA, B) and adoptFrom(B, qB, A).
	done := make(chan error, 1)
	go func() {
		for round := range 40 {
			idA := fmt.Sprintf("a-%d", round)
			idB := fmt.Sprintf("b-%d", round)
			qA.mu.Lock()
			qA.doc = queueDoc{Items: []queueItem{{ID: idA, Text: "from A", Source: "composer"}}}
			errA := qA.save(runA)
			qA.mu.Unlock()
			if errA != nil {
				done <- errA
				return
			}
			qB.mu.Lock()
			qB.doc = queueDoc{Items: []queueItem{{ID: idB, Text: "from B", Source: "composer"}}}
			errB := qB.save(runB)
			qB.mu.Unlock()
			if errB != nil {
				done <- errB
				return
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			var adoptErrA, adoptErrB error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, adoptErrA = h.adoptFrom(runA, qA, runB)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, adoptErrB = h.adoptFrom(runB, qB, runA)
			}()
			close(start)
			wg.Wait()
			if adoptErrA != nil {
				done <- adoptErrA
				return
			}
			if adoptErrB != nil {
				done <- adoptErrB
				return
			}

			// Verify every seeded item exists in exactly one queue (no loss or dup).
			seen := map[string]int{}
			qA.mu.Lock()
			for _, it := range qA.doc.Items {
				seen[it.ID]++
			}
			qA.mu.Unlock()
			qB.mu.Lock()
			for _, it := range qB.doc.Items {
				seen[it.ID]++
			}
			qB.mu.Unlock()
			if seen[idA] != 1 || seen[idB] != 1 {
				done <- fmt.Errorf("round %d: item counts = %v, want each once", round, seen)
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent opposite-direction adoptFrom deadlocked")
	}
}

func TestResumeLaunchPlanRefreshesCreatedAtPersistTime(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	peer := viewerR2Wire(t, false, func(req ptyd.Request) ptyd.Response {
		return ptyd.Response{OK: true}
	})
	s := viewerR2Server(t, f, peer)
	stop := errors.New("fixture stop after store.Create")
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, stop }

	p1 := f.prepare(t, false)
	p2 := f.prepare(t, false)
	stale1 := time.Now().UTC().Add(-2 * time.Hour)
	stale2 := time.Now().UTC().Add(-1 * time.Hour)
	p1.m.Created = stale1
	p2.m.Created = stale2

	beforeLaunch := time.Now().UTC()
	// Launch p2 first, then p1: persisted Created must follow serialized launch order.
	if _, refused := s.launchPlan(p2); refused == nil || !errors.Is(refused.err, stop) {
		t.Fatalf("launchPlan(p2) refused = %+v, want %v", refused, stop)
	}
	time.Sleep(2 * time.Millisecond)
	if _, refused := s.launchPlan(p1); refused == nil || !errors.Is(refused.err, stop) {
		t.Fatalf("launchPlan(p1) refused = %+v, want %v", refused, stop)
	}

	m1, err := store.ManifestReadOnly(p1.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := store.ManifestReadOnly(p2.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Created.Before(beforeLaunch) || !m2.Created.Equal(p2.m.Created) {
		t.Fatalf("m2.Created = %v (plan %v), want refreshed >= %v", m2.Created, p2.m.Created, beforeLaunch)
	}
	if m1.Created.Before(beforeLaunch) || !m1.Created.Equal(p1.m.Created) {
		t.Fatalf("m1.Created = %v (plan %v), want refreshed >= %v", m1.Created, p1.m.Created, beforeLaunch)
	}
	if !m1.Created.After(m2.Created) {
		t.Fatalf("m1.Created (%v) must be after m2.Created (%v) to reflect launch order", m1.Created, m2.Created)
	}

	// Older launched run m2 must not adopt from newer launched run m1.
	fromM2, err := runsOfSession(m2, f.old.NativeHome, f.old.RootSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(fromM2, m1.ID) {
		t.Fatalf("older launch m2 adopted from newer launch m1: %v", fromM2)
	}
	fromM1, err := runsOfSession(m1, f.old.NativeHome, f.old.RootSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fromM1, m2.ID) {
		t.Fatalf("newer launch m1 missed older launch m2: %v", fromM1)
	}
}

func TestResumeIgnoresCodexClearFencedRuns(t *testing.T) {
	t.Run("CodexClear covering launch, session, and home excludes run from runsOfSession and adoptQueues", func(t *testing.T) {
		s, _, id, old, _ := savedLaunchFixture(t, "codex")
		s.queue = newQueueHub(s)
		at := time.Now().Add(time.Hour).UTC()
		if err := store.Write(old.ID, queueFileName, queueDoc{
			CodexClear: &codexClear{Session: id, Launch: old.LaunchID, Home: old.NativeHome},
			Items:      []queueItem{{ID: "post-clear", Text: "for fresh conversation", Submit: true, Source: "composer"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(old.ID, laterFileName, laterDoc{
			Version: laterVersion,
			Items:   []queueItem{{ID: "post-clear-later", Text: "scheduled for fresh conversation", Submit: true, Source: "composer", NotBefore: at}},
		}); err != nil {
			t.Fatal(err)
		}

		next := old
		next.ID = store.NewID()
		next.LaunchID = store.NewID()
		next.Created = old.Created.Add(time.Minute)
		next.Resume = true
		if err := store.Create(next); err != nil {
			t.Fatal(err)
		}

		got, err := runsOfSession(next, old.NativeHome, id)
		if err != nil {
			t.Fatalf("runsOfSession: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("runsOfSession included CodexClear-fenced run: %v", got)
		}

		// Even if old.ID were already selected before a concurrent /clear persisted,
		// adoptSession and adopt must both honor CodexClear under q.mu.
		if n, err := s.queue.adoptSession(next.ID, []string{old.ID}, old.NativeHome, id); err != nil || n != 0 {
			t.Fatalf("adoptSession = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := s.queue.adopt(next.ID, []string{old.ID}); err != nil || n != 0 {
			t.Fatalf("adopt = (%d, %v), want (0, nil)", n, err)
		}
		s.adoptQueues(next, "term-next", old.NativeHome, id)

		var dstDoc queueDoc
		if err := store.Read(next.ID, queueFileName, &dstDoc); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read next queue: %v", err)
		}
		if len(dstDoc.Items) != 0 {
			t.Fatalf("next queue adopted fenced items: %+v", dstDoc.Items)
		}
		var dstLater laterDoc
		if err := store.Read(next.ID, laterFileName, &dstLater); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read next later: %v", err)
		}
		if len(dstLater.Items) != 0 {
			t.Fatalf("next later adopted fenced items: %+v", dstLater.Items)
		}

		var srcDoc queueDoc
		if err := store.Read(old.ID, queueFileName, &srcDoc); err != nil {
			t.Fatal(err)
		}
		if len(srcDoc.Items) != 1 || srcDoc.Items[0].ID != "post-clear" {
			t.Fatalf("old queue lost fenced item: %+v", srcDoc.Items)
		}
		var srcLater laterDoc
		if err := store.Read(old.ID, laterFileName, &srcLater); err != nil {
			t.Fatal(err)
		}
		if len(srcLater.Items) != 1 || srcLater.Items[0].ID != "post-clear-later" {
			t.Fatalf("old later lost fenced item: %+v", srcLater.Items)
		}
	})

	t.Run("corrupt queue.json skips Codex run conservatively", func(t *testing.T) {
		_, _, id, old, _ := savedLaunchFixture(t, "codex")
		dir, err := store.Dir(old.ID)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, queueFileName), "{")
		next := model.Manifest{ID: store.NewID(), Profile: old.Profile, WorkspaceID: old.WorkspaceID, Transcript: old.Transcript}
		got, err := runsOfSession(next, old.NativeHome, id)
		if err != nil || len(got) != 0 {
			t.Fatalf("runsOfSession with corrupt queue.json = (%v, %v), want ([], nil)", got, err)
		}
	})

	t.Run("relaunched run or CodexClear targeting different session or home stays eligible", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			clear func(id string, old model.Manifest, t *testing.T) *codexClear
		}{
			{
				name: "different launch",
				clear: func(id string, old model.Manifest, _ *testing.T) *codexClear {
					return &codexClear{Session: id, Launch: "previous-launch", Home: old.NativeHome}
				},
			},
			{
				name: "different session",
				clear: func(_ string, old model.Manifest, _ *testing.T) *codexClear {
					return &codexClear{Session: store.UUID(), Launch: old.LaunchID, Home: old.NativeHome}
				},
			},
			{
				name: "different home",
				clear: func(id string, old model.Manifest, t *testing.T) *codexClear {
					return &codexClear{Session: id, Launch: old.LaunchID, Home: t.TempDir()}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, _, id, old, _ := savedLaunchFixture(t, "codex")
				s.queue = newQueueHub(s)
				at := time.Now().Add(time.Hour).UTC()
				if err := store.Write(old.ID, queueFileName, queueDoc{
					CodexClear: tc.clear(id, old, t),
					Items:      []queueItem{{ID: "keep-moving", Text: "eligible item", Submit: true, Source: "composer"}},
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(old.ID, laterFileName, laterDoc{
					Version: laterVersion,
					Items:   []queueItem{{ID: "keep-moving-later", Text: "eligible later", Submit: true, Source: "composer", NotBefore: at}},
				}); err != nil {
					t.Fatal(err)
				}

				next := old
				next.ID = store.NewID()
				next.LaunchID = store.NewID()
				next.Created = old.Created.Add(time.Minute)
				next.Resume = true
				if err := store.Create(next); err != nil {
					t.Fatal(err)
				}

				got, err := runsOfSession(next, old.NativeHome, id)
				if err != nil || !slices.Equal(got, []string{old.ID}) {
					t.Fatalf("runsOfSession = (%v, %v), want [%s]", got, err, old.ID)
				}
				n, err := s.queue.adoptSession(next.ID, got, old.NativeHome, id)
				if err != nil || n != 2 {
					t.Fatalf("adoptSession = (%d, %v), want (2, nil)", n, err)
				}
				var dstDoc queueDoc
				if err := store.Read(next.ID, queueFileName, &dstDoc); err != nil {
					t.Fatal(err)
				}
				var dstLater laterDoc
				if err := store.Read(next.ID, laterFileName, &dstLater); err != nil {
					t.Fatal(err)
				}
				if len(dstDoc.Items) != 1 || dstDoc.Items[0].ID != "keep-moving" || len(dstLater.Items) != 1 || dstLater.Items[0].ID != "keep-moving-later" {
					t.Fatalf("adopted docs: items=%+v later=%+v", dstDoc.Items, dstLater.Items)
				}
			})
		}
	})
}
