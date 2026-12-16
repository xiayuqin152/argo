package uibus

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"loom/internal/control"
)

func TestExpiredPresenceLosesPriority(t *testing.T) {
	b := New(nil)
	now := time.Now()
	b.now = func() time.Time { return now }
	old, current := &page{seq: 1, ws: "a", present: now}, &page{seq: 2, ws: "b"}
	b.pages[old], b.pages[current] = struct{}{}, struct{}{}
	now = now.Add(2 * time.Minute)
	if b.shownLocked([]string{"a", "b"}) != "a" {
		t.Fatal("fresh presence lost priority")
	}
	now = now.Add(time.Minute)
	if b.shownLocked([]string{"a", "b"}) != "b" {
		t.Error("expired presence chose the wrong workspace")
	}
	current.ws = old.ws
	if b.rankLocked(old.ws)[0] != current {
		t.Fatal("expired presence outranked the newest page")
	}
}

type cancelingSink func()

func (c cancelingSink) Send([]byte) bool { c(); return false }
func (cancelingSink) End(string, string) {}

func TestCanceledNewTerminalDoesNotEnqueue(t *testing.T) {
	b := New(nil)
	out := make(chanSink, 1)
	b.pages[&page{ws: "w", sink: out, gone: make(chan struct{})}] = struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The first queue is full. Cancellation must stop delivery to the next.
	b.pages[&page{seq: 1, ws: "w", sink: cancelingSink(cancel)}] = struct{}{}
	_, err := b.NewTerminal(ctx, control.Caller{}, "w", t.TempDir(), "fixture", false)
	if !errors.Is(err, context.Canceled) || len(out) != 0 {
		t.Fatalf("canceled terminal.new: queued=%d err=%v", len(out), err)
	}
}

// The page ranked first is skipped when it is not reading (its queue is
// full); the next one runs the event. No page able to take it is the
// disconnected error.
func TestSendSkipsAPageThatIsNotReading(t *testing.T) {
	b := New(nil)
	stuck := &page{seq: 2, sink: chanSink(make(chan []byte)), gone: make(chan struct{})}
	out := make(chan []byte, 1)
	free := &page{seq: 1, sink: chanSink(out), gone: make(chan struct{})}
	b.pages[stuck], b.pages[free] = struct{}{}, struct{}{}
	go func() {
		var ev Event
		json.Unmarshal(<-out, &ev)
		b.mu.Lock()
		reply := b.pending[ev.ID]
		b.mu.Unlock()
		reply <- Ack{ID: ev.ID, OK: true}
	}()
	if _, err := b.send(context.Background(), Event{Op: "notify"}, control.Request{}); err != nil {
		t.Fatal(err)
	}
	delete(b.pages, free)
	if _, err := b.send(context.Background(), Event{Op: "notify"}, control.Request{}); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("only a stuck page: %v", err)
	}
}

// chanSink is a subscription whose queue is the channel: a full channel is
// a page that is not reading.
type chanSink chan []byte

func (c chanSink) Send(data []byte) bool {
	select {
	case c <- data:
		return true
	default:
		return false
	}
}

func (chanSink) End(code, msg string) {}
