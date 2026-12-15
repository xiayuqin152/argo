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

func macRuntimeLayouts(t *testing.T) (public, private Layout) {
	t.Helper()
	home := t.TempDir()
	runtime := filepath.Join(home, "Library", "Application Support", "Argo", "runtime")
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(runtime, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(runtime, "state"))
	public, err := DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	private = public
	private.Link = filepath.Join(runtime, "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(public.Link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary(t, "#!/bin/sh\nexit 0\n"), public.Link); err != nil {
		t.Fatal(err)
	}
	return public, private
}

func TestStablePathUsesMacRuntimeLink(t *testing.T) {
	public, private := macRuntimeLayouts(t)
	exe := filepath.Join(installVersion(t, private, "v1"), "argo")
	for _, saved := range []string{exe, public.Link, public.LegacyLink(), private.Link} {
		if got := StablePath(saved); got != private.Link {
			t.Errorf("StablePath(%q) = %q, want the private link %q", saved, got, private.Link)
		}
	}
	other := target(t, public)
	if got := StablePath(other); got != other {
		t.Fatalf("the unrelated executable moved to %q", got)
	}
}

func TestStablePathMacRuntimeRejectsForeignLinks(t *testing.T) {
	public, private := macRuntimeLayouts(t)
	exe := filepath.Join(installVersion(t, private, "v1"), "argo")
	if err := os.Remove(private.Link); err != nil {
		t.Fatal(err)
	}
	if got := StablePath(exe); got != exe {
		t.Fatalf("without a private link StablePath(%q) = %q", exe, got)
	}
	if err := os.Symlink(public.Link, private.Link); err != nil {
		t.Fatal(err)
	}
	if got := StablePath(exe); got != exe {
		t.Fatalf("with a foreign private link StablePath(%q) = %q", exe, got)
	}
}

func TestStablePathUsesOwnedDefaultLinkWithSiblingXDGDirs(t *testing.T) {
	public, _ := macRuntimeLayouts(t)
	exe := filepath.Join(installVersion(t, public, "v1"), "argo")
	if got := StablePath(exe); got != public.Link {
		t.Fatalf("StablePath(%q) = %q, want the owned default link %q", exe, got, public.Link)
	}
}

func TestStablePathMacRuntimeValidatesTarget(t *testing.T) {
	public, private := macRuntimeLayouts(t)
	exe := filepath.Join(installVersion(t, private, "v1"), "argo")
	rel, err := filepath.Rel(filepath.Dir(private.Link), exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(private.Link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rel, private.Link); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveRecordedPath(public.Link); err != nil || got != private.Link {
		t.Fatalf("relative link into the store: %q %v", got, err)
	}
	if err := os.Chmod(exe, 0600); err != nil {
		t.Fatal(err)
	}
	checkRejected := func() {
		t.Helper()
		for _, saved := range []string{public.Link, private.Link, exe} {
			if got, err := ResolveRecordedPath(saved); err == nil || got != "" {
				t.Errorf("selected unusable runner for %q: %q, %v", saved, got, err)
			}
		}
	}
	checkRejected()
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	checkRejected()
	if err := os.Symlink(public.Link, exe); err != nil {
		t.Fatal(err)
	}
	checkRejected()
}

func TestStablePathKeepsPlainBuildsWithoutAVersionStore(t *testing.T) {
	public, private := macRuntimeLayouts(t)
	if err := os.Remove(public.Link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{public.Link, private.Link} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := ResolveRecordedPath(path); err != nil || got != path {
			t.Errorf("plain build %q changed: %q %v", path, got, err)
		}
	}
}

func TestStablePathPrunedVersionUnderSymlinkedData(t *testing.T) {
	_, private := macRuntimeLayouts(t)
	data := os.Getenv("XDG_DATA_HOME")
	if err := os.MkdirAll(filepath.Dir(data), 0700); err != nil {
		t.Fatal(err)
	}
	realData := filepath.Join(os.Getenv("HOME"), "real-data")
	if err := os.Mkdir(realData, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realData, data); err != nil {
		t.Fatal(err)
	}
	installVersion(t, private, "v3")
	saved := filepath.Join(private.Base, "v1-deadbeef", "argo")
	if got := StablePath(saved); got != private.Link {
		t.Fatalf("pruned version under a data alias resolved to %q, want %q", got, private.Link)
	}
}
