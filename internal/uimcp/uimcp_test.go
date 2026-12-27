package uimcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"loom/internal/control"
	"loom/internal/uibus"
)

type sent struct {
	method string
	params string
}

// serve answers the requests in lines with a server whose control call is
// fake (it records what it was asked and fails with failWith when set).
func serve(t *testing.T, failWith error, lines ...string) ([]sent, []map[string]any) {
	t.Helper()
	var calls []sent
	var mu sync.Mutex // tools/call requests run concurrently
	m := &MCP{Version: "test", Dir: "/w/proj", Call: func(_ context.Context, method string, params any) (uibus.Result, error) {
		b, _ := json.Marshal(params)
		mu.Lock()
		calls = append(calls, sent{method, string(b)})
		mu.Unlock()
		if failWith != nil {
			return uibus.Result{}, failWith
		}
		return uibus.Result{Op: strings.TrimPrefix(method, "ui."), Path: "/w/proj/x"}, nil
	}}
	pr, pw := io.Pipe()
	done := make(chan []map[string]any)
	go func() {
		var out []map[string]any
		dec := json.NewDecoder(pr)
		for {
			var r map[string]any
			if dec.Decode(&r) != nil {
				break
			}
			out = append(out, r)
		}
		done <- out
	}()
	if err := m.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), pw); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	slices.SortFunc(calls, func(a, b sent) int { return strings.Compare(a.method, b.method) })
	return calls, <-done
}

func call(id int, name string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	return string(b)
}

func result(t *testing.T, replies []map[string]any, id int) (string, bool) {
	t.Helper()
	for _, r := range replies {
		if r["id"] == float64(id) {
			res := r["result"].(map[string]any)
			text := res["content"].([]any)[0].(map[string]any)["text"].(string)
			return text, res["isError"] == true
		}
	}
	t.Fatalf("no reply %d in %v", id, replies)
	return "", false
}

// FT169-01: exactly ui_open, ui_diff and ui_preview, each the same control
// method `loomd ui` calls, paths resolved against the Agent's directory.
func TestUIToolsCallTheUIControlMethods(t *testing.T) {
	t.Parallel()
	calls, replies := serve(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		call(2, "ui_open", map[string]any{"path": "src/a.go", "line": 12, "column": 3}),
		call(3, "ui_diff", map[string]any{"path": "/abs/b.go"}),
		call(4, "ui_preview", map[string]any{"path": "out/report.html"}),
		call(5, "ui_open", map[string]any{"path": ""}),
		call(6, "ui_open", map[string]any{"path": "a", "line": "x"}),
		call(7, "ui_notify", map[string]any{"path": "/w/a", "title": "x"}), // not a tool, even with a path
	)
	var names []string
	wantDesc := map[string]string{"ui_open": "行号", "ui_diff": "内置审阅", "ui_preview": "预览文件"}
	for _, r := range replies {
		if r["id"] == float64(1) {
			for _, tool := range r["result"].(map[string]any)["tools"].([]any) {
				tl := tool.(map[string]any)
				name, desc := tl["name"].(string), tl["description"].(string)
				names = append(names, name)
				if !strings.Contains(desc, wantDesc[name]) || !strings.Contains(desc, "不要每改一个文件就打开") {
					t.Errorf("%s description: %s", name, desc)
				}
			}
		}
	}
	if strings.Join(names, ",") != "ui_open,ui_diff,ui_preview" {
		t.Fatalf("tools %v", names)
	}
	want := []sent{ // sorted by method
		{"ui.diff", `{"path":"/abs/b.go"}`},
		{"ui.open", `{"path":"/w/proj/src/a.go","line":12,"column":3}`},
		{"ui.preview", `{"path":"/w/proj/out/report.html"}`},
	}
	if len(calls) != len(want) {
		t.Fatalf("control calls %v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("call %d = %v, want %v", i, calls[i], want[i])
		}
	}
	if text, isErr := result(t, replies, 2); isErr || !strings.Contains(text, "/w/proj/x") {
		t.Fatalf("open result %q %v", text, isErr)
	}
	for _, id := range []int{5, 6, 7} {
		if _, isErr := result(t, replies, id); !isErr {
			t.Fatalf("call %d accepted", id)
		}
	}
}

// A refused or unconnected call is a tool error that says why, not a crash.
func TestUIToolErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err  error
		want string
	}{
		{control.Disconnected("界面操作"), "Argo 窗口当前没有连上"},
		{&control.Error{Msg: "路径不在工作区根目录内", Code: control.CodeUsage}, "参数错误：路径不在工作区根目录内"},
		{errors.New("Argo 没有在运行"), "Argo 没有在运行"},
	} {
		_, replies := serve(t, c.err, call(1, "ui_open", map[string]any{"path": "/w/a"}))
		if text, isErr := result(t, replies, 1); !isErr || !strings.HasPrefix(text, c.want) {
			t.Fatalf("%v → %q %v", c.err, text, isErr)
		}
	}
}

// The server reports its client's initialize (「已连上」, FT68-02).
func TestUIMCPReportsConnected(t *testing.T) {
	t.Parallel()
	n := 0
	m := &MCP{Version: "test", Connected: func() { n++ }}
	var out strings.Builder
	if err := m.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "指定行") || !strings.Contains(out.String(), "内置审阅") {
		t.Errorf("missing file navigation or review instructions: %s", out.String())
	}
	if n != 1 {
		t.Fatalf("Connected ran %d times", n)
	}
}
