package review

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile/statefiletest"
)

func TestA2NotesUpgradeAndReadBack(t *testing.T) {
	dir := t.TempDir()
	repo := "/work/repo-a"
	path := filepath.Join(dir, RepoKey(repo)+".json")
	raw := statefiletest.Install(t, "state/notes/"+RepoKey(repo)+".json", path)
	n := &Notes{dir: dir, now: time.Now}
	list, err := n.List(repo, "", false)
	if err != nil || len(list) != 1 || list[0].Messages[0].Body != "这里要处理错误" || list[0].Anchor.Selected != "func main() {" || list[0].StartLine != 3 {
		t.Fatalf("read back %+v %v", list, err)
	}
	f, err := n.read(RepoKey(repo))
	if err != nil || f.Viewed["main.go"] != "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391" {
		t.Fatalf("viewed %+v %v", f.Viewed, err)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 1`) {
		t.Fatal("not upgraded")
	}
	if b := statefiletest.Siblings(t, path, ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	if err := n.SetViewed(repo, "b.go", "x"); err != nil {
		t.Fatal(err)
	}
	// One repository's broken file is set aside; the others are untouched.
	other := filepath.Join(dir, RepoKey("/work/other")+".json")
	statefiletest.Write(t, other, []byte(`{"notes":[`))
	if l, err := n.List("/work/other", "", false); err != nil || len(l) != 0 {
		t.Fatalf("broken repo: %v %v", l, err)
	}
	if l, err := n.List(repo, "", false); err != nil || len(l) != 1 {
		t.Fatalf("healthy repo after a broken one: %v %v", l, err)
	}
}
