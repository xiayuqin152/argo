package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	dir := filepath.Join(out, "fixture", "repo-a")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(filepath.Join(out, "config", "workspaces.json"))
	p, _, err := s.CreateProject("样例项目", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("第二个工作区", p.ID); err != nil {
		t.Fatal(err)
	}
	r := OpenRetiredAt(filepath.Join(out, "config", "retired-tasks.json"))
	if err := r.Add("old-task"); err != nil {
		t.Fatal(err)
	}
}
