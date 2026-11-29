package ide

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
	path := filepath.Join(out, "state", "ide-settings.json")
	os.MkdirAll(filepath.Dir(path), 0700)
	m := &Manager{settings: path}
	if err := m.SetConfirmBeforeEdit(true); err != nil {
		t.Fatal(err)
	}
}
