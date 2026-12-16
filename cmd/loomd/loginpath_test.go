package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/hostenv"
	"loom/internal/loginenv"
	"loom/internal/testisolate"
)

// loginPathFixture is a private HOME whose .profile a real bash runs; the
// test binary answers the snapshot's `_env` (TestMain), so neither the user's
// rc files nor the user's argo read this.
func loginPathFixture(t *testing.T, profile string) (*loginenv.Snapshot, string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &loginenv.Snapshot{Shell: "/bin/bash", Exe: exe, Timeout: 3 * time.Second}, home
}

func waitForPath(t *testing.T, what string, cond func(string) bool) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if p := os.Getenv("PATH"); cond(p) {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: PATH = %q", what, os.Getenv("PATH"))
		}
	}
}

// writeRC replaces a file in one step. The watcher stats the startup files
// and may do so at any moment: a truncate-then-write edit can show it two
// versions, and each one is a login shell the tests count.
func writeRC(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// loginPathShell is an executable stand-in for the user's login shell: it
// counts its runs and exports the PATH kept in $HOME/login-path, so a test
// can tell how many login shells a watcher actually started.
func loginPathShell(t *testing.T, home string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"printf 'run\\n' >> " + shQuote(filepath.Join(home, "shell-runs")) + "\n" +
		"export PATH=\"$(cat " + shQuote(filepath.Join(home, "login-path")) + ")\"\n" +
		"exec " + shQuote(exe) + " _env\n"
	path := filepath.Join(home, "fake-login-shell")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func shellRuns(t *testing.T, home string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, "shell-runs"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run")
}

// loginPathCountingFixture is a private HOME with the counting login shell
// exporting $HOME/login-path and a short MaxAge: a watcher that still reads on
// MaxAge would start many shells in the periods these tests wait through.
func loginPathCountingFixture(t *testing.T) (*loginenv.Snapshot, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", testisolate.Path())
	if err := os.WriteFile(filepath.Join(home, "login-path"), []byte(filepath.Join(home, "one", "bin")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &loginenv.Snapshot{Shell: loginPathShell(t, home), Exe: exe, Timeout: 3 * time.Second, MaxAge: 50 * time.Millisecond}, home
}

// The watcher only stats the startup files: an unchanged rc starts one login
// shell, not one per period or per MaxAge; editing an rc file is read on the
// next period (one run) and the process PATH follows.
func TestLoginPathStatsInsteadOfRunningTheShell(t *testing.T) {
	if isolate(t) {
		return
	}
	snap, home := loginPathCountingFixture(t)
	l := startLoginPathEvery(snap, 10*time.Millisecond)
	defer l.close()
	one, two := filepath.Join(home, "one", "bin"), filepath.Join(home, "two", "bin")
	waitForPath(t, "the first snapshot", func(p string) bool { return strings.HasPrefix(p, one+":") })
	// Several periods and several MaxAges: an unchanged rc runs nothing.
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if n := shellRuns(t, home); n != 1 {
			t.Fatalf("an unchanged rc started %d login shells", n)
		}
	}
	writeRC(t, filepath.Join(home, "login-path"), two)
	writeRC(t, filepath.Join(home, ".profile"), "one\ntwo\n")
	waitForPath(t, "the edited rc", func(p string) bool { return strings.HasPrefix(p, two+":") })
	if n := shellRuns(t, home); n != 2 {
		t.Fatalf("the edited rc started %d login shells, want 2 overall", n)
	}
	time.Sleep(150 * time.Millisecond)
	if n := shellRuns(t, home); n != 2 {
		t.Fatalf("after the refresh: %d login shells", n)
	}
}

// A snapshot the Agent launch (s.LoginEnv) or fetch.ShellEnv takes anyway
// updates the process PATH through OnEnv; the watcher adds no second shell.
// The watcher's periods are driven by hand (check) here: on a timer, a tick
// that lands between the rc edit and the Agent launch takes, or shares, the
// capture this test counts as the Agent's.
func TestLoginPathFollowsSnapshotsTakenByServe(t *testing.T) {
	if isolate(t) {
		return
	}
	snap, home := loginPathCountingFixture(t)
	l := startLoginPathEvery(snap, time.Hour) // only the first period runs by itself
	defer l.close()
	one, two, three := filepath.Join(home, "one", "bin"), filepath.Join(home, "two", "bin"), filepath.Join(home, "three", "bin")
	waitForPath(t, "the first snapshot", func(p string) bool { return strings.HasPrefix(p, one+":") })
	if n := shellRuns(t, home); n != 1 {
		t.Fatalf("start: %d login shells", n)
	}
	// An Agent launch reads the changed rc itself (s.LoginEnv = snap.Get);
	// PATH must follow with no extra shell from the watcher.
	writeRC(t, filepath.Join(home, "login-path"), two)
	writeRC(t, filepath.Join(home, ".profile"), "one\ntwo\n")
	env, err := snap.Get()
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := envPath(env); v != two && !strings.HasPrefix(v, two+":") {
		t.Fatalf("the login snapshot PATH = %q", v)
	}
	if p := os.Getenv("PATH"); !strings.HasPrefix(p, two+":") {
		t.Fatalf("PATH after the Agent's snapshot = %q", p)
	}
	if n := shellRuns(t, home); n != 2 {
		t.Fatalf("the Agent launch ran %d login shells, want 2 overall", n)
	}
	// Past MaxAge, the watcher's period still finds nothing changed.
	time.Sleep(2 * snap.MaxAge)
	l.check()
	if n := shellRuns(t, home); n != 2 {
		t.Fatalf("after the Agent's snapshot a watcher period ran: %d login shells", n)
	}
	// fetch.ShellEnv calls Last, whose background refresh is applied too.
	writeRC(t, filepath.Join(home, "login-path"), three)
	writeRC(t, filepath.Join(home, ".profile"), "one\ntwo\nthree\n")
	snap.Last()
	waitForPath(t, "fetch.ShellEnv's refresh", func(p string) bool { return strings.HasPrefix(p, three+":") })
	if n := shellRuns(t, home); n != 3 {
		t.Fatalf("Last's refresh ran %d login shells, want 3 overall", n)
	}
	l.check()
	if n := shellRuns(t, home); n != 3 {
		t.Fatalf("after Last's refresh a watcher period ran: %d login shells", n)
	}
}

// The login shell's PATH is merged in front of the process's own, without
// duplicates, with the tool directories still the fallback; the CLI detection
// searches the new directory, and a child started afterwards inherits the
// merged PATH.
func TestLoginPathMerge(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("LOOM_CLI_PATH", "") // CLIDirs follows PATH in this test
	sys := testisolate.Path()
	t.Setenv("PATH", sys+":/opt/own")
	snap, home := loginPathFixture(t, "export PATH=\"$HOME/tools/bin:"+sys+"\"\n")
	tools := filepath.Join(home, "tools", "bin")
	if err := os.MkdirAll(tools, 0700); err != nil {
		t.Fatal(err)
	}
	// A neutral wrapper around a public command: the screen reads its content
	// and never runs it.
	if err := os.WriteFile(filepath.Join(tools, "fake-cc"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// What serve's process PATH is when the watcher starts.
	local := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(local, 0700); err != nil {
		t.Fatal(err)
	}
	hostenv.EnsureToolPath()

	l := startLoginPathEvery(snap, 20*time.Millisecond)
	defer l.close()
	want := tools + ":" + sys + ":" + local + ":/opt/own"
	if got := waitForPath(t, "login shell's PATH in front", func(p string) bool { return p == want }); got != want {
		t.Fatalf("PATH = %q, want %q", got, want)
	}
	if dirs := providers.CLIDirs(); len(dirs) == 0 || dirs[0] != tools {
		t.Fatalf("CLIDirs = %q, want %q first", dirs, tools)
	}
	found := false
	for _, c := range providers.ScreenCLIs(providers.CLIDirs()) {
		if c.Command == "fake-cc" {
			found = true
			if c.Source != "wrapper" || c.Hint != "claude" {
				t.Errorf("fake-cc: %+v", c)
			}
		}
	}
	if !found {
		t.Fatalf("fake-cc not detected in %q", providers.CLIDirs())
	}
	if got, err := exec.LookPath("fake-cc"); err != nil || got != filepath.Join(tools, "fake-cc") {
		t.Errorf("LookPath = %q, %v", got, err)
	}
	// A child started by the process (a check, a task) gets this PATH.
	out, err := exec.Command("/bin/sh", "-c", `printf '%s' "$PATH"`).Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != want {
		t.Fatalf("child PATH = %q, want %q", out, want)
	}
}

// The detector's cache follows the process PATH: after the merge a background
// refresh lists the CLI that lives in the rc directory.
func TestLoginPathCLIDetectionFollowsTheMerge(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("LOOM_CLI_PATH", "")
	t.Setenv("PATH", testisolate.Path())
	t.Setenv("SHELL", "/bin/bash")
	snap, home := loginPathFixture(t, "export PATH=\"$HOME/tools/bin:$PATH\"\n")
	tools := filepath.Join(home, "tools", "bin")
	if err := os.MkdirAll(tools, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "fake-cc"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	l := startLoginPathEvery(snap, 20*time.Millisecond)
	defer l.close()
	waitForPath(t, "login shell's PATH in front", func(p string) bool {
		return slices.Contains(filepath.SplitList(p), tools)
	})
	providers.RescanCLIs()
	if !slices.ContainsFunc(providers.DetectedCLIs(), func(c providers.CLI) bool { return c.Command == "fake-cc" }) {
		t.Fatalf("detector still lists only %v", providers.DetectedCLIs())
	}
}

// An rc change reaches the process PATH without a restart: the next snapshot
// refresh rewrites it.
func TestLoginPathFollowsRcChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("PATH", testisolate.Path())
	snap, home := loginPathFixture(t, "export PATH=\"$HOME/one/bin:$PATH\"\n")
	l := startLoginPathEvery(snap, 20*time.Millisecond)
	defer l.close()
	one, two := filepath.Join(home, "one", "bin"), filepath.Join(home, "two", "bin")
	waitForPath(t, "the first rc", func(p string) bool { return strings.HasPrefix(p, one+":") })
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("export PATH=\"$HOME/two/bin:$HOME/one/bin:$PATH\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	waitForPath(t, "the edited rc", func(p string) bool { return strings.HasPrefix(p, two+":"+one+":") })
}

// A login shell that hangs never delays the caller and leaves the process
// PATH alone; once the rc answers, the watcher merges it.
func TestLoginPathDoesNotWaitForAHangingShell(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("PATH", testisolate.Path())
	snap, home := loginPathFixture(t, "sleep 30\n")
	snap.Timeout = 1500 * time.Millisecond
	before := os.Getenv("PATH")
	start := time.Now()
	l := startLoginPathEvery(snap, 20*time.Millisecond)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("starting the watcher took %v", d)
	}
	defer l.close()
	select {
	case <-l.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("hanging shell did not release waiting launches")
	}
	if got := os.Getenv("PATH"); got != before {
		t.Fatalf("PATH after a hanging shell = %q, want %q", got, before)
	}
	writeRC(t, filepath.Join(home, ".profile"), "export PATH=\"$HOME/late/bin:$PATH\"\n")
	waitForPath(t, "the fixed rc", func(p string) bool {
		return strings.HasPrefix(p, filepath.Join(home, "late", "bin")+":")
	})
}

func TestLoginPathFollowsHomeIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	snap, _ := loginPathCountingFixture(t)
	// The same shell and cache can be shared by homes without any rc files.
	link := filepath.Join(t.TempDir(), "home")
	first, next := t.TempDir(), t.TempDir()
	t.Setenv("HOME", first)
	stamp := snap.Stamp()
	t.Setenv("HOME", next)
	if snap.Stamp() == stamp {
		t.Error("another login home reused the previous PATH stamp")
	}
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	if _, err := snap.Get(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(next, link+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link+".new", link); err != nil {
		t.Fatal(err)
	}
	if !snap.Changed() {
		t.Fatal("retargeting HOME kept the old login snapshot")
	}
}

func TestLoginPathDiskCacheSyncSeedAndNoOpApply(t *testing.T) {
	if isolate(t) {
		return
	}
	snap, home := loginPathCountingFixture(t)
	cacheDir := filepath.Join(home, "cache")
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	one := filepath.Join(home, "one", "bin")

	l1 := startLoginPathEvery(snap, time.Hour)
	select {
	case <-l1.ready:
	case <-time.After(5 * time.Second):
		l1.close()
		t.Fatal("login PATH never became ready")
	}
	l1.close()
	if got := os.Getenv("PATH"); !strings.HasPrefix(got, one+":") {
		t.Fatalf("PATH at first capture = %q", got)
	}

	cachePath, err := loginPathCachePath()
	if err != nil {
		t.Fatalf("loginPathCachePath: %v", err)
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("loginpath.json missing: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("loginpath.json perm = %#o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal loginpath.json: %v", err)
	}
	if len(fields) != 3 {
		t.Fatalf("loginpath.json must persist only version/stamp/path, got %v", fields)
	}
	if fields["path"] != one || fields["stamp"] != snap.Stamp() {
		t.Fatalf("unexpected loginpath.json content: %v", fields)
	}

	// Simulate restart: reset PATH to own, start watcher with a fresh Snapshot
	// whose shell blocks briefly; PATH must be seeded synchronously before watch()
	// finishes its background capture.
	own := testisolate.Path()
	t.Setenv("PATH", own)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	snap2 := &loginenv.Snapshot{Shell: snap.Shell, Exe: exe, Timeout: 3 * time.Second}
	l2 := startLoginPathEvery(snap2, time.Hour)
	defer l2.close()
	if l2.ready != nil {
		t.Fatal("valid login PATH cache still waits for the shell")
	}

	// Synchronous seed must already be visible immediately after startLoginPathEvery.
	if got := os.Getenv("PATH"); !strings.HasPrefix(got, one+":") {
		t.Fatalf("PATH not synchronously seeded from loginpath.json: %q", got)
	}

	// Applying the same PATH must be a no-op (does not rewrite PATH or return true).
	if l2.apply([]string{"PATH=" + one, "SECRET_TOKEN=must-not-be-persisted"}) {
		t.Fatal("apply with unchanged PATH returned true, want no-op false")
	}

	// Background snap.Get() still runs once (snapshot was not marked captured).
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, ok := snap2.Peek(); ok {
			break
		}
	}
	if _, ok := snap2.Peek(); !ok {
		t.Fatal("background snap.Get() did not populate snapshot after sync seed")
	}
	// Verify no secrets leaked into loginpath.json.
	raw2, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), "SECRET_TOKEN") {
		t.Fatalf("secret leaked into loginpath.json: %s", string(raw2))
	}

	// Relative XDG_CACHE_HOME must be rejected.
	t.Setenv("XDG_CACHE_HOME", "disabled-relative-cache")
	if p, err := loginPathCachePath(); err == nil {
		t.Fatalf("relative XDG_CACHE_HOME accepted: %q", p)
	}
}
