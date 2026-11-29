package review

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	n := &Notes{dir: filepath.Join(out, "state", "notes"), now: time.Now}
	repo := "/work/repo-a"
	if _, err := n.Create(repo, NewNote{Path: "main.go", Side: SideNew, StartLine: 3, EndLine: 4,
		Anchor: Anchor{Before: []string{"package main"}, Selected: "func main() {", After: []string{"}"}}, Body: "这里要处理错误"}, "user", ""); err != nil {
		t.Fatal(err)
	}
	if err := n.SetViewed(repo, "main.go", "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"); err != nil {
		t.Fatal(err)
	}
}
