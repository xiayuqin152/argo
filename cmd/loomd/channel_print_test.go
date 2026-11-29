package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/channel"
)

// BG90-02: `loomd channel list` shows a channel's refused connections even
// when its current state is fine (LastError cleared by a later success).
func TestPrintChannelShowsRefusals(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	last := time.Date(2026, 11, 6, 1, 2, 3, 0, time.Local)
	printChannel(channel.Info{Spec: channel.Spec{Name: "adb", Kind: channel.ADB, Target: "127.0.0.1:5037"}, State: "ready",
		Refused: &channel.Refused{Count: 3, Last: last, Reason: "拒绝了一个连接：对端不是本用户的进程", Peer: "127.0.0.1:50122"}}, false)
	w.Close()
	os.Stdout = stdout
	out, _ := io.ReadAll(r)
	if want := "已拒绝 3 个连接（最近 11-06 01:02:03，来自 127.0.0.1:50122）"; !strings.Contains(string(out), want) {
		t.Fatalf("%q lacks %q", out, want)
	}
}
