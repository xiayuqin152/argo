package uibus

import (
	"context"
	"encoding/json"
	"testing"

	"loom/internal/control"
)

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
