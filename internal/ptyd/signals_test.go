package ptyd

// Generic terminal status signals (docs/api.md v1.21): OSC 9, OSC 99,
// OSC 777 notify and BEL. Sequences are split across reads on purpose.

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"
)

func TestTerminalInput(t *testing.T) {
	t.Parallel()
	t.Run("response before write completion", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		defer writer.Close()
		reader.SetReadDeadline(time.Now().Add(5 * time.Second))
		term := &terminal{ptmx: writer, meta: Info{Alive: true}}
		data := bytes.Repeat([]byte("x"), 1<<20)
		done := make(chan error, 1)
		go func() { done <- term.input(data) }()
		// The CLI can react to input while the rest is still being written.
		// Holding the rest of the pipe makes that ordering deterministic.
		if _, err := io.ReadFull(reader, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		responseAt := time.Now()
		if _, err := io.CopyN(io.Discard, reader, int64(len(data)-1)); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !term.inputAt.Before(responseAt) {
			t.Fatalf("response at %s preceded InputAt %s; its notification would be treated as answered", responseAt, term.inputAt)
		}
	})
	t.Run("failed writes keep previous input time", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		writer.Close()
		at := time.Now().Add(-time.Minute)
		term := &terminal{ptmx: writer, meta: Info{Alive: true}, inputAt: at}
		if err := term.input([]byte("reply")); err == nil || !term.inputAt.Equal(at) {
			t.Fatalf("failed input changed timestamp: at=%s err=%v", term.inputAt, err)
		}
	})
}

func TestVTOscNotifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		chunks []string
		text   string
	}{
		{"osc9", []string{"\x1b]9;", "build done\x07"}, "build done"},
		{"osc9-st", []string{"\x1b]9;build ", "done\x1b\\"}, "build done"},
		{"osc99", []string{"\x1b]99;", "needs you\x07"}, "needs you"},
		{"osc777", []string{"\x1b]777;notify;agent;", "please answer\x1b\\"}, "notify;agent;please answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVT()
			for _, c := range tc.chunks {
				v.Feed([]byte(c))
				if len(tc.chunks) > 1 && c != tc.chunks[len(tc.chunks)-1] && v.hasNotify {
					t.Fatalf("notify reported before the sequence ended: %q", v.notifyText)
				}
			}
			if !v.hasNotify || v.notifyText != tc.text {
				t.Fatalf("notify %v %q, want %q", v.hasNotify, v.notifyText, tc.text)
			}
			if v.hasBell {
				t.Fatal("the BEL that terminated an OSC was counted as a bell")
			}
		})
	}
}

// OSC 9;4 is a progress report (UX-C01). Claude Code sends 9;4;3 when a turn
// starts and 9;4;0 when it ends (and at start and exit) under Ghostty ≥1.2 and
// iTerm2 ≥3.6.6; those must not read as 「等你回答」. A notification whose text
// merely starts with the digit 4 is still a notification.
func TestVTOscProgressIsNotNotification(t *testing.T) {
	t.Parallel()
	for _, chunks := range [][]string{
		{"\x1b]9;4;3;\x07"},
		{"\x1b]9;4;0;\x1b\\"},
		{"\x1b]9;4;1;50\x07"},
		{"\x1b]9;", "4;2;", "80\x07"},
		{"\x1b]9;4\x07"},
	} {
		v := newVT()
		for _, c := range chunks {
			v.Feed([]byte(c))
			if v.hasNotify {
				t.Fatalf("progress %q counted as a notification", chunks)
			}
		}
	}
	v := newVT()
	v.Feed([]byte("\x1b]9;4 tests failed\x07"))
	if !v.hasNotify || v.notifyText != "4 tests failed" {
		t.Fatalf("notification starting with 4: %v %q", v.hasNotify, v.notifyText)
	}
}

func TestVTBell(t *testing.T) {
	t.Parallel()
	v := newVT()
	v.Feed([]byte("done\x07"))
	if !v.hasBell {
		t.Fatal("BEL not recorded")
	}
	// A new Feed clears the previous signal.
	v.Feed([]byte("plain output"))
	if v.hasBell || v.hasNotify {
		t.Fatalf("signals leaked into the next Feed: bell=%v notify=%v", v.hasBell, v.hasNotify)
	}
	// OSC 777 without notify is not a notification (e.g. a title-like form).
	v.Feed([]byte("\x1b]777;something;x\x07"))
	if v.hasNotify {
		t.Fatal("non-notify OSC 777 counted")
	}
}
