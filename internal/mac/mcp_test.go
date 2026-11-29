package mac

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestMCPToolsMapToOps(t *testing.T) {
	m := &MCP{Version: "test", Call: func(ctx context.Context, op string, args map[string]any) (*Reply, error) {
		switch op {
		case "screenshot":
			return &Reply{Result: json.RawMessage(`{"png":"` + base64.StdEncoding.EncodeToString(pngBytes) + `","width":1280,"height":737,"window":42,"scale":0.8465608}`)}, nil
		case "fs.read":
			return &Reply{Result: json.RawMessage(`{"data":"` + base64.StdEncoding.EncodeToString([]byte("hello")) + `","size":5}`)}, nil
		case "apps":
			return nil, usage("Argo 客户端未连接")
		}
		return &Reply{Result: json.RawMessage(`{"ok":true}`), Effect: "L1"}, nil
	}}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mac_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mac_screenshot","arguments":{"target":"w1"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"mac_fs_read","arguments":{"path":"~/a"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"mac_apps","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"nope"}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"mac_fs_write","arguments":{"path":"~/b","content":"hi"}}}`,
	}, "\n") + "\n"
	pr, pw := io.Pipe()
	go func() {
		m.Serve(context.Background(), strings.NewReader(in), pw)
		pw.Close()
	}()
	replies := map[float64]map[string]any{}
	sc := bufio.NewScanner(pr)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r map[string]any
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		replies[r["id"].(float64)] = r
	}
	if len(replies) != 8 {
		t.Fatalf("got %d replies (the notification must get none)", len(replies))
	}
	init := replies[1]["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || init["serverInfo"].(map[string]any)["name"] != "loom-mac" {
		t.Fatalf("initialize %v", init)
	}
	tools := replies[2]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(Ops)-1 {
		t.Fatalf("%d tools for %d ops", len(tools), len(Ops)-1)
	}
	names := map[string]bool{}
	var findSchema map[string]any
	for _, tl := range tools {
		tool := tl.(map[string]any)
		names[tool["name"].(string)] = true
		if tool["name"] == "mac_fs_find" {
			findSchema = tool["inputSchema"].(map[string]any)
		}
	}
	for _, n := range []string{"mac_status", "mac_fs_read", "mac_clip_set", "mac_click"} {
		if !names[n] {
			t.Fatalf("missing tool %s", n)
		}
	}
	if findSchema == nil {
		t.Fatal("missing mac_fs_find")
	}
	props := findSchema["properties"].(map[string]any)
	for _, k := range []string{"path", "name", "maxResults", "maxDepth"} {
		if _, ok := props[k]; !ok {
			t.Fatalf("mac_fs_find schema missing %q: %v", k, props)
		}
	}
	for _, legacy := range []string{"pattern", "limit"} {
		if _, ok := props[legacy]; ok {
			t.Fatalf("mac_fs_find schema still advertises %q: %v", legacy, props)
		}
	}
	content := func(id float64) (map[string]any, bool) {
		res := replies[id]["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any), res["isError"].(bool)
	}
	if c, isErr := content(3); isErr || !strings.Contains(c["text"].(string), `"effect":"L1"`) {
		t.Fatalf("status %v", c)
	}
	if c, _ := content(4); c["type"] != "image" || c["mimeType"] != "image/png" {
		t.Fatalf("screenshot %v", c)
	}
	shotContent := replies[4]["result"].(map[string]any)["content"].([]any)
	if len(shotContent) != 2 {
		t.Fatalf("screenshot metadata missing: %v", shotContent)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(shotContent[1].(map[string]any)["text"].(string)), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["scale"] != 0.8465608 || meta["window"] != float64(42) || meta["png"] != nil {
		t.Fatalf("screenshot must keep coordinate scale without repeating image data: %v", meta)
	}
	if c, _ := content(5); c["text"] != "hello" {
		t.Fatalf("fs read %v", c)
	}
	if _, isErr := content(6); !isErr {
		t.Fatal("tool error not flagged")
	}
	if replies[7]["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Fatalf("unknown method %v", replies[7])
	}
	if _, isErr := content(8); isErr {
		t.Fatalf("fs write %v", replies[8])
	}
}
