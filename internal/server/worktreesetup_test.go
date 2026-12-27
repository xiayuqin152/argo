package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/paths"
	"loom/internal/ports"
	"loom/internal/statefile/statefiletest"
	"loom/internal/testisolate"
	"loom/internal/worktreesetup"
)

func TestWorktreeSetupSaveAtomic(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	git := filepath.Join(repo, ".git")
	if err := os.Mkdir(git, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(git, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&Server{}).registerWorkspaceRoutes(mux)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
	put := func(path, fields string) *httptest.ResponseRecorder {
		return request(http.MethodPut, "/api/worktree-setup", fmt.Sprintf(`{"repo":%q,%s}`, path, fields))
	}
	checkView := func(w *httptest.ResponseRecorder, base, timeout int, copy string) {
		t.Helper()
		var view worktreesetup.View
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil ||
			!view.Supported || view.PortBase != base || view.Config.TimeoutSeconds != timeout ||
			!slices.Equal(view.Config.Copy, []string{copy}) {
			t.Fatalf("want portBase %d, timeout %d, copy %q: %d %s", base, timeout, copy, w.Code, w.Body)
		}
	}
	get := func() *httptest.ResponseRecorder {
		return request(http.MethodGet, "/api/worktree-setup?repo="+url.QueryEscape(repo), "")
	}
	path, err := worktreesetup.StatePath()
	if err != nil {
		t.Fatal(err)
	}
	checkView(put(repo, `"portBase":21000,"timeoutSeconds":60,"copy":["fixture"]`), 21000, 60, "fixture")
	before := statefiletest.Read(t, path)
	for _, tc := range []struct{ name, repo, fields, detail string }{
		{"copy mode", repo, `"portBase":22000,"copyModes":{"absent":"clone"}`, "路径不在复制列表里"},
		{"sparse preset", repo, `"portBase":22000,"sparsePresets":[{"name":"bad","paths":["../outside"]}]`, "不能指向仓库外"},
		{"non-repository", t.TempDir(), `"portBase":22000,"copy":["other"]`, "不是 Git 仓库"},
		{"zero port", repo, `"portBase":0,"copy":["other"]`, "端口起点不合法"},
		{"segment too high", repo, `"portBase":65527,"copy":["other"]`, "端口起点不合法"},
		{"overflow port", repo, fmt.Sprintf(`"portBase":%d,"copy":["other"]`, math.MaxInt), "端口起点不合法"},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			w := put(tc.repo, tc.fields)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.detail) {
				t.Fatalf("invalid settings: %d %s", w.Code, w.Body)
			}
			if after := statefiletest.Read(t, path); !bytes.Equal(before, after) {
				t.Fatalf("rejected save changed state: %s", after)
			}
		}) {
			return
		}
	}
	checkView(get(), 21000, 60, "fixture")
	checkView(put(repo, `"portBase":65526,"timeoutSeconds":90,"copy":["updated"]`), 65526, 90, "updated")
	checkView(put(repo, `"timeoutSeconds":30,"copy":["updated-again"]`), 65526, 30, "updated-again")
	checkView(get(), 65526, 30, "updated-again")

	future := statefiletest.WithVersion(t, statefiletest.Read(t, path), 2)
	statefiletest.Write(t, path, future)
	w := put(repo, `"portBase":22000,"copy":["other"]`)
	if w.Code != http.StatusConflict || !bytes.Equal(future, statefiletest.Read(t, path)) {
		t.Fatalf("save over a newer state file: %d %s", w.Code, w.Body)
	}
}

func TestWorktreeSetupForOrdinaryFolder(t *testing.T) {
	e := newEnv(t)
	folder := filepath.Join(e.home, "ordinary-folder")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	w := e.do(http.MethodGet, "/api/worktree-setup?repo="+url.QueryEscape(folder), nil, bearer)
	var view struct {
		Supported bool   `json:"supported"`
		Reason    string `json:"reason"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || view.Supported || view.Reason != "not_git_repository" || !strings.Contains(view.Message, "不是 Git 仓库") {
		t.Fatalf("folder: %d %s", w.Code, w.Body.String())
	}
	log.SetOutput(previous)
	if strings.Contains(logs.String(), "error:") {
		t.Fatalf("ordinary input logged an error: %s", logs.String())
	}
	missing := e.do(http.MethodGet, "/api/worktree-setup?repo="+url.QueryEscape(filepath.Join(folder, "missing")), nil, bearer)
	if missing.Code != 404 {
		t.Fatalf("missing directory: %d %s", missing.Code, missing.Body.String())
	}
}

type setupTaskView struct {
	Name  string `json:"name"`
	Repos []struct {
		Path string `json:"path"`
	} `json:"repos"`
}

type setupStatusView struct {
	Worktree  string `json:"worktree"`
	State     string `json:"state"`
	Port      int    `json:"port"`
	PortRange string `json:"portRange"`
	Error     string `json:"error"`
	LogTail   string `json:"logTail"`
}

func setupTestEnv(t *testing.T) (*env, string, string) {
	t.Helper()
	e := newEnv(t)
	// This fake runner only needs to exit; its location differs across Unix.
	runner, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	e.s.Exe = runner
	t.Setenv("SHELL", "/bin/sh")
	c := e.container()
	repo := filepath.Join(c, "repos", "a", "main")
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("LOCAL=1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Fake Agent","engine":"other","command":"true","alias":true}]}`)
	v := e.projectFixture(c, "setup")
	return e, v.ID, repo
}

func (e *env) createSetupTask(ws, name string) string {
	e.t.Helper()
	var tv setupTaskView
	e.api(http.MethodPost, "/api/workspaces/"+ws+"/tasks", map[string]any{"name": name, "repos": []string{"a"}}, &tv)
	if len(tv.Repos) != 1 {
		e.t.Fatalf("task: %+v", tv)
	}
	cleanupSetup(e.t, tv.Repos[0].Path)
	return tv.Repos[0].Path
}

// Cancel uses runShell's process-group cancellation and Cmd.Wait before the
// fixture directories disappear, even when the test fails before release.
func cleanupSetup(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return // a removal test has already stopped and removed this worktree
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := worktreesetup.Cancel(ctx, path); err != nil {
			t.Errorf("cancel and wait for fixture setup: %v", err)
		}
	})
}

func waitSetup(t *testing.T, e *env, path string) setupStatusView {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var st setupStatusView
	for time.Now().Before(deadline) {
		e.api(http.MethodGet, "/api/worktree-setup/status?path="+path, nil, &st)
		if st.State == worktreesetup.StateSucceeded || st.State == worktreesetup.StateFailed {
			return st
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("setup did not finish: %+v", st)
	return st
}

func TestWorktreeSetupConfigAPIAndStatus(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, repo := setupTestEnv(t)
	var view struct {
		Repo      string               `json:"repo"`
		PortBase  int                  `json:"portBase"`
		Config    worktreesetup.Config `json:"config"`
		Supported bool                 `json:"supported"`
	}
	e.api(http.MethodGet, "/api/worktree-setup?repo="+repo, nil, &view)
	if view.Repo != repo || !view.Supported || view.PortBase == 0 {
		t.Fatalf("view: %+v", view)
	}
	portBase := 31000
	var saved struct {
		PortBase int                  `json:"portBase"`
		Config   worktreesetup.Config `json:"config"`
	}
	e.api(http.MethodPut, "/api/worktree-setup", map[string]any{
		"repo": repo, "copy": []string{".env"}, "init": "test -f .env && echo made > made.txt",
		"archive": "true", "timeoutSeconds": 30, "portBase": portBase, "check": " make test ",
	}, &saved)
	if saved.Config.Init == "" || len(saved.Config.Copy) != 1 || saved.Config.TimeoutSeconds != 30 || saved.PortBase != portBase || saved.Config.Check != "make test" {
		t.Fatalf("saved: %+v", saved)
	}
	wt := e.createSetupTask(ws, "cfg")
	st := waitSetup(t, e, wt)
	if st.State != worktreesetup.StateSucceeded || st.PortRange == "" {
		t.Fatalf("status: %+v", st)
	}
	if got, err := os.ReadFile(filepath.Join(wt, "made.txt")); err != nil || !strings.Contains(string(got), "made") {
		t.Fatalf("init did not run: %v %q", err, got)
	}
	if got, err := os.ReadFile(filepath.Join(wt, ".env")); err != nil || !strings.Contains(string(got), "LOCAL=1") {
		t.Fatalf(".env not copied: %v %q", err, got)
	}
	// Ports inside the segment carry the worktree's identity; ports outside do not.
	found := annotateWorktrees([]ports.Port{{Port: st.Port + 1}, {Port: st.Port + worktreesetup.SegmentSize}})
	if found[0].Worktree != wt || found[0].WorktreeName == "" || found[0].PortRange != st.PortRange {
		t.Fatalf("annotated: %+v", found[0])
	}
	if found[1].Worktree != "" {
		t.Fatalf("port outside segment annotated: %+v", found[1])
	}
	// A terminal view carries the summary; the page does not need a second
	// status request per pane.
	var tv terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{
		"ws": ws, "cwd": wt, "command": []string{"sleep", "30"}, "context": "root:" + repo,
	}, &tv)
	if tv.Setup == nil || tv.Setup.State != worktreesetup.StateSucceeded || tv.Setup.PortRange != st.PortRange || tv.Setup.Worktree != wt {
		t.Fatalf("terminal setup summary: %+v", tv.Setup)
	}
	var plain terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{
		"ws": ws, "cwd": repo, "command": []string{"sleep", "30"}, "context": "root:" + repo,
	}, &plain)
	if plain.Setup != nil {
		t.Fatalf("main checkout has a worktree summary: %+v", plain.Setup)
	}

	// The variables are what a terminal or Agent in the worktree receives.
	env := worktreesetup.ParseEnvEntries(worktreesetup.EnvForDir(wt))
	if env["ARGO_PORT"] != strings.Split(st.PortRange, "-")[0] || env["ARGO_ROOT_PATH"] != repo || env["ARGO_WORKTREE_PATH"] != wt {
		t.Fatalf("env: %v", env)
	}
}

func TestAgentWaitsForWorktreeInitialisation(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, repo := setupTestEnv(t)
	gate := testisolate.NewGate(t)
	// The init command blocks on a socket: seeing
	// started.txt proves setup is still running when the Agent is launched.
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Copy: []string{".env"}, Init: "echo started > started.txt; " + gate.Command() + " || exit $?; test -f .env && echo ready > ready.txt", TimeoutSeconds: 30,
	}); err != nil {
		t.Fatal(err)
	}
	wt := e.createSetupTask(ws, "slow")
	// The status endpoint names the worktree the init command really runs in.
	var started setupStatusView
	eventually(t, "worktree path published", func() bool {
		e.api(http.MethodGet, "/api/worktree-setup/status?path="+wt, nil, &started)
		return started.Worktree != ""
	})
	eventually(t, "worktree setup started", func() bool {
		_, err := os.Stat(filepath.Join(started.Worktree, "started.txt"))
		return err == nil
	})
	// Immediately after creation the setup is still running: the Agent must not start.
	w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": wt, "profile": "Fake Agent"}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("agent launch during setup: %d %s", w.Code, w.Body)
	}
	var blocked struct {
		Error string          `json:"error"`
		Setup setupStatusView `json:"setup"`
	}
	json.Unmarshal(w.Body.Bytes(), &blocked)
	if blocked.Setup.State != worktreesetup.StateRunning && blocked.Setup.State != worktreesetup.StatePending {
		t.Fatalf("blocked setup: %+v", blocked)
	}
	if n := len(e.terminals(t)); n != 0 {
		t.Fatalf("Agent started during setup: %d terminals", n)
	}
	// Let the blocked init command finish and prove it copied .env.
	gate.Release()
	st := waitSetup(t, e, wt)
	if st.State != worktreesetup.StateSucceeded {
		t.Fatalf("setup: %+v", st)
	}
	w = e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": wt, "profile": "Fake Agent"}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("agent after setup: %d %s", w.Code, w.Body)
	}
}

func TestFailedInitialisationBlocksAgentUntilSkipOrRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, repo := setupTestEnv(t)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "echo broken; exit 3"}); err != nil {
		t.Fatal(err)
	}
	wt := e.createSetupTask(ws, "broken")
	st := waitSetup(t, e, wt)
	if st.State != worktreesetup.StateFailed || st.LogTail == "" {
		t.Fatalf("status: %+v", st)
	}
	w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": wt, "profile": "Fake Agent"}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("failed setup allowed an Agent: %d %s", w.Code, w.Body)
	}
	var body struct {
		Error string          `json:"error"`
		Setup setupStatusView `json:"setup"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	if !strings.Contains(body.Error, "初始化失败") || body.Setup.LogTail == "" || !strings.Contains(body.Setup.LogTail, "broken") {
		t.Fatalf("failure detail: %+v", body)
	}
	if n := len(e.terminals(t)); n != 0 {
		t.Fatalf("Agent started despite failure: %d", n)
	}
	// Skip starts once, without changing the recorded failure.
	w = e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": wt, "profile": "Fake Agent", "skipSetup": true}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("skip launch: %d %s", w.Code, w.Body)
	}
	// Retry reruns the configured command and can succeed.
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "echo fixed > fixed.txt"}); err != nil {
		t.Fatal(err)
	}
	var retried setupStatusView
	w = e.do(http.MethodPost, "/api/worktree-setup/run", map[string]any{"path": wt}, bearer)
	if w.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	json.Unmarshal(w.Body.Bytes(), &retried)
	st = waitSetup(t, e, wt)
	if st.State != worktreesetup.StateSucceeded {
		t.Fatalf("retry: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(wt, "fixed.txt")); err != nil {
		t.Fatalf("retry did not run: %v", err)
	}
}

func (e *env) terminals(t *testing.T) []string {
	t.Helper()
	list, err := e.s.PTY.List()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(list))
	for _, info := range list {
		out = append(out, info.ID)
	}
	return out
}

// The v1.44 manager's delete path and the v1.43 archive/port segment are one
// flow: archive failure blocks deletion and keeps the segment; success
// deletes and releases it.
func TestWorktreeManagerDeleteRunsArchiveAndReleasesSegment(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("SHELL", "/bin/sh")
	c := e.container()
	repo := filepath.Join(c, "repos", "a", "main")
	var ws wsView
	e.createProject("manager", []string{repo}, &ws)
	wt := filepath.Join(e.home, "wts", "arch")
	git(t, repo, "worktree", "add", "-q", "-b", "arch", wt)
	allow := filepath.Join(e.home, "archive-allow")
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Archive: "test -f '" + allow + "' || { echo archive-not-ready; exit 5; }",
	}); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/worktree-setup/run", map[string]any{"path": wt}, bearer)
	if w.Code != http.StatusAccepted {
		t.Fatalf("setup run: %d %s", w.Code, w.Body)
	}
	st := waitSetup(t, e, wt)
	if st.State != worktreesetup.StateSucceeded || st.PortRange == "" {
		t.Fatalf("setup: %+v", st)
	}
	portRange := st.PortRange

	// The manager listing carries the segment, initialisation state and
	// archive command so the page can render them without another request.
	var listed struct {
		Worktrees []struct {
			Path           string `json:"path"`
			PortRange      string `json:"portRange"`
			SetupState     string `json:"setupState"`
			ArchiveCommand string `json:"archiveCommand"`
		} `json:"worktrees"`
	}
	e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &listed)
	var found bool
	for _, item := range listed.Worktrees {
		if item.Path != wt {
			continue
		}
		found = true
		if item.PortRange != portRange || item.SetupState != worktreesetup.StateSucceeded || !strings.Contains(item.ArchiveCommand, "archive-allow") {
			t.Fatalf("listed annotation: %+v", item)
		}
	}
	if !found {
		t.Fatalf("worktree missing from listing: %+v", listed)
	}

	// Deleting without the archive condition: 409 with structured detail, and
	// neither the checkout nor the segment is removed.
	w = e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": wt}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("archive failure: %d %s", w.Code, w.Body)
	}
	var blocked struct {
		Error   string         `json:"error"`
		Detail  string         `json:"detail"`
		Code    string         `json:"code"`
		Archive map[string]any `json:"archive"`
	}
	json.Unmarshal(w.Body.Bytes(), &blocked)
	if blocked.Archive["kind"] != "archive" || blocked.Archive["exitCode"] != float64(5) || !strings.Contains(blocked.Archive["logTail"].(string), "archive-not-ready") {
		t.Fatalf("archive: %+v", blocked)
	}
	// The summary is one line; the command's log tail stays in detail.
	if blocked.Code != "archive_failed" || strings.Contains(blocked.Error, "archive-not-ready") || !strings.Contains(blocked.Detail, "archive-not-ready") {
		t.Fatalf("error fields: %+v", blocked)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree removed despite archive failure: %v", err)
	}
	if again, _ := worktreesetup.StatusForDir(wt); again.PortRange != portRange {
		t.Fatalf("segment changed after failed delete: %+v", again)
	}

	// Fix the condition: deletion succeeds, the port segment is released and
	// the archived marker proves the command ran.
	if err := os.WriteFile(allow, []byte("ok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w = e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": wt}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if after, _ := worktreesetup.StatusForPath(wt); after.State != worktreesetup.StateNone {
		t.Fatalf("segment not released: %+v", after)
	}
	var status setupStatusView
	e.api(http.MethodGet, "/api/worktree-setup/status?path="+wt, nil, &status)
	if status.State != worktreesetup.StateNone {
		t.Fatalf("status after delete: %+v", status)
	}
	// The list no longer annotates the deleted worktree.
	var list struct {
		Worktrees []struct {
			Path      string `json:"path"`
			PortRange string `json:"portRange"`
		} `json:"worktrees"`
	}
	e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &list)
	for _, item := range list.Worktrees {
		if item.Path == wt && item.PortRange != "" {
			t.Fatalf("stale segment in list: %+v", item)
		}
	}
}

// BG3-03: the manager refuses to delete a worktree whose real initialisation
// is still running (single and batch), and allows it once the run ended.
func TestWorktreeManagerKeepsAWorktreeWhileItInitialises(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("SHELL", "/bin/sh")
	c := e.container()
	repo := filepath.Join(c, "repos", "a", "main")
	var ws wsView
	e.createProject("init", []string{repo}, &ws)
	wt := filepath.Join(e.home, "wts", "slow")
	git(t, repo, "worktree", "add", "-q", "-b", "slow", wt)
	// Git lists canonical worktree paths, including Darwin's /tmp alias.
	wt, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	gate := testisolate.NewGate(t)
	cleanupSetup(t, wt)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "exec " + gate.Command(), TimeoutSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/worktree-setup/run", map[string]any{"path": wt}, bearer); w.Code != http.StatusAccepted {
		t.Fatalf("setup run: %d %s", w.Code, w.Body)
	}
	entry := func() map[string]any {
		var res struct {
			Worktrees []map[string]any `json:"worktrees"`
		}
		e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &res)
		for _, x := range res.Worktrees {
			if x["path"] == wt {
				return x
			}
		}
		t.Fatalf("%s not listed", wt)
		return nil
	}
	x := entry()
	if x["initializing"] != true || x["safe"] != false {
		t.Fatalf("while initialising: %v", x)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": wt, "force": true, "fingerprint": x["fingerprint"]}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("forced remove while initialising: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove-safe", map[string]any{"paths": []string{wt}, "expectedHeads": map[string]string{wt: fmt.Sprint(x["head"])}}, bearer); !strings.Contains(w.Body.String(), `"removed":[]`) {
		t.Fatalf("batch while initialising: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("the initialising worktree was deleted")
	}
	gate.Release()
	if st := waitSetup(t, e, wt); st.State != worktreesetup.StateSucceeded {
		t.Fatalf("setup: %+v", st)
	}
	if x := entry(); x["initializing"] == true || x["safe"] != true {
		t.Fatalf("after the run: %v", x)
	}
}

// BG132-01 (D68): an initialisation state that cannot be read may hide a
// running npm ci. The manager must treat it as "initialising" — refuse single,
// forced and batch deletes with the reason — not as "not initialising".
func TestWorktreeManagerKeepsAWorktreeWhenSetupStateIsUnreadable(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("SHELL", "/bin/sh")
	c := e.container()
	repo := filepath.Join(c, "repos", "a", "main")
	var ws wsView
	e.createProject("unknown", []string{repo}, &ws)
	wt := filepath.Join(e.home, "wts", "unknown")
	git(t, repo, "worktree", "add", "-q", "-b", "unknown", wt)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "true"}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/worktree-setup/run", map[string]any{"path": wt}, bearer); w.Code != http.StatusAccepted {
		t.Fatalf("setup run: %d %s", w.Code, w.Body)
	}
	if st := waitSetup(t, e, wt); st.State != worktreesetup.StateSucceeded {
		t.Fatalf("setup: %+v", st)
	}
	statePath, err := paths.State("worktree-setup.json")
	if err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	entry := func() map[string]any {
		var res struct {
			Worktrees []map[string]any `json:"worktrees"`
		}
		e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &res)
		for _, x := range res.Worktrees {
			if x["path"] == wt {
				return x
			}
		}
		t.Fatalf("%s not listed", wt)
		return nil
	}
	if x := entry(); x["safe"] != true {
		t.Fatalf("before: %v", x)
	}
	if err := os.WriteFile(statePath, good[:len(good)/2], 0600); err != nil {
		t.Fatal(err)
	}
	x := entry()
	if x["safe"] != false || !strings.Contains(fmt.Sprint(x["setupError"]), "初始化状态未知") {
		t.Fatalf("with an unreadable state: %v", x)
	}
	w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": wt, "force": true, "fingerprint": x["fingerprint"]}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "初始化状态未知") || !strings.Contains(w.Body.String(), "暂不删除") {
		t.Fatalf("forced remove with an unreadable state: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove-safe", map[string]any{"paths": []string{wt}, "expectedHeads": map[string]string{wt: fmt.Sprint(x["head"])}}, bearer); !strings.Contains(w.Body.String(), `"removed":[]`) {
		t.Fatalf("batch with an unreadable state: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("the worktree was deleted while its setup state was unknown")
	}
	if err := os.WriteFile(statePath, good, 0600); err != nil {
		t.Fatal(err)
	}
	if x := entry(); x["safe"] != true || x["setupError"] != nil {
		t.Fatalf("after the state is readable again: %v", x)
	}
}
