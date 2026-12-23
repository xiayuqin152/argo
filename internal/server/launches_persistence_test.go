package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

func launchPersistenceFixture(t *testing.T, state string) (*Server, pendingLaunch, string, *http.ServeMux) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	_, w, err := ws.CreateProject("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec := pendingLaunch{
		ID: "fixture", Version: pendingLaunchVersion, State: state,
		Request: agentRequest{WS: w.ID, CWD: w.Path, Prompt: "keep the prompt"},
	}
	rec.Worktree = failedLaunchWorktree(t, rec.Request.CWD)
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
	s := &Server{WS: ws, agents: &agentHub{}}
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

func TestPendingLaunchCloseDuringStartup(t *testing.T) {
	fixture, body, _, saved, current := savedLaunchFixture(t, "codex")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	wt := failedLaunchWorktree(t, saved.CWD)
	if _, err := worktreesetup.Retry(wt); err != nil {
		t.Fatal(err)
	}
	rec := pendingLaunch{ID: store.NewID(), Version: pendingLaunchVersion, State: launchWaiting, Worktree: wt,
		Request: agentRequest{WS: body.WS, CWD: wt, Profile: current.Name}}
	if err := store.CreatePending(rec.ID); err != nil {
		t.Fatal(err)
	}
	if err := writePending(&rec); err != nil {
		t.Fatal(err)
	}
	open := func() *Server {
		s, err := NewLocal(testToken, fixture.WS, nil, nil, "/bin/false")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s := open()
	s.LoginPathReady = make(chan struct{})
	s.StartAutoAliases()
	s.Handler()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := readPending(t, rec.ID); err != nil || got.State != launchWaiting {
		t.Fatalf("shutdown claimed the launch before PATH was ready: %+v, %v", got, err)
	}

	s = open()
	entered := make(chan struct{})
	s.LoginEnv = func() ([]string, error) {
		close(entered)
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	}
	s.Handler()
	receiveCompletion(t, entered)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Manifest(rec.ID); !os.IsNotExist(err) {
		t.Fatalf("shutdown promoted the pending launch: %v", err)
	}
	if got, err := readPending(t, rec.ID); err != nil || got.State != launchBlocked {
		t.Fatalf("interrupted launch: %+v, %v", got, err)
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

func failedLaunchWorktree(t *testing.T, cwd string) string {
	t.Helper()
	wt, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	admin := filepath.Join(repo, ".git", "worktrees", "fixture")
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/fixture\n")
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(wt, ".git")+"\n")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+admin+"\n")
	writeSetupAllocations(t, map[string]worktreesetup.Allocation{
		wt: {Repo: repo, Port: 20000, State: worktreesetup.StateFailed},
	})
	return wt
}

func writeSetupAllocations(t *testing.T, allocations map[string]worktreesetup.Allocation) {
	t.Helper()
	setup, err := paths.State("worktree-setup.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"version": 1, "allocations": allocations,
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, setup, string(data))
}

func TestPendingLaunchKeepsWorktreeAfterReload(t *testing.T) {
	s, _, _, m, profile := savedLaunchFixture(t, "codex")
	s.ctx, s.Exe, s.agents = t.Context(), "/bin/false", &agentHub{}
	s.launches = newLaunchHub(s)
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "commit", "--allow-empty", "-qm", "base")
	a, b, alias := filepath.Join(m.CWD, "a"), filepath.Join(m.CWD, "b"), filepath.Join(m.CWD, "current")
	git(t, repo, "worktree", "add", "-qb", "one", a)
	git(t, repo, "worktree", "add", "-qb", "two", b)
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	wt, err := worktreesetup.Resolve(alias)
	if err != nil {
		t.Fatal(err)
	}
	writeSetupAllocations(t, map[string]worktreesetup.Allocation{
		wt.Path: {Repo: wt.Repo, Port: 20000, State: worktreesetup.StateFailed},
	})
	w := boundaryRequest(mux, http.MethodPost, "/api/agents", map[string]any{
		"ws": m.WorkspaceID, "cwd": alias, "profile": profile.Name, "afterSetup": true,
	}, "")
	var out struct{ Pending string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusAccepted || out.Pending == "" {
		t.Fatalf("pending launch: %d %s", w.Code, w.Body)
	}
	path := "/api/launches/" + out.Pending
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/retry", http.StatusAccepted)
	var started string
	s.AgentEnv = func(m model.Manifest) ([]string, error) {
		dir, err := filepath.EvalSymlinks(m.CWD)
		if err != nil {
			t.Fatal(err)
		}
		started = dir
		return nil, errors.New("stop before terminal creation")
	}
	redirect := func(dir string) {
		t.Helper()
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, alias); err != nil {
			t.Fatal(err)
		}
	}
	checkBlocked := func() {
		t.Helper()
		s.launches.step()
		rec, err := readPending(t, out.Pending)
		if err != nil || rec.Request.WS != m.WorkspaceID || rec.Worktree != wt.Path || rec.GitDir != wt.GitDir ||
			rec.State != launchBlocked || !strings.Contains(rec.Error, "工作树") || started != "" {
			t.Fatalf("redirected launch: %+v, started=%q (%v)", rec, started, err)
		}
		for _, action := range []string{"retry", "skip"} {
			launchPersistenceRequest(t, mux, http.MethodPost, path+"/"+action, http.StatusConflict)
		}
	}
	redirect(b)
	s.launches = newLaunchHub(s)
	s.launches.ensureLoaded()
	checkBlocked()
	redirect(a)
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/retry", http.StatusAccepted)
	git(t, repo, "worktree", "move", a, a+".moved")
	git(t, repo, "worktree", "move", b, a)
	checkBlocked()
	git(t, repo, "worktree", "move", a, b)
	git(t, repo, "worktree", "move", a+".moved", a)
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/retry", http.StatusAccepted)
	s.launches.step()
	if started != wt.Path {
		t.Fatalf("restored launch reached %q, want %q", started, wt.Path)
	}
	if err := s.WS.Delete(m.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	createTestProject(t, s.WS, "replacement", m.CWD)
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/retry", http.StatusNotFound)
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/cancel", http.StatusOK)
}

func TestPendingLaunchRetryPersistsBeforeRestartingSetup(t *testing.T) {
	_, rec, dir, mux := launchPersistenceFixture(t, launchBlocked)
	rec.Version, rec.Request.AwaitViewer = pendingViewerVersion, true
	if err := writePending(&rec); err != nil {
		t.Fatal(err)
	}
	wt := rec.Worktree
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
	if disk, err := readPending(t, rec.ID); err != nil || disk.State != launchWaiting || !disk.Request.AwaitViewer || disk.Version != pendingCheckoutVersion || disk.CheckoutID == "" {
		t.Fatalf("record after retry: %+v, %v", disk, err)
	}
}

func pendingSetupFixture(t *testing.T) (*Server, model.Manifest, string, *http.ServeMux) {
	t.Helper()
	s, m, _ := openingQueueFixture(t)
	s.ctx, s.Exe = t.Context(), "/bin/false"
	t.Cleanup(s.bg.Wait)
	s.launches = newLaunchHub(s)
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	return s, m, failedLaunchWorktree(t, m.CWD), mux
}

func TestLaunchCheckoutChangesDuringLogin(t *testing.T) {
	for _, dropWS := range []bool{false, true} {
		s, m, wt, mux := pendingSetupFixture(t)
		s.LoginEnv = func() ([]string, error) {
			if dropWS {
				return nil, s.WS.Delete(m.WorkspaceID)
			}
			failedLaunchWorktree(t, wt)
			return nil, nil
		}
		s.AgentEnv = func(model.Manifest) ([]string, error) {
			t.Error("promoted a different checkout during login")
			return nil, errors.New("stop before PTY")
		}
		w := boundaryRequest(mux, http.MethodPost, "/api/agents", map[string]any{
			"ws": m.WorkspaceID, "cwd": wt, "profile": m.Profile.Name, "afterSetup": dropWS, "skipSetup": !dropWS,
		}, "")
		want := http.StatusConflict
		if dropWS {
			want = http.StatusNotFound
		}
		if w.Code != want {
			t.Fatalf("launch response: %d %s, want %d", w.Code, w.Body, want)
		}
		assertLaunchList(t, mux)
	}
}

func TestLaunchWaitsForWorktreeRemoval(t *testing.T) {
	s, m, wt, _ := pendingSetupFixture(t)
	req := agentRequest{WS: m.WorkspaceID, CWD: wt, Profile: m.Profile.Name}
	launch, err := s.resolveAgent(t.Context(), &req)
	if err != nil {
		t.Fatal(err)
	}
	launch.skipSetup = true
	release, err := providers.LockWorktreeMutation(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	id := store.NewID()
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, errors.New("stop before PTY") }
	if _, err := s.startAgent(ctx, id, false, req, launch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("launch while removing checkout: %v", err)
	}
	if _, err := store.Manifest(id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote a run while removal held the lock: %v", err)
	}
}

func TestPendingLaunchWorkspaceDeletedDuringLogin(t *testing.T) {
	s, m, wt, mux := pendingSetupFixture(t)
	w := boundaryRequest(mux, http.MethodPost, "/api/agents", map[string]any{
		"ws": m.WorkspaceID, "cwd": wt, "profile": m.Profile.Name, "afterSetup": true, "prompt": "saved",
	}, "")
	var out struct{ Pending string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusAccepted || out.Pending == "" {
		t.Fatalf("queue: %d %s, %v", w.Code, w.Body, err)
	}
	path := "/api/launches/" + out.Pending
	ws, err := s.WS.Get(m.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WS.Delete(ws.ID); err != nil {
		t.Fatal(err)
	}
	s.launches = newLaunchHub(s)
	for _, action := range []string{"retry", "skip"} {
		launchPersistenceRequest(t, mux, http.MethodPost, path+"/"+action, http.StatusNotFound)
	}
	if st, _ := worktreesetup.StatusForDir(wt); st.State != worktreesetup.StateFailed {
		t.Fatalf("setup ran in a deleted workspace: %+v", st)
	}
	if _, err := s.WS.Restore(ws); err != nil {
		t.Fatal(err)
	}
	launchPersistenceRequest(t, mux, http.MethodPost, path+"/retry", http.StatusAccepted)
	s.LoginEnv = func() ([]string, error) { return nil, s.WS.Delete(ws.ID) }
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, errors.New("stop before PTY") }
	s.launches.step()
	if _, err := store.Manifest(out.Pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("promoted a run in a deleted workspace: %v", err)
	}
	if rec, err := readPending(t, out.Pending); err != nil || rec.State != launchBlocked || rec.Request.Prompt != "saved" {
		t.Fatalf("lost pending launch: %+v, %v", rec, err)
	}
}

func TestPendingLaunchCheckoutAfterRestart(t *testing.T) {
	for _, change := range []string{"checkout", "subdirectory during login", "missing setup"} {
		t.Run(change, func(t *testing.T) {
			s, m, wt, mux := pendingSetupFixture(t)
			cwd := filepath.Join(wt, "sub")
			if err := os.Mkdir(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			w := boundaryRequest(mux, http.MethodPost, "/api/agents", map[string]any{
				"ws": m.WorkspaceID, "cwd": cwd, "profile": m.Profile.Name, "afterSetup": true, "prompt": "saved",
			}, "")
			var out struct{ Pending string }
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusAccepted || out.Pending == "" {
				t.Fatalf("queue: %d %s, %v", w.Code, w.Body, err)
			}
			path := "/api/launches/" + out.Pending
			launchPersistenceRequest(t, mux, http.MethodPost, path+"/retry", http.StatusAccepted)
			s.launches = newLaunchHub(s)
			s.launches.ensureLoaded()
			switch change {
			case "checkout":
				failedLaunchWorktree(t, wt)
			case "missing setup":
				file, err := worktreesetup.StatePath()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			case "subdirectory during login":
				s.LoginEnv = func() ([]string, error) {
					if err := os.Rename(cwd, cwd+".old"); err != nil {
						t.Fatal(err)
					}
					return nil, os.Mkdir(cwd, 0700)
				}
			}
			s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, errors.New("stop before PTY") }
			s.launches.step()
			rec, err := readPending(t, out.Pending)
			if err != nil || rec.State != launchBlocked || rec.Request.Prompt != "saved" {
				t.Fatalf("record: %+v, %v", rec, err)
			}
			if _, err := store.Manifest(out.Pending); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("promoted stale launch: %v", err)
			}
			if setup := s.launches.viewOf(&rec, nil).Setup; setup.State != worktreesetup.StateUnknown || setup.Port != 0 {
				t.Errorf("exposed replacement setup: %+v", setup)
			}
			for _, action := range []string{"retry", "skip"} {
				launchPersistenceRequest(t, mux, http.MethodPost, path+"/"+action, http.StatusConflict)
			}
			launchPersistenceRequest(t, mux, http.MethodPost, path+"/cancel", http.StatusOK)
		})
	}
}

func TestPendingLaunchOpeningImagesSurviveRetry(t *testing.T) {
	s, m, wt, mux := pendingSetupFixture(t)

	up := httptest.NewRecorder()
	s.pasteImage(up, httptest.NewRequest(http.MethodPost, "/api/paste-image", bytes.NewReader(testPNG)))
	var image uploaded
	if err := json.Unmarshal(up.Body.Bytes(), &image); err != nil || up.Code != http.StatusOK || image.Path == "" {
		t.Fatalf("paste image: %d %s (%v)", up.Code, up.Body, err)
	}
	images := []string{image.Path}
	w := boundaryRequest(mux, http.MethodPost, "/api/agents", map[string]any{
		"ws": m.WorkspaceID, "cwd": wt, "profile": m.Profile.Name, "afterSetup": true,
		"prompt": "\x1b[31mcaption", "images": images,
	}, "")
	var out struct{ Pending string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusAccepted || out.Pending == "" {
		t.Fatalf("pending launch: %d %s (%v)", w.Code, w.Body, err)
	}
	id := out.Pending
	rec, err := readPending(t, id)
	if err != nil || rec.Version != pendingCheckoutVersion || rec.GitDir == "" || rec.CheckoutID == "" || rec.State != launchBlocked || rec.Request.Prompt != "caption" || !slices.Equal(rec.Request.Images, images) || s.queue.hasLiveOrDiskQueue(id) {
		t.Fatalf("pending record before setup retry: %+v (%v)", rec, err)
	}
	// A legacy v3 record must keep the images when bound on retry.
	rec.Version, rec.GitDir, rec.CheckoutID = pendingImagesVersion, "", ""
	if err := writePending(&rec); err != nil {
		t.Fatal(err)
	}
	root, err := uploadRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanUploads(root, time.Now().Add(uploadKeep+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(image.Path); err != nil {
		t.Fatalf("pending upload swept before startup: %v", err)
	}

	// The first retry completes setup. Both launches fail after saving the
	// opening, so the next retry must find it even with fresh in-memory hubs.
	stop := errors.New("fixture stopped before terminal creation")
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, stop }
	retry := func() []queueItem {
		t.Helper()
		s.launches = newLaunchHub(s)
		reloadQueueHub(t, s)
		launchPersistenceRequest(t, mux, http.MethodPost, "/api/launches/"+id+"/retry", http.StatusAccepted)
		s.launches.step()
		rec, err := readPending(t, id)
		if err != nil || rec.State != launchBlocked || !strings.Contains(rec.Error, stop.Error()) {
			t.Fatalf("retried launch: %+v (%v)", rec, err)
		}
		return loadSavedQueue(t, id).doc.Items
	}
	for range 2 {
		items := retry()
		if len(items) != 1 || items[0].ID != openingPromptID(id) || items[0].Text != "caption" || !slices.Equal(items[0].Images, images) {
			t.Fatalf("retried opening: %+v", items)
		}
	}

	// Retrying a failed launch must respect withdrawal of the saved opening.
	stubQueueTerminals(t, nil)
	launchPersistenceRequest(t, mux, http.MethodDelete, "/api/agents/"+id+"/queue/"+openingPromptID(id), http.StatusOK)
	if items := retry(); len(items) != 0 {
		t.Fatalf("launch retry restored withdrawn opening: %+v", items)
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
	// The request has no profile, so resolution fails before any PTY call.
	if _, err := h.launch(t.Context(), claimed, false); !errors.Is(err, os.ErrPermission) {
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
