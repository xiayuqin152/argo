package mac

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
	"loom/internal/control"
)

var pngBytes = []byte("\x89PNG\r\n\x1a\nfake")

func TestBackgroundControlArgs(t *testing.T) {
	for _, op := range []string{"click", "press", "setvalue", "type", "key"} {
		args := map[string]any{"ref": "e1", "allowForeground": true}
		if op == "setvalue" {
			args["value"] = "hello"
		}
		if op == "type" {
			args["text"] = "hello"
		}
		if op == "key" {
			args["keys"] = "Enter"
		}
		raw, _ := json.Marshal(args)
		if _, err := CheckArgs(op, raw); err == nil || !strings.Contains(err.Error(), "后台") {
			t.Fatalf("%s allowed foreground: %v", op, err)
		}
	}
	for _, tc := range []struct {
		op, args string
		ok       bool
	}{
		{"tree", `{"target":"42","maxNodes":200}`, true},
		{"tree", `{"target":"42","maxNodes":1201}`, false},
		{"screenshot", `{"target":"42","maxSize":1280}`, true},
		{"screenshot", `{"target":"42","maxSize":255}`, false},
		{"screenshot", `{"target":"42","maxSize":true}`, false},
		{"open", `{"target":"/tmp/example","in":"finder"}`, false},
	} {
		if _, err := CheckArgs(tc.op, json.RawMessage(tc.args)); (err == nil) != tc.ok {
			t.Errorf("%s %s: %v", tc.op, tc.args, err)
		}
	}
	for _, tool := range Tools() {
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if _, ok := props["allowForeground"]; ok {
			t.Errorf("%s still offers foreground takeover", tool["name"])
		}
		if tool["name"] == "mac_open" && props["in"] != nil {
			t.Error("Mac MCP still offers the foreground-only UI opener")
		}
	}
}

// validCalls has a valid call for every op and the args the host must see.
var validCalls = map[string]struct {
	args map[string]any
	want map[string]any
}{
	"device.status": {},
	"run":           {args: map[string]any{"tool": "/usr/bin/xcrun", "argv": []string{"simctl", "list"}, "timeoutMs": 1000}},
	"status":        {},
	"apps":          {},
	"windows":       {args: map[string]any{"app": "Safari"}},
	"tree":          {args: map[string]any{"target": "w12", "depth": 5}, want: map[string]any{"target": "w12", "depth": float64(5)}},
	"screenshot":    {args: map[string]any{"target": "w12"}},
	"click":         {args: map[string]any{"ref": "@e3", "button": "right", "count": 2}, want: map[string]any{"ref": "e3", "button": "right", "count": float64(2)}},
	"press":         {args: map[string]any{"ref": "ref=e4", "allowForeground": false}, want: map[string]any{"ref": "e4", "allowForeground": false}},
	"setvalue":      {args: map[string]any{"ref": "e5", "value": "你好"}},
	"type":          {args: map[string]any{"x": 10, "y": 20, "win": "w1", "text": "abc"}, want: map[string]any{"x": float64(10), "y": float64(20), "win": "w1", "text": "abc"}},
	"key":           {args: map[string]any{"keys": "cmd+s"}},
	"open":          {args: map[string]any{"target": "https://example.com/a"}},
	"fs.ls":         {args: map[string]any{"path": "~/Documents"}},
	"fs.stat":       {args: map[string]any{"path": "/Users/me/a.txt"}},
	"fs.read":       {args: map[string]any{"path": "~/a.txt"}, want: map[string]any{"path": "~/a.txt", "length": float64(MaxChunk)}},
	"fs.write":      {args: map[string]any{"path": "~/a.txt", "data": base64.StdEncoding.EncodeToString([]byte("hi")), "offset": 0, "total": 2, "upload": "u1", "overwrite": true}},
	"fs.find":       {args: map[string]any{"path": "~", "name": "*.go", "maxResults": 10, "maxDepth": 3}},
	"clip.get":      {},
	"clip.set":      {args: map[string]any{"text": "copied"}},
}

func resultFor(op string) map[string]any {
	switch op {
	case "screenshot":
		return map[string]any{"png": base64.StdEncoding.EncodeToString(pngBytes), "width": 10}
	case "fs.read":
		return map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("hello")), "size": 5}
	}
	return map[string]any{"op": op}
}

func TestEveryOpRoundTripsThroughControl(t *testing.T) {
	e := newEnv(t)
	fh := e.host(func(r request) map[string]any {
		return map[string]any{"result": resultFor(r.Op), "effect": "L1", "escalation": ""}
	})
	if len(validCalls) != len(Ops) {
		t.Fatalf("validCalls covers %d of %d ops", len(validCalls), len(Ops))
	}
	t.Setenv("LOOM_RUN_ID", "run7")
	t.Setenv("LOOM_TERMINAL_ID", "term3")
	for _, op := range OpNames() {
		c := validCalls[op]
		var rep Reply
		if err := control.Call(context.Background(), MethodPrefix+op, c.args, &rep); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if rep.Effect != "L1" {
			t.Fatalf("%s: effect %q", op, rep.Effect)
		}
		want, _ := json.Marshal(resultFor(op))
		if !jsonEqual(rep.Result, want) {
			t.Fatalf("%s: result %s, want %s", op, rep.Result, want)
		}
		got := fh.requests()
		last := got[len(got)-1]
		if last.Op != op || last.Caller != (Caller{Run: "run7", Terminal: "term3"}) {
			t.Fatalf("%s: host got %+v", op, last)
		}
		wantArgs := c.want
		if wantArgs == nil {
			wantArgs = c.args
		}
		if wantArgs == nil {
			wantArgs = map[string]any{}
		}
		a, _ := json.Marshal(last.Args)
		w, _ := json.Marshal(wantArgs)
		if !jsonEqual(a, w) {
			t.Fatalf("%s: host args %s, want %s", op, a, w)
		}
	}
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ax, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return bytes.Equal(ax, by)
}

func TestDisconnectedIsExitCode3(t *testing.T) {
	newEnv(t)
	err := control.Call(context.Background(), MethodPrefix+"status", nil, nil)
	if control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("got %v (code %d)", err, control.ExitCode(err))
	}
}

func TestTimeoutCancelsOnHost(t *testing.T) {
	e := newEnv(t)
	fh := e.host(func(r request) map[string]any { return nil }) // never answers
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := e.hub.Do(ctx, Caller{}, "apps", nil)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("got %v", err)
	}
	waitFor(t, func() bool {
		for _, r := range fh.requests() {
			if r.Type == "cancel" && r.ID == 1 {
				return true
			}
		}
		return false
	})
}

func TestHostMustUseBearer(t *testing.T) {
	e := newEnv(t)
	// A page has the cookie; it must not become the host.
	id, err := e.sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{"Cookie": {"loom_" + strings.Split(e.srv.URL, ":")[2] + "=" + id}}
	_, resp, err := e.dial("/api/mac/host", h)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie host: err %v resp %v", err, resp)
	}
	// Cookie valid, bearer wrong: the guard lets it through, the hub not.
	h.Set("Authorization", "Bearer "+strings.Repeat("f", 64))
	_, resp, err = e.dial("/api/mac/host", h)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: err %v resp %v", err, resp)
	}
	if e.hub.Connected() {
		t.Fatal("hub took a host without the bearer token")
	}
	// No token at all: the guard refuses.
	_, resp, err = e.dial("/api/mac/host", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: err %v resp %v", err, resp)
	}
}

func TestLaterHostReplacesEarlier(t *testing.T) {
	e := newEnv(t)
	first := e.host(func(r request) map[string]any { return nil })
	done := make(chan error, 1)
	go func() {
		_, err := e.hub.Do(context.Background(), Caller{}, "apps", nil)
		done <- err
	}()
	waitFor(t, func() bool { return len(first.requests()) == 1 })
	second := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{"second": true}} })
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "接替") {
			t.Fatalf("pending call on the old host: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending call not failed")
	}
	waitFor(t, func() bool {
		for _, r := range first.requests() {
			if r.Type == "replaced" {
				return true
			}
		}
		return false
	})
	rep, err := e.hub.Do(context.Background(), Caller{}, "apps", nil)
	if err != nil || !strings.Contains(string(rep.Result), "second") {
		t.Fatalf("after replace: %v %v", rep, err)
	}
	_ = second
}

func TestHostErrorCodes(t *testing.T) {
	e := newEnv(t)
	e.host(func(r request) map[string]any {
		switch r.Op {
		case "apps":
			return map[string]any{"error": "Mac 能力已关闭", "code": "off"}
		case "windows":
			return map[string]any{"error": "参数不对", "code": "usage"}
		case "device.status":
			return map[string]any{"error": "通道正在恢复，请稍后重试", "code": "unavailable"}
		case "click":
			return map[string]any{"error": "需要前台", "code": "denied", "effect": "L2", "escalation": "L3"}
		}
		return map[string]any{"effect": "bad effect!"}
	})
	cases := map[string]int{"apps": control.CodeDisconnected, "windows": control.CodeUsage, "device.status": control.CodeDisconnected}
	for op, code := range cases {
		_, err := e.hub.Do(context.Background(), Caller{}, op, nil)
		if control.ExitCode(err) != code {
			t.Fatalf("%s: %v code %d", op, err, control.ExitCode(err))
		}
	}
	_, err := e.hub.Do(context.Background(), Caller{}, "click", json.RawMessage(`{"ref":"e1"}`))
	if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "L3") {
		t.Fatalf("click: %v", err)
	}
	if _, err := e.hub.Do(context.Background(), Caller{}, "status", nil); err == nil {
		t.Fatal("invalid effect accepted")
	}
}

func TestArgumentChecks(t *testing.T) {
	bad := map[string]string{
		"apps":       `{"x":1}`,
		"tree":       `{}`,
		"windows":    `{"app":5}`,
		"click":      `{}`,
		"press":      `{"x":1,"y":2}`,
		"type":       `{"x":1,"text":"a"}`,
		"key":        `{"ref":"button1","keys":"a"}`,
		"open":       `{"target":"javascript:alert(1)"}`,
		"fs.ls":      `{"path":"relative/dir"}`,
		"fs.stat":    `{"path":"/a\u0000b"}`,
		"fs.read":    `{"path":"~/a","offset":33554432}`,
		"fs.write":   `{"path":"~/a","data":"aGk=","offset":1,"total":2,"upload":"u"}`,
		"fs.find":    `{"path":"~","name":"*","maxResults":100000}`,
		"clip.set":   `{"text":"` + strings.Repeat("a", MaxClipboard+1) + `"}`,
		"screenshot": `{"target":"w1","extra":true}`,
		"setvalue":   `{"ref":"e1","value":1}`,
	}
	for op, raw := range bad {
		if _, err := CheckArgs(op, json.RawMessage(raw)); control.ExitCode(err) != control.CodeUsage {
			t.Errorf("%s %s: got %v", op, raw, err)
		}
	}
	// fs.find speaks the native host's names; the old CLI-only names must not
	// be silently accepted and then ignored by the Mac app.
	for _, raw := range []string{
		`{"path":"~","pattern":"*"}`,
		`{"path":"~","name":"*","limit":5}`,
	} {
		if _, err := CheckArgs("fs.find", json.RawMessage(raw)); control.ExitCode(err) != control.CodeUsage {
			t.Errorf("fs.find legacy keys %s: got %v", raw, err)
		}
	}
	for _, target := range []string{"https://a.example/x", "Safari", "Visual Studio Code", "~/Downloads/a.pdf", "/Applications/Xcode.app"} {
		if err := CheckOpenTarget(target); err != nil {
			t.Errorf("open %q refused: %v", target, err)
		}
	}
	for _, target := range []string{"file:///etc/passwd", "x-apple.systempreferences:com.apple", "vscode://cmd", "smb://host/share", "a/b"} {
		if err := CheckOpenTarget(target); err == nil {
			t.Errorf("open %q allowed", target)
		}
	}
}

func TestResultChecks(t *testing.T) {
	e := newEnv(t)
	e.host(func(r request) map[string]any {
		switch r.Op {
		case "screenshot":
			return map[string]any{"result": map[string]any{"png": base64.StdEncoding.EncodeToString([]byte("GIF89a not png"))}}
		case "fs.read":
			return map[string]any{"result": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("too long")), "size": 8}}
		}
		return nil
	})
	if _, err := e.hub.Do(context.Background(), Caller{}, "screenshot", json.RawMessage(`{"target":"w"}`)); err == nil {
		t.Fatal("non-PNG screenshot accepted")
	}
	if _, err := e.hub.Do(context.Background(), Caller{}, "fs.read", json.RawMessage(`{"path":"~/a","length":3}`)); err == nil {
		t.Fatal("over-long read accepted")
	}
}

func TestEventsCarryActivity(t *testing.T) {
	e := newEnv(t)
	page, _, err := e.dial("/api/mac/events", http.Header{"Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatal(err)
	}
	defer page.CloseNow()
	read := func() map[string]any {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, b, err := page.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		return m
	}
	if m := read(); m["type"] != "host" || m["connected"] != false {
		t.Fatalf("first event %v", m)
	}
	fh := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} })
	if m := read(); m["type"] != "host" || m["connected"] != true {
		t.Fatalf("connect event %v", m)
	}
	if _, err := e.hub.Do(context.Background(), Caller{Run: "r1"}, "open", json.RawMessage(`{"target":"https://a.example"}`)); err != nil {
		t.Fatal(err)
	}
	start, end := read(), read()
	if start["type"] != "macActivity" || start["run"] != "r1" || start["op"] != "open" || start["target"] != "https://a.example" || start["done"] != nil {
		t.Fatalf("start %v", start)
	}
	if end["done"] != true || end["ok"] != true || end["effect"] != "L0" {
		t.Fatalf("end %v", end)
	}
	// The host's own events reach the pages too.
	fh.conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"macActivity","takeover":true}`))
	if m := read(); m["takeover"] != true {
		t.Fatalf("host event %v", m)
	}
}

// PM-03: every Agent call is a start/done pair with one id, a page that
// connects while calls run gets them right after the host state, and the Mac
// host is told about the phone operations it does not run itself (its menu
// bar counts them) — also a host that connects mid-operation.
func TestActivityPairsReachLatePagesAndTheHost(t *testing.T) {
	e := newEnv(t)
	header := http.Header{"Authorization": {"Bearer " + testToken}}
	reader := func(c *websocket.Conn) func() map[string]any {
		return func() map[string]any {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			return m
		}
	}
	fh := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L1"} })
	early, _, err := e.dial("/api/mac/events", header)
	if err != nil {
		t.Fatal(err)
	}
	defer early.CloseNow()
	readEarly := reader(early)
	if m := readEarly(); m["type"] != "host" {
		t.Fatalf("first %v", m)
	}

	x, y := 3, 4
	end := e.hub.BeginActivity("r1", "t1", "phone.tap", "手机", ActivityCoords{X: &x, Y: &y})
	start := readEarly()
	id := start["id"]
	if start["type"] != "macActivity" || start["run"] != "r1" || start["op"] != "phone.tap" || start["x"] != 3.0 || start["done"] != nil || id == nil {
		t.Fatalf("start %v", start)
	}
	hostFrame := func(f *fakeHost) request {
		timeout := time.After(5 * time.Second)
		for {
			select {
			case r, ok := <-f.msgs:
				if !ok {
					t.Fatal("host connection ended")
				}
				if r.Type == "activity" {
					return r
				}
			case <-timeout:
				t.Fatal("no activity frame reached the host")
			}
		}
	}
	if r := hostFrame(fh); float64(r.ID) != id || r.Op != "phone.tap" || r.Done {
		t.Fatalf("host start %+v", r)
	}

	late, _, err := e.dial("/api/mac/events", header)
	if err != nil {
		t.Fatal(err)
	}
	defer late.CloseNow()
	readLate := reader(late)
	if m := readLate(); m["type"] != "host" || m["connected"] != true {
		t.Fatalf("late first %v", m)
	}
	if m := readLate(); m["id"] != id || m["op"] != "phone.tap" || m["done"] != nil {
		t.Fatalf("late page did not get the running call: %v", m)
	}
	// A new host (Mac relaunch, another window) learns about it on connect.
	fh2 := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L1"} })
	if r := hostFrame(fh2); float64(r.ID) != id || r.Done {
		t.Fatalf("new host snapshot %+v", r)
	}
	for m := readEarly(); m["type"] != "host"; m = readEarly() {
	}
	for m := readLate(); m["type"] != "host"; m = readLate() {
	}

	end(true)
	for _, read := range []func() map[string]any{readEarly, readLate} {
		if m := read(); m["id"] != id || m["done"] != true || m["ok"] != true {
			t.Fatalf("done %v", m)
		}
	}
	if r := hostFrame(fh2); float64(r.ID) != id || !r.Done {
		t.Fatalf("host done %+v", r)
	}

	// A Mac op: one id for both events, nothing extra for the host (the Mac
	// counts the calls it executes itself).
	if _, err := e.hub.Do(context.Background(), Caller{Run: "r2"}, "apps", nil); err != nil {
		t.Fatal(err)
	}
	a, b := readEarly(), readEarly()
	if a["id"] == nil || a["id"] != b["id"] || a["id"] == id || b["done"] != true || b["effect"] != "L1" {
		t.Fatalf("mac op pair %v %v", a, b)
	}
	time.Sleep(50 * time.Millisecond)
	for _, r := range fh2.requests() {
		if r.Type == "activity" && float64(r.ID) != id {
			t.Fatalf("host told about its own op: %+v", r)
		}
	}
	// Nothing is left running for the next page.
	third, _, err := e.dial("/api/mac/events", header)
	if err != nil {
		t.Fatal(err)
	}
	defer third.CloseNow()
	readThird := reader(third)
	readThird()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, b, err := third.Read(ctx); err == nil {
		t.Fatalf("ended calls replayed: %s", b)
	}
}

func TestEndRunActivityReleasesOnlyThatRunAndIsIdempotent(t *testing.T) {
	e := newEnv(t)
	fh := e.host(nil)
	openPage := func() (*websocket.Conn, func() map[string]any) {
		t.Helper()
		c, _, err := e.dial("/api/mac/events", http.Header{"Authorization": {"Bearer " + testToken}})
		if err != nil {
			t.Fatal(err)
		}
		read := func() map[string]any {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			return m
		}
		if m := read(); m["type"] != "host" {
			t.Fatalf("first frame %v", m)
		}
		return c, read
	}
	readActivity := func(read func() map[string]any) map[string]any {
		for {
			m := read()
			if m["type"] == "macActivity" {
				return m
			}
		}
	}
	nextHost := func() request {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case r := <-fh.msgs:
				if r.Type == "activity" {
					return r
				}
			case <-timeout:
				t.Fatal("no activity frame reached the host")
				return request{}
			}
		}
	}

	page, read := openPage()
	defer page.CloseNow()
	endFirst := e.hub.BeginActivity("run-ended", "t1", "phone.tap", "手机", ActivityCoords{})
	first := readActivity(read)
	endSecond := e.hub.BeginActivity("run-live", "t2", "phone.text", "手机", ActivityCoords{})
	second := readActivity(read)
	if r := nextHost(); r.Done {
		t.Fatalf("unexpected first host done %+v", r)
	}
	if r := nextHost(); r.Done {
		t.Fatalf("unexpected second host done %+v", r)
	}

	e.hub.EndRunActivity("run-ended")
	if m := readActivity(read); m["id"] != first["id"] || m["done"] != true {
		t.Fatalf("run-ended page done %v", m)
	}
	if r := nextHost(); float64(r.ID) != first["id"] || !r.Done {
		t.Fatalf("run-ended host done %+v", r)
	}
	late, lateRead := openPage()
	defer late.CloseNow()
	if m := readActivity(lateRead); m["id"] != second["id"] || m["done"] != nil {
		t.Fatalf("late page must replay only the surviving run: %v", m)
	}
	// The command's own completion after terminal close must not emit a second
	// done; the other run completes normally.
	endFirst(true)
	endSecond(true)
	if m := readActivity(read); m["id"] != second["id"] || m["done"] != true {
		t.Fatalf("surviving run done %v", m)
	}
	e.hub.EndRunActivity("run-ended")
}

func TestPhoneControlReachesLatePagesAndTheHost(t *testing.T) {
	e := newEnv(t)
	fh := e.host(nil)
	nextHost := func() request {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case r := <-fh.msgs:
				if r.Type == "phoneControl" {
					return r
				}
			case <-timeout:
				t.Fatal("no phoneControl frame reached the host")
				return request{}
			}
		}
	}
	type pageConn struct {
		c    *websocket.Conn
		read func() map[string]any
	}
	openPage := func(owner string) pageConn {
		t.Helper()
		header := http.Header{"Authorization": {"Bearer " + testToken}}
		if owner != "" {
			header.Set("Cookie", auth.CookieName(strings.TrimPrefix(e.srv.URL, "http://"))+"="+owner)
		}
		c, _, err := e.dial("/api/mac/events", header)
		if err != nil {
			t.Fatal(err)
		}
		p := pageConn{c: c}
		p.read = func() map[string]any {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			return m
		}
		if m := p.read(); m["type"] != "host" {
			t.Fatalf("first page frame %v", m)
		}
		return p
	}
	readControl := func(p pageConn) map[string]any {
		t.Helper()
		for {
			m := p.read()
			if m["type"] == "phoneControl" {
				return m
			}
		}
	}

	first := openPage("page-a")
	e.hub.SetPhoneControl("page-a", true)
	if m := readControl(first); m["active"] != true {
		t.Fatalf("live page start %v", m)
	}
	if r := nextHost(); !r.Active {
		t.Fatalf("host start %+v", r)
	}
	second := openPage("page-a")
	if m := readControl(second); m["active"] != true {
		t.Fatalf("late page snapshot %v", m)
	}
	first.c.CloseNow()
	select {
	case r := <-fh.msgs:
		if r.Type == "phoneControl" {
			t.Fatalf("one of two pages closing released the hold: %+v", r)
		}
	case <-time.After(100 * time.Millisecond):
	}
	second.c.CloseNow()
	if r := nextHost(); r.Active {
		t.Fatalf("last page closing did not release: %+v", r)
	}

	// An unrelated page must not keep A's hold. B then has an independent
	// takeover, reconnect snapshot and explicit release.
	other := openPage("page-b")
	defer other.c.CloseNow()
	e.hub.SetPhoneControl("page-b", true)
	if m := readControl(other); m["active"] != true {
		t.Fatalf("independent owner start %v", m)
	}
	if r := nextHost(); !r.Active {
		t.Fatalf("independent owner host start %+v", r)
	}
	third := openPage("page-b")
	defer third.c.CloseNow()
	if m := readControl(third); m["active"] != true {
		t.Fatalf("reconnected page snapshot %v", m)
	}
	e.hub.SetPhoneControl("page-b", false)
	if m := readControl(third); m["active"] != false {
		t.Fatalf("page release %v", m)
	}
	if r := nextHost(); r.Active {
		t.Fatalf("host release %+v", r)
	}
}

// memFS is a fake host's file system for the chunked read and write.
type memFS struct {
	mu      sync.Mutex
	files   map[string][]byte
	uploads map[string][]byte
	calls   int
}

func (m *memFS) reply(r request) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	path, _ := r.Args["path"].(string)
	switch r.Op {
	case "fs.read":
		data := m.files[path]
		off, n := int(r.Args["offset"].(float64)), int(r.Args["length"].(float64))
		end := min(off+n, len(data))
		return map[string]any{"result": map[string]any{"data": base64.StdEncoding.EncodeToString(data[off:end]), "size": len(data)}}
	case "fs.write":
		b, _ := base64.StdEncoding.DecodeString(r.Args["data"].(string))
		up := r.Args["upload"].(string)
		if int(r.Args["offset"].(float64)) != len(m.uploads[up]) {
			return map[string]any{"error": "out of order"}
		}
		m.uploads[up] = append(m.uploads[up], b...)
		if len(m.uploads[up]) == int(r.Args["total"].(float64)) {
			m.files[path] = m.uploads[up]
			delete(m.uploads, up)
		}
		return map[string]any{"result": map[string]any{}}
	}
	return map[string]any{"error": "unexpected"}
}

func TestReadWriteFileInChunks(t *testing.T) {
	e := newEnv(t)
	fs := &memFS{files: map[string][]byte{}, uploads: map[string][]byte{}}
	e.host(fs.reply)
	call := func(ctx context.Context, op string, args map[string]any) (*Reply, error) {
		raw, _ := json.Marshal(args)
		return e.hub.Do(ctx, Caller{}, op, raw)
	}
	data := bytes.Repeat([]byte("0123456789"), (9<<20)/10)
	if _, err := WriteFile(context.Background(), call, "~/big.bin", data, false); err != nil {
		t.Fatal(err)
	}
	if fs.calls != 3 {
		t.Fatalf("write took %d calls", fs.calls)
	}
	got, err := ReadFile(context.Background(), call, "~/big.bin")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back %d bytes, %v", len(got), err)
	}
	if _, err := WriteFile(context.Background(), call, "~/x", make([]byte, MaxFile+1), false); err == nil {
		t.Fatal("over-limit write allowed")
	}
	// An empty file is one empty chunk.
	if _, err := WriteFile(context.Background(), call, "~/empty", nil, false); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadFile(context.Background(), call, "~/empty"); err != nil || len(got) != 0 {
		t.Fatalf("empty: %q %v", got, err)
	}
}

func TestReadFileChunkConsistency(t *testing.T) {
	chunk := func(data string, size int, version string) *Reply {
		result := map[string]any{"data": base64.StdEncoding.EncodeToString([]byte(data)), "size": size}
		if version != "" {
			result["version"] = version
		}
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return &Reply{Result: raw}
	}
	first := chunk("AA", 4, "v1")
	legacy := chunk("AA", 4, "")
	for _, tc := range []struct {
		name        string
		first, next *Reply
		want        string
	}{
		{"stable", first, &Reply{Result: json.RawMessage(`{"data":"QkM=","size":4,"version":"v1","offset":2}`)}, "AABC"},
		{"legacy", legacy, chunk("BC", 4, ""), "AABC"},
		{"same-size replacement", first, chunk("BB", 4, "v2"), ""},
		{"version lost", first, chunk("BB", 4, ""), ""},
		{"version appeared", legacy, chunk("BB", 4, "v2"), ""},
		{"shrank", legacy, chunk("B", 3, ""), ""},
		{"grew", legacy, chunk("BC", 5, ""), ""},
		{"no progress", first, chunk("", 4, "v1"), ""},
		{"past end", first, chunk("BCD", 4, "v1"), ""},
		{"repeated offset", first, &Reply{Result: json.RawMessage(`{"data":"QUE=","size":4,"version":"v1","offset":0}`)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := func(_ context.Context, op string, args map[string]any) (*Reply, error) {
				if op != "fs.read" {
					t.Fatalf("unexpected request: %s %v", op, args)
				}
				if args["offset"] == 0 && args["length"] == MaxChunk {
					return tc.first, nil
				}
				if args["offset"] != 2 || args["length"] != 2 {
					t.Fatalf("unexpected remaining range: %v", args)
				}
				return tc.next, nil
			}
			got, err := ReadFile(context.Background(), call, "~/file")
			if tc.want == "" {
				if got != nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "重试") {
					t.Fatalf("expected retry without data, got %q, %v", got, err)
				}
			} else if err != nil || string(got) != tc.want {
				t.Fatalf("got %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestReadFileRefusesOversize(t *testing.T) {
	e := newEnv(t)
	e.host(func(r request) map[string]any {
		return map[string]any{"result": map[string]any{"data": "", "size": MaxFile + 1}}
	})
	call := func(ctx context.Context, op string, args map[string]any) (*Reply, error) {
		raw, _ := json.Marshal(args)
		return e.hub.Do(ctx, Caller{}, op, raw)
	}
	if _, err := ReadFile(context.Background(), call, "~/huge"); err == nil || !strings.Contains(err.Error(), "32 MiB") {
		t.Fatalf("got %v", err)
	}
}

func TestRequestForChannels(t *testing.T) {
	e := newEnv(t)
	if err := e.hub.Request(context.Background(), "channel.open", map[string]any{"name": "adb"}); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("disconnected: %v", err)
	}
	fh := e.host(func(r request) map[string]any {
		if r.Op == "channel.open" && r.Args["tcp"] != nil {
			return map[string]any{"error": "用户拒绝了 TCP 端口", "code": "denied"}
		}
		return map[string]any{"result": map[string]any{}}
	})
	if err := e.hub.Request(context.Background(), "channel.open", map[string]any{"name": "adb"}); err != nil {
		t.Fatal(err)
	}
	if err := e.hub.Request(context.Background(), "channel.open", map[string]any{"name": "adb", "tcp": 15037}); err == nil {
		t.Fatal("denied open succeeded")
	}
	if r := fh.requests()[0]; r.Op != "channel.open" || r.Args["name"] != "adb" {
		t.Fatalf("host got %+v", r)
	}
	// Internal ops are not control methods.
	if err := control.Call(context.Background(), MethodPrefix+"channel.open", nil, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("channel.open over control: %v", err)
	}
}

func TestMidCallDisconnectIsExit3(t *testing.T) {
	e := newEnv(t)
	first := e.host(func(r request) map[string]any { return nil })
	done := make(chan error, 1)
	go func() { _, err := e.hub.Do(context.Background(), Caller{}, "apps", nil); done <- err }()
	waitFor(t, func() bool { return len(first.requests()) > 0 })
	first.conn.CloseNow()
	select {
	case err := <-done:
		if control.ExitCode(err) != 3 {
			t.Fatalf("disconnect: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("hung")
	}
}

func TestMasterOffRevokesDaemonChannels(t *testing.T) {
	e := newEnv(t)
	revoked := make(chan bool, 1)
	e.hub.opts.RevokeChannels = func(phone bool) { revoked <- phone }
	host := e.host(func(r request) map[string]any { return nil })
	b := []byte(`{"type":"status","state":{"enabled":false}}`)
	if err := host.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	select {
	case phone := <-revoked:
		if phone {
			t.Fatal("only phone revoked")
		}
	case <-time.After(time.Second):
		t.Fatal("not revoked")
	}
}

func TestHostPhoneControlWireOrderConvergence(t *testing.T) {
	e := newEnv(t)
	fh := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}} })

	openPage := func(owner string) *websocket.Conn {
		t.Helper()
		header := http.Header{"Authorization": {"Bearer " + testToken}}
		header.Set("Cookie", auth.CookieName(strings.TrimPrefix(e.srv.URL, "http://"))+"="+owner)
		c, _, err := e.dial("/api/mac/events", header)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		if m["type"] != "host" {
			t.Fatalf("first page frame %v", m)
		}
		return c
	}

	currentHost := func() *host {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return e.hub.host
	}

	barrier := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.hub.Request(ctx, "status", nil); err != nil {
			t.Fatalf("barrier request failed: %v", err)
		}
	}

	phoneControlFrames := func() []bool {
		var out []bool
		for _, r := range fh.requests() {
			if r.Type == "phoneControl" {
				out = append(out, r.Active)
			}
		}
		return out
	}

	hs := currentHost()

	// Case 1: SetPhoneControl(true) transitions under h.mu, then the owner's last
	// page closes (flipping h.phoneControl back to false) and reaches hs.wmu
	// BEFORE the earlier true transition calls syncPhoneControlHost.
	pA := openPage("owner-a")
	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.hub.mu.Lock()
	if e.hub.phoneControlDesired == nil {
		e.hub.phoneControlDesired = map[string]bool{}
	}
	e.hub.phoneControlDesired["owner-a"] = true
	hsA, changedA := e.hub.syncPhoneControlLocked("owner-a", nil)
	e.hub.mu.Unlock()
	if !changedA || hsA != hs {
		hs.wmu.Release(1)
		t.Fatalf("expected initial phoneControl transition on current host: changed=%v", changedA)
	}

	// Closing pA makes serveEvents' defer run syncPhoneControlLocked -> false and
	// wait on hs.wmu first; release hs.wmu so the false transition runs first, then
	// run the delayed syncPhoneControlHost from the earlier true transition.
	pA.CloseNow()
	waitFor(t, func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return !e.hub.phoneControl && len(e.hub.subs) == 0
	})
	hs.wmu.Release(1)
	barrier()

	e.hub.syncPhoneControlHost(hsA)
	barrier()

	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	sent := hs.sentPhoneControl
	hs.wmu.Release(1)
	if sent {
		t.Fatalf("stale true sync stuck host sentPhoneControl=true; frames=%v", phoneControlFrames())
	}
	if frames := phoneControlFrames(); len(frames) != 0 && frames[len(frames)-1] {
		t.Fatalf("host ended with stale phoneControl active=true: frames=%v", frames)
	}

	// Case 2: Starting from active=true, hold hs.wmu while forcing a false -> true
	// transition where the older false sync arrives at hs.wmu behind the newer true
	// transition; host must remain active=true and then cleanly drop to false.
	pB := openPage("owner-b")
	defer pB.CloseNow()
	e.hub.SetPhoneControl("owner-b", true)
	barrier()
	if frames := phoneControlFrames(); len(frames) == 0 || !frames[len(frames)-1] {
		t.Fatalf("expected host phoneControl active=true, got %v", frames)
	}

	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.hub.mu.Lock()
	delete(e.hub.phoneControlDesired, "owner-b")
	hsFalse, changedFalse := e.hub.syncPhoneControlLocked("owner-b", nil)
	e.hub.mu.Unlock()
	if !changedFalse || hsFalse != hs {
		hs.wmu.Release(1)
		t.Fatalf("expected false transition on current host: changed=%v", changedFalse)
	}

	doneTrue := make(chan struct{})
	go func() {
		defer close(doneTrue)
		e.hub.SetPhoneControl("owner-b", true)
	}()
	waitFor(t, func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return e.hub.phoneControl
	})
	doneStaleFalse := make(chan struct{})
	go func() {
		defer close(doneStaleFalse)
		e.hub.syncPhoneControlHost(hsFalse)
	}()
	hs.wmu.Release(1)
	<-doneTrue
	<-doneStaleFalse
	barrier()

	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	sent = hs.sentPhoneControl
	hs.wmu.Release(1)
	if !sent {
		t.Fatalf("host sentPhoneControl reverted to false; frames=%v", phoneControlFrames())
	}
	if frames := phoneControlFrames(); len(frames) == 0 || !frames[len(frames)-1] {
		t.Fatalf("host ended with stale phoneControl active=false: frames=%v", frames)
	}

	e.hub.SetPhoneControl("owner-b", false)
	barrier()
	if frames := phoneControlFrames(); len(frames) == 0 || frames[len(frames)-1] {
		t.Fatalf("final host release did not converge to false: frames=%v", frames)
	}
}

func TestHostActivityWireOrderNeverSendsStartAfterDone(t *testing.T) {
	e := newEnv(t)
	fh := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}} })

	currentHost := func() *host {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return e.hub.host
	}
	barrier := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.hub.Request(ctx, "status", nil); err != nil {
			t.Fatalf("barrier request failed: %v", err)
		}
	}

	hs := currentHost()

	// Case 1: Strict arrival-order inversion — EndRunActivity runs to completion
	// through hs.wmu BEFORE beginActivity's sendHostActivityStart reaches hs.wmu.
	e.hub.mu.Lock()
	e.hub.actID++
	invID := e.hub.actID
	e.hub.inflight[invID] = inflightActivity{
		activity: activity{Type: "macActivity", ID: invID, Run: "run-inv", Op: "phone.tap", At: now()},
		host:     true,
	}
	e.hub.mu.Unlock()

	e.hub.EndRunActivity("run-inv")
	e.hub.sendHostActivityStart(hs, hostActivity{Type: "activity", ID: invID, Op: "phone.tap"})

	// Case 2: Hold hs.wmu while both BeginActivity and EndRunActivity race behind
	// the writer lock, plus a delayed inverted start behind EndRunActivity.
	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.hub.mu.Lock()
	e.hub.actID++
	heldInvID := e.hub.actID
	e.hub.inflight[heldInvID] = inflightActivity{
		activity: activity{Type: "macActivity", ID: heldInvID, Run: "run-held-inv", Op: "phone.tap", At: now()},
		host:     true,
	}
	e.hub.mu.Unlock()

	doneHeldInv := make(chan struct{})
	go func() {
		defer close(doneHeldInv)
		e.hub.EndRunActivity("run-held-inv")
	}()
	waitFor(t, func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		_, ok := e.hub.inflight[heldInvID]
		return !ok
	})
	startHeldInv := make(chan struct{})
	go func() {
		defer close(startHeldInv)
		e.hub.sendHostActivityStart(hs, hostActivity{Type: "activity", ID: heldInvID, Op: "phone.tap"})
	}()

	beginDone := make(chan func(bool), 1)
	go func() {
		beginDone <- e.hub.BeginActivity("run-held", "t1", "phone.tap", "手机", ActivityCoords{})
	}()
	waitFor(t, func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return len(e.hub.inflight) == 1
	})
	endHeld := make(chan struct{})
	go func() {
		defer close(endHeld)
		e.hub.EndRunActivity("run-held")
	}()
	waitFor(t, func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return len(e.hub.inflight) == 0
	})

	hs.wmu.Release(1)
	<-doneHeldInv
	<-startHeldInv
	endFunc := <-beginDone
	<-endHeld
	endFunc(true)

	// Case 3: Normal live activity still delivers start then done in order.
	endLive := e.hub.BeginActivity("run-live", "t2", "phone.swipe", "手机", ActivityCoords{})
	endLive(true)
	barrier()

	type state int
	const (
		unseen state = iota
		started
		finished
	)
	states := map[int64]state{}
	for _, r := range fh.requests() {
		if r.Type != "activity" {
			continue
		}
		if !r.Done {
			if states[r.ID] == finished {
				t.Fatalf("activity %d sent done:false AFTER done:true: %+v", r.ID, fh.requests())
			}
			if states[r.ID] == started {
				t.Fatalf("activity %d sent duplicate done:false: %+v", r.ID, fh.requests())
			}
			states[r.ID] = started
		} else {
			if states[r.ID] != started {
				t.Fatalf("activity %d sent done:true without prior done:false (state=%d): %+v", r.ID, states[r.ID], fh.requests())
			}
			states[r.ID] = finished
		}
	}
	for id, st := range states {
		if st != finished {
			t.Fatalf("activity %d left open on host (state=%d): %+v", id, st, fh.requests())
		}
	}
	if len(states) != 1 {
		t.Fatalf("expected only the live activity to hit the wire, got states=%v frames=%+v", states, fh.requests())
	}

	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	left := len(hs.sentActivity)
	hs.wmu.Release(1)
	if left != 0 {
		t.Fatalf("expected sentActivity empty, got %d entries", left)
	}

	// Case 4: Activity started before host reconnect is sent via serveHost snapshot
	// (recording sentActivity) and cleanly closed by EndRunActivity.
	endSnap := e.hub.BeginActivity("run-snap", "t3", "phone.tap", "手机", ActivityCoords{})
	fh2 := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}} })
	hs2 := currentHost()
	e.hub.EndRunActivity("run-snap")
	endSnap(true)
	barrier()

	var snapFrames []request
	for _, r := range fh2.requests() {
		if r.Type == "activity" {
			snapFrames = append(snapFrames, r)
		}
	}
	if len(snapFrames) != 2 || snapFrames[0].Done || !snapFrames[1].Done || snapFrames[0].ID != snapFrames[1].ID {
		t.Fatalf("reconnect snapshot + EndRunActivity frames = %+v, want paired start then done", snapFrames)
	}
	if err := hs2.wmu.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	left2 := len(hs2.sentActivity)
	hs2.wmu.Release(1)
	if left2 != 0 {
		t.Fatalf("expected replacement host sentActivity empty, got %d entries", left2)
	}
}
