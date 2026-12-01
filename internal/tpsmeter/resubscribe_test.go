package tpsmeter

import (
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/usagestats"
)

func TestRapidResubscribeSerializesWatchers(t *testing.T) {
	home := t.TempDir()
	var active atomic.Int32
	var maxConcurrent atomic.Int32
	svc := New(Options{
		Tick:  5 * time.Millisecond,
		Homes: func() []usagestats.Home { return []usagestats.Home{{Path: home, Engine: "claude"}} },
		Watch: func(_ []string, _ func([]string)) (func(), error) {
			cur := active.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			return func() {
				time.Sleep(10 * time.Millisecond)
				active.Add(-1)
			}, nil
		},
	})
	for range 8 {
		cancel := svc.Subscribe(func(Frame) {})
		time.Sleep(3 * time.Millisecond)
		cancel()
	}
	svc.Close()
	if got := active.Load(); got != 0 {
		t.Fatalf("leaked active watchers after Close: %d", got)
	}
	if got := maxConcurrent.Load(); got > 1 {
		t.Fatalf("concurrent run() watchers overlapped: max=%d", got)
	}
}
