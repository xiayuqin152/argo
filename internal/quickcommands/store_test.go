package quickcommands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"loom/internal/statefile"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "quick-commands.json")
	return OpenAt(path), path
}

func item(name string) Item {
	return Item{Name: name, Kind: KindShell, Command: "echo " + name, AppendEnter: true, CWD: CWD{Kind: CWDProject}, Target: TargetCurrent}
}

func TestCreateListScopes(t *testing.T) {
	s, _ := openTemp(t)
	global, err := s.Create("", item("全局"))
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.Create("p1", item("项目"))
	if err != nil {
		t.Fatal(err)
	}
	if global.ID == "" || project.ID == "" || global.ID == project.ID {
		t.Fatalf("ids: %q %q", global.ID, project.ID)
	}
	g, p, err := s.List("p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 1 || len(p) != 1 || g[0].Name != "全局" || p[0].Name != "项目" {
		t.Fatalf("list: %+v %+v", g, p)
	}
	if g, p, err = s.List(""); err != nil || len(g) != 1 || len(p) != 0 {
		t.Fatalf("global only: %+v %+v %v", g, p, err)
	}
	if _, p, err = s.List("unknown"); err != nil || len(p) != 0 {
		t.Fatalf("unknown project: %+v %v", p, err)
	}
}

func TestUpdateKeepsPositionAndMovesScope(t *testing.T) {
	s, _ := openTemp(t)
	a, _ := s.Create("", item("a"))
	b, _ := s.Create("", item("b"))
	c, _ := s.Create("", item("c"))
	a.Name = "a2"
	if _, err := s.Update(a.ID, "", a); err != nil {
		t.Fatal(err)
	}
	g, _, _ := s.List("")
	if len(g) != 3 || g[0].ID != a.ID || g[1].ID != b.ID || g[2].ID != c.ID || g[0].Name != "a2" {
		t.Fatalf("order after update: %+v", g)
	}
	b.Name = "b moved"
	moved, err := s.Update(b.ID, "p1", b)
	if err != nil {
		t.Fatal(err)
	}
	if moved.ID != b.ID {
		t.Fatalf("move changed id: %+v", moved)
	}
	g, p, _ := s.List("p1")
	if len(g) != 2 || len(p) != 1 || p[0].Name != "b moved" {
		t.Fatalf("after move: %+v %+v", g, p)
	}
	if _, err := s.Update("missing", "", item("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing update: %v", err)
	}
}

func TestDeleteAndReorder(t *testing.T) {
	s, _ := openTemp(t)
	a, _ := s.Create("p1", item("a"))
	b, _ := s.Create("p1", item("b"))
	c, _ := s.Create("p1", item("c"))
	if _, err := s.Delete(b.ID); err != nil {
		t.Fatal(err)
	}
	_, p, _ := s.List("p1")
	if len(p) != 2 || p[0].ID != a.ID || p[1].ID != c.ID {
		t.Fatalf("after delete: %+v", p)
	}
	if err := s.Reorder("p1", []string{c.ID, a.ID}); err != nil {
		t.Fatal(err)
	}
	_, p, _ = s.List("p1")
	if p[0].ID != c.ID || p[1].ID != a.ID {
		t.Fatalf("after reorder: %+v", p)
	}
	if err := s.Reorder("p1", []string{a.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short order: %v", err)
	}
	if err := s.Reorder("p1", []string{a.ID, a.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate order: %v", err)
	}
	if _, err := s.Delete("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing delete: %v", err)
	}
}

func TestConcurrentWritesStayWhole(t *testing.T) {
	s, path := openTemp(t)
	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.Create("p1", item(string(rune('a'+i%26)))); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	_, list, err := s.List("p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != n {
		t.Fatalf("lost writes: %d of %d", len(list), n)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc file
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("invalid JSON after concurrent writes: %v", err)
	}
	if doc.Version != Version || len(doc.Projects["p1"]) != n {
		t.Fatalf("document: %+v", doc)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("state file is not private: %v", info.Mode())
	}
}

// D68: a newer build's file is shown read-only and never replaced; invalid
// JSON is set aside (bytes kept) and the store starts empty.
func TestNewerVersionIsReadOnlyAndBadJSONIsSetAside(t *testing.T) {
	s, path := openTemp(t)
	newer := `{"version":4,"global":[{"id":"x","name":"新版命令","kind":"shell","command":"ls","cwd":{"kind":"project"},"target":"current"}]}`
	if err := os.WriteFile(path, []byte(newer), 0600); err != nil {
		t.Fatal(err)
	}
	if global, _, err := s.List(""); err != nil || len(global) != 1 {
		t.Fatalf("newer: %+v %v", global, err)
	}
	var ro *statefile.ReadOnlyError
	if _, err := s.Create("", Item{Name: "x", Kind: KindShell, Command: "ls", CWD: CWD{Kind: CWDProject}, Target: TargetCurrent}); !errors.As(err, &ro) {
		t.Fatalf("newer overwritten: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != newer {
		t.Fatalf("bytes changed: %q", b)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,`), 0600); err != nil {
		t.Fatal(err)
	}
	if global, _, err := s.List(""); err != nil || len(global) != 0 {
		t.Fatalf("invalid JSON: %+v %v", global, err)
	}
	q, _ := filepath.Glob(path + ".invalid-*")
	if len(q) != 1 {
		t.Fatalf("not set aside: %v", q)
	}
	if b, _ := os.ReadFile(q[0]); string(b) != `{"version":1,` {
		t.Fatalf("bytes changed: %q", b)
	}
}

// A version 1 document (golden sample of what 0.1.0 wrote) is backed up
// byte for byte, then rewritten at the current version with every item
// unchanged (the 1→2 and 2→3 steps are both SameShape).
const v1Sample = `{
  "version": 1,
  "global": [{"id":"g1","name":"跑单测","kind":"shell","command":"make check","appendEnter":true,"cwd":{"kind":"project"},"target":"current"}],
  "projects": {"p1": [{"id":"a1","name":"看日志","kind":"agent","appendEnter":false,"cli":"Claude Code","prompt":"先看最近的错误","cwd":{"kind":"path","path":"/dev/repo/log"},"target":"new"}]}
}
`

func TestUpgradeV1BacksUpFirst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(v1Sample), 0600); err != nil {
		t.Fatal(err)
	}
	// The backup cannot be written: nothing is rewritten, writes are refused.
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	s := OpenAt(path)
	g, p, err := s.List("p1")
	if err != nil || len(g) != 1 || len(p) != 1 {
		t.Fatalf("read-only list: %+v %+v %v", g, p, err)
	}
	if _, err := s.Create("", item("x")); err == nil || s.ReadOnly() == nil {
		t.Fatalf("write without a backup: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != v1Sample {
		t.Fatalf("rewritten without a backup: %s", b)
	}
	// Once the backup can be written the next access upgrades.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("", item("x")); err != nil {
		t.Fatal(err)
	}
	backups, _ := filepath.Glob(path + ".pre-v3-*")
	if len(backups) != 1 {
		t.Fatalf("backups %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != v1Sample {
		t.Fatalf("backup bytes: %s", b)
	}
	var doc file
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &doc); err != nil || doc.Version != Version || len(doc.Global) != 2 || doc.Global[0].Command != "make check" ||
		doc.Projects["p1"][0].Prompt != "先看最近的错误" || doc.Projects["p1"][0].CWD.Path != "/dev/repo/log" {
		t.Fatalf("upgraded: %s %v", b, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("left temporary files: %v", entries)
	}
}

func TestOpenUpgradesAtStart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte(v1Sample), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(s.path); !strings.Contains(string(b), fmt.Sprintf(`"version": %d`, Version)) {
		t.Fatalf("not upgraded at start: %s", b)
	}
}

func TestMessageItemKeepsText(t *testing.T) {
	s, _ := openTemp(t)
	m, err := s.Create("", Item{Name: "自检", Kind: KindMessage, Text: "先跑单测\n再汇报", CWD: CWD{Kind: CWDProject}, Target: TargetCurrent})
	if err != nil {
		t.Fatal(err)
	}
	if g, _, _ := s.List(""); len(g) != 1 || g[0].ID != m.ID || g[0].Text != "先跑单测\n再汇报" {
		t.Fatalf("message item: %+v", g)
	}
}

// FT46-05: an undone delete puts the command back with its id and place.
func TestRestoreKeepsIDAndPlace(t *testing.T) {
	s, _ := openTemp(t)
	a, _ := s.Create("p1", item("a"))
	b, _ := s.Create("p1", item("b"))
	c, _ := s.Create("p1", item("c"))
	if _, err := s.Delete(b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore("p1", 1, b); err != nil {
		t.Fatal(err)
	}
	_, p, _ := s.List("p1")
	if len(p) != 3 || p[0].ID != a.ID || p[1].ID != b.ID || p[2].ID != c.ID || p[1].Command != b.Command {
		t.Fatalf("after restore: %+v", p)
	}
	// A second undo of the same delete, or an id another list holds now.
	if _, err := s.Restore("", 0, b); !errors.Is(err, ErrConflict) {
		t.Fatalf("restore of a live id: %v", err)
	}
	// The index is clamped; an empty list is recreated.
	if _, err := s.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore("p2", 99, a); err != nil {
		t.Fatal(err)
	}
	if _, p, _ = s.List("p2"); len(p) != 1 || p[0].ID != a.ID {
		t.Fatalf("restore into another list: %+v", p)
	}
	if _, err := s.Restore("p1", -3, Item{Name: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("restore without an id: %v", err)
	}
}
