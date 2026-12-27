package preflight

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/statefile"
)

var testKind = statefile.Register(statefile.Kind{Text: statefile.NoText, Name: "pf-test", Class: "pftest", Label: "测试状态", Root: statefile.StateRoot, Glob: "pf.json", Current: 2, Legacy: 1,
	Steps: []statefile.Step{{From: 1, Up: statefile.SameShape}}})

func env(t *testing.T) Env {
	t.Helper()
	base := t.TempDir()
	e := Env{Dirs: statefile.Dirs{Config: filepath.Join(base, "c"), State: filepath.Join(base, "s")}}
	e.PTYDDir = e.Dirs.State
	for _, d := range []string{e.Dirs.Config, e.Dirs.State} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// livePTYD listens on ptyd-v<v>.sock with the given terminal list.
func livePTYD(t *testing.T, e Env, v int, list string) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(e.PTYDDir, "ptyd-v"+string(rune('0'+v))+".sock"))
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
	if list != "" {
		if err := os.WriteFile(filepath.Join(e.PTYDDir, "ptyd-v"+string(rune('0'+v))+"-terminals.json"), []byte(list), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

const twoTerminals = `{"version":1,"terminals":[{"id":"t1","title":"vim","cwd":"/a","cwdNow":"/a/sub"},{"id":"t2","cwd":"/b"}]}`

func TestCheckBeforePTYDManifestWrite(t *testing.T) {
	e := env(t)
	// Expose the real daemon's socket separately from its background writer
	// so the missing and stale manifests below are independent of scheduling.
	c := ptydtest.Start(t, filepath.Join(t.TempDir(), ptyd.SocketName))
	socket := filepath.Join(e.PTYDDir, ptyd.SocketName)
	if err := os.Symlink(c.Socket, socket); err != nil {
		t.Fatal(err)
	}
	create := func(title string) Terminal {
		t.Helper()
		info, err := c.Create(ptyd.CreateSpec{
			WS: "w", Title: title, CWD: e.Dirs.Config, Command: []string{"sleep", "60"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return Terminal{ID: info.ID, Title: title, CWD: e.Dirs.Config, PTYD: ptyd.Version}
	}
	check := func(target Target, want ...Terminal) Report {
		t.Helper()
		r, err := Check(e, target)
		if err != nil || !slices.Equal(r.Stranded, want) {
			t.Fatalf("%s: got %+v %v, want %+v", target.Version, r, err, want)
		}
		if (r.Confirm == "") != (len(want) == 0) || r.Err(target, r.Confirm) != nil {
			t.Fatalf("%s: invalid confirmation in %+v", target.Version, r)
		}
		return r
	}

	first := create("build")
	const v = ptyd.Version
	next := Target{Version: "next", PTYD: v + 1, PTYDAttachable: []int{v + 1}, State: statefile.Declared()}
	r := check(next, first)
	if r.Err(next, "") == nil {
		t.Fatal("unconfirmed switch before first manifest")
	}
	check(Target{Version: "old", PTYD: v, State: next.State})
	check(Target{Version: "wide", PTYD: v + 1, PTYDAttachable: []int{v, v + 1}, State: next.State})

	if err := os.WriteFile(ptyd.PathsFor(socket).Manifest, []byte(twoTerminals), 0600); err != nil {
		t.Fatal(err)
	}
	second := create("test")
	updated := check(next, first, second)
	if updated.Err(next, r.Confirm) == nil {
		t.Fatal("old confirmation covered a newly created terminal")
	}
	for _, term := range updated.Stranded {
		if err := c.Kill(term.ID); err != nil {
			t.Fatal(err)
		}
	}
	check(next) // An empty live list also supersedes the stale manifest.
}

func TestLiveTerminalsMatchManifest(t *testing.T) {
	got := liveTerminals([]ptyd.Info{
		{ID: "a", Alive: true, Title: "vim", CWD: "/a", CwdNow: "/a/sub"},
		{ID: "exited"},
		{ID: "external", Alive: true, External: true},
		{ID: "b", Alive: true, CWD: "/b"},
	})
	want := []Terminal{
		{ID: "a", Title: "vim", CWD: "/a/sub", PTYD: ptyd.Version},
		{ID: "b", CWD: "/b", PTYD: ptyd.Version},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestCheckOtherProtocolUsesManifest(t *testing.T) {
	e := env(t)
	livePTYD(t, e, 0, twoTerminals)
	livePTYD(t, e, ptyd.Version, "") // accepts and closes without answering hello
	current := Target{Version: "current", PTYD: ptyd.Version, State: statefile.Declared()}
	r, err := Check(e, current)
	if err != nil || len(r.Stranded) != 2 || r.Stranded[0].PTYD != 0 || r.Stranded[0].CWD != "/a/sub" || r.Confirm == "" {
		t.Fatalf("older protocol: %+v %v", r, err)
	}
	next := Target{Version: "next", PTYD: ptyd.Version + 1, PTYDAttachable: []int{0, ptyd.Version + 1}, State: current.State}
	if _, err := Check(e, next); !errors.Is(err, ptyd.ErrNoAnswer) {
		t.Fatalf("no live answer and no manifest: %v", err)
	}
}

func TestStrandedTerminalsNeedTheirOwnConfirmation(t *testing.T) {
	e := env(t)
	livePTYD(t, e, 1, twoTerminals)
	next := Target{Version: "next", PTYD: 2, State: statefile.Declared()}
	r, err := Check(e, next)
	if err != nil || len(r.Stranded) != 2 || r.Confirm == "" || r.Stranded[0].CWD != "/a/sub" {
		t.Fatalf("%+v %v", r, err)
	}
	var pe *Error
	if err := r.Err(next, ""); !errors.As(err, &pe) || pe.Code != "ptyd" || !strings.Contains(err.Error(), "「vim」（/a/sub）") || !strings.Contains(err.Error(), "「t2」（/b）") || !strings.Contains(err.Error(), r.Confirm) {
		t.Fatalf("unconfirmed: %v", err)
	}
	if err := r.Err(next, "force"); err == nil {
		t.Fatal("a wrong token passed")
	}
	if err := r.Err(next, r.Confirm); err != nil {
		t.Fatalf("confirmed: %v", err)
	}
	// One more terminal: the old confirmation no longer covers the list.
	old := r.Confirm
	if err := os.WriteFile(filepath.Join(e.PTYDDir, "ptyd-v1-terminals.json"), []byte(`{"terminals":[{"id":"t1"},{"id":"t2"},{"id":"t3"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	r2, _ := Check(e, next)
	if r2.Confirm == old || r2.Err(next, old) == nil || !strings.Contains(r2.Err(next, old).Error(), "重新确认") {
		t.Fatalf("stale confirmation accepted: %+v", r2)
	}
}

func TestNothingToConfirm(t *testing.T) {
	e := env(t)
	same := Target{Version: "same", PTYD: 1, State: statefile.Declared()}
	livePTYD(t, e, 1, twoTerminals)
	if r, err := Check(e, same); err != nil || len(r.Stranded) != 0 || r.Err(same, "") != nil {
		t.Fatalf("attachable ptyd: %+v %v", r, err)
	}
	// A newer protocol with a declared range still attaching v1.
	wide := Target{Version: "wide", PTYD: 2, PTYDAttachable: []int{1, 2}, State: statefile.Declared()}
	if r, _ := Check(e, wide); len(r.Stranded) != 0 {
		t.Fatalf("attachable range: %+v", r)
	}
	// A leftover socket nobody listens on is no running ptyd.
	e2 := env(t)
	if err := os.WriteFile(filepath.Join(e2.PTYDDir, "ptyd-v1.sock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if r, _ := Check(e2, Target{Version: "x", PTYD: 2}); len(r.Stranded) != 0 {
		t.Fatalf("dead socket: %+v", r)
	}
}

func TestUnreadableStateIsRefusedWithoutOverride(t *testing.T) {
	e := env(t)
	if err := os.WriteFile(filepath.Join(e.Dirs.State, "pf.json"), []byte(`{"version":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	old := Target{Version: "a2", PTYD: 1} // no declaration: Legacy 1
	r, err := Check(e, old)
	if err != nil || len(r.State) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	var pe *Error
	if err := r.Err(old, r.Confirm); !errors.As(err, &pe) || pe.Code != "state" || !strings.Contains(err.Error(), "argo state restore") || !strings.Contains(err.Error(), "pftest") {
		t.Fatalf("downgrade over newer state: %v", err)
	}
	_ = testKind
}

// LiveCommands is how the install of the argo name learns whether a running
// Agent still calls back through the old loomd link: the commands of the live
// terminals of every running ptyd.
func TestLiveCommandsListsTheTerminalsOfRunningPtyds(t *testing.T) {
	e := env(t)
	if got, err := LiveCommands(e.PTYDDir); err != nil || len(got) != 0 {
		t.Fatalf("no ptyd: %v %v", got, err)
	}
	livePTYD(t, e, 1, `{"terminals":[{"id":"t1","command":["claude","--plugin-dir","/p"]},{"id":"t2","command":["/bin/bash"]},{"id":"t3"}]}`)
	got, err := LiveCommands(e.PTYDDir)
	if err != nil || len(got) != 3 || strings.Join(got[0], " ") != "claude --plugin-dir /p" || got[1][0] != "/bin/bash" || len(got[2]) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	// the list of a ptyd that is no longer running is stale
	if err := os.WriteFile(filepath.Join(e.PTYDDir, "ptyd-v2-terminals.json"), []byte(`{"terminals":[{"id":"x","command":["gone"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, _ := LiveCommands(e.PTYDDir); len(got) != 3 {
		t.Fatalf("a dead ptyd's terminals counted: %v", got)
	}
	// unreadable: an error, never an empty answer
	if err := os.WriteFile(filepath.Join(e.PTYDDir, "ptyd-v1-terminals.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := LiveCommands(e.PTYDDir); err == nil {
		t.Fatalf("unreadable list answered %v", got)
	}
}
