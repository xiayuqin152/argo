package ptyd

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestFailedBlockSubscriptionHasExactOutputAndCancels(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := c.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Create(CreateSpec{WS: "ws", CWD: shortTemp(t), Command: []string{"/bin/sh", "-c",
		`printf 'outside-before\033]133;A\007\033]133;E;fake-test\007\033]133;C\007error: own-block\n\033]133;D;2\007outside-after\033]133;D;2\007'`}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type != "command_failed" {
				continue
			}
			if ev.ID != info.ID || ev.Terminal == nil || ev.Terminal.WS != "ws" || ev.Block == nil || ev.Block.Command != "fake-test" || ev.Block.Exit == nil || *ev.Block.Exit != 2 || !strings.Contains(ev.Output, "error: own-block") || strings.Contains(ev.Output, "outside-") {
				t.Fatalf("wrong block evidence: %+v", ev)
			}
			goto received
		case <-deadline:
			t.Fatal("no failed command event")
		}
	}
received:
	quiet := time.NewTimer(60 * time.Millisecond)
	defer quiet.Stop()
	for {
		select {
		case ev := <-events:
			if ev.Type == "command_failed" {
				t.Fatal("repeated D emitted another failure")
			}
		case <-quiet.C:
			goto cancelled
		}
	}
cancelled:
	cancel()
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-time.After(time.Second):
			t.Fatal("cancel did not close subscription")
		}
	}
}
