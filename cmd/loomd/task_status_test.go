package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// BG1-18: `task status` of an ended execution whose runner died with
// auto_pending recorded says nothing will continue it.
func TestTaskStatusShowsAStaleContinuation(t *testing.T) {
	now := time.Now()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	printStatus(providers.TaskMeta{ID: "t1", Status: providers.TaskDone, Finished: &now, AutoPending: true, RunnerPID: 0})
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)
	if strings.Contains(string(out), "即将自动续跑") || !strings.Contains(string(out), "runner 已退出，没有自动续跑") {
		t.Fatalf("status:\n%s", out)
	}
}
