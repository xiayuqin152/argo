package ptyd

import (
	"os"
	"path/filepath"
	"testing"
)

// A short existing Linux/Darwin state root keeps the exact old socket path
// and manifest location; no global sockets/ move is allowed.
func TestSocketPathKeepsShortPathAndManifest(t *testing.T) {
	state, err := os.MkdirTemp("/tmp", "loom-ptyd-short-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	t.Setenv("XDG_STATE_HOME", state)
	got, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(state, "loom", SocketName)
	if got != want {
		t.Fatalf("SocketPath = %q, want unchanged %q", got, want)
	}
	paths := PathsFor(got)
	if paths.Manifest != filepath.Join(state, "loom", "ptyd-v1-terminals.json") {
		t.Fatalf("manifest moved to %q", paths.Manifest)
	}
}
