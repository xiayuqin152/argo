package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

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
