package statefile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"loom/internal/paths"
)

func TestLoadLimitKeepsVersionRulesAndCountsInput(t *testing.T) {
	k := sampleKind()
	k.Lazy, k.InPlace = true, true
	path := filepath.Join(t.TempDir(), "state.json")
	input := `  ["old"]  `
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	want, err := k.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got, n, err := k.LoadLimit(path, int64(len(input)))
	if err != nil || n != int64(len(input)) || !reflect.DeepEqual(got, want) {
		t.Fatalf("bounded version read: %+v %d %v; want %+v", got, n, err, want)
	}
	if b, _ := os.ReadFile(path); string(b) != input {
		t.Fatal("lazy query rewrote input")
	}
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", 10000)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, n, err := k.LoadLimit(path, 100); err == nil || n != 101 {
		t.Fatalf("hard input bound: %d %v", n, err)
	}
	if b, _ := os.ReadFile(path); len(b) != 10000 {
		t.Fatal("oversized input changed")
	}
	if _, _, err := k.LoadLimit(path, 0); err == nil {
		t.Fatal("invalid bound accepted")
	}
}

func TestLoadLimitRejectsNonregularOpenedInode(t *testing.T) {
	k := sampleKind()
	k.Lazy, k.InPlace = true, true
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, n, err := k.LoadLimit(path, 100); !errors.Is(err, paths.ErrNotRegular) || n != 0 {
		t.Fatalf("FIFO accepted: n=%d err=%v", n, err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, n, err := k.LoadLimit(link, 100); err == nil || n != 0 {
		t.Fatalf("symlink followed: n=%d err=%v", n, err)
	}
}
