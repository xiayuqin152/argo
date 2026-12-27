package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/preflight"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
)

func privateDirs(t *testing.T) statefile.Dirs {
	t.Helper()
	base := t.TempDir()
	for key, dir := range map[string]string{"HOME": "home", "XDG_STATE_HOME": "state", "XDG_DATA_HOME": "data", "XDG_CONFIG_HOME": "config"} {
		t.Setenv(key, filepath.Join(base, dir))
		if err := os.MkdirAll(filepath.Join(base, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	d, err := statefile.DefaultDirs()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Every A2 sample belongs to a registered kind of this build: nothing the
// A2 build wrote is left out of the backups and the preflight.
func TestEveryA2StateFileIsRegistered(t *testing.T) {
	root := filepath.Join("..", "..", "internal", "statefile", "testdata", "a2")
	var missing []string
	filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		top, rest, _ := strings.Cut(filepath.ToSlash(rel), "/")
		for _, k := range statefile.Kinds() {
			if ok, _ := filepath.Match(k.Glob, rest); ok && string(k.Root) == top && !k.Cache {
				return nil
			}
		}
		switch rest {
		case "sessions/20261104-100000-a1b2c3d4/binding.json":
			return nil // rewritten by the native CLI hooks; see the report
		case "ide-settings.json":
			return nil // BG202-01: the setting is gone, nothing reads the file (internal/ide TestA2ConfirmSettingFileIsLeftAlone)
		}
		missing = append(missing, rel)
		return nil
	})
	if len(missing) > 0 {
		t.Fatalf("A2 state files without a kind: %v", missing)
	}
}

func TestStateBackupAndRestoreOneClass(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	ws := filepath.Join(d.Config, "workspaces.json")
	raw := statefiletest.Install(t, "config/workspaces.json", ws)
	notify := filepath.Join(d.Config, "notify.json")
	statefiletest.Install(t, "config/notify.json", notify)
	var out bytes.Buffer
	if err := stateCommand([]string{"backup"}, &out); err != nil || !strings.Contains(out.String(), "已备份") {
		t.Fatalf("backup: %v %s", err, out.String())
	}
	statefiletest.Write(t, ws, []byte(`{"version":3,"projects":[],"workspaces":[]}`))
	statefiletest.Write(t, notify, []byte(`{"version":1,"targets":[]}`))
	out.Reset()
	if err := stateCommand([]string{"restore", "workspaces"}, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(statefiletest.Read(t, ws), raw) {
		t.Fatal("workspaces not restored")
	}
	if string(statefiletest.Read(t, notify)) != `{"version":1,"targets":[]}` {
		t.Fatal("restoring workspaces touched notify")
	}
	if !strings.Contains(out.String(), "要撤销：argo state restore workspaces --at ") {
		t.Fatalf("no undo hint: %s", out.String())
	}
	out.Reset()
	if err := stateCommand([]string{"list"}, &out); err != nil || !strings.Contains(out.String(), "pre-restore") || !strings.Contains(out.String(), "manual") || !strings.Contains(out.String(), "workspaces") {
		t.Fatalf("list: %v %s", err, out.String())
	}
	if err := stateCommand([]string{"restore", "no-such"}, &out); err == nil || !strings.Contains(err.Error(), "workspaces") {
		t.Fatalf("unknown class: %v", err)
	}
	if err := stateCommand([]string{"restore", "workspaces", "--at", "2001-01-01 00:00"}, &out); err == nil {
		t.Fatal("restored from a backup newer than --at")
	}
	if err := stateCommand([]string{"restore", "workspaces", "--at", "yesterday-ish"}, &out); err == nil || commandExitCode(err) != 2 {
		t.Fatalf("bad --at: %v", err)
	}
}

func TestStateRestoreRefusesWhileServeRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	lock, err := lockPID(1)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := stateCommand([]string{"restore", "workspaces"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "argo stop") {
		t.Fatalf("restore under a running serve: %v", err)
	}
}

func TestStateRestoreRequiresIdleSupervisor(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	ws := filepath.Join(d.Config, "workspaces.json")
	statefiletest.Install(t, "config/workspaces.json", ws)
	if _, err := statefile.TakeSnapshot(d, statefile.ReasonManual, "before", false); err != nil {
		t.Fatal(err)
	}
	current := []byte(`{"version":3,"projects":[],"workspaces":[]}`)
	statefiletest.Write(t, ws, current)
	refuse := func() {
		t.Helper()
		err := stateCommand([]string{"restore", "workspaces"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "拒绝恢复") || !bytes.Equal(statefiletest.Read(t, ws), current) {
			t.Fatalf("restore with an unavailable supervisor lock: %v", err)
		}
	}
	dir := filepath.Join(d.State, "supervise")
	lock, err := supervise.Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	refuse() // no serve during restart backoff
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	path := supervise.PIDFile(dir)
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".old", path); err != nil {
		t.Fatal(err)
	}
	refuse()
}

func TestVersionDeclaresStateAndPTYD(t *testing.T) {
	var out bytes.Buffer
	if err := versionCommand([]string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var got preflight.Target
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// The state declaration is the kind registry itself, so a version bump
	// (workspaces v5 for Project groups) needs no edit here.
	if got.PTYD != ptyd.Version || !got.Attachable(ptyd.Version) || !maps.Equal(got.State, statefile.Declared()) || got.State["workspaces"].Current < 4 || got.State["channels"].Min != 0 || len(got.State) < 20 {
		t.Fatalf("declaration %s", out.String())
	}
}

// livePTYD stands in for a running ptyd of another protocol with one
// terminal on its list.
func livePTYD(t *testing.T, d statefile.Dirs, v string) {
	t.Helper()
	sock, err := paths.EnsureSocketPath(filepath.Join(d.State, "ptyd-v"+v+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	statefiletest.Write(t, filepath.Join(d.State, "ptyd-v"+v+"-terminals.json"), []byte(`{"version":1,"terminals":[{"id":"t7","title":"build","cwd":"/work"}]}`))
}

// D68: `loomd install` lists the terminals it would strand and needs their
// confirmation code (not just --force); a confirmed install snapshots the
// state first.
func TestInstallRefusesToStrandLiveTerminalsWithoutTheirCode(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	livePTYD(t, d, "0") // an older protocol this build cannot attach
	var out bytes.Buffer
	err := installCommand(nil, &out)
	var pe *preflight.Error
	if !errors.As(err, &pe) || pe.Code != "ptyd" || !strings.Contains(err.Error(), "「build」（/work）") || pe.Report.Confirm == "" {
		t.Fatalf("install over live terminals: %v", err)
	}
	l, _ := install.DefaultLayout()
	if _, err := os.Lstat(l.Link); !os.IsNotExist(err) {
		t.Fatal("a refused install switched the link")
	}
	if err := installCommand([]string{"--confirm-terminals", "wrong"}, &out); err == nil {
		t.Fatal("a wrong code was accepted")
	}
	if err := installCommand([]string{"--confirm-terminals", pe.Report.Confirm}, &out); err != nil {
		t.Fatal(err)
	}
	snaps, err := statefile.Snapshots(d)
	if err != nil || len(snaps) != 1 || snaps[0].Reason != statefile.ReasonPreUpgrade {
		t.Fatalf("pre-upgrade snapshot %+v %v", snaps, err)
	}
}

// A state file this build cannot read refuses install and setup alike, and
// there is no flag that overrides it.
func TestInstallRefusesStateItCannotRead(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	newer := statefiletest.WithVersion(t, statefiletest.A2(t, "config/workspaces.json"), 9)
	statefiletest.Write(t, filepath.Join(d.Config, "workspaces.json"), newer)
	var pe *preflight.Error
	for _, run := range []func() error{
		func() error { return installCommand(nil, &bytes.Buffer{}) },
		func() error { return setupCommand(nil, strings.NewReader(""), &bytes.Buffer{}) },
	} {
		if err := run(); !errors.As(err, &pe) || pe.Code != "state" || !strings.Contains(err.Error(), "argo state restore") {
			t.Fatalf("install over newer state: %v", err)
		}
	}
	if !bytes.Equal(statefiletest.Read(t, filepath.Join(d.Config, "workspaces.json")), newer) {
		t.Fatal("refused install changed the state")
	}
}

// serve keeps rolling backups: the timer snapshots the state, skips an
// unchanged one, and serve starts it.
func TestHourlySnapshotsWhileServeRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	statefiletest.Install(t, "config/workspaces.json", filepath.Join(d.Config, "workspaces.json"))
	snapshotFirst, snapshotEvery = 10*time.Millisecond, 20*time.Millisecond
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { hourlySnapshots(stop); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		list, _ := statefile.Snapshots(d)
		if len(list) == 1 && list[0].Reason == statefile.ReasonHourly {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no hourly snapshot: %+v", list)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // several more ticks, nothing changed
	close(stop)
	<-done
	if list, _ := statefile.Snapshots(d); len(list) != 1 {
		t.Fatalf("unchanged state snapshotted again: %d", len(list))
	}
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "go hourlySnapshots(stopBackups)") {
		t.Fatal("serve does not start the rolling backups")
	}
}

func rollbackScript(t *testing.T, body string) (string, os.FileInfo) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	image, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, image
}

// BG53-01: the supervisor's rollback hook asks the previous binary what it
// reads (a build without a declaration: each kind's Legacy) and puts back
// the files it cannot read; one that reads them is left alone.
func TestRollbackPutBackAsksThePreviousBinary(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	qc := filepath.Join(d.State, "quick-commands.json")
	v1 := `{"version":1,"commands":[]}`
	statefiletest.Write(t, qc, []byte(`{"version":2,"commands":[]}`))
	statefiletest.Write(t, qc+".pre-v2-20261105T000000Z-1", []byte(v1)) // the original the upgrade kept
	declaring, image := rollbackScript(t, `echo '{"version":"9","commit":"x","state":{"quick-commands":{"min":1,"current":2}}}'`)
	if note, err := rollbackPutBack(declaring, image); err != nil || note != "" || string(statefiletest.Read(t, qc)) != `{"version":2,"commands":[]}` {
		t.Fatalf("a build that reads v2: %q %v %s", note, err, statefiletest.Read(t, qc))
	}
	undeclared, image := rollbackScript(t, `echo '{"version":"0.1.0","commit":"a2"}'`)
	note, err := rollbackPutBack(undeclared, image)
	if err != nil || string(statefiletest.Read(t, qc)) != v1 || !strings.Contains(note, "1 个状态文件已换回") || !strings.Contains(note, qc) {
		t.Fatalf("a build without a declaration: %q %v %s", note, err, statefiletest.Read(t, qc))
	}
}

func TestRollbackPutBackKeepsCompletedTaskOnProbeFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	path := filepath.Join(d.State, "tasks", "synthetic", "meta.json")
	statefiletest.Write(t, path, []byte(`{"version":1,"id":"synthetic","status":"queued"}`))
	if _, err := statefile.TakeSnapshot(d, statefile.ReasonHourly, "older", false); err != nil {
		t.Fatal(err)
	}
	done := []byte(`{"version":2,"id":"synthetic","status":"done"}`)
	statefiletest.Write(t, path, done)
	if _, err := statefile.TakeSnapshot(d, statefile.ReasonPreUpgrade, "previous", false); err != nil {
		t.Fatal(err)
	}
	const legacy = `echo '{"version":"old"}'`
	for _, tc := range []struct{ name, script string }{
		{"missing", legacy},
		{"replaced before probe", legacy},
		{"not executable", legacy},
		{"probe failed", legacy + "; exit 7"},
		{"invalid json", "echo broken"},
		{"missing version", "echo '{}'"},
		{"removed during probe", `rm "$0" && ` + legacy},
		{"replaced during probe", `mv "$0" "$0.orig" && cp "$0.orig" "$0" && ` + legacy},
		{"no longer executable", `chmod 0600 "$0" && ` + legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev, image := rollbackScript(t, tc.script)
			var err error
			switch tc.name {
			case "missing":
				err = os.Remove(prev)
			case "replaced before probe":
				other, _ := rollbackScript(t, legacy)
				err = os.Rename(other, prev)
			case "not executable":
				err = os.Chmod(prev, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if note, err := rollbackPutBack(prev, image); err == nil || !strings.Contains(err.Error(), prev) || note != "" {
				t.Fatalf("rollback to %s: %q %v", prev, note, err)
			}
			if got := statefiletest.Read(t, path); !bytes.Equal(got, done) {
				t.Fatalf("completed task changed to %s", got)
			}
		})
	}
}

// BG54-03 through the command: an unreadable run names the one-record
// command (with --only), which puts back that manifest alone; a whole-class
// restore lists the run deleted since the backup instead of recreating it.
func TestStateRestoreOneRunAndSkipDeletedRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	manifest := func(id string) string { return filepath.Join(d.State, "sessions", id, "manifest.json") }
	for _, id := range []string{"20261106-010000-aaaaaaaa", "20261106-010000-bbbbbbbb"} {
		statefiletest.Write(t, manifest(id), []byte(`{"version":1,"id":"`+id+`"}`))
	}
	var out bytes.Buffer
	if err := stateCommand([]string{"backup"}, &out); err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, manifest("20261106-010000-aaaaaaaa"), []byte("{"))
	os.RemoveAll(filepath.Dir(manifest("20261106-010000-bbbbbbbb")))
	_, broken, err := store.ListChecked()
	rel := "sessions/20261106-010000-aaaaaaaa/manifest.json"
	if err != nil || len(broken) != 1 || !strings.Contains(broken[0].Error(), "argo state restore runs --at ") || !strings.Contains(broken[0].Error(), "--only "+rel) {
		t.Fatalf("hint: %v %v", broken, err)
	}
	out.Reset()
	if err := stateCommand([]string{"restore", "runs", "--only", rel}, &out); err != nil || !strings.Contains(out.String(), "恢复 runs 的 1 个文件") || !regexp.MustCompile(`要撤销：argo state restore runs --at \S+ --only `+regexp.QuoteMeta(rel)).MatchString(out.String()) {
		t.Fatalf("--only: %v %s", err, out.String())
	}
	out.Reset()
	snaps, _ := statefile.Snapshots(d)
	manual := snaps[len(snaps)-1].ID // the backup above, before the --only restore's own
	if err := stateCommand([]string{"restore", "runs", "--at", manual}, &out); err != nil || !strings.Contains(out.String(), "20261106-010000-bbbbbbbb") || !strings.Contains(out.String(), "--include-deleted") {
		t.Fatalf("whole class: %v %s", err, out.String())
	}
	if _, err := os.Stat(filepath.Dir(manifest("20261106-010000-bbbbbbbb"))); !os.IsNotExist(err) {
		t.Fatal("a deleted run came back")
	}
	if err := stateCommand([]string{"restore", "runs", "--at", manual, "--include-deleted"}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(manifest("20261106-010000-bbbbbbbb")); err != nil {
		t.Fatalf("--include-deleted: %v", err)
	}
	// A backup taken after the damage, asked for by --at: restored as asked,
	// and the output says that copy is broken too.
	statefiletest.Write(t, manifest("20261106-010000-aaaaaaaa"), []byte("{"))
	if err := stateCommand([]string{"backup"}, &out); err != nil {
		t.Fatal(err)
	}
	snaps, _ = statefile.Snapshots(d)
	out.Reset()
	if err := stateCommand([]string{"restore", "runs", "--at", snaps[0].ID, "--only", rel}, &out); err != nil || !strings.Contains(out.String(), "本身就读不出") || !strings.Contains(out.String(), manifest("20261106-010000-aaaaaaaa")) {
		t.Fatalf("broken copy by --at: %v %s", err, out.String())
	}
}

// BG123-01: the kinds of this binary that hold message text, which the
// purge of internal data rewrites. A new kind must declare Text (Register
// refuses otherwise); one that holds message text changes this list, so
// adding it is a decision the purge test then covers.
func TestKindsHoldingMessageText(t *testing.T) {
	var got []string
	for _, k := range statefile.Kinds() {
		if k.Text == statefile.UserText {
			got = append(got, k.Name)
		}
	}
	sort.Strings(got)
	want := "agent-approvals,agent-session-queue,automation-state,browser-demo,browser-demo-meta,checkpoints-index,notify-outbox,quick-commands,races,review-debates,review-notes,run-conclusions,run-ledger,run-manifest,scheduled,sessions-index,task-meta,terminal-wakes,workspaces"
	if strings.Join(got, ",") != want {
		t.Fatalf("kinds holding message text: %s\nwant %s", strings.Join(got, ","), want)
	}
}

// BG213-01: the supervisor's rollback backup skips the uploads and the
// browser downloads under the state root; BG226-02: and the D68 snapshots,
// which have their own retention.
func TestRollbackBackupSkipsUserFilesAndSnapshots(t *testing.T) {
	if isolate(t) {
		return
	}
	d := privateDirs(t)
	got := strings.Join(rollbackSkipDirs(), ",")
	want := strings.Join([]string{
		filepath.Join(d.State, "uploads"),
		filepath.Join(d.State, "browser", "downloads"),
		d.BackupRoot(),
		filepath.Join(d.State, "app-updates"),
		filepath.Join(d.State, "hostmetrics"),
		filepath.Join(d.State, "deleted-workspaces"),
		filepath.Join(d.Config, "gateway", "tailcat"),
	}, ",")
	if got != want {
		t.Fatalf("skipped %s\nwant %s", got, want)
	}
}
