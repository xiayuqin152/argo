package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestSameNameOutsideStoreThroughParent(t *testing.T) {
	l := layout(t)
	installVersion(t, l, "installed")
	dir := filepath.Dir(binary(t, "standalone"))
	if err := os.Symlink(dir, filepath.Join(l.Base, "step")); err != nil {
		t.Fatal(err)
	}
	// Lexically a version path, but step/.. leaves the store.
	rel := "step/../" + filepath.Base(dir) + "/argo"
	path := l.Base + "/" + rel
	alias := filepath.Join(l.Base, "argo")
	if err := os.Symlink(rel, alias); err != nil {
		t.Fatal(err)
	}
	if l.Manages(path) || l.RelocatedPlain(alias, filepath.Join(l.Base, "previous-12345678", "argo")) {
		t.Error("claimed a standalone argo")
	}
	got, err := ResolveRecordedPath(path)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(got); err != nil || string(body) != "standalone" {
		t.Fatalf("redirected standalone argo to %q: %v", body, err)
	}
}

// The public and private links share an image until one is rebuilt.
func TestStablePathThroughPrivateParent(t *testing.T) {
	public := layout(t)
	image := filepath.Join(installVersion(t, public, "v1"), "argo")
	t.Chdir(filepath.Dir(public.Link))
	if err := os.MkdirAll("private/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private/child", "step"); err != nil {
		t.Fatal(err)
	}
	private := Layout{Base: public.Base, Link: "step/../argo"}
	installVersion(t, private, "v1")
	if SameLink(private.Link, public.Link) || !SameLink(private.Link, "private/argo") {
		t.Error("wrong private link identity")
	}
	t.Setenv("PATH", filepath.Dir(public.Link)+"/step/..")
	for _, arg := range []string{private.Link, "step/../argo-cli", "argo", "argo-cli"} {
		got, err := stablePath(image, arg)
		if err != nil || !filepath.IsAbs(got) || !SameLink(got, "private/argo") {
			t.Errorf("wrong callback for %s: %q, %v", arg, got, err)
		}
	}
	if _, err := private.Install(binary(t, "rebuilt"), "v1"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile("private/argo-cli"); err != nil || string(got) != "rebuilt" || target(t, public) != image {
		t.Fatalf("private rebuild: %q, %v, public link %q", got, err, target(t, public))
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
	public, private := macRuntimeLayouts(t)
	two := filepath.Join(installVersion(t, public, "v2"), "argo")
	if got := StablePath(two); got != public.Link {
		t.Fatalf("StablePath(%q) = %q, want the owned default link %q", two, got, public.Link)
	}
	one := filepath.Join(installVersion(t, private, "v1"), "argo")
	custom := filepath.Join(t.TempDir(), "custom-argo")
	t.Chdir(filepath.Dir(custom))
	rel, err := filepath.Rel(filepath.Dir(custom), two)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rel, custom); err != nil {
		t.Fatal(err)
	}
	for exe, want := range map[string]string{
		public.Link: public.Link, private.Link: private.Link, custom: custom,
		one: private.Link, two: public.Link,
	} {
		if got := StablePath(exe); got != want {
			t.Errorf("StablePath(%q) = %q, want %q", exe, got, want)
		}
		if got, err := ResolveRecordedPath(exe); err != nil || got != want {
			t.Errorf("saved %q = %q, %v, want %q", exe, got, err, want)
		}
	}
	if got, err := stablePath(two, "./custom-argo"); err != nil || got != custom {
		t.Fatalf("invocation link lost: %q %v", got, err)
	}
	if got, err := stablePath(one, custom); err != nil || got != private.Link {
		t.Fatalf("unrelated argv[0] selected: %q %v", got, err)
	}
	installVersion(t, private, "v2") // both links now name the same image
	alias := filepath.Join(filepath.Dir(private.Link), "argo-cli")
	if got, err := stablePath(two, alias); err != nil || got != private.Link {
		t.Fatalf("lost private invocation through argo-cli: %q %v", got, err)
	}
}

func TestStablePathUsesExecutableForCurrentUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can execute a file with any execute bit")
	}
	public, l := macRuntimeLayouts(t)
	one := filepath.Join(installVersion(t, l, "v1"), "argo")
	two := filepath.Join(installVersion(t, l, "v2"), "argo")
	if err := os.Chmod(two, 0655); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath(l.Link); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected permission denied, got %v", err)
	}
	if got := StablePath(one); got != one {
		t.Fatalf("selected %q over executable %q", got, one)
	}
	if got, err := ResolveRecordedPath(l.Link); got != "" || err == nil || !strings.Contains(err.Error(), l.Link) {
		t.Fatalf("denied link without an alternative: %q %v", got, err)
	}
	installVersion(t, public, "pinned")
	if got, err := ResolveRecordedPath(one); err != nil || got != one {
		t.Fatalf("borrowed an unrelated link: %q %v", got, err)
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
	if err := os.MkdirAll(public.Base, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveRecordedPath(public.Link); err != nil || got != public.Link {
		t.Fatalf("empty store displaced standalone build: %q %v", got, err)
	}
}

func TestStablePathPrivateRecordsThroughAliases(t *testing.T) {
	public, private := macRuntimeLayouts(t)
	exe := filepath.Join(installVersion(t, private, "v1"), "argo")
	alias := t.TempDir()
	for name, dir := range map[string]string{"home": os.Getenv("HOME"), "state": os.Getenv("XDG_STATE_HOME")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, filepath.Join(alias, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(alias, "state"))
	old := filepath.Join(alias, "home", ".local", "bin", "argo")
	for _, saved := range []string{exe, old, public.LegacyLink()} {
		if got, err := ResolveRecordedPath(saved); err != nil || got != private.Link {
			t.Errorf("private record %q: %q %v", saved, got, err)
		}
	}
	if err := os.Rename(private.Base, private.Base+".archived"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(public.Link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(public.Link, []byte("public"), 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveRecordedPath(old); got != "" || err == nil {
		t.Fatalf("lost private store fell through to %q, %v", got, err)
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
