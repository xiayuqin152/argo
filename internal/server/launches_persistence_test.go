package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/worktreesetup"
)

func launchPersistenceFixture(t *testing.T, state string) (*Server, pendingLaunch, string, *http.ServeMux) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rec := pendingLaunch{
		ID: "fixture", Version: pendingLaunchVersion, State: state,
		Request: agentRequest{CWD: t.TempDir(), Prompt: "keep the prompt"},
	}
	if err := store.CreatePending(rec.ID); err != nil {
		t.Fatal(err)
	}
	if err := writePending(&rec); err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{agents: &agentHub{}}
	s.launches = newLaunchHub(s)
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	return s, rec, dir, mux
}

func readOnlyLaunchDir(t *testing.T, dir string) func() {
	t.Helper()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := os.Chmod(dir, 0700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	t.Cleanup(restore)
	probe, err := os.CreateTemp(dir, "probe-")
	if err == nil {
		probe.Close()
		t.Skip("fixture permissions allow writes")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected write permission error: %v", err)
	}
	return restore
}

func launchPersistenceRequest(t *testing.T, mux *http.ServeMux, method, path string, status int) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	if w.Code != status {
		t.Fatalf("%s %s: got HTTP %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	return w.Body.Bytes()
}

func assertLaunchList(t *testing.T, mux *http.ServeMux, states ...string) {
	t.Helper()
	var got []launchView
	b := launchPersistenceRequest(t, mux, http.MethodGet, "/api/launches", http.StatusOK)
	if err := json.Unmarshal(b, &got); err != nil || len(got) != len(states) {
		t.Fatalf("launch list: %s, want states %v (%v)", b, states, err)
	}
	for i, state := range states {
		if got[i].State != state {
			t.Fatalf("launch list: %s, want states %v", b, states)
		}
	}
}

func TestPendingLaunchCancelPersistsBeforeSuccess(t *testing.T) {
	s, rec, dir, mux := launchPersistenceFixture(t, launchWaiting)
	path := "/api/launches/" + rec.ID + "/cancel"
	events := make(chan agentEvent, 1)
	s.agents.subs = map[*agentSub]struct{}{{C: events}: {}}
	restore := readOnlyLaunchDir(t, dir)
	launchPersistenceRequest(t, mux, http.MethodPost, path, http.StatusInternalServerError)
	assertLaunchList(t, mux, launchWaiting)
	if len(events) != 0 {
		t.Fatal("failed cancel published a launch change")
	}
	if disk, err := readPending(t, rec.ID); err != nil || disk.State != launchWaiting || disk.Request.Prompt != rec.Request.Prompt {
		t.Fatalf("record after failed cancel: %+v, %v", disk, err)
	}
	restore()
	launchPersistenceRequest(t, mux, http.MethodPost, path, http.StatusOK)
	select {
	case ev := <-events:
		if !ev.Launch {
			t.Fatalf("cancel event: %+v", ev)
		}
	default:
		t.Fatal("successful cancel did not publish a launch change")
	}
	launchPersistenceRequest(t, mux, http.MethodPost, path, http.StatusNotFound)
	assertLaunchList(t, mux)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty launch directory after cancel: %v", err)
	}
	s.launches = newLaunchHub(s)
	assertLaunchList(t, mux)
}

func TestPendingLaunchCancelCommitsDespiteCleanupFailure(t *testing.T) {
	s, rec, dir, mux := launchPersistenceFixture(t, launchBlocked)
	readOnlyLaunchDir(t, filepath.Dir(dir))
	launchPersistenceRequest(t, mux, http.MethodPost, "/api/launches/"+rec.ID+"/cancel", http.StatusOK)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected only the empty directory to remain: %v, %v", entries, err)
	}
	s.launches = newLaunchHub(s)
	assertLaunchList(t, mux)
}

func TestPendingLaunchConcurrentCancelCommitsOnce(t *testing.T) {
	s, rec, _, mux := launchPersistenceFixture(t, launchWaiting)
	path := "/api/launches/" + rec.ID + "/cancel"
	results := make(chan int, 2)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			results <- w.Code
		}()
	}
	first, second := <-results, <-results
	if min(first, second) != http.StatusOK || max(first, second) != http.StatusNotFound {
		t.Fatalf("concurrent cancel responses: %d, %d", first, second)
	}
	s.launches = newLaunchHub(s)
	assertLaunchList(t, mux)
}

func TestPendingLaunchFailedWritePreventsClaimAndRetry(t *testing.T) {
	s, rec, dir, mux := launchPersistenceFixture(t, launchWaiting)
	restore := readOnlyLaunchDir(t, dir)
	s.launches.ensureLoaded()
	if !s.launches.step() {
		t.Fatal("failed claim should leave the waiting launch eligible for another poll")
	}
	for _, action := range []string{"skip", "retry"} {
		launchPersistenceRequest(t, mux, http.MethodPost, "/api/launches/"+rec.ID+"/"+action, http.StatusInternalServerError)
	}
	assertLaunchList(t, mux, launchWaiting)
	if disk, err := readPending(t, rec.ID); err != nil || disk.State != launchWaiting {
		t.Fatalf("record after failed transitions: %+v, %v", disk, err)
	}
	restore()
	launchPersistenceRequest(t, mux, http.MethodPost, "/api/launches/"+rec.ID+"/retry", http.StatusAccepted)
}

func TestPendingLaunchRetryPersistsBeforeRestartingSetup(t *testing.T) {
	_, rec, dir, mux := launchPersistenceFixture(t, launchBlocked)
	wt, err := filepath.EvalSymlinks(rec.Request.CWD)
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	admin := filepath.Join(repo, ".git", "worktrees", "fixture")
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/fixture\n")
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(wt, ".git")+"\n")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+admin+"\n")
	setup, err := paths.State("worktree-setup.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"version": 1, "allocations": map[string]worktreesetup.Allocation{
			wt: {Repo: repo, Port: 20000, State: worktreesetup.StateFailed},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, setup, string(data))

	restore := readOnlyLaunchDir(t, dir)
	path := "/api/launches/" + rec.ID + "/retry"
	launchPersistenceRequest(t, mux, http.MethodPost, path, http.StatusInternalServerError)
	assertLaunchList(t, mux, launchBlocked)
	if st, _ := worktreesetup.StatusForDir(wt); st.State != worktreesetup.StateFailed {
		t.Fatalf("setup changed during failed retry: %+v", st)
	}
	restore()
	launchPersistenceRequest(t, mux, http.MethodPost, path, http.StatusAccepted)
	if st, _ := worktreesetup.StatusForDir(wt); st.State != worktreesetup.StateSucceeded {
		t.Fatalf("empty setup after retry: %+v", st)
	}
	if disk, err := readPending(t, rec.ID); err != nil || disk.State != launchWaiting {
		t.Fatalf("record after retry: %+v, %v", disk, err)
	}
}

func TestPendingLaunchFailedAttemptRemainsCancelable(t *testing.T) {
	s, rec, dir, mux := launchPersistenceFixture(t, launchWaiting)
	h := s.launches
	h.ensureLoaded()
	h.mu.Lock()
	err := h.setStateLocked(h.recs[rec.ID], launchLaunching, "")
	claimed := h.recs[rec.ID]
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/launches/" + rec.ID
	for _, action := range []string{"cancel", "skip", "retry"} {
		body := launchPersistenceRequest(t, mux, http.MethodPost, path+"/"+action, http.StatusConflict)
		if !strings.Contains(string(body), `"code":"launch_launching"`) {
			t.Fatalf("%s response: %s", action, body)
		}
	}
	if err := store.Promote(model.Manifest{ID: rec.ID}); err != nil {
		t.Fatal(err)
	}
	restore := readOnlyLaunchDir(t, dir)
	// The request has no workspace, so resolution fails before any PTY call.
	if _, err := h.launch(claimed); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("failed attempt must report the state write error: %v", err)
	}
	assertLaunchList(t, mux, launchBlocked)
	if disk, err := readPending(t, rec.ID); err != nil || disk.State != launchLaunching {
		t.Fatalf("interrupted record on disk: %+v, %v", disk, err)
	}
	restore()
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/cancel", http.StatusOK)
	if m, err := store.Manifest(rec.ID); err != nil || m.ID != rec.ID {
		t.Fatalf("cancel removed the existing manifest: %+v, %v", m, err)
	}
	s.launches = newLaunchHub(s)
	assertLaunchList(t, mux)
}
