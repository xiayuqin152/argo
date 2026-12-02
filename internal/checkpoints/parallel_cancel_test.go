package checkpoints

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/workspace"
)

func newMultiRepoFixture(t *testing.T, n int) (*Service, workspace.Workspace, []string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	for _, d := range []string{"state", "config"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	store := workspace.OpenAt(filepath.Join(base, "config", "workspaces.json"))
	repos := make([]string, n)
	for i := 0; i < n; i++ {
		repos[i] = filepath.Join(base, fmt.Sprintf("repo-%02d", i))
		initRepo(t, repos[i], map[string]string{"f.txt": fmt.Sprintf("init-%d\n", i)})
	}
	project, ws, err := store.CreateProject("multi", repos[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repos[1:] {
		if _, _, err := store.AddProjectRoot(project.ID, r); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := New(Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc, ws, repos
}

func TestMultiRepoDeterministicOrdering(t *testing.T) {
	svc, ws, repos := newMultiRepoFixture(t, 6)

	res1, err := svc.Create(ws.ID, TriggerManual, "cp1", "")
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range repos {
		writeFile(t, filepath.Join(r, "f.txt"), fmt.Sprintf("mod-%d\n", i))
		writeFile(t, filepath.Join(r, fmt.Sprintf("extra-%d.txt", i)), "extra\n")
	}
	res2, err := svc.Create(ws.ID, TriggerManual, "cp2", "")
	if err != nil {
		t.Fatal(err)
	}
	if res2.Checkpoint.Delta == nil || res2.Checkpoint.Delta.Added != 6 || res2.Checkpoint.Delta.Modified != 6 {
		t.Fatalf("unexpected multi-repo delta: %+v", res2.Checkpoint.Delta)
	}
	for i, r := range res2.Checkpoint.Repos {
		wantName := fmt.Sprintf("repo-%02d", i)
		if r.Name != wantName {
			t.Fatalf("repo[%d] = %q, want %q", i, r.Name, wantName)
		}
		if r.Delta == nil || r.Delta.Added != 1 || r.Delta.Modified != 1 {
			t.Fatalf("repo[%d] delta = %+v", i, r.Delta)
		}
	}

	// UsageContext must return repos in deterministic order.
	u, err := svc.UsageContext(context.Background(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Repos) != 6 || u.Refs != 12 {
		t.Fatalf("unexpected usage: %+v", u)
	}
	for i, ru := range u.Repos {
		wantName := fmt.Sprintf("repo-%02d", i)
		if ru.Name != wantName {
			t.Fatalf("usage.Repos[%d].Name = %q, want %q", i, ru.Name, wantName)
		}
	}

	// PlanPruneContext must aggregate across all 6 repos deterministically.
	prunePlan, err := svc.PlanPruneContext(context.Background(), ws.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(prunePlan.Remove) != 1 || prunePlan.Remove[0].ID != res1.Checkpoint.ID {
		t.Fatalf("unexpected prune plan: %+v", prunePlan)
	}

	// PlanRestoreContext must return plans in deterministic order matching cp.Repos.
	plan, err := svc.PlanRestoreContext(context.Background(), ws.ID, res1.Checkpoint.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Repos) != 6 || plan.Files != 12 {
		t.Fatalf("unexpected restore plan: %d repos, %d files", len(plan.Repos), plan.Files)
	}
	for i, rp := range plan.Repos {
		wantName := fmt.Sprintf("repo-%02d", i)
		if rp.Name != wantName {
			t.Fatalf("plan.Repos[%d].Name = %q, want %q", i, rp.Name, wantName)
		}
	}
}

func TestPlanReposSiblingCancelDoesNotShadowRootCause(t *testing.T) {
	svc, ws, repos := newMultiRepoFixture(t, 6)
	res, err := svc.Create(ws.ID, TriggerManual, "base", "")
	if err != nil {
		t.Fatal(err)
	}
	// Lock a later repository so earlier repos may still be running when subCancel fires.
	lockPath := filepath.Join(repos[4], ".git", "index.lock")
	if err := os.WriteFile(lockPath, []byte("lock"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lockPath) })

	for iter := 0; iter < 5; iter++ {
		_, err := svc.PlanRestoreContext(context.Background(), ws.ID, res.Checkpoint.ID, "", nil)
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("iter %d: expected ErrBusy, got %v", iter, err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("iter %d: sibling cancellation shadowed ErrBusy: %v", iter, err)
		}
	}
}

func TestContextCancellationAllMethodsAndSummaryContract(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	// Add a minimal valid 1x1 PNG so ImageFileBytesContext can target a real image.
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	if err := os.WriteFile(filepath.Join(repo, "img.png"), pngBytes, 0644); err != nil {
		t.Fatal(err)
	}
	cp := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "a.txt"), "edited\n")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := f.svc.UsageContext(canceled, f.ws.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("UsageContext: want context.Canceled, got %v", err)
	}
	if _, err := f.svc.PlanPruneContext(canceled, f.ws.ID, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("PlanPruneContext: want context.Canceled, got %v", err)
	}
	if _, err := f.svc.PlanRestoreContext(canceled, f.ws.ID, cp.ID, "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("PlanRestoreContext: want context.Canceled, got %v", err)
	}
	if _, err := f.svc.ImageFileBytesContext(canceled, f.ws.ID, cp.ID, repo, "img.png", "before"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ImageFileBytesContext: want context.Canceled, got %v", err)
	}
	if _, err := f.svc.DiffFileContext(canceled, f.ws.ID, cp.ID, repo, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DiffFileContext: want context.Canceled, got %v", err)
	}

	// Verify runGit maps cancellation cleanly and gitExit returns -1.
	_, gitErr := f.svc.git(canceled, repo, nil, nil, "rev-parse", "HEAD")
	if !errors.Is(gitErr, context.Canceled) {
		t.Fatalf("runGit on canceled ctx: want context.Canceled, got %v", gitErr)
	}
	if code := gitExit(gitErr); code != -1 {
		t.Fatalf("gitExit on canceled ctx = %d, want -1", code)
	}

	// Verify snapshotWith does not fabricate "不是 Git 工作区" on cancellation.
	if _, err := f.svc.snapshotWith(canceled, repo, false, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("snapshotWith on canceled ctx: want context.Canceled, got %v", err)
	}

	// Verify Summary timeout/cancel contract: returns Count/Keys with Bytes = -1 and nil error.
	sum, err := f.svc.Summary(canceled, f.ws.ID)
	if err != nil {
		t.Fatalf("Summary on canceled ctx must not fail, got %v", err)
	}
	if sum.Count != 1 || sum.Bytes != -1 {
		t.Fatalf("Summary on canceled ctx: want Count=1 Bytes=-1, got %+v", sum)
	}
}

func TestHTTPPlanReleasesLockOnDisconnect(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	mux := http.NewServeMux()
	f.svc.Register(mux)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body, _ := json.Marshal(map[string]any{})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/checkpoints/"+cp.ID+"/plan?ws="+f.ws.ID, bytes.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	// Workspace lock must be fully released immediately after disconnect.
	done := make(chan struct{})
	go func() {
		unlock := f.svc.lock(f.ws.ID)
		unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("workspace lock remained held after canceled httpPlan request")
	}
	f.svc.locksMu.Lock()
	remaining := len(f.svc.locks)
	f.svc.locksMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 active workspace locks, got %d", remaining)
	}
}
