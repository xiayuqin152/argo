package install

import (
	"os"
	"path/filepath"
	"testing"
)

// A managed version is pruned on upgrade; callers that outlive this process
// must use the link instead. Once its directory is gone, the path still names
// the managed store and must not be handed to a new Agent.
func TestStablePathUsesTheLinkForManagedVersions(t *testing.T) {
	l := layout(t)
	src := binary(t, "#!/bin/sh\nexit 0\n")
	v1, err := l.Install(src, "v1")
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(v1, "argo")
	if got := StablePath(exe); got != l.Link {
		t.Fatalf("StablePath(%q) = %q, want the link %q", exe, got, l.Link)
	}
	if got := StablePath(l.Link); got != l.Link {
		t.Fatalf("StablePath(link) = %q, want the link", got)
	}
	if _, err := l.Install(src, "v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Install(src, "v3"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(exe); !os.IsNotExist(err) {
		t.Fatalf("v1 still exists after installing v3: %v", err)
	}
	if got := StablePath(exe); got != l.Link {
		t.Fatalf("StablePath(deleted version) = %q, want the link", got)
	}
}

func TestStablePathKeepsUnmanagedExecutables(t *testing.T) {
	layout(t) // private store, empty
	for _, exe := range []string{"/opt/argo/argo", filepath.Join(t.TempDir(), "argo"), "argo"} {
		if got := StablePath(exe); got != exe {
			t.Errorf("StablePath(%q) = %q, want it unchanged", exe, got)
		}
	}
}

// A dangling link is not a usable command; the versioned path is no worse and
// names the binary that is actually running.
func TestStablePathKeepsExeWhenTheLinkIsBroken(t *testing.T) {
	l := layout(t)
	src := binary(t, "#!/bin/sh\nexit 0\n")
	dir, err := l.Install(src, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(l.Link); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "argo")
	if got := StablePath(exe); got != exe {
		t.Fatalf("StablePath with a broken link = %q, want %q", got, exe)
	}
}
