package uibus_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func TestExternalWSIsolation(t *testing.T) {
	e := uibustest.New(t)
	wsB := elsewhere(t, e)
	otherDir := filepath.Join(e.Base, "home", "other")
	fileA := filepath.Join(e.Root, "a.go")
	fileB := filepath.Join(otherDir, "b.go")
	if err := os.WriteFile(fileB, []byte("package b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.Terminals["term-a"] = e.WS
	e.Terminals["term-b"] = wsB

	pA := e.Connect(e.WS, nil)
	pB := e.Connect(wsB, nil)
	// Make pageB have fresher presence than pageA so an unbound WS="" url event
	// would wrongly route to pageB.
	pA.Present()
	time.Sleep(10 * time.Millisecond)
	pB.Present()

	extCalls := 0
	extWS, extOK := e.WS, true
	e.Bus.ExternalWS = func(peer int) (string, bool) {
		extCalls++
		if peer <= 0 {
			return "", false
		}
		return extWS, extOK
	}

	// 1. Cross-workspace open, diff, changed, Target (used by ui.preview),
	//    terminal.focus, and terminal.set-title are rejected; own workspace works.
	if _, err := call("ui.open", uibus.OpenParams{Path: fileB}); err == nil || !strings.Contains(err.Error(), "拒绝访问") {
		t.Fatalf("external open(fileB): got %v, want forbidden", err)
	}
	if _, err := call("ui.diff", uibus.DiffParams{Path: fileB}); err == nil || !strings.Contains(err.Error(), "拒绝访问") {
		t.Fatalf("external diff(fileB): got %v, want forbidden", err)
	}
	if _, err := call("ui.changed", uibus.ChangedParams{Repo: otherDir}); err == nil || !strings.Contains(err.Error(), "拒绝访问") {
		t.Fatalf("external changed(otherDir): got %v, want forbidden", err)
	}
	if _, _, err := e.Bus.Target(control.Request{Method: "ui.preview", Peer: os.Getpid()}, fileB); err == nil || !strings.Contains(err.Error(), "拒绝访问") {
		t.Fatalf("external Target(fileB): got %v, want forbidden", err)
	}
	if _, err := call("ui.terminal.focus", uibus.TerminalEditParams{ID: "term-b"}); err == nil || !strings.Contains(err.Error(), "不在调用方工作区") {
		t.Fatalf("external focus(term-b): got %v, want workspace mismatch", err)
	}
	if _, err := call("ui.terminal.set-title", uibus.TerminalEditParams{ID: "term-b", Title: "pwned"}); err == nil || !strings.Contains(err.Error(), "不在调用方工作区") {
		t.Fatalf("external set-title(term-b): got %v, want workspace mismatch", err)
	}
	quiet(t, pB)

	// Own-workspace operations succeed and dispatch strictly to wsA.
	if _, err := call("ui.open", uibus.OpenParams{Path: fileA}); err != nil {
		t.Fatalf("external open(fileA): %v", err)
	}
	if ev := next(t, pA); ev.Op != "open" || ev.WS != e.WS {
		t.Fatalf("external open(fileA) event = %+v, want ws %s", ev, e.WS)
	}
	if _, err := call("ui.terminal.set-title", uibus.TerminalEditParams{ID: "term-a", Title: "ok"}); err != nil {
		t.Fatalf("external set-title(term-a): %v", err)
	}
	if ev := next(t, pA); ev.Op != "terminal.set-title" || ev.WS != e.WS {
		t.Fatalf("external set-title(term-a) event = %+v, want ws %s", ev, e.WS)
	}
	if ws, cands, err := e.Bus.Target(control.Request{Method: "ui.preview", Peer: os.Getpid()}, fileA); err != nil || ws != e.WS || len(cands) != 0 {
		t.Fatalf("external Target(fileA) = (%q, %v, %v), want (%q, nil, nil)", ws, cands, err, e.WS)
	}

	// 2. ui.url binds WS=e.WS (routing to pageA despite pageB's fresher presence)
	//    and rate-limits per external caller rather than sharing the "" bucket.
	for i := range uibus.URLLimit {
		if _, err := call("ui.url", uibus.URLParams{URL: "https://example.test/ext/" + strconv.Itoa(i)}); err != nil {
			t.Fatalf("external ui.url #%d: %v", i, err)
		}
		if ev := next(t, pA); ev.Op != "url" || ev.WS != e.WS {
			t.Fatalf("external ui.url #%d event = %+v, want ws %s", i, ev, e.WS)
		}
	}
	quiet(t, pB)
	if _, err := call("ui.url", uibus.URLParams{URL: "https://example.test/ext/over"}); err == nil || !strings.Contains(err.Error(), "太频繁") {
		t.Fatalf("external ui.url over limit: got %v, want rate limit", err)
	}
	// A non-hosted caller (empty bucket "") must not be rate-limited by the external Agent.
	extOK = false
	if _, err := call("ui.url", uibus.URLParams{URL: "https://example.test/human"}); err != nil {
		t.Fatalf("human ui.url after external rate limit: %v", err)
	}
	_ = next(t, pB)

	// 3. External hosted Agent with empty workspace fails closed; Agent=true
	//    with ExternalWS=nil also fails closed.
	extWS, extOK = "", true
	if _, err := call("ui.open", uibus.OpenParams{Path: fileA}); err == nil || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("external empty ws open: got %v, want fail closed", err)
	}
	e.Bus.ExternalWS = nil
	if _, _, err := e.Bus.Target(control.Request{Method: "ui.open", Agent: true, Peer: os.Getpid()}, fileA); err == nil || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("unwired Agent Target: got %v, want fail closed", err)
	}

	// 4. ui.terminal.diagnostics never invokes ExternalWS (read-only invariant)
	//    and still fails closed without Run/Terminal.
	extCalls = 0
	extWS, extOK = e.WS, true
	e.Bus.ExternalWS = func(int) (string, bool) {
		extCalls++
		return extWS, extOK
	}
	if _, err := call("ui.terminal.diagnostics", map[string]string{"id": "term-a"}); err == nil || !strings.Contains(err.Error(), "诊断需要调用方工作区") {
		t.Fatalf("external ui.terminal.diagnostics: got %v, want fail closed", err)
	}
	if extCalls != 0 {
		t.Fatalf("ui.terminal.diagnostics called ExternalWS %d times, want 0", extCalls)
	}
}
