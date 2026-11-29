package uibus_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// elsewhere adds a workspace of another project, sharing no root.
func elsewhere(t *testing.T, e *uibustest.Env) string {
	t.Helper()
	dir := filepath.Join(e.Base, "home", "other")
	os.MkdirAll(dir, 0700)
	w, err := workspacetest.Create(e.Store, "c", []workspace.Root{{Path: dir, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	return w.ID
}

// quiet fails when p receives an event.
func quiet(t *testing.T, p *uibustest.Page) {
	t.Helper()
	select {
	case ev := <-p.Events:
		t.Fatalf("event reached the wrong page: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// BG3-01: the same repository is a root of workspaces A and B. A call from an
// agent or terminal in B goes to B, not to A (first in the list), for every
// path-carrying command, also when the path goes through a symlink.
func TestCallerWorkspaceWinsOverListOrder(t *testing.T) {
	e := uibustest.New(t)
	b := e.Twin("b")
	pA := e.Connect(e.WS, nil)
	pB := e.Connect(b, nil)
	e.BindRun("run-b", b)
	e.Terminals["term-b"] = b
	link := filepath.Join(e.Base, "link")
	if err := os.Symlink(e.Root, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(e.Root, "a.go")
	calls := []struct {
		method string
		params any
	}{
		{"ui.open", uibus.OpenParams{Path: file}},
		{"ui.open", uibus.OpenParams{Path: filepath.Join(link, "a.go")}},
		{"ui.diff", uibus.DiffParams{Path: filepath.Join(e.Root, "gone.go")}},
		{"ui.changed", uibus.ChangedParams{Repo: e.Root}},
		{"ui.terminal.new", uibus.TerminalParams{Cwd: e.Root}},
	}
	for _, caller := range [][2]string{{"run-b", ""}, {"", "term-b"}} {
		t.Setenv("LOOM_RUN_ID", caller[0])
		t.Setenv("LOOM_TERMINAL_ID", caller[1])
		for _, c := range calls {
			if _, err := call(c.method, c.params); err != nil {
				t.Fatalf("%v %s: %v", caller, c.method, err)
			}
			if ev := next(t, pB); ev.WS != b || len(ev.Candidates) != 0 {
				t.Fatalf("%v %s: event %+v, want ws %s", caller, c.method, ev, b)
			}
		}
	}
	quiet(t, pA)
}

// A caller with a workspace never reaches another workspace, and caller
// metadata that cannot be read is an error rather than a guess.
func TestCallerOutsideItsWorkspaceIsRefused(t *testing.T) {
	e := uibustest.New(t)
	c := elsewhere(t, e)
	p := e.Connect(e.WS, nil)
	e.BindRun("run-c", c)
	e.Terminals["term-c"] = c
	file := filepath.Join(e.Root, "a.go")
	for _, tc := range []struct{ run, term, want string }{
		{"run-c", "", "拒绝访问"},
		{"", "term-c", "拒绝访问"},
		{"run-gone", "", "读取调用方 Agent"},
		{"", "term-gone", "读取调用方终端"},
	} {
		t.Setenv("LOOM_RUN_ID", tc.run)
		t.Setenv("LOOM_TERMINAL_ID", tc.term)
		if _, err := call("ui.open", uibus.OpenParams{Path: file}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: got %v", tc, err)
		}
	}
	quiet(t, p)
}

// Without a caller workspace (the user typed `loomd ui` outside Loom, or the
// run started outside any workspace) a path in several workspaces goes to the
// one a page shows; when no page shows any, the page is asked to choose.
func TestCallWithoutWorkspaceAmongSeveral(t *testing.T) {
	e := uibustest.New(t)
	b := e.Twin("b")
	c := elsewhere(t, e)
	e.BindRun("run-loose", "")
	file := filepath.Join(e.Root, "a.go")
	for _, run := range []string{"", "run-loose"} {
		t.Setenv("LOOM_RUN_ID", run)
		pB := e.Connect(b, nil)
		if _, err := call("ui.open", uibus.OpenParams{Path: file}); err != nil {
			t.Fatal(err)
		}
		if ev := next(t, pB); ev.WS != b || len(ev.Candidates) != 0 {
			t.Fatalf("run %q, page on b: %+v", run, ev)
		}
		pB.Close()
		other := e.Connect(c, nil)
		if _, err := call("ui.open", uibus.OpenParams{Path: file}); err != nil {
			t.Fatal(err)
		}
		if ev := next(t, other); ev.WS != "" || !slices.Equal(ev.Candidates, []string{e.WS, b}) {
			t.Fatalf("run %q, no page on a candidate: %+v", run, ev)
		}
		other.Close()
	}
}

// Two pages show two candidates: the one the user used last wins, not the
// first in the workspace list.
func TestCandidateOfTheLastUsedPage(t *testing.T) {
	e := uibustest.New(t)
	b := e.Twin("b")
	pA, pB := e.Connect(e.WS, nil), e.Connect(b, nil)
	pA.Present()
	pB.Present()
	if _, err := call("ui.open", uibus.OpenParams{Path: filepath.Join(e.Root, "a.go")}); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, pB); ev.WS != b {
		t.Fatalf("event %+v, want ws %s", ev, b)
	}
	quiet(t, pA)
}

// Preview (the artifact service's delivery) keeps candidates like the other
// commands: the shown one wins, else the page asks.
func TestPreviewCarriesCandidates(t *testing.T) {
	e := uibustest.New(t)
	b := e.Twin("b")
	other := e.Connect(elsewhere(t, e), nil)
	file := filepath.Join(e.Root, "a.go")
	if _, err := e.Bus.Preview(context.Background(), control.Request{}, "", []string{e.WS, b}, file); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, other); ev.Op != "preview" || ev.WS != "" || !slices.Equal(ev.Candidates, []string{e.WS, b}) {
		t.Fatalf("no candidate shown: %+v", ev)
	}
	pB := e.Connect(b, nil)
	if _, err := e.Bus.Preview(context.Background(), control.Request{}, "", []string{e.WS, b}, file); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, pB); ev.WS != b || len(ev.Candidates) != 0 {
		t.Fatalf("b shown: %+v", ev)
	}
}
