package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/index"
	"loom/internal/ptyd"
)

func TestCanceledIndexQueryLeavesWorkspaceIdle(t *testing.T) {
	s := newWatchTestServer(t)
	root := t.TempDir()
	if _, _, err := s.WS.CreateProject("idle", root); err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(indexParams{Cwd: root, Name: "Foo"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.indexQuery(ctx, control.Request{Params: params}, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query returned %v", err)
	}
	if n := s.index.Stats().Roots; n != 0 {
		t.Fatalf("canceled query started %d indexes", n)
	}
}

// indexClient serves RegisterIndexControl on the env's control socket and
// returns a call that sends one index.* request as the given terminal.
func indexClient(t *testing.T, e *env) func(method string, params map[string]any, terminal string) (indexReply, error) {
	t.Helper()
	c := control.NewServer()
	t.Cleanup(func() { c.Close() })
	e.s.RegisterIndexControl(c)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	return func(method string, params map[string]any, terminal string) (indexReply, error) {
		t.Setenv("LOOM_TERMINAL_ID", terminal)
		var out indexReply
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err := control.Call(ctx, method, params, &out)
		return out, err
	}
}

func matchPaths(ms []index.Match) []string {
	var out []string
	for _, m := range ms {
		out = append(out, fmt.Sprintf("%s:%d", m.Path, m.Line))
	}
	return out
}

// FT161-01: only the roots of the caller's workspace are searched; the
// caller is its terminal (or run), --workspace, or else the one workspace
// whose roots contain its cwd.
func TestIndexControlScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := filepath.Join(e.home, "a"), filepath.Join(e.home, "b")
	write(t, filepath.Join(a, "foo.go"), "package a\n\nfunc Foo() {}\n")
	write(t, filepath.Join(b, "foo.go"), "package b\n\nfunc Foo() {}\n")
	wsA, wsB := e.workspace(a), e.workspace(b)
	inA, inB := []string{filepath.Join(a, "foo.go") + ":3"}, []string{filepath.Join(b, "foo.go") + ":3"}
	call := indexClient(t, e)
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: wsB, CWD: b, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, method, terminal string
		params                 map[string]any
		want                   []string
		code                   int
	}{
		// Also the first query on a fresh index: the settle wait answers it.
		{"def by cwd", "index.def", "", map[string]any{"name": "Foo", "cwd": a}, inA, 0},
		{"symbols by cwd", "index.symbols", "", map[string]any{"query": "Foo", "cwd": a}, inA, 0},
		{"--workspace", "index.def", "", map[string]any{"name": "Foo", "cwd": a, "ws": wsB}, inB, 0},
		{"terminal beats cwd", "index.def", term.ID, map[string]any{"name": "Foo", "cwd": a}, inB, 0},
		{"terminal vs --workspace", "index.def", term.ID, map[string]any{"name": "Foo", "ws": wsA}, nil, control.CodeUsage},
		{"cwd outside", "index.def", "", map[string]any{"name": "Foo", "cwd": e.home}, nil, control.CodeUsage},
		{"unknown kind", "index.def", "", map[string]any{"name": "Foo", "cwd": a, "kinds": []string{"func"}}, nil, control.CodeUsage},
	} {
		got, err := call(c.method, c.params, c.terminal)
		if control.ExitCode(err) != c.code || strings.Join(matchPaths(got.Matches), " ") != strings.Join(c.want, " ") || got.Building != nil {
			t.Errorf("%s: %v %q building=%v err=%v", c.name, control.ExitCode(err), matchPaths(got.Matches), got.Building, err)
		}
	}
	// A cwd whose root belongs to two workspaces names neither.
	e.createProject("again", []string{a}, nil)
	if _, err := call("index.def", map[string]any{"name": "Foo", "cwd": a}, ""); control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "2 个工作区") {
		t.Errorf("shared root: %v", err)
	}
}

// While a root's first index is being built the reply says so (and how
// far it is) instead of an empty answer; once built it answers.
func TestIndexControlBuilding(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{IndexSettle: time.Nanosecond})
	root := filepath.Join(e.home, "big")
	for i := range 3000 {
		write(t, filepath.Join(root, fmt.Sprintf("f%d.go", i)), fmt.Sprintf("package big\n\nfunc F%d() {}\n", i))
	}
	e.workspace(root)
	call := indexClient(t, e)
	got, err := call("index.def", map[string]any{"name": "F2999", "cwd": root}, "")
	if err != nil || got.Building == nil || strings.Join(got.Building.Roots, " ") != root || got.Building.Percent > 99 {
		t.Fatalf("first query: %+v %v", got, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := e.s.index.Wait(ctx, root); err != nil {
		t.Fatal(err)
	}
	got, err = call("index.def", map[string]any{"name": "F2999", "cwd": root}, "")
	if err != nil || got.Building != nil || len(got.Matches) != 1 {
		t.Fatalf("built: %+v %v", got, err)
	}
}

func TestIndexReadiness(t *testing.T) {
	built := time.Now()
	for _, c := range []struct {
		name    string
		sts     []index.Status
		percent int // -1: not building
		roots   string
		errs    string
	}{
		{"ready", []index.Status{{Root: "/a", State: index.StateReady, Updated: built}}, -1, "", ""},
		{"refreshing answers from the previous index", []index.Status{{Root: "/a", State: index.StateIndexing, Updated: built, Done: 1, Total: 9}}, -1, "", ""},
		{"first build", []index.Status{{Root: "/a", State: index.StateIndexing, Done: 30, Total: 100}, {Root: "/b", State: index.StateReady, Updated: built}, {Root: "/c", State: index.StateIdle, Done: 0, Total: 100}}, 15, "/a /c", ""},
		{"still listing", []index.Status{{Root: "/a", State: index.StateIndexing}}, 0, "/a", ""},
		{"never 100 while building", []index.Status{{Root: "/a", State: index.StateIndexing, Done: 5, Total: 5}}, 99, "/a", ""},
		{"failed", []index.Status{{Root: "/a", State: index.StateError, Error: "boom", Updated: built}}, -1, "", "/a: boom"},
	} {
		b, errs := indexReadiness(c.sts)
		percent, roots := -1, ""
		if b != nil {
			percent, roots = b.Percent, strings.Join(b.Roots, " ")
		}
		var es []string
		for _, e := range errs {
			es = append(es, e.Root+": "+e.Error)
		}
		if percent != c.percent || roots != c.roots || strings.Join(es, ";") != c.errs {
			t.Errorf("%s: %d %q %q", c.name, percent, roots, es)
		}
	}
}
