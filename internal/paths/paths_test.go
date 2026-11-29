package paths

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestConfigDirHonoursExplicitXDG(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	got, err := ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "loom"); got != want {
		t.Fatalf("ConfigDir = %q, want %q", got, want)
	}
}

func TestConfigDirRejectsRelativeXDG(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "relative/config")
	if _, err := ConfigDir(); err == nil {
		t.Fatal("relative XDG_CONFIG_HOME accepted")
	}
}

func TestConfigDirWithoutXDGUsesUserConfigDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	base, err := os.UserConfigDir()
	if err != nil {
		t.Skipf("os.UserConfigDir: %v", err)
	}
	got, err := ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "loom"); got != want {
		t.Fatalf("ConfigDir = %q, want %q", got, want)
	}
}

func TestShortSocketPathUnchanged(t *testing.T) {
	// Darwin's t.TempDir is under /var/folders and can itself exceed
	// sun_path; use a genuinely short /tmp root to test the unchanged branch
	// on both platforms.
	state, err := os.MkdirTemp("/tmp", "loom-short-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	t.Setenv("XDG_STATE_HOME", state)
	original := filepath.Join(state, "loom", "ptyd-v1.sock")
	got, err := ResolveSocketPath(original)
	if err != nil || got != original {
		t.Fatalf("ResolveSocketPath = %q %v, want unchanged %q", got, err, original)
	}
	ensured, err := EnsureSocketPath(original)
	if err != nil || ensured != original {
		t.Fatalf("EnsureSocketPath = %q %v, want unchanged %q", ensured, err, original)
	}
}

func TestLongSocketPathAliasPreservesAddressing(t *testing.T) {
	base := t.TempDir()
	long := filepath.Join(base, strings.Repeat("long-state-segment-", 12))
	if err := os.MkdirAll(long, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", long)
	original := filepath.Join(long, "loom", "control.sock")
	path, err := ResolveSocketPath(original)
	if err != nil {
		t.Fatal(err)
	}
	if len(path) > SocketPathLimit() {
		t.Fatalf("socket path %d > limit %d: %s", len(path), SocketPathLimit(), path)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("ResolveSocketPath created the alias: %v", err)
	}
	if _, err := EnsureSocketPath(original); err != nil {
		t.Fatal(err)
	}
	if err := PrivateSocketDir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	defer ln.Close()
	accepted := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
		accepted <- err
	}()
	// Removing the short alias must not remove the socket; Ensure recreates
	// the alias to the same original parent and a client still connects.
	root := filepath.Dir(path)
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	again, err := EnsureSocketPath(original)
	if err != nil || again != path {
		t.Fatalf("recreated socket path = %q %v, want %q", again, err, path)
	}
	c, err := net.Dial("unix", again)
	if err != nil {
		t.Fatalf("dial after alias recreation: %v", err)
	}
	c.Close()
	if err := <-accepted; err != nil {
		t.Fatalf("accept after alias recreation: %v", err)
	}
}

func TestSocketResolveRejectsUnsafeInput(t *testing.T) {
	for _, original := range []string{"relative.sock", "/tmp/..", "/tmp/" + strings.Repeat("x", maxSocketName+1)} {
		if _, err := ResolveSocketPath(original); err == nil {
			t.Fatalf("accepted socket path %q", original)
		}
	}
}

func TestSocketAliasRefusesTampering(t *testing.T) {
	base := t.TempDir()
	long := filepath.Join(base, strings.Repeat("long-state-segment-", 12))
	if err := os.MkdirAll(long, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", long)
	original := filepath.Join(long, "loom", "control.sock")
	path, err := EnsureSocketPath(original)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(path)
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	wrong := t.TempDir()
	if err := os.Symlink(wrong, root); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureSocketPath(original); err == nil {
		t.Fatal("accepted a socket alias pointing at an unexpected directory")
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureSocketPath(original); err == nil {
		t.Fatal("accepted a directory where the socket alias must be a symlink")
	}
}

func TestSocketAliasConcurrentFirstCall(t *testing.T) {
	base := t.TempDir()
	long := filepath.Join(base, strings.Repeat("long-state-segment-", 12))
	if err := os.MkdirAll(long, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", long)
	original := filepath.Join(long, "loom", "control.sock")
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	pathsSeen := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := EnsureSocketPath(original)
			if err != nil {
				errs <- err
				return
			}
			pathsSeen <- p
		}()
	}
	wg.Wait()
	close(errs)
	close(pathsSeen)
	for err := range errs {
		t.Fatal(err)
	}
	var first string
	for p := range pathsSeen {
		if first == "" {
			first = p
		} else if p != first {
			t.Fatalf("concurrent callers saw %q and %q", first, p)
		}
	}
	if first == "" {
		t.Fatal("no path")
	}
	if _, err := os.Readlink(filepath.Dir(first)); err != nil {
		t.Fatalf("alias is not a symlink: %v", err)
	}
}

func TestSocketPathWithHeadroomShortensNearLimitPath(t *testing.T) {
	// Construct a path that fits SocketPathLimit() directly, yet exceeds
	// SocketPathLimit()-16 so a companion .holder.<8hex>.sock would overflow.
	const headroom = 16
	limit := SocketPathLimit()
	base, err := os.MkdirTemp("/tmp", "loom-hr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	name := "default.sock"
	targetLen := limit - 4 // fits SocketPathLimit(), exceeds limit-16
	padLen := targetLen - len(base) - 1 - len(name) - 1
	if padLen < 1 {
		padLen = 1
	}
	original := filepath.Join(base, strings.Repeat("p", padLen), name)
	if len(original) <= limit-headroom || len(original) > limit {
		t.Fatalf("unexpected test path length %d (limit=%d)", len(original), limit)
	}
	plain, err := ResolveSocketPath(original)
	if err != nil || plain != original {
		t.Fatalf("ResolveSocketPath = %q %v, want unchanged %q", plain, err, original)
	}
	shortened, err := EnsureSocketPathWithHeadroom(original, headroom)
	if err != nil {
		t.Fatalf("EnsureSocketPathWithHeadroom: %v", err)
	}
	t.Cleanup(func() { os.Remove(filepath.Dir(shortened)) })
	if len(shortened) > limit-headroom {
		t.Fatalf("shortened socket %q has length %d > %d", shortened, len(shortened), limit-headroom)
	}
	holder := strings.TrimSuffix(shortened, ".sock") + ".holder.deadbeef.sock"
	if len(holder) > limit {
		t.Fatalf("companion holder socket %q has length %d > %d", holder, len(holder), limit)
	}
}