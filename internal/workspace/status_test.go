package workspace

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestWorkspaceStatusValues(t *testing.T) {
	for _, status := range []string{"", StatusTodo, StatusInProgress, StatusInReview, StatusCompleted} {
		if !ValidStatus(status) {
			t.Errorf("ValidStatus(%q) = false", status)
		}
	}
	for _, status := range []string{"done", "idle", "working", " todo", "todo ", "unknown"} {
		if ValidStatus(status) {
			t.Errorf("ValidStatus(%q) = true", status)
		}
	}
}

func TestSetWorkspaceStatusPersistsWithTheRecord(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "store", "workspaces.json")
	s := OpenAt(path)
	p, w, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.Create("另一个工作区", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.Status != "" {
		t.Fatalf("new workspace status = %q, want unset", w.Status)
	}
	detailsRevision := DetailsRevision(w)
	got, err := s.SetStatus(w.ID, StatusInProgress)
	if err != nil || got.Status != StatusInProgress || got.Updated.Before(w.Updated) {
		t.Fatalf("SetStatus = %+v, %v (before %v)", got, err, w.Updated)
	}
	if DetailsRevision(got) != detailsRevision {
		t.Fatal("manual status invented a workspace-details revision conflict")
	}
	other, err := s.Get(sibling.ID)
	if err != nil || other.Status != "" {
		t.Fatalf("sibling status = %+v, %v", other, err)
	}
	reopened, err := OpenAt(path).Get(w.ID)
	if err != nil || reopened.Status != StatusInProgress {
		t.Fatalf("reopened status = %+v, %v", reopened, err)
	}
	if _, err := s.SetStatus(w.ID, "done"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid status: %v", err)
	}
	unchanged, _ := s.Get(w.ID)
	if unchanged.Status != StatusInProgress {
		t.Fatalf("invalid write changed status to %q", unchanged.Status)
	}
	if _, err := s.SetStatus("missing", StatusTodo); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown workspace: %v", err)
	}

	record, err := s.Get(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(w.ID); err != nil {
		t.Fatal(err)
	}
	restored, err := s.Restore(record)
	if err != nil || restored.Status != StatusInProgress {
		t.Fatalf("restored status = %+v, %v", restored, err)
	}
	cleared, err := s.SetStatus(w.ID, "")
	if err != nil || cleared.Status != "" {
		t.Fatalf("clear status = %+v, %v", cleared, err)
	}
}
