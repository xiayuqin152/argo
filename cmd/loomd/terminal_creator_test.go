package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"loom/internal/server"
)

func TestPrintTerminalListShowsCreatorAndIndependentStates(t *testing.T) {
	var rows server.TerminalReadList
	data := []byte(`{"ws":"w1","terminals":[` +
		`{"id":"t1","title":"worker","status":"exited","cwd":"/tmp/work","alive":false,"exitCode":0,"creator":{"execution":"exec-1","name":"creator worker","state":"done","outcome":"reported_done"}},` +
		`{"id":"t-old","title":"legacy","status":"running","cwd":"/tmp/old","alive":true},` +
		`{"id":"t2","title":"broken","status":"exited","cwd":"/tmp/broken","alive":false,"exitCode":3,"creator":{"execution":"exec-2","name":"snapshot","state":"unknown","error":"meta missing"}}]}`)
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printTerminalList(&out, rows); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"任务状态", "创建任务", "creator worker（exec-1）", "done/reported_done", "未记录", "未知（读取失败）", "snapshot（exec-2）", "exited"} {
		if !strings.Contains(text, want) {
			t.Errorf("terminal list missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "exec-2）  done") {
		t.Fatalf("read failure was presented as done:\n%s", text)
	}
}

func TestPrintTerminalListEmptyStateUnchanged(t *testing.T) {
	var out bytes.Buffer
	if err := printTerminalList(&out, server.TerminalReadList{}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "这个工作区没有终端\n" {
		t.Fatalf("empty output changed: %q", out.String())
	}
}
