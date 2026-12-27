package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
)

func runUI(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := uiMain(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestUIFileHelp(t *testing.T) {
	for cmd, want := range map[string]string{
		"open": "1-based", "preview": "preview a file", "diff": "built-in review",
		"changed": "uncommitted changes", "mcp": "ui_open",
	} {
		code, out, stderr := runUI(cmd, "--help")
		if code != 0 || !strings.Contains(out, "argo ui "+cmd+" ") || !strings.Contains(out, want) {
			t.Errorf("ui %s --help: exit %d, stdout %q, stderr %q", cmd, code, out, stderr)
		}
	}
}

func TestSplitLocation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	literal := filepath.Join(dir, "中文 文件:7")
	if err := os.WriteFile(literal, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string][3]any{
		literal:          {literal, 0, 0},
		literal + ":4":   {literal, 4, 0},
		literal + ":4:3": {literal, 4, 3},
		"a.go":           {"a.go", 0, 0},
		"a.go:12":        {"a.go", 12, 0},
		"a.go:12:4":      {"a.go", 12, 4},
		"/x/a.go:0":      {"/x/a.go:0", 0, 0},
		"dir:x/a.go":     {"dir:x/a.go", 0, 0},
		"a.go:1:2:3":     {"a.go:1", 2, 3},
		"C++:notline":    {"C++:notline", 0, 0},
	} {
		p, l, c := splitLocation(in)
		if p != want[0] || l != want[1] || c != want[2] {
			t.Errorf("%s → %s %d %d, want %v", in, p, l, c, want)
		}
	}
}

func TestUIEmptyFilePath(t *testing.T) {
	for _, verb := range []string{"open", "diff", "preview"} {
		if code, _, _ := runUI(verb, ""); code != control.CodeUsage {
			t.Errorf("%s accepted an empty path, exit %d", verb, code)
		}
	}
}

func TestUICommands(t *testing.T) {
	if isolate(t) {
		return
	}
	e := uibustest.New(t)
	file := filepath.Join(e.Root, "a.go")

	// No page: every command but help exits 3.
	if code, _, stderr := runUI("open", file+":3"); code != control.CodeDisconnected || !strings.Contains(stderr, "未连接") {
		t.Fatalf("open without page: %d %s", code, stderr)
	}
	if code, out, _ := runUI("status", "--json"); code != control.CodeDisconnected || !strings.Contains(out, `"connected":false`) {
		t.Fatalf("status without page: %d %s", code, out)
	}

	p := e.Connect(e.WS, nil)
	recv := func() uibus.Event {
		select {
		case ev := <-p.Events:
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("no event")
		}
		return uibus.Event{}
	}
	code, out, stderr := runUI("open", file+":3:7", "--json")
	if code != 0 {
		t.Fatalf("open: %d %s", code, stderr)
	}
	var res uibus.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Op != "open" || res.Path != file {
		t.Fatalf("open json: %s %v", out, err)
	}
	if ev := recv(); ev.Line != 3 || ev.Column != 7 || ev.Path != file {
		t.Fatalf("open event %+v", ev)
	}

	// Relative paths resolve against the cwd.
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	if err := os.Chdir(e.Root); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runUI("diff", "a.go"); code != 0 {
		t.Fatalf("diff: %d %s", code, stderr)
	}
	if ev := recv(); ev.Op != "diff" || ev.Path != file {
		t.Fatalf("diff event %+v", ev)
	}
	if code, _, stderr := runUI("changed"); code != 0 {
		t.Fatalf("changed: %d %s", code, stderr)
	}
	if ev := recv(); ev.Repo != e.Root {
		t.Fatalf("changed event %+v", ev)
	}
	// Flags after positionals.
	if code, _, stderr := runUI("notify", "完成", "全部通过", "--id", "k1"); code != 0 {
		t.Fatalf("notify: %d %s", code, stderr)
	}
	if ev := recv(); ev.Title != "完成" || ev.Body != "全部通过" || ev.Key != "k1" {
		t.Fatalf("notify event %+v", ev)
	}
	if code, out, _ := runUI("notify", "again", "--id=k1"); code != 0 || !strings.Contains(out, "未重复发送") {
		t.Fatalf("dedupe: %d %s", code, out)
	}
	if code, out, stderr := runUI("notify", "--id", "--", "双横线", "--json"); code != 0 {
		t.Fatalf("notify --id -- --json: %d %s", code, stderr)
	} else {
		var nres uibus.Result
		if err := json.Unmarshal([]byte(out), &nres); err != nil || nres.Op != "notify" {
			t.Fatalf("notify --id -- --json output = %q (%v)", out, err)
		}
	}
	if ev := recv(); ev.Title != "双横线" || ev.Body != "" || ev.Key != "--" {
		t.Fatalf("notify --id -- event %+v", ev)
	}
	if code, _, stderr := runUI("terminal", "new", "--title", "构建"); code != 0 {
		t.Fatalf("terminal new: %d %s", code, stderr)
	}
	if ev := recv(); ev.Op != "terminal.new" || ev.Cwd != e.Root || ev.Title != "构建" || ev.Focus {
		t.Fatalf("terminal event %+v", ev)
	}
	if code, out, _ := runUI("status"); code != 0 || !strings.Contains(out, "已连接") {
		t.Fatalf("status: %d %s", code, out)
	}

	// Outside a root: failed (1), and nothing reaches the page.
	if code, _, stderr := runUI("open", filepath.Join(e.Out, "secret.txt")); code != control.CodeFailed || !strings.Contains(stderr, "拒绝访问") {
		t.Fatalf("outside: %d %s", code, stderr)
	}
	// Usage errors exit 2.
	for _, args := range [][]string{{"open"}, {"bogus"}, {"terminal"}, {"notify"}, {"open", "a", "b"}, {"changed", "--nope"}} {
		if code, _, _ := runUI(args...); code != control.CodeUsage {
			t.Errorf("%v: code %d, want 2", args, code)
		}
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("unexpected event %+v", ev)
	default:
	}
}

// navRecorder is the browser hub as `ui url` sees it, remembering whether each
// link asked for a new tab (`--new`).
type navRecorder struct {
	mu    sync.Mutex
	fresh []bool
}

func (n *navRecorder) Reuse(control.Request, string, string) (string, bool) { return "", false }
func (n *navRecorder) Expect(control.Request, string, string) (string, func(context.Context, time.Duration) string, func()) {
	return "", func(context.Context, time.Duration) string { return "" }, func() {}
}
func (n *navRecorder) NavTarget(_ control.Request, _ string, fresh bool) (string, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fresh = append(n.fresh, fresh)
	return "", ""
}
func (n *navRecorder) NavigateURL(context.Context, control.Request, string, string, string, string, string) (any, error) {
	return nil, nil
}

// `loomd ui url` moves the Agent's own page by default; only --new asks for
// another tab (round 6): the flag must reach the hub's decision.
func TestUIURLNewFlagAsksForAnotherTab(t *testing.T) {
	if isolate(t) {
		return
	}
	e := uibustest.New(t)
	hub := &navRecorder{}
	e.Bus.Tabs = hub
	e.Connect(e.WS, nil)
	for _, args := range [][]string{{"url", "https://example.com/a"}, {"url", "--new", "https://example.com/b"}, {"url", "https://example.com/c", "--new"}} {
		if code, _, stderr := runUI(args...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, stderr)
		}
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if want := []bool{false, true, true}; !reflect.DeepEqual(hub.fresh, want) {
		t.Fatalf("--new reached the hub as %v, want %v", hub.fresh, want)
	}
}

// FT64-02: `loomd ui url` is $BROWSER in Argo. Without a window it exits 3
// and prints the link so the CLI that called it can tell the user.
func TestUIURL(t *testing.T) {
	if isolate(t) {
		return
	}
	e := uibustest.New(t)
	link := "https://example.com/login?code=1&x=%E4%B8%AD"
	if code, _, stderr := runUI("url", link); code != control.CodeDisconnected || !strings.Contains(stderr, link) {
		t.Fatalf("no window: %d %q", code, stderr)
	}
	p := e.Connect(e.WS, nil)
	if code, out, stderr := runUI("url", link); code != 0 || !strings.Contains(out, link) {
		t.Fatalf("url: %d %s %s", code, out, stderr)
	}
	select {
	case ev := <-p.Events:
		if ev.Op != "url" || ev.URL != link {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event")
	}
	for _, args := range [][]string{{"url"}, {"url", "a", "b"}, {"url", "file:///etc/passwd"}, {"url", "javascript:alert(1)"}} {
		if code, _, _ := runUI(args...); code != control.CodeUsage {
			t.Errorf("%v: code %d, want 2", args, code)
		}
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("unexpected event %+v", ev)
	default:
	}
}

func TestParseInterleavedDoubleDashFlagValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantID     string
		wantJSON   bool
		wantSubmit bool
		wantPos    []string
	}{
		{
			name:     "double-dash flag value keeps parsing trailing flags",
			args:     []string{"--id", "--", "Build done", "--json"},
			wantID:   "--",
			wantJSON: true,
			wantPos:  []string{"Build done"},
		},
		{
			name:     "single-dash form with double-dash value",
			args:     []string{"-id", "--", "Build done", "--json"},
			wantID:   "--",
			wantJSON: true,
			wantPos:  []string{"Build done"},
		},
		{
			name:     "equals-attached double-dash value",
			args:     []string{"--id=--", "Build done", "--json"},
			wantID:   "--",
			wantJSON: true,
			wantPos:  []string{"Build done"},
		},
		{
			name:       "interleaved positional before and after double-dash value",
			args:       []string{"term-1", "--id", "--", "body", "--submit", "--json"},
			wantID:     "--",
			wantJSON:   true,
			wantSubmit: true,
			wantPos:    []string{"term-1", "body"},
		},
		{
			name:     "double-dash value followed by real double-dash terminator",
			args:     []string{"--id", "--", "--", "Build done", "--json"},
			wantID:   "--",
			wantJSON: false,
			wantPos:  []string{"Build done", "--json"},
		},
		{
			name:     "bool flag followed by real double-dash terminator",
			args:     []string{"--json", "--", "Build done", "--id", "x"},
			wantID:   "",
			wantJSON: true,
			wantPos:  []string{"Build done", "--id", "x"},
		},
		{
			name:     "equals bool flag followed by real double-dash terminator",
			args:     []string{"--json=false", "--", "Build done", "--id", "x"},
			wantID:   "",
			wantJSON: false,
			wantPos:  []string{"Build done", "--id", "x"},
		},
		{
			name:     "flag value resembling bool flag before real terminator",
			args:     []string{"--id", "--json", "--", "Build done", "--submit"},
			wantID:   "--json",
			wantJSON: false,
			wantPos:  []string{"Build done", "--submit"},
		},
		{
			name:     "leading real double-dash terminator",
			args:     []string{"--", "--id", "x", "--json"},
			wantID:   "",
			wantJSON: false,
			wantPos:  []string{"--id", "x", "--json"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := flag.NewFlagSet("test", flag.ContinueOnError)
			id := f.String("id", "", "")
			asJSON := f.Bool("json", false, "")
			submit := f.Bool("submit", false, "")
			pos, err := parseInterleaved(f, tc.args, uiUsage)
			if err != nil {
				t.Fatalf("parseInterleaved(%v) unexpected error: %v", tc.args, err)
			}
			if *id != tc.wantID || *asJSON != tc.wantJSON || *submit != tc.wantSubmit || !reflect.DeepEqual(pos, tc.wantPos) {
				t.Fatalf("parseInterleaved(%v) = (id=%q json=%v submit=%v pos=%v), want (id=%q json=%v submit=%v pos=%v)",
					tc.args, *id, *asJSON, *submit, pos, tc.wantID, tc.wantJSON, tc.wantSubmit, tc.wantPos)
			}
		})
	}
}
