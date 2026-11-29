package checkpoints

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// confirmedFiles is the rewrite/delete list a confirmation dialog showed.
func confirmedFiles(plan Plan) []FileRef {
	out := []FileRef{}
	for _, rp := range plan.Repos {
		for _, c := range rp.Rewrite {
			out = append(out, FileRef{Repo: rp.Path, Rel: c.Rel, Kind: KindRewrite})
		}
		for _, c := range rp.Delete {
			out = append(out, FileRef{Repo: rp.Path, Rel: c.Rel, Kind: KindDelete})
		}
	}
	return out
}

// restoreConfirmed plans and restores with exactly the lists that plan
// showed, like the page does.
func (f *fixture) restoreConfirmed(ws, cpID, repo string, paths []string, opts RestoreOptions) (RestoreResult, error) {
	f.t.Helper()
	plan, err := f.svc.PlanRestore(ws, cpID, repo, paths)
	if err != nil {
		return RestoreResult{}, err
	}
	opts.Files = confirmedFiles(plan)
	return f.svc.Restore(ws, cpID, repo, paths, opts)
}

// BG157-01: files that appear (or change into the plan) while the
// confirmation is open are neither deleted nor rewritten; the result lists
// them as not handled, and what was confirmed is restored.
func TestRestoreTouchesOnlyConfirmedFiles(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(api, "a.txt"), "two\n")
	writeFile(t, filepath.Join(api, "seen.txt"), "shown in the dialog\n")
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	files := confirmedFiles(plan)
	// The Agent keeps working while the dialog is open.
	writeFile(t, filepath.Join(api, "new*.txt"), "created after the confirmation\n")
	writeFile(t, filepath.Join(api, "sub", "b.txt"), "changed after the confirmation\n")
	res, err := f.svc.Restore(f.ws.ID, base.ID, "", nil, RestoreOptions{Files: files})
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(api, "a.txt")) != "one\n" {
		t.Fatal("a confirmed rewrite was not done")
	}
	if _, err := os.Stat(filepath.Join(api, "seen.txt")); !os.IsNotExist(err) {
		t.Fatal("a confirmed delete was not done")
	}
	if readFile(t, filepath.Join(api, "new*.txt")) != "created after the confirmation\n" {
		t.Fatal("a file created after the confirmation was deleted")
	}
	if readFile(t, filepath.Join(api, "sub", "b.txt")) != "changed after the confirmation\n" {
		t.Fatal("a file changed after the confirmation was rewritten")
	}
	got := map[string]string{}
	for _, u := range res.Unconfirmed {
		got[u.Rel] = u.Kind
	}
	if len(got) != 2 || got["new*.txt"] != KindDelete || got["sub/b.txt"] != KindRewrite {
		t.Fatalf("unconfirmed: %+v", res.Unconfirmed)
	}
	// Nothing but unconfirmed paths left: no pre-restore checkpoint, no write.
	before := len(mustList(t, f))
	res, err = f.svc.Restore(f.ws.ID, base.ID, "", nil, RestoreOptions{Files: []FileRef{}})
	if err != nil || !res.Empty || len(res.Unconfirmed) != 2 || len(mustList(t, f)) != before {
		t.Fatalf("empty confirmation: %+v %v", res, err)
	}
	// The confirmed list is part of the contract.
	if _, err := f.svc.Restore(f.ws.ID, base.ID, "", nil, RestoreOptions{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("restore without a confirmed list: %v", err)
	}
	mux := http.NewServeMux()
	f.svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/checkpoints/"+base.ID+"/restore?ws="+f.ws.ID, strings.NewReader(`{"confirm":true}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("HTTP restore without files: %d %s", rec.Code, rec.Body)
	}
}

func mustList(t *testing.T, f *fixture) []Checkpoint {
	t.Helper()
	list, err := f.svc.List(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// A body over the cap is refused with a size error, never parsed from its
// first bytes: here the prefix alone would be valid JSON.
func TestDecodeMaxRefusesOversizeBodies(t *testing.T) {
	var v struct{ Files []FileRef }
	if err := decodeMax(httptest.NewRequest("POST", "/", strings.NewReader(`{"files":[]}`)), &v, 64); err != nil {
		t.Fatal(err)
	}
	body := `{"files":[]}` + strings.Repeat(" ", 100)
	if err := decodeMax(httptest.NewRequest("POST", "/", strings.NewReader(body)), &v, 64); err == nil || !strings.Contains(err.Error(), "请求超过") {
		t.Fatalf("%d bytes over a 64-byte cap: %v", len(body), err)
	}
}
