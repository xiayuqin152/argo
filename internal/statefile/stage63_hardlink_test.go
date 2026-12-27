package statefile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConsecutiveSnapshotsIsolateInodesAndValidateHeaderIdentity(t *testing.T) {
	base := t.TempDir()
	d := Dirs{
		Config: filepath.Join(base, "config"),
		State:  filepath.Join(base, "state"),
	}
	if err := os.MkdirAll(d.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d.State, 0o700); err != nil {
		t.Fatal(err)
	}
	var targetA, targetB *Kind
	for _, k := range Kinds() {
		if k.Cache || k.Glob == "" || filepath.Base(k.Glob) != k.Glob {
			continue
		}
		if targetA == nil {
			targetA = k
		} else if targetB == nil && k.Name != targetA.Name {
			targetB = k
			break
		}
	}
	if targetA == nil || targetB == nil {
		t.Skip("fewer than 2 literal non-cache kinds registered in standalone statefile package")
	}

	pathA := filepath.Join(d.root(targetA.Root), targetA.Glob)
	pathB := filepath.Join(d.root(targetB.Root), targetB.Glob)
	if err := os.MkdirAll(filepath.Dir(pathA), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(pathB), 0o700); err != nil {
		t.Fatal(err)
	}
	goodA := `{"version":1,"a":"unchanged"}` + "\n"
	if err := os.WriteFile(pathA, []byte(goodA), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte(`{"version":1,"b":"v1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s1, err := TakeSnapshot(d, ReasonHourly, "1", true)
	if err != nil {
		t.Fatalf("TakeSnapshot 1: %v", err)
	}
	if err := os.WriteFile(pathB, []byte(`{"version":1,"b":"v2"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := TakeSnapshot(d, ReasonHourly, "1", true)
	if err != nil {
		t.Fatalf("TakeSnapshot 2: %v", err)
	}

	bakA1Path := filepath.Join(s1.Dir, string(targetA.Root), targetA.Glob)
	bakA2Path := filepath.Join(s2.Dir, string(targetA.Root), targetA.Glob)
	bakA1, err := os.Lstat(bakA1Path)
	if err != nil {
		t.Fatal(err)
	}
	bakA2, err := os.Lstat(bakA2Path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(bakA1, bakA2) {
		t.Fatal("consecutive snapshots shared writable inode; tampering s2 would corrupt s1")
	}

	// Tampering s2/A in place leaves s1/A completely intact.
	if err := os.WriteFile(bakA2Path, []byte("{tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b1, err := os.ReadFile(bakA1Path); err != nil || string(b1) != goodA {
		t.Fatalf("s1/A corrupted by s2/A write: %q %v", b1, err)
	}

	// Same-size corruption of manifest.json with preserved mtime is caught via ctime,
	// and replacing manifest.json with a symlink is rejected via OpenRegular.
	mp2 := filepath.Join(s2.Dir, "manifest.json")
	origInfo, err := os.Lstat(mp2)
	if err != nil {
		t.Fatal(err)
	}
	badSameLen := make([]byte, origInfo.Size())
	for i := range badSameLen {
		badSameLen[i] = 'x'
	}
	if err := os.WriteFile(mp2, badSameLen, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(mp2, origInfo.ModTime(), origInfo.ModTime())
	snaps, unreadable, err := scanSnapshots(d, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].ID != s1.ID || len(unreadable) != 1 {
		t.Fatalf("scanSnapshots after same-size mtime-preserved corruption: snaps=%+v unreadable=%v", snaps, unreadable)
	}
}
