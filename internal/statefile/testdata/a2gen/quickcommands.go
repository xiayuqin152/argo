package quickcommands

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
	s := OpenAt(filepath.Join(out, "state", FileName))
	if _, err := s.Create("", Item{Name: "构建", Kind: KindShell, Command: "make build", AppendEnter: true, CWD: CWD{Kind: CWDProject}, Target: TargetCurrent}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("proj-1", Item{Name: "审阅", Kind: KindAgent, CLI: "claude", Prompt: "看一下改动", CWD: CWD{Kind: CWDPath, Path: "/work/repo-a"}, Target: TargetNew}); err != nil {
		t.Fatal(err)
	}
}
