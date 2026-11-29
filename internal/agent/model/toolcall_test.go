package model

import (
	"testing"
	"time"
)

func TestOpenToolLifecycle(t *testing.T) {
	at := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	a := Agent{}
	a.OpenTool(ToolCall{ID: "1", Name: "Bash", Activity: "跑测试", At: at})
	a.OpenTool(ToolCall{ID: "1", Name: "Bash", At: at}) // the same call read twice
	if len(a.Open) != 1 || a.Open[0].Activity != "跑测试" {
		t.Fatalf("open = %+v", a.Open)
	}
	a.OpenTool(ToolCall{ID: "2", Name: "Read", At: at.Add(time.Second)})
	a.CloseTool("", "Read") // no id: closes the oldest call of that name
	if len(a.Open) != 1 || a.Open[0].ID != "1" {
		t.Fatalf("close by name = %+v", a.Open)
	}
	a.CloseTool("1", "Bash")
	if len(a.Open) != 0 {
		t.Fatalf("close by id = %+v", a.Open)
	}

	a.OpenTool(ToolCall{ID: "old", Name: "Bash", At: at})
	a.OpenTool(ToolCall{ID: "new", Name: "Bash", At: at.Add(time.Minute)})
	a.SettleTools(at.Add(30 * time.Second))
	if len(a.Open) != 1 || a.Open[0].ID != "new" {
		t.Fatalf("settle = %+v", a.Open)
	}
	SetAgentStatus(&a, Done, at.Add(2*time.Minute))
	if len(a.Open) != 0 {
		t.Fatalf("a finished turn left calls open: %+v", a.Open)
	}
}
