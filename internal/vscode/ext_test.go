package vscode

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Extension requests from loom-bridge go to Options.ExtCall with the window's roots.
func TestBridgeExtCallForwarding(t *testing.T) {
	f := &bridgeFixture{l: testEnv(t), idx: &recordingIndex{}}
	dirs := mkdirs(t, t.TempDir(), "a", "other")
	f.a, f.other = dirs[0], dirs[1]
	type call struct {
		ext, method, params string
		roots               []string
	}
	calls := make(chan call, 4)
	extCall := func(ctx context.Context, ext, method string, params json.RawMessage, roots []string) (any, error) {
		calls <- call{ext, method, string(params), roots}
		if method == "boom" {
			return nil, errors.New("不行")
		}
		return map[string]any{"enabled": true}, nil
	}
	f.ts = newTestServer(t, Options{Roots: rootsOf(map[string][]Root{"w1": {{Path: f.a, Name: "a"}}}), Index: f.idx, ExtCall: extCall})
	scope := openScope(t, f.ts, "w1", "root:"+f.a, f.a)
	ext := dialExt(t, f.l, scope, f.a)
	ext.send(map[string]any{"id": 1, "type": "ext", "ext": "example-corp", "method": "mr.status", "params": map[string]any{"folder": f.a}})
	res := ext.read()
	if res["id"] != float64(1) || res["error"] != nil || res["result"].(map[string]any)["enabled"] != true {
		t.Fatalf("reply %v", res)
	}
	c := <-calls
	if c.ext != "example-corp" || c.method != "mr.status" || !strings.Contains(c.params, f.a) || len(c.roots) != 1 || c.roots[0] != f.a {
		t.Fatalf("call %+v", c)
	}
	ext.send(map[string]any{"id": 2, "type": "ext", "ext": "example-corp", "method": "boom"})
	if res := ext.read(); res["id"] != float64(2) || res["error"] != "不行" {
		t.Fatalf("error reply %v", res)
	}
}
