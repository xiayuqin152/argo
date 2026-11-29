package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFindScrollBudgetArgs(t *testing.T) {
	t.Parallel()
	for _, args := range []string{`{"text":"客户","scroll":true}`, `{"role":"row","scroll":true,"scrollSteps":1}`, `{"label":"a","scroll":true,"scrollSteps":200}`} {
		if _, err := checkArgs("find", ops["find"], json.RawMessage(args)); err != nil {
			t.Fatalf("%s: %v", args, err)
		}
	}
	for _, args := range []string{`{"text":"客户","scroll":"true"}`, `{"text":"客户","scrollSteps":2}`, `{"text":"客户","scroll":true,"scrollSteps":0}`, `{"text":"客户","scroll":true,"scrollSteps":201}`, `{"text":"客户","scroll":true,"scrollSteps":1.5}`} {
		if _, err := checkArgs("find", ops["find"], json.RawMessage(args)); err == nil || exitCode(err) != 2 {
			t.Fatalf("%s: %v", args, err)
		}
	}
}

func TestFindScrollRespectsTakeover(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab := openTab(t, e, f)
	f.send(map[string]any{"type": "ui", "requestId": "take-scroll", "action": "takeover", "tab": tab, "ws": "w1", "active": true})
	f.readMap("uiResult")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := e.h.Do(ctx, mustCaller("w1", "r1"), Params{Op: "find", Args: json.RawMessage(`{"text":"客户","scroll":true}`)})
	if err == nil || !strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("scroll find during takeover: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "find", Args: json.RawMessage(`{"text":"客户"}`)})
		done <- err
	}()
	cmd := f.nextCommand()
	if cmd.Op != "find" {
		t.Fatalf("%+v", cmd)
	}
	f.reply(f.commandID(cmd), map[string]any{"matches": []any{}, "total": 0})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestFindScrollReportsRangeAndLimit(t *testing.T) {
	t.Parallel()
	out := Format("find", map[string]any{"selector": "text=客户", "total": 0.0, "matches": []any{}, "search": map[string]any{"steps": 2.0, "limited": true, "containers": []any{map[string]any{"ref": "f2e8", "frame": "f2", "label": "- grid 客户", "from": 0.0, "to": 320.0, "end": 10000.0}}}})
	for _, want := range []string{"滚动查找 2 次", "达到搜索上限", "--scroll-steps", "f2 @f2e8", "y=0 → 320 / 10000"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
}
