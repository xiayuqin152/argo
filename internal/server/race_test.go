package server

import (
	"encoding/json"
	"errors"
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
	"loom/internal/testisolate"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

func TestRaceStartKeepsSelectedWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("PATH", testisolate.Path(dir))
	t.Setenv("LOOM_RUN_ID", "lead")
	t.Setenv("LOOM_TASK_ID", "")
	// Exercise the real start and worktree creation with all runners queued.
	write(t, filepath.Join(dir, "config/loom/config.json"), `{"profiles":[
{"name":"one","command":"one","engine":"claude"},
{"name":"two","command":"two","engine":"claude"}],"tasks":{"limit":1}}`)
	for _, cli := range []string{"one", "two", "systemd-run"} {
		writeExec(t, filepath.Join(dir, cli), "#!/bin/sh\nexit 1\n")
	}
	putTaskMeta(t, providers.TaskMeta{ID: "holder", ProtocolVersion: providers.TaskProtocolVersion,
		Status: providers.TaskRunning, Created: time.Now(), RunnerPID: os.Getpid(), Autonomy: providers.AutonomyReadonly})
	git(t, dir, "init", "-q", "repo")
	repo := git(t, filepath.Join(dir, "repo"), "rev-parse", "--show-toplevel")
	git(t, repo, "commit", "--allow-empty", "-qm", "base")
	allocations := map[string]worktreesetup.Allocation{}
	for _, name := range []string{"first", "second"} {
		for _, cli := range []string{"one", "two"} {
			allocations[workspace.WorktreeDest(repo, "race/"+name+"/"+cli)] = worktreesetup.Allocation{Repo: repo}
		}
	}
	writeSetupAllocations(t, allocations)
	db := filepath.Join(dir, "workspaces.json")
	s := &Server{WS: workspace.OpenAt(db)}
	_, a := createTestProject(t, s.WS, "a", repo)
	_, b := createTestProject(t, s.WS, "b", repo)
	if err := store.Create(model.Manifest{Version: 1, ID: "lead", WorkspaceID: a.ID, CWD: repo, Leader: true}); err != nil {
		t.Fatal(err)
	}
	start := func(name, ws, run string, want int) []string {
		t.Helper()
		w := boundaryRequest(http.HandlerFunc(s.startRace), http.MethodPost, "/api/tasks/race", map[string]any{
			"workspace": ws, "repo": repo, "name": name, "run": run, "prompt": "compare",
			"clis": []string{"one", "two"}, "autonomy": "readonly",
		}, "")
		if w.Code != want {
			t.Fatalf("start %s: got %d, want %d: %s", name, w.Code, want, w.Body)
		}
		if want != http.StatusOK {
			return nil
		}
		var race providers.RaceView
		if err := json.Unmarshal(w.Body.Bytes(), &race); err != nil || race.Run != run || len(race.Members) != 2 {
			t.Fatalf("race %s: %s", name, w.Body)
		}
		return []string{race.Members[1].Task, race.Members[0].Task}
	}
	first := start("first", a.ID, "lead", http.StatusOK)
	start("second", b.ID, "lead", http.StatusForbidden)
	second := start("second", b.ID, "", http.StatusOK)
	s = &Server{WS: workspace.OpenAt(db)}
	checkTaskLists(t, s, a.ID, first...)
	checkTaskLists(t, s, b.ID, second...)
	notices := s.attentionRaces(time.Now())
	if notices == nil || len(*notices) != 2 || (*notices)[0].WS != a.ID || (*notices)[1].WS != b.ID || (*notices)[1].Workspace != "default" {
		t.Fatalf("workspace notices: %+v", notices)
	}
	if err := providers.StopTask(second[0]); err != nil {
		t.Fatal(err)
	}
	next, err := providers.AgainTask(second[0], providers.TaskSpec{}, "/bin/false")
	if err != nil || next.WorkspaceID != b.ID || next.Run != "" || next.Worktree == nil || next.Worktree.GitDir == "" {
		t.Fatalf("restarted member: workspace=%q run=%q worktree=%+v (%v)", next.WorkspaceID, next.Run, next.Worktree, err)
	}
}

// A pick refused for ignored files must be distinguishable by code, so the
// page can confirm and retry with force instead of matching text.
func TestRaceFailMapsIgnoredFiles(t *testing.T) {
	rec := httptest.NewRecorder()
	raceFail(rec, &providers.IgnoredFilesError{
		Msg: "不能选 beta，下面的败者工作树包含被 .gitignore 忽略的文件，删除后无法恢复：\n  alpha：…--force",
		Files: []providers.IgnoredWorktree{{
			Member: "alpha", Task: "t-alpha", Path: "/w/alpha", Ignored: 2,
			IgnoredSample: []string{".env.local", "node_modules/"},
		}},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error     string                      `json:"error"`
		Code      string                      `json:"code"`
		Worktrees []providers.IgnoredWorktree `json:"worktrees"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "ignored_files" {
		t.Fatalf("code = %q: %s", body.Code, rec.Body.String())
	}
	if len(body.Worktrees) != 1 {
		t.Fatalf("worktrees = %+v", body.Worktrees)
	}
	w := body.Worktrees[0]
	if w.Member != "alpha" || w.Path != "/w/alpha" || w.Ignored != 2 || len(w.IgnoredSample) != 2 {
		t.Fatalf("worktree = %+v", w)
	}
	if body.Error == "" {
		t.Fatal("error text is missing")
	}
}

// FT56-04: the comparison asks for each member's usage with that member's
// own task record; a reader error is shown on the member, not the dialog.
func TestRaceViewCarriesEachMembersUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"t-a", "t-b"} {
		write(t, filepath.Join(dir, id, "meta.json"), `{"id":"`+id+`","status":"done","session_id":"s-`+id+`","engine":"claude"}`)
	}
	asked := map[string]string{}
	s := &Server{RaceUsage: func(task providers.TaskMeta) (*providers.RaceUsage, error) {
		asked[task.ID] = task.SessionID
		if task.ID == "t-b" {
			return &providers.RaceUsage{Input: 1}, errors.New("line 9: unexpected EOF\nmore")
		}
		return &providers.RaceUsage{Input: 10, Output: 2, Total: 12}, nil
	}}
	v := providers.RaceView{Members: []providers.RaceMemberView{{Name: "a", Task: "t-a"}, {Name: "b", Task: "t-b"}, {Name: "gone", Task: "t-gone"}}}
	s.addRaceUsage(&v)
	if !reflect.DeepEqual(asked, map[string]string{"t-a": "s-t-a", "t-b": "s-t-b"}) {
		t.Fatalf("asked for %v", asked)
	}
	if u := v.Members[0].Usage; u == nil || u.Total != 12 || u.Error != "" {
		t.Fatalf("a: %+v", u)
	}
	if u := v.Members[1].Usage; u == nil || u.Input != 1 || u.Error != "line 9: unexpected EOF more" {
		t.Fatalf("b: %+v", u)
	}
	if v.Members[2].Usage != nil {
		t.Fatalf("a member without a record got usage %+v", v.Members[2].Usage)
	}
}

// FT56-05's HTTP entry: refusals keep their class (unknown race 404, a bad
// request 400) so the dialog shows them in place.
func TestRaceShareHTTPRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/tasks/race/{id}/share", (&Server{}).shareRace)
	for body, want := range map[string]int{
		`{"from":"a","to":"b"}`: http.StatusNotFound,
		`{"from":`:              http.StatusBadRequest,
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/race/nope/share", strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s: %d %s, want %d", body, rec.Code, rec.Body.String(), want)
		}
	}
}
