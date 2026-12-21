package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/fetch"
	"loom/internal/install"
	"loom/internal/logrotate"
	"loom/internal/preflight"
	"loom/internal/procid"
	"loom/internal/server"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
)

const updateCommit = "0123456789abcdef0123456789abcdef01234567"

func updateBuild(v string, n int, commit string) preflight.Target {
	target := localTarget()
	target.Version, target.Build, target.Commit = v, n, commit
	return target
}

func updateScript(t *testing.T, target preflight.Target) []byte {
	t.Helper()
	b, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	return []byte("#!/bin/sh\n[ \"$1 $2\" = 'version --json' ] || exit 7\nprintf '%s\\n' '" + string(b) + "'\n")
}

func updateFile(t *testing.T, target preflight.Target) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "new argo")
	if err := os.WriteFile(path, updateScript(t, target), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func updateJSON(t *testing.T, args ...string) updateResult {
	t.Helper()
	var buf bytes.Buffer
	if err := updateCommand(append(args, "--json"), &buf); err != nil {
		t.Fatal(err)
	}
	var r updateResult
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
		t.Fatalf("update output %q: %v", buf.String(), err)
	}
	return r
}

func requireEmptyHome(t *testing.T, home string) {
	t.Helper()
	if entries, err := os.ReadDir(home); err != nil || len(entries) > 0 {
		t.Fatalf("read-only operation changed HOME: %v, %v", entries, err)
	}
}

func TestUpdateOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	t.Setenv("HTTPS_PROXY", "invalid://no-network")
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	target := updateBuild("1.10.0", 90, updateCommit[:12])
	path := updateFile(t, target)
	t.Chdir(filepath.Dir(path))
	out, err := capture(t, func() error {
		return run([]string{"update", "--check", "--binary", filepath.Base(path), "--json"})
	})
	var check updateResult
	if err != nil || json.Unmarshal([]byte(out), &check) != nil || check.Status != "available" ||
		!check.Available || check.Restarted || check.Target != versionOf(target) || check.Link != l.Link {
		t.Fatalf("check: %s, %v", out, err)
	}
	requireEmptyHome(t, home)
	first := updateJSON(t, "--binary", filepath.Base(path))
	if first.Status != "installed" || first.Restarted || first.Path != filepath.Join(l.Base, "1.10.0-"+check.SHA256[:8], "argo") ||
		!sameFile(l.Link, first.Path) || !sameFile(filepath.Join(home, ".local/bin/argo-cli"), first.Path) {
		t.Fatalf("install: %+v", first)
	}
	for _, name := range []string{"loomd.pid", "supervise/supervisor.pid", "control.sock"} {
		if _, err := os.Lstat(filepath.Join(home, "s/loom", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stopped update touched %s: %v", name, err)
		}
	}
	before, err := os.Lstat(l.Link)
	if err != nil {
		t.Fatal(err)
	}
	current := updateJSON(t, "--binary", path)
	if current.Status != "current" || current.Available || current.Restarted || current.Current != first.Target {
		t.Fatalf("second call: %+v", current)
	}
	after, err := os.Lstat(l.Link)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("no-op replaced link: %v", err)
	}
	d, _ := statefile.DefaultDirs()
	snaps, err := statefile.Snapshots(d)
	if err != nil || len(snaps) != 1 || snaps[0].Reason != statefile.ReasonPreUpgrade {
		t.Fatalf("snapshots: %v, %v", snaps, err)
	}
}

func TestUpdateCancelProbeAndRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	first := updateJSON(t, "--binary", updateFile(t, updateBuild("1.0.1", 1, "one")))
	next := updateBuild("1.0.2", 2, "two")
	path := filepath.Join(t.TempDir(), "candidate")
	t.Setenv("CANDIDATE", path)
	// Block only the first probe of the copy under the install lock.
	script := `#!/bin/sh
if [ "$0" != "$CANDIDATE" ] && [ ! -s "$CANDIDATE.pid" ]; then
    sleep 8 &
    echo $$ $! > "$CANDIDATE.pid"
    wait
fi
`
	if err := os.WriteFile(path, append([]byte(script), updateScript(t, next)...), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := updateArgo(ctx, path, "", false)
		done <- err
	}()
	var pid, child int
	waitFor(t, path+".pid", func(s string) bool {
		_, err := fmt.Sscan(s, &pid, &child)
		return err == nil && pid > 0 && child > 0
	}, "version probe")
	childStart := procid.Start(child)
	if childStart == "" {
		t.Fatal("probe child exited before cancellation")
	}
	start := time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second || !sameFile(first.Link, first.Path) {
		t.Fatalf("canceled probe after %s: %v, original link expected", time.Since(start), err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("probe was not reaped: %v", err)
	}
	waitGoneForTest(t, child, childStart)
	if r := updateJSON(t, "--binary", path); r.Status != "installed" || r.Target != versionOf(next) {
		t.Fatalf("retry: %+v", r)
	}
}

func TestUpdateRelease(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, version, commit string
		build                 int
		checksumFailure       bool
	}{
		{"short commit and plain version", "1.0.90", updateCommit[:12], 90, false},
		{"version mismatch", "1.0.91", updateCommit, 90, false},
		{"commit mismatch", "1.0.90", "123456789abc", 90, false},
		{"ambiguous prefix", "1.0.90", "0", 90, false},
		{"build mismatch", "1.0.90", updateCommit, 89, false},
		{"digest mismatch", "1.0.90", updateCommit, 90, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTestHome(t)
			asset := updateScript(t, updateBuild(tc.version, tc.build, tc.commit))
			digest := fmt.Sprintf("%x", sha256.Sum256(asset))
			manifest := fmt.Sprintf(`{"version":"v1.0.90","build":90,"commit":"%s","sha256":{"%s":"%s"}}`, updateCommit, runtime.GOARCH, digest)
			var downloads int
			old := fetch.Client
			t.Cleanup(func() { fetch.Client = old })
			fetch.Client = func(func(*http.Request) (*url.URL, error)) *http.Client {
				return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var body []byte
					switch req.URL.String() {
					case "https://github.com/xiayuqin152/argo/releases/latest/download/argo-linux.json":
						body = []byte(manifest)
					case "https://github.com/xiayuqin152/argo/releases/download/v1.0.90/argo-linux-" + runtime.GOARCH:
						downloads++
						body = asset
						if tc.checksumFailure {
							body = []byte("corrupt")
						}
					default:
						t.Fatalf("unexpected request: %s", req.URL)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
				})}
			}
			if tc.name == "short commit and plain version" {
				check := updateJSON(t, "--check")
				if !check.Available || check.Target.Commit != updateCommit || downloads != 0 {
					t.Fatalf("check: %+v, downloads=%d", check, downloads)
				}
				requireEmptyHome(t, home)
				dir, err := superviseDir()
				if err != nil {
					t.Fatal(err)
				}
				statefiletest.Write(t, supervise.RolledBackFile(dir), []byte(fmt.Sprintf(`[{"sha256":"%s","reason":"failed release"}]`, digest)))
				for _, check := range []bool{true, false} {
					if _, err := updateArgo(t.Context(), "", "", check); err == nil || !strings.Contains(err.Error(), "failed release") || downloads != 0 {
						t.Fatalf("failed release: %v, downloads=%d", err, downloads)
					}
				}
				if err := supervise.ClearRolledBack(dir); err != nil {
					t.Fatal(err)
				}
			}
			result, err := updateArgo(t.Context(), "", "", false)
			if downloads != 1 {
				t.Fatalf("%d downloads", downloads)
			}
			if dirs, _ := filepath.Glob(filepath.Join(home, "d/loom/bin/.update-*")); len(dirs) > 0 {
				t.Fatalf("temporary download leaked: %v", dirs)
			}
			if tc.name == "short commit and plain version" {
				if err != nil || result.Status != "installed" || !sameFile(result.Link, result.Path) || result.SHA256 != digest {
					t.Fatalf("release: %+v, %v", result, err)
				}
				if again := updateJSON(t); again.Status != "current" || downloads != 1 {
					t.Fatalf("duplicate: %+v, downloads=%d", again, downloads)
				}
				return
			}
			if err == nil || tc.checksumFailure && !errors.Is(err, fetch.ErrChecksum) ||
				!tc.checksumFailure && !strings.Contains(err.Error(), "清单不符") {
				t.Fatalf("identity check: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(home, ".local/bin/argo")); !os.IsNotExist(err) {
				t.Fatalf("refusal touched link: %v", err)
			}
		})
	}
}

func TestUpdateRefusalsKeepLink(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	first := updateJSON(t, "--binary", updateFile(t, updateBuild("1.10.0", 100, "abcdef123456")))
	before, err := os.Lstat(first.Link)
	if err != nil {
		t.Fatal(err)
	}
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		info, err := os.Lstat(first.Link)
		if err != nil || !os.SameFile(before, info) || !sameFile(first.Link, first.Path) {
			t.Fatalf("current version changed on refusal: %v", err)
		}
	}
	for _, tc := range []struct {
		name   string
		target preflight.Target
		want   string
	}{
		{"older build", updateBuild("1.11.0", 99, "new"), "降级"},
		{"older version", updateBuild("v1.9.0", 101, "new"), "降级"},
		{"older git describe", updateBuild("v1.9.0-12-gabcdef0", 101, "new"), "降级"},
		{"older with build metadata", updateBuild("1.9.0+local", 101, "new"), "降级"},
		{"equal build different commit", updateBuild("1.10.0", 100, "new"), "替换"},
		{"equal build different version", updateBuild("1.10.1", 100, "abcdef123456"), "替换"},
		{"unnumbered", updateBuild("1.11.0", 0, "new"), "build"},
		{"missing commit", updateBuild("1.11.0", 101, ""), "commit"},
		{"missing ptyd", preflight.Target{Version: "1.11.0", Build: 101, Commit: "new"}, "ptyd"},
		{"path traversal", updateBuild("../1.11.0", 101, "new"), "版本号"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := updateFile(t, tc.target)
			for _, check := range []bool{true, false} {
				r, err := updateArgo(t.Context(), path, "", check)
				if err == nil || !strings.Contains(err.Error(), tc.want) || r.Status != "" || r.Restarted {
					t.Fatalf("check=%v got %+v, %v, want %s", check, r, err, tc.want)
				}
			}
			assertUnchanged(t)
		})
	}
	path := updateFile(t, updateBuild("1.11.0", 101, "next"))
	t.Run("rollback", func(t *testing.T) {
		sha, _ := install.FileSHA(path)
		dir, _ := superviseDir()
		f := supervise.RolledBackFile(dir)
		t.Cleanup(func() { os.Remove(f) })
		statefiletest.Write(t, f, []byte(fmt.Sprintf(`[{"sha256":"%s","reason":"startup failed"}]`, sha)))
		for _, check := range []bool{true, false} {
			if _, err := updateArgo(t.Context(), path, "", check); err == nil || !strings.Contains(err.Error(), "startup failed") {
				t.Fatalf("rolled-back binary: %v", err)
			}
		}
		statefiletest.Write(t, f, []byte("[corrupt"))
		if _, err := updateArgo(t.Context(), path, "", false); err == nil || !strings.Contains(err.Error(), "rolledback.json") {
			t.Fatalf("corrupt history: %v", err)
		}
		assertUnchanged(t)
	})
	t.Run("snapshot failure", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		d, err := statefile.DefaultDirs()
		if err != nil {
			t.Fatal(err)
		}
		statefiletest.Write(t, d.BackupRoot(), []byte("occupied"))
		if !updateJSON(t, "--check", "--binary", path).Available {
			t.Fatal("check tried to take a snapshot")
		}
		if _, err := updateArgo(t.Context(), path, "", false); err == nil || !strings.Contains(err.Error(), "升级前备份状态失败") {
			t.Fatalf("snapshot failure: %v", err)
		}
		assertUnchanged(t)
	})
	t.Run("state", func(t *testing.T) {
		d, _ := statefile.DefaultDirs()
		newer := statefiletest.WithVersion(t, statefiletest.A2(t, "config/workspaces.json"), 9)
		statefiletest.Write(t, filepath.Join(d.Config, "workspaces.json"), newer)
		for _, check := range []bool{true, false} {
			_, err := updateArgo(t.Context(), path, "", check)
			var pe *preflight.Error
			if !errors.As(err, &pe) || pe.Code != "state" {
				t.Fatalf("state refusal: %v", err)
			}
		}
		assertUnchanged(t)
	})
}

func TestUpdateStoppedLegacyInstall(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	legacy := m.layout.LegacyLink()
	old := filepath.Join(m.version, "loomd")
	m.write(old, string(updateScript(t, updateBuild("1.0.9", 9, "old"))), 0755)
	if _, err := updateArgo(t.Context(), updateFile(t, updateBuild("1.0.8", 8, "earlier")), "", false); err == nil || !strings.Contains(err.Error(), "降级") {
		t.Fatalf("replaced newer legacy install: %v", err)
	}
	if _, err := os.Lstat(m.layout.Link); !os.IsNotExist(err) {
		t.Fatalf("refusal created argo: %v", err)
	}
	m.symlink("loomd", m.layout.Link)
	r := updateJSON(t, "--binary", updateFile(t, updateBuild("1.0.10", 10, "new")))
	if r.Current.Build != 9 || r.Status != "installed" || r.Link != m.layout.Link ||
		!sameFile(r.Path, r.Link) || !sameFile(legacy, old) || m.systemctlCalls() != "" {
		t.Fatalf("wrong stopped migration or autostart touched: %+v", r)
	}
}

func TestUpdateStoppedExplicitLink(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	next := updateBuild("1.0.92", 92, "new")
	target := updateFile(t, next)
	def := updateJSON(t, "--binary", updateFile(t, updateBuild("1.0.93", 93, "other")))
	private := filepath.Join(home, "other bin", "custom")
	old := updateBuild("1.0.89", 89, "old")
	path := updateFile(t, old)
	t.Chdir(home)
	if err := os.MkdirAll("other bin/child", 0700); err != nil {
		t.Fatal(err)
	}
	// Cleaning step/.. before following step would pick both names in HOME.
	for name, dest := range map[string]string{
		"step":              "other bin/child",
		"other bin/release": target,
		"release":           def.Path,
		private:             path,
		"custom":            path,
	} {
		if err := os.Symlink(dest, name); err != nil {
			t.Fatal(err)
		}
	}
	// The final release symlink also counts toward Linux's 40-link limit.
	tooMany := strings.Repeat("step/../../", 40) + "release"
	if err := updateCommand([]string{"--check", "--binary", tooMany, "--json"}, io.Discard); err == nil {
		t.Error("accepted an executable beyond the symlink limit")
	}
	args := []string{"--binary", "step/../release", "--link", home + "/step/../custom"}
	check := updateJSON(t, append(args, "--check")...)
	if check.Status != "available" || check.Link != private || check.Current != versionOf(old) ||
		check.Target != versionOf(next) || !sameFile(private, path) {
		t.Errorf("wrong installation or candidate at check: %+v", check)
	}
	t.Run("running link", func(t *testing.T) {
		const link = "step/../custom"
		if o, err := parseServe([]string{"--daemon", "--link", link}); err != nil || o.link != private {
			t.Errorf("launcher link = %q, want %q: %v", o.link, private, err)
		}
		// An older serve can still report a link relative to its own cwd.
		holdStartingServe(t, "--link", link)
		t.Chdir(t.TempDir())
		if i, err := readUpdateInstance(true, private); err != nil || i.Layout.Link != private {
			t.Errorf("recorded link = %q, want %q: %v", i.Layout.Link, private, err)
		}
		if _, err := readUpdateInstance(true, filepath.Join(home, "custom")); err == nil {
			t.Error("accepted another link to the same binary")
		}
	})
	r := updateJSON(t, args...)
	if r.Status != "installed" || r.Restarted || r.Link != private || r.Target != versionOf(next) ||
		!sameFile(private, r.Path) || !sameFile("custom", path) ||
		!sameFile(filepath.Join(filepath.Dir(private), "argo-cli"), r.Path) || !sameFile(def.Link, def.Path) {
		t.Fatalf("wrong installation after switch: %+v", r)
	}
	repeat := updateJSON(t, "--binary", target, "--link", "other bin/custom")
	if repeat.Status != "current" || repeat.Link != private || repeat.Current != versionOf(next) {
		t.Fatalf("repeat: %+v", repeat)
	}
	broken := filepath.Join(home, "broken")
	if err := os.Symlink("missing", broken); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{filepath.Join(home, "missing"), broken, home, r.Path} {
		for _, check := range []bool{true, false} {
			_, err := updateArgo(t.Context(), def.Path, invalid, check)
			if err == nil || !strings.Contains(err.Error(), "--link") || !strings.Contains(err.Error(), invalid) {
				t.Fatalf("invalid link %q (check=%v): %v", invalid, check, err)
			}
		}
	}
	if info, err := os.Lstat(r.Path); err != nil || !info.Mode().IsRegular() || !sameFile(private, r.Path) {
		t.Fatalf("replaced the stored version: %v", err)
	}
}

func TestStoppedUpdatePreservesIndependentPublicNames(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	public := updateJSON(t, "--binary", updateFile(t, updateBuild("1.0.93", 93, "public")))
	dir := filepath.Dir(public.Link)
	cli := filepath.Join(dir, "argo-cli")
	legacy := filepath.Join(dir, "loomd")
	custom := filepath.Join(dir, "custom")
	old := updateFile(t, updateBuild("1.0.9", 9, "old"))
	next := updateFile(t, updateBuild("1.0.92", 92, "private"))
	for _, link := range []string{custom, legacy} {
		if err := os.Symlink(old, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{legacy, cli} {
		for _, check := range []bool{true, false} {
			if _, err := updateArgo(t.Context(), next, link, check); err == nil || !strings.Contains(err.Error(), "--link") {
				t.Fatalf("accepted conflicting --link %s (check=%v): %v", link, check, err)
			}
		}
	}
	r := updateJSON(t, "--binary", next, "--link", custom)
	if r.Status != "installed" || !sameFile(custom, r.Path) || !sameFile(legacy, old) ||
		!sameFile(public.Link, public.Path) || !sameFile(cli, public.Path) {
		t.Fatalf("private update changed an independent link: %+v", r)
	}
}

func TestUpdateBeforeSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	first := updateJSON(t, "--binary", updateFile(t, updateBuild("1.0.1", 1, "one")))
	i, err := inspectUpdateInstance()
	if err != nil {
		t.Fatal(err)
	}
	next := updateBuild("1.0.2", 2, "two")
	path := updateFile(t, next)
	sha, _ := install.FileSHA(path)
	r := updateRequest{Instance: i, Binary: path, Target: versionOf(next), SHA256: sha}
	mismatch := r
	mismatch.Target.Commit = "different"
	if _, err := mismatch.install(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "commit 不符") || !sameFile(first.Link, first.Path) {
		t.Fatalf("accepted unchecked binary identity: %v", err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"relative", fifo} {
		bad := r
		bad.Binary = invalid
		if _, err := bad.install(t.Context(), nil); err == nil || !sameFile(first.Link, first.Path) {
			t.Fatalf("accepted invalid control source %q: %v", invalid, err)
		}
	}
	lost := errors.New("lost ack")
	if _, err := r.install(t.Context(), func(exe string) error {
		if !sameFile(first.Link, first.Path) || sameFile(first.Link, exe) {
			t.Fatal("switched before ACK")
		}
		return lost
	}); !errors.Is(err, lost) || !sameFile(first.Link, first.Path) {
		t.Fatalf("lost ACK: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := r.install(ctx, func(string) error {
		cancel()
		return nil
	}); !errors.Is(err, context.Canceled) || !sameFile(first.Link, first.Path) {
		t.Fatalf("canceled at ACK: %v", err)
	}
	if _, err := r.install(t.Context(), func(string) error {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		return nil
	}); err == nil || !strings.Contains(err.Error(), "实例已改变") || !sameFile(first.Link, first.Path) {
		t.Fatalf("instance changed at ACK: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Dir(i.Dirs.State))
	changed := r
	changed.Instance.PID = os.Getpid()
	b, _ := json.Marshal(changed)
	upgraded := make(chan struct{}, 1)
	guard := new(atomic.Bool)
	if _, err := updateHandler(supervisorInfo{pid: 123}, guard, upgraded)(t.Context(), control.Request{Params: b}); err == nil || guard.Load() || len(upgraded) != 0 {
		t.Fatalf("foreign request accepted: %v", err)
	}
	newer := updateJSON(t, "--binary", updateFile(t, updateBuild("1.0.3", 3, "three")))
	if _, err := r.install(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "降级") || !sameFile(first.Link, newer.Path) {
		t.Fatalf("stale request replaced new installation: %v", err)
	}
}

func TestUpdateMatchesPinnedState(t *testing.T) {
	home := setupTestHome(t)
	alias := filepath.Join(home, "state-alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(alias, "s"))
	request, err := inspectUpdateInstance()
	if err != nil {
		t.Fatal(err)
	}
	if err := pinStateHome(); err != nil {
		t.Fatal(err)
	}
	pinned, err := inspectUpdateInstance()
	if err != nil || pinned.Dirs.State == request.Dirs.State || !pinned.matches(request) {
		t.Fatalf("same state via alias: %+v, %+v, %v", request, pinned, err)
	}
	stale := request
	stale.Start = "stale"
	if pinned.matches(stale) {
		t.Fatal("alias hid a changed start token")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(request.Dirs.State, 0700); err != nil {
		t.Fatal(err)
	}
	if pinned.matches(request) {
		t.Fatal("accepted a different state root at the old path")
	}
}

func TestUpdatePublicationFollowsSupervisor(t *testing.T) {
	for _, tc := range []struct {
		name, parent, stage string
		want                supervisorInfo
	}{
		{"foreground", "", "", supervisorInfo{}},
		{"old argo supervisor", "123", "", supervisorInfo{pid: 123}},
		{"inherited marker", "123", "122", supervisorInfo{pid: 123}},
		{"staging supervisor", "123", "123", supervisorInfo{pid: 123, stageUpdates: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(supervise.EnvSupervised, tc.parent)
			t.Setenv(supervise.EnvStageUpdate, tc.stage)
			if got := supervisedBy(); got != tc.want {
				t.Fatalf("supervisor = %+v, want %+v", got, tc.want)
			}
			for _, key := range []string{supervise.EnvSupervised, supervise.EnvStageUpdate} {
				if _, ok := os.LookupEnv(key); ok {
					t.Fatalf("child environment retained %s", key)
				}
			}
		})
	}
}

func TestUpdateRefusesUnverifiedLiveProcesses(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	target := updateFile(t, updateBuild("1.0.2", 2, "two"))
	i, _ := inspectUpdateInstance()
	for _, file := range []string{filepath.Join(i.Dirs.State, "loomd.pid"), supervise.PIDFile(i.superviseDir())} {
		t.Run(filepath.Base(file), func(t *testing.T) {
			statefiletest.Write(t, file, []byte("123"))
			lock, err := os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			for _, check := range []bool{true, false} {
				for _, link := range []string{"", target} {
					if _, err := updateArgo(t.Context(), target, link, check); err == nil || !strings.Contains(err.Error(), "看护") {
						t.Fatalf("unverified live service (link=%q, check=%v): %v", link, check, err)
					}
				}
			}
			if _, err := os.Lstat(i.Layout.Link); !os.IsNotExist(err) {
				t.Fatalf("link changed: %v", err)
			}
		})
	}
	if r := updateJSON(t, "--binary", target); r.Status != "installed" {
		t.Fatalf("stale unlocked records: %+v", r)
	}
}

func TestUpdateDoesNotAssumeRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	i, _ := inspectUpdateInstance()
	i.PID = 123
	r := updateRequest{Instance: i}
	now := time.Now().UTC()
	const exe = "/fixture/argo"
	var records bytes.Buffer
	for _, e := range []supervise.Event{
		{Kind: supervise.KindUpgrade, Exe: exe, Time: now.Add(-time.Second), PID: i.PID},
		{Kind: supervise.KindUpgraded, Exe: exe, Time: now.Add(-time.Second), PID: 321},
		{Kind: supervise.KindUpgrade, Exe: exe, Time: now, PID: 111},
		{Kind: supervise.KindUpgraded, Exe: exe, Time: now, PID: 222},
		{Kind: supervise.KindUpgradeRefused, Exe: exe, Time: now, PID: 111},
		{Kind: supervise.KindRollback, Exe: exe, Time: now, PID: 222},
		{Kind: supervise.KindUpgrade, Exe: exe, Time: now, PID: i.PID},
		{Kind: supervise.KindUpgraded, Exe: "/other/argo", Time: now, PID: 333},
	} {
		if err := json.NewEncoder(&records).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	statefiletest.Write(t, supervise.EventsFile(i.superviseDir()), records.Bytes())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.waitUpgrade(ctx, now, exe); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected success at handoff: %v", err)
	}
	if err := json.NewEncoder(&records).Encode(supervise.Event{Kind: supervise.KindUpgraded, Exe: exe, Time: now, PID: 333}); err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, supervise.EventsFile(i.superviseDir()), records.Bytes())
	if err := r.waitUpgrade(ctx, now, exe); err == nil || !strings.Contains(err.Error(), "实例或安装链接") {
		t.Fatalf("reported success with no verified replacement process: %v", err)
	}
	const failure = "回滚失败，旧版本已被清理"
	for _, e := range []supervise.Event{
		{Kind: supervise.KindUpgrade, Exe: exe, Time: now, PID: i.PID},
		{Kind: supervise.KindCrash, Exe: exe, Time: now, Message: failure},
	} {
		if err := json.NewEncoder(&records).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	statefiletest.Write(t, supervise.EventsFile(i.superviseDir()), records.Bytes())
	if err := r.waitUpgrade(ctx, now, exe); err == nil || err.Error() != failure {
		t.Fatalf("lost the supervisor's startup failure: %v", err)
	}
}

func TestUpdateCLIUsageAndTaskCap(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	for _, args := range [][]string{{"--force"}, {"--binary", ""}, {"--binary"}, {"--link", ""}, {"--link"}, {"positional"}} {
		if err := updateCommand(args, io.Discard); commandExitCode(err) != 2 {
			t.Fatalf("args %q: %v", args, err)
		}
	}
	path := updateFile(t, updateBuild("1.0.1", 1, "one"))
	t.Setenv("PATH", filepath.Dir(path)+":"+os.Getenv("PATH"))
	if err := updateCommand([]string{"--check", "--binary", filepath.Base(path)}, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolved through PATH: %v", err)
	}
	requireEmptyHome(t, home)
	s := new(server.Server)
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: updateMethod}); err != nil {
		t.Fatalf("local user: %v", err)
	}
	writeTeamTask(t, providers.TaskMeta{ID: "limited", Autonomy: providers.AutonomyReadonly, Status: providers.TaskRunning, Created: time.Now()})
	t.Setenv("LOOM_TASK_ID", "limited")
	if err := updateCommand([]string{"--binary", path}, io.Discard); err == nil || !strings.Contains(err.Error(), "无权") {
		t.Fatalf("limited task: %v", err)
	}
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: updateMethod, Task: "limited"}); err == nil || !strings.Contains(err.Error(), updateMethod) {
		t.Fatalf("limited task bypassed the control gate: %v", err)
	}
}

func TestUpdateAndHCOperatorGateInteractiveAgentAndCorruptTask(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	t.Setenv("LOOM_TASK_ID", "")
	t.Setenv("LOOM_RUN_ID", "")

	// Clean home: strictly read-only, creates nothing and reports no warnings.
	if err := requireOperatorCLI("argo update", false, ""); err != nil {
		t.Fatalf("clean unaffiliated caller: %v", err)
	}
	requireEmptyHome(t, home)

	// Unrelated corrupt task record must not block an unaffiliated user terminal.
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	corruptDir := filepath.Join(tasksDir, "unrelated-corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireOperatorCLI("argo hc restart", false, ""); err != nil {
		t.Fatalf("unaffiliated caller blocked by unrelated corrupt task: %v", err)
	}

	// Claiming the corrupt task fails closed.
	t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
	if err := requireOperatorCLI("argo update", false, ""); err == nil {
		t.Fatal("claimed corrupt LOOM_TASK_ID must fail closed")
	}
	t.Setenv("LOOM_TASK_ID", "")

	writeInteractiveRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: home,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			rt := model.Runtime{PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now()}
			if err := store.Write(id, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeRun := func(id string) {
		if d, err := store.Dir(id); err == nil {
			_ = os.RemoveAll(d)
		}
	}

	// Sentinel --binary that creates a marker file if executed by probeUpdate.
	marker := filepath.Join(t.TempDir(), "probe-ran")
	sentinel := filepath.Join(t.TempDir(), "sentinel-argo")
	if err := os.WriteFile(sentinel, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Restricted interactive Agents (readonly, workspace, workspace-shell) must be
	// refused before probeUpdate executes --binary and before hc restart/update touch herdr-core.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		runID := "agent-" + level
		writeInteractiveRun(runID, level, os.Getpid())

		wantPrefix := "Agent " + runID + "（自主级别 " + level + "）无权执行 "
		if err := updateCommand([]string{"--binary", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), wantPrefix+"argo update") {
			removeRun(runID)
			t.Fatalf("updateCommand under interactive Agent %s: %v", level, err)
		}
		if err := updateCommand([]string{"--check", "--binary", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), wantPrefix+"argo update") {
			removeRun(runID)
			t.Fatalf("updateCommand --check --binary under interactive Agent %s: %v", level, err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			removeRun(runID)
			t.Fatalf("probeUpdate executed --binary under restricted interactive Agent %s", level)
		}
		if err := hcRestartCommand(nil, io.Discard); err == nil || !strings.Contains(err.Error(), wantPrefix+"argo hc restart") {
			removeRun(runID)
			t.Fatalf("hcRestartCommand under interactive Agent %s: %v", level, err)
		}
		if err := hcUpdateCommand([]string{"--from", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), wantPrefix+"argo hc update") {
			removeRun(runID)
			t.Fatalf("hcUpdateCommand under interactive Agent %s: %v", level, err)
		}
		removeRun(runID)
	}

	// Full-autonomy interactive Agent is ALSO refused by operator gate on argo update / hc update / hc restart.
	writeInteractiveRun("agent-full", providers.AutonomyFull, os.Getpid())
	defer removeRun("agent-full")
	if err := updateCommand([]string{"--binary", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), "Agent agent-full 不能直接执行 argo update") || !strings.Contains(err.Error(), "POST /api/runtime/argo/update") {
		t.Fatalf("full interactive Agent updateCommand = %v", err)
	}
	if err := updateCommand([]string{"--check", "--binary", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), "Agent agent-full 不能直接执行 argo update") {
		t.Fatalf("full interactive Agent updateCommand --check --binary = %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("probeUpdate executed --binary under full interactive Agent")
	}
	if err := hcUpdateCommand([]string{"--from", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), "Agent agent-full 不能直接执行 argo hc update") || !strings.Contains(err.Error(), "POST /api/runtime/herdr-core/update") {
		t.Fatalf("full interactive Agent hcUpdateCommand = %v", err)
	}
	if err := hcRestartCommand(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "Agent agent-full 不能直接执行 argo hc restart") {
		t.Fatalf("full interactive Agent hcRestartCommand = %v", err)
	}
	removeRun("agent-full")

	// Restricted background task keeps "后台任务 <id>（自主级别 <level>）无权执行 <action>".
	writeTeamTask(t, providers.TaskMeta{ID: "bg-limited", Autonomy: providers.AutonomyShell, Status: providers.TaskRunning, Created: time.Now()})
	t.Setenv("LOOM_TASK_ID", "bg-limited")
	if err := hcUpdateCommand([]string{"--from", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), "后台任务 bg-limited（自主级别 workspace-shell）无权执行 argo hc update") {
		t.Fatalf("restricted background task error = %v", err)
	}

	// Full-autonomy background task is ALSO refused by operator gate on argo update / hc update / hc restart.
	writeTeamTask(t, providers.TaskMeta{ID: "bg-full", Autonomy: providers.AutonomyFull, Status: providers.TaskRunning, Created: time.Now()})
	t.Setenv("LOOM_TASK_ID", "bg-full")
	if err := updateCommand([]string{"--binary", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), "后台任务 bg-full 不能直接执行 argo update") {
		t.Fatalf("full background task updateCommand = %v", err)
	}
	if err := hcUpdateCommand([]string{"--from", sentinel}, io.Discard); err == nil || !strings.Contains(err.Error(), "后台任务 bg-full 不能直接执行 argo hc update") {
		t.Fatalf("full background task hcUpdateCommand = %v", err)
	}
	if err := hcRestartCommand(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "后台任务 bg-full 不能直接执行 argo hc restart") {
		t.Fatalf("full background task hcRestartCommand = %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("probeUpdate executed --binary under full background task")
	}
}

// Run the real supervisor and its child-exit protocol without a listener.
// Both children publish readiness by file. Only a healthy handover may
// keep the staged link when the supervisor shuts down.
func TestUpdateSupervisorRollback(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name string
		exit int
		want string
	}{
		{"healthy", supervise.ExitUpgrade, ""},
		{"startup failure", supervise.ExitUpgrade, "已回滚"},
		{"plain rollback", supervise.ExitUpgrade, "已回滚"},
		{"modified copy", supervise.ExitUpgrade, "sha256 不符"},
		{"preflight refusal", supervise.ExitUpgrade, "读不了这台机器上现有的状态"},
		{"ordinary exit", 1, "交接前退出"},
		{"clean exit", 0, "交接前退出"},
		{"concurrent install", supervise.ExitUpgrade, "安装已改变"},
		{"cancel before ready", supervise.ExitUpgrade, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTestHome(t)
			ready := filepath.Join(home, "ready")
			trigger := filepath.Join(home, "upgrade")
			previous := filepath.Join(home, "previous argo")
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = serve ]; then
  touch %q
  while [ ! -f %q ]; do sleep 0.02; done
  rm %q %q
  exit %d
fi
`, ready, trigger, trigger, ready, tc.exit)
			oldScript := append([]byte(script), updateScript(t, updateBuild("1.0.1", 1, "old"))...)
			if err := os.WriteFile(previous, oldScript, 0700); err != nil {
				t.Fatal(err)
			}
			old := updateJSON(t, "--binary", previous)
			i, err := inspectUpdateInstance()
			if err != nil {
				t.Fatal(err)
			}
			rollbackPath := old.Path
			if tc.name == "plain rollback" {
				if err := os.Remove(old.Link); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(old.Link, oldScript, 0700); err != nil {
					t.Fatal(err)
				}
				old.Path = old.Link
				rollbackPath = filepath.Join(i.Layout.Base, "previous-"+old.SHA256[:8], "argo")
			}
			log, err := logrotate.Open(filepath.Join(home, "supervise.log"), logrotate.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			done := make(chan struct{})
			var supervisorErr error
			reports := make(chan supervise.Status, 3)
			started := time.Now()
			stopDuringStart := tc.name == "cancel before ready"
			go func() {
				defer close(done)
				supervisorErr = supervise.Run(ctx, supervise.Options{
					Exe: old.Path, Args: []string{"serve"}, StateDir: i.superviseDir(), Link: old.Link, Log: log,
					BackoffMin: 20 * time.Millisecond,
					Health: func(context.Context, int) error {
						if stopDuringStart && !sameFile(old.Link, old.Path) {
							cancel()
						}
						_, err := os.Stat(ready)
						return err
					},
					Preflight:      handoverPreflight,
					BeforeRollback: rollbackPutBack,
					Report:         func(_ context.Context, st supervise.Status) error { reports <- st; return nil },
				})
			}()
			defer func() {
				cancel()
				<-done
				if supervisorErr != nil {
					t.Error(supervisorErr)
				}
			}()
			report := func() supervise.Status {
				t.Helper()
				select {
				case s := <-reports:
					return s
				case <-ctx.Done():
					t.Fatalf("supervisor: %s", statefiletest.Read(t, log.Path()))
					return supervise.Status{}
				}
			}
			initial := report()
			target := updateBuild("1.0.2", 2, "candidate")
			path := filepath.Join(home, "candidate argo")
			candidate := updateScript(t, target)
			if stopDuringStart || tc.name == "healthy" {
				var mark string
				if !stopDuringStart {
					mark = fmt.Sprintf("touch %q; ", ready)
				}
				script := "#!/bin/sh\nif [ \"$1\" = serve ]; then " + mark + "exec sleep 30; fi\n"
				candidate = append([]byte(script), candidate...)
			}
			if err := os.WriteFile(path, candidate, 0700); err != nil {
				t.Fatal(err)
			}
			sha, err := install.FileSHA(path)
			if err != nil {
				t.Fatal(err)
			}
			req := updateRequest{Instance: i, Binary: path, Target: versionOf(target), SHA256: sha}
			req.Instance.PID, req.Instance.Exe = initial.Serve, old.Path
			wantLink := old.Path
			exe, err := req.stage(ctx, func(exe string) error {
				if tc.name == "concurrent install" {
					// Simulate a link change while waiting for the ACK.
					wantLink = updateFile(t, updateBuild("1.0.3", 3, "other"))
					_, err := i.Layout.Switch(wantLink)
					return err
				}
				return handoverPreflight(exe, "")
			})
			if err != nil {
				t.Fatal(err)
			}
			if !sameFile(old.Link, wantLink) {
				t.Fatal("published the candidate before ExitUpgrade")
			}
			switch tc.name {
			case "modified copy":
				if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
			case "preflight refusal":
				// A write during drain invalidates the earlier preflight.
				ws := filepath.Join(i.Dirs.Config, "workspaces.json")
				newer := statefiletest.WithVersion(t, statefiletest.A2(t, "config/workspaces.json"), 9)
				statefiletest.Write(t, ws, newer)
				defer func() {
					if !bytes.Equal(statefiletest.Read(t, ws), newer) {
						t.Error("handover refusal changed the newer state")
					}
				}()
			}
			statefiletest.Write(t, trigger, nil)
			switch tc.name {
			case "healthy":
				st := report()
				if st.Exe != exe || st.Serve == initial.Serve || len(st.Events) != 2 ||
					st.Events[0].Kind != supervise.KindUpgrade || st.Events[0].PID != initial.Serve ||
					st.Events[1].Kind != supervise.KindUpgraded || st.Events[1].PID != st.Serve {
					t.Fatalf("wrong handover: %+v", st)
				}
				wantLink = exe
				cancel()
				<-done
			case "cancel before ready":
				<-done
				if ctx.Err() != context.Canceled {
					t.Fatalf("canceling supervisor: %v", ctx.Err())
				}
			default:
				st := report()
				if tc.name == "plain rollback" {
					wantLink = rollbackPath
				}
				if st.Exe != rollbackPath || st.Serve == initial.Serve {
					t.Fatalf("old service was not restored: %+v", st)
				}
				if err := req.waitUpgrade(ctx, started, exe); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("handover result: %v, want %q", err, tc.want)
				}
			}
			if !sameFile(old.Link, wantLink) || !sameFile(filepath.Join(filepath.Dir(old.Link), "argo-cli"), wantLink) {
				t.Fatalf("installation no longer resolves to %s", wantLink)
			}
			if _, err := os.Stat(supervise.UpgradeFile(i.superviseDir())); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unconsumed handover: %v", err)
			}
			if blocked := i.rejectRolledBack(sha) != nil; blocked != (tc.want == "已回滚") {
				t.Fatalf("candidate SHA blocked=%v", blocked)
			}
		})
	}
}
