package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/paths"
)

// FT17-02: the export of a history session is its turns split at each
// prompt, tool calls with the result the CLI recorded, the native text of
// an answer past the 12000-character entry cap, a duplicated record once,
// credentials masked before anything reaches the page.
func TestSessionExportReadsTheWholeSessionMasked(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "export")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	long := strings.Repeat("长", 12500) + "END"
	rec := func(body string) string {
		return `{"sessionId":"` + id + `","cwd":"` + root + `",` + body + "}\n"
	}
	turn2 := rec(`"type":"user","timestamp":"2026-11-06T09:00:06.000Z","uuid":"u2","message":{"role":"user","content":"第二问"}`)
	head := rec(`"type":"user","timestamp":"2026-11-06T09:00:00.000Z","uuid":"u1","message":{"role":"user","content":"排查 token=SECRETVALUE42 的问题"}`) +
		rec(`"message":{"content":[{"type":"text","text":"先跑测试"}]},"type":"assistant","timestamp":"2026-11-06T09:00:01.000Z","uuid":"a1"`) +
		rec(`"message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}}]},"type":"assistant","timestamp":"2026-11-06T09:00:02.000Z","uuid":"a2"`) +
		rec(`"type":"user","timestamp":"2026-11-06T09:00:03.000Z","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"FAIL"}]}`) +
		rec(`"message":{"content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go vet ./..."}}]},"type":"assistant","timestamp":"2026-11-06T09:00:04.000Z","uuid":"a3"`) +
		rec(`"type":"user","timestamp":"2026-11-06T09:00:04.500Z","uuid":"r2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}`) +
		rec(`"message":{"content":[{"type":"text","text":"`+long+`"}]},"type":"assistant","timestamp":"2026-11-06T09:00:05.000Z","uuid":"a4"`)
	dup := rec(`"message":{"content":[{"type":"text","text":"` + long + `"}]},"type":"assistant","timestamp":"2026-11-06T09:00:05.000Z","uuid":"a4"`)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), id+".jsonl"),
		head+dup+turn2+rec(`"message":{"content":[{"type":"text","text":"好"}]},"type":"assistant","timestamp":"2026-11-06T09:00:07.000Z","uuid":"a5"`))

	var v exportView
	e.api(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(ws), nil, &v)
	if v.Engine != "claude" || v.ID != id || !v.Masked || v.Earlier != 0 || len(v.Turns) != 2 {
		t.Fatalf("export: %+v", v)
	}
	t1, t2 := v.Turns[0], v.Turns[1]
	if t1.Prompt != "排查 token=*** 的问题" || t1.Offset != 0 || t2.Prompt != "第二问" || t2.Offset != int64(len(head)+len(dup)) {
		t.Fatalf("prompts/offsets: %q@%d %q@%d", t1.Prompt, t1.Offset, t2.Prompt, t2.Offset)
	}
	got := []string{}
	for _, it := range t1.Items {
		switch {
		case it.Tool:
			got = append(got, "tool:"+it.Text+"|"+it.Command+map[bool]string{true: " ended", false: ""}[it.Ended]+map[bool]string{true: " failed", false: ""}[it.Failed])
		case len(it.Text) > 100:
			got = append(got, it.Role+":long")
		default:
			got = append(got, it.Role+":"+it.Text)
		}
	}
	want := []string{"assistant:先跑测试", "tool:跑测试|go test ./... ended failed", "tool:检查代码|go vet ./... ended", "assistant:long"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("items:\n got %q\nwant %q", got, want)
	}
	if last := t1.Items[3].Text; last != long {
		t.Fatalf("clipped answer not restored: %d runes, tail %q", len([]rune(last)), last[len(last)-6:])
	}
	if len(t2.Items) != 1 || t2.Items[0].Text != "好" {
		t.Fatalf("turn 2: %+v", t2.Items)
	}
	if w := e.do(http.MethodGet, "/api/sessions/"+id+"/export?ws="+url.QueryEscape(e.workspace(sessionRoot(t, e, "other"))), nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("another workspace's session: %d %s", w.Code, w.Body)
	}
}

// boundTurns keeps the newest turns that fit; the newest always stays.
func TestExportBoundKeepsTheNewestTurns(t *testing.T) {
	t.Parallel()
	turn := func(n int) exportTurn { return exportTurn{Prompt: strings.Repeat("x", n), Items: []exportItem{}} }
	for _, c := range []struct {
		sizes   []int
		max     int
		kept    int
		earlier int
	}{
		{[]int{3, 3, 3}, 9, 3, 0},
		{[]int{3, 3, 3}, 8, 2, 1},
		{[]int{3, 3, 30}, 8, 1, 2},
		{nil, 8, 0, 0},
	} {
		var in []exportTurn
		for _, n := range c.sizes {
			in = append(in, turn(n))
		}
		kept, earlier := boundTurns(in, c.max)
		if len(kept) != c.kept || earlier != c.earlier || len(kept) > 0 && len(kept[len(kept)-1].Prompt) != c.sizes[len(c.sizes)-1] {
			t.Fatalf("%v max %d: kept %d earlier %d", c.sizes, c.max, len(kept), earlier)
		}
	}
}

// The export file: masked again, never replacing a file, nothing left when
// the write fails (and a retry works), downloadable through the workspace
// scope, deleted only inside the exports directory.
func TestExportFileWriteRetryAndDelete(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "files"))
	dir, err := paths.SessionExports(ws)
	if err != nil {
		t.Fatal(err)
	}
	post := func(name, text string) (int, string) {
		w := e.do(http.MethodPost, "/api/exports", map[string]string{"ws": ws, "name": name, "text": text}, bearer)
		var out struct{ Path string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Path
	}
	listing := func() []string {
		list, _ := os.ReadDir(dir)
		var names []string
		for _, f := range list {
			names = append(names, f.Name())
		}
		return names
	}

	orig := exportSync
	exportSync = func(*os.File) error { return errors.New("disk full") }
	if code, _ := post("修复/限流", "x"); code != http.StatusInternalServerError {
		t.Fatalf("failed write: %d", code)
	}
	if left := listing(); len(left) != 0 {
		t.Fatalf("a failed write left %q", left)
	}
	exportSync = orig
	code, first := post("修复/限流", "Authorization: Bearer abcdefgh123")
	if code != http.StatusOK || first != filepath.Join(dir, "限流.md") {
		t.Fatalf("retry: %d %q", code, first)
	}
	if b, _ := os.ReadFile(first); string(b) != "Authorization: Bearer ***" {
		t.Fatalf("not masked on write: %q", b)
	}
	if _, second := post("限流.md", "二"); second != filepath.Join(dir, "限流 2.md") {
		t.Fatalf("same name: %q", second)
	}
	if b, _ := os.ReadFile(first); string(b) != "Authorization: Bearer ***" {
		t.Fatalf("first file replaced: %q", b)
	}
	if w := e.do(http.MethodGet, "/api/download?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(first), nil, bearer); w.Code != http.StatusOK || w.Body.String() != "Authorization: Bearer ***" {
		t.Fatalf("download: %d %q", w.Code, w.Body)
	}
	outside := filepath.Join(e.home, "keep.md")
	write(t, outside, "keep")
	for _, p := range []string{outside, filepath.Join(dir, "..", "keep.md")} {
		if w := e.do(http.MethodDelete, "/api/exports?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(p), nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("delete %s: %d", p, w.Code)
		}
	}
	if w := e.do(http.MethodDelete, "/api/exports?ws="+url.QueryEscape(ws)+"&path="+url.QueryEscape(first), nil, bearer); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if left := listing(); len(left) != 1 || left[0] != "限流 2.md" {
		t.Fatalf("after delete: %q", left)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
}
