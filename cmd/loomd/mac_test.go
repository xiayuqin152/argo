package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/mac"
)

func TestParseInterspersed(t *testing.T) {
	t.Parallel()
	f := flag.NewFlagSet("x", flag.ContinueOnError)
	fg := f.Bool("allow-foreground", false, "")
	win := f.String("win", "", "")
	pos, err := parseInterspersed(f, []string{"e3", "--allow-foreground", "hello", "--win", "w1", "--", "-5", "--win"})
	if err != nil {
		t.Fatal(err)
	}
	if !*fg || *win != "w1" || strings.Join(pos, "|") != "e3|hello|-5|--win" {
		t.Fatalf("fg %v win %q pos %q", *fg, *win, pos)
	}
}

func TestMacParseInterspersedDoubleDashFlagValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		args      []string
		wantWin   string
		wantCount int
		wantJSON  bool
		wantFG    bool
		wantPos   []string
	}{
		{
			name:      "double-dash flag value keeps parsing trailing flags",
			args:      []string{"--win", "--", "e3", "--count", "2", "--json"},
			wantWin:   "--",
			wantCount: 2,
			wantJSON:  true,
			wantPos:   []string{"e3"},
		},
		{
			name:      "single-dash form with double-dash value",
			args:      []string{"-win", "--", "e3", "--count", "2", "--json"},
			wantWin:   "--",
			wantCount: 2,
			wantJSON:  true,
			wantPos:   []string{"e3"},
		},
		{
			name:      "equals-attached double-dash value",
			args:      []string{"--win=--", "e3", "--count", "2", "--json"},
			wantWin:   "--",
			wantCount: 2,
			wantJSON:  true,
			wantPos:   []string{"e3"},
		},
		{
			name:      "double-dash value followed by real double-dash terminator",
			args:      []string{"--win", "--", "--", "e3", "--count", "2", "--json"},
			wantWin:   "--",
			wantCount: 0,
			wantJSON:  false,
			wantPos:   []string{"e3", "--count", "2", "--json"},
		},
		{
			name:     "bool flag followed by real double-dash terminator",
			args:     []string{"--json", "--", "e3", "--win", "w1"},
			wantWin:  "",
			wantJSON: true,
			wantPos:  []string{"e3", "--win", "w1"},
		},
		{
			name:     "equals bool flag followed by real double-dash terminator",
			args:     []string{"--allow-foreground=false", "--", "e3", "--win", "w1"},
			wantWin:  "",
			wantFG:   false,
			wantPos:  []string{"e3", "--win", "w1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := flag.NewFlagSet("mac", flag.ContinueOnError)
			win := f.String("win", "", "")
			count := f.Int("count", 0, "")
			asJSON := f.Bool("json", false, "")
			fg := f.Bool("allow-foreground", false, "")
			pos, err := parseInterspersed(f, tc.args)
			if err != nil {
				t.Fatalf("parseInterspersed(%v) unexpected error: %v", tc.args, err)
			}
			if *win != tc.wantWin || *count != tc.wantCount || *asJSON != tc.wantJSON || *fg != tc.wantFG || !reflect.DeepEqual(pos, tc.wantPos) {
				t.Fatalf("parseInterspersed(%v) = (win=%q count=%d json=%v fg=%v pos=%v), want (win=%q count=%d json=%v fg=%v pos=%v)",
					tc.args, *win, *count, *asJSON, *fg, pos, tc.wantWin, tc.wantCount, tc.wantJSON, tc.wantFG, tc.wantPos)
			}
		})
	}
}

func TestTargetForms(t *testing.T) {
	t.Parallel()
	a := map[string]any{}
	if err := target(a, "@e12"); err != nil || a["ref"] != "e12" {
		t.Fatalf("%v %v", a, err)
	}
	a = map[string]any{}
	if err := target(a, "10,-20"); err != nil || a["x"] != 10 || a["y"] != -20 {
		t.Fatalf("%v %v", a, err)
	}
	if err := target(map[string]any{}, "button"); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("bad target: %v", err)
	}
}

func TestMacObservationOptionsAndForegroundRefusal(t *testing.T) {
	if isolate(t) {
		return
	}
	env := newCLIEnv(t, true)
	if _, err := capture(t, func() error { return MacMain([]string{"tree", "Notes", "--max-nodes", "100", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(t, func() error { return MacMain([]string{"screenshot", "42", "--max-size", "800", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, call := range env.hostCalls() {
		if call.Op == "tree" {
			seen["nodes"] = call.Args["maxNodes"] == float64(100)
		}
		if call.Op == "screenshot" {
			seen["size"] = call.Args["maxSize"] == float64(800)
		}
	}
	if !seen["nodes"] || !seen["size"] {
		t.Fatalf("observation options: %v", env.hostCalls())
	}
	before := len(env.hostCalls())
	if _, err := capture(t, func() error { return MacMain([]string{"click", "e1", "--allow-foreground"}) }); err == nil || !strings.Contains(err.Error(), "后台") {
		t.Fatalf("foreground refusal: %v", err)
	}
	if len(env.hostCalls()) != before {
		t.Fatal("foreground request reached the Mac host")
	}
	shot := filepath.Join(t.TempDir(), "shot.png")
	raw := json.RawMessage(`{"png":"` + base64.StdEncoding.EncodeToString([]byte("png-data")) + `","width":800,"height":500,"scale":0.5,"window":42}`)
	output, err := capture(t, func() error { return printReply("screenshot", &mac.Reply{Result: raw, Effect: "L1"}, true, shot) })
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(output), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["scale"] != 0.5 || meta["width"] != float64(800) || meta["file"] != shot || meta["png"] != nil {
		t.Fatalf("screenshot coordinates metadata: %s", output)
	}
}

const cliToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// cliEnv runs a control socket with the mac hub and a fake Mac host whose
// file system is a map.
type cliEnv struct {
	hub   *mac.Hub
	srv   *httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	parts map[string][]byte
	ops   []string
	calls []hostCall
}

// hostCall is one request the fake Mac host actually received.
type hostCall struct {
	Op   string
	Args map[string]any
}

func (e *cliEnv) hostCalls() []hostCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]hostCall(nil), e.calls...)
}

func newCLIEnv(t *testing.T, withHost bool) *cliEnv {
	t.Helper()
	dir, err := os.MkdirTemp("", "lcli")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("XDG_STATE_HOME", dir)
	e := &cliEnv{files: map[string][]byte{}, parts: map[string][]byte{}}
	e.hub = mac.New(mac.Options{Token: func() string { return cliToken }})
	mux := http.NewServeMux()
	e.hub.Register(mux)
	e.srv = httptest.NewServer(auth.New(cliToken, auth.MemorySessions(cliToken)).Wrap(mux))
	cs := control.NewServer()
	e.hub.RegisterControl(cs)
	path, _ := control.SocketPath()
	if err := cs.Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); e.hub.Close(); e.srv.Close() })
	if withHost {
		e.startHost(t)
	}
	return e
}

func (e *cliEnv) startHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/api/mac/host", &websocket.DialOptions{HTTPHeader: http.Header{
		"Authorization": {"Bearer " + cliToken}, "Origin": {e.srv.URL},
	}})
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(32 << 20)
	t.Cleanup(func() { conn.CloseNow() })
	go func() {
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var r struct {
				ID   int64          `json:"id"`
				Op   string         `json:"op"`
				Type string         `json:"type"`
				Args map[string]any `json:"args"`
			}
			json.Unmarshal(b, &r)
			if r.Type != "" {
				continue
			}
			out, _ := json.Marshal(e.reply(r.Op, r.Args, r.ID))
			conn.Write(context.Background(), websocket.MessageText, out)
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); !e.hub.Connected(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("host not connected")
		}
	}
}

func (e *cliEnv) reply(op string, args map[string]any, id int64) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ops = append(e.ops, op)
	e.calls = append(e.calls, hostCall{Op: op, Args: args})
	res := map[string]any{"id": id, "effect": "L0"}
	path, _ := args["path"].(string)
	switch op {
	case "fs.write":
		b, _ := base64.StdEncoding.DecodeString(args["data"].(string))
		up := args["upload"].(string)
		e.parts[up] = append(e.parts[up], b...)
		if len(e.parts[up]) == int(args["total"].(float64)) {
			e.files[path] = e.parts[up]
		}
		res["result"] = map[string]any{}
	case "fs.read":
		data := e.files[path]
		off, n := int(args["offset"].(float64)), int(args["length"].(float64))
		end := min(off+n, len(data))
		res["result"] = map[string]any{"data": base64.StdEncoding.EncodeToString(data[off:end]), "size": len(data)}
	case "screenshot":
		res["result"] = map[string]any{"png": base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nxx"))}
	case "tree":
		res["result"] = map[string]any{"tree": "window \"Notes\"\n  button \"OK\" [ref=e1]\n"}
	case "click":
		res["result"], res["effect"], res["escalation"] = map[string]any{}, "L3", "L3"
	default:
		res["result"] = map[string]any{"op": op, "args": args}
	}
	return res
}

// capture runs fn with stdout redirected and returns what it printed.
func capture(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); done <- b }()
	ferr := fn()
	os.Stdout = old
	w.Close()
	return string(<-done), ferr
}

func TestMacCLIEndToEnd(t *testing.T) {
	if isolate(t) {
		return
	}
	newCLIEnv(t, true)
	dir := t.TempDir()
	src := filepath.Join(dir, "in.bin")
	data := bytes.Repeat([]byte("abcdefgh"), (5<<20)/8+3) // two chunks
	os.WriteFile(src, data, 0600)
	if _, err := capture(t, func() error { return MacMain([]string{"fs", "write", "~/x.bin", "--from", src, "--overwrite"}) }); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.bin")
	if _, err := capture(t, func() error { return MacMain([]string{"fs", "read", "~/x.bin", "-o", dst}) }); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, data) {
		t.Fatalf("round trip: %d bytes", len(got))
	}
	shot := filepath.Join(dir, "w.png")
	if out, err := capture(t, func() error { return MacMain([]string{"screenshot", "w1", "-o", shot}) }); err != nil || strings.TrimSpace(out) != shot {
		t.Fatalf("screenshot %q %v", out, err)
	}
	if b, _ := os.ReadFile(shot); !bytes.HasPrefix(b, []byte("\x89PNG")) {
		t.Fatal("screenshot file is not the PNG")
	}
	if out, err := capture(t, func() error { return MacMain([]string{"tree", "Notes"}) }); err != nil || !strings.Contains(out, "[ref=e1]") {
		t.Fatalf("tree %q %v", out, err)
	}
	out, err := capture(t, func() error { return MacMain([]string{"click", "e1", "--json"}) })
	var rep mac.Reply
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || rep.Escalation != "L3" {
		t.Fatalf("click --json %q %v", out, err)
	}
	out, err = capture(t, func() error { return MacMain([]string{"type", "10,20", "hello world"}) })
	if err != nil || !strings.Contains(out, `"text": "hello world"`) || !strings.Contains(out, `"x": 10`) {
		t.Fatalf("type %q %v", out, err)
	}
	if err := MacMain([]string{"press", "1,2"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("press by coordinates: %v", err)
	}
	if err := MacMain([]string{"nope"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("unknown: %v", err)
	}
}

func TestMacFSFindUsesNativeRequestKeys(t *testing.T) {
	if isolate(t) {
		return
	}
	env := newCLIEnv(t, true)
	out, err := capture(t, func() error {
		return MacMain([]string{"fs", "find", "~", "Argo.app", "--max-depth", "3", "--limit", "5", "--json"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var rep mac.Reply
	if json.Unmarshal([]byte(out), &rep) != nil {
		t.Fatalf("fs find --json output %q", out)
	}
	var find *hostCall
	count := 0
	for _, c := range env.hostCalls() {
		if c.Op == "fs.find" {
			count++
			find = &c
		}
	}
	if count != 1 || find == nil {
		t.Fatalf("the fake Mac host received %d fs.find requests; want 1", count)
	}
	want := map[string]any{"path": "~", "name": "Argo.app", "maxDepth": float64(3), "maxResults": float64(5)}
	if !reflect.DeepEqual(find.Args, want) {
		t.Fatalf("fs.find args = %#v, want %#v", find.Args, want)
	}
	for _, legacy := range []string{"pattern", "limit"} {
		if _, ok := find.Args[legacy]; ok {
			t.Fatalf("fs.find still sends legacy key %q: %#v", legacy, find.Args)
		}
	}
}

func TestMacOpenInAppRefusesForegroundLauncher(t *testing.T) {
	if isolate(t) {
		return
	}
	env := newCLIEnv(t, true)
	_, err := capture(t, func() error { return MacMain([]string{"open", "/srv/data/w/feat", "--in", "vscode", "--json"}) })
	if err == nil || !strings.Contains(err.Error(), "前台") {
		t.Fatalf("open --in refusal: %v", err)
	}
	for _, call := range env.hostCalls() {
		if call.Op == "open" {
			t.Fatal("foreground opener reached the Mac")
		}
	}
	if _, err := capture(t, func() error { return MacMain([]string{"open", "https://example.com"}) }); err != nil {
		t.Fatal(err)
	}
	calls := env.hostCalls()
	last := calls[len(calls)-1]
	if last.Op != "open" || !reflect.DeepEqual(last.Args, map[string]any{"target": "https://example.com"}) {
		t.Fatalf("plain open args = %#v", last.Args)
	}
}

func TestPrintReplyTreeCompactAndJSON(t *testing.T) {
	t.Parallel()
	rep := &mac.Reply{
		Result: json.RawMessage(`{"tree":"window \"Notes\"\n  button \"OK\" [ref=e1]\n","nodes":2,"truncated":false,"window":{"id":7},"note":"坐标"}`),
		Effect: "L1",
	}
	out, err := capture(t, func() error { return printReply("tree", rep, false, "") })
	if err != nil {
		t.Fatal(err)
	}
	if want := "window \"Notes\"\n  button \"OK\" [ref=e1]\n"; out != want {
		t.Fatalf("tree text = %q, want %q", out, want)
	}

	out, err = capture(t, func() error { return printReply("tree", rep, true, "") })
	if err != nil {
		t.Fatal(err)
	}
	var got mac.Reply
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("tree --json %q: %v", out, err)
	}
	var result map[string]any
	if err := json.Unmarshal(got.Result, &result); err != nil {
		t.Fatalf("tree --json result %q: %v", got.Result, err)
	}
	if result["tree"] != "window \"Notes\"\n  button \"OK\" [ref=e1]\n" ||
		result["nodes"] != float64(2) || result["truncated"] != false || result["note"] != "坐标" {
		t.Fatalf("tree --json lost metadata: %#v", result)
	}

	clip := &mac.Reply{Result: json.RawMessage(`{"text":"hello"}`)}
	out, err = capture(t, func() error { return printReply("clip.get", clip, false, "") })
	if err != nil {
		t.Fatal(err)
	}
	if out != "hello\n" {
		t.Fatalf("clip text = %q; tree formatting must not change clipboard output", out)
	}
}

func TestMacCLIDisconnected(t *testing.T) {
	if isolate(t) {
		return
	}
	newCLIEnv(t, false)
	_, err := capture(t, func() error { return MacMain([]string{"status"}) })
	if control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("got %v", err)
	}
}
