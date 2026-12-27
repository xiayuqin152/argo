package events

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestSnapshotStreamsBeforeLiveAndCancels(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := &sub{c: &conn{wake: make(chan struct{}, 1)}, q: make(chan []byte, 2)}
	send := SnapshotSender(ctx, s)
	done := make(chan bool, 1)
	go func() {
		for i := range 1000 {
			if !send([]byte(strconv.Itoa(i))) {
				done <- false
				return
			}
		}
		done <- s.Send([]byte("1000"))
	}()
	for i := 0; i <= 1000; {
		select {
		case <-s.c.wake:
			for {
				b, ok := s.next()
				if !ok {
					break
				}
				if string(b) != strconv.Itoa(i) {
					t.Fatalf("frame %d: %s", i, b)
				}
				i++
			}
		case <-ctx.Done():
			t.Fatalf("stalled after %d frames, end=%+v", i, s.end.Load())
		}
	}
	if !<-done || s.end.Load() != nil {
		t.Fatalf("unexpected end: %+v", s.end.Load())
	}

	// An unsubscribed feed has no writer left to take a pending frame.
	go func() { done <- send([]byte("1001")) }()
	for len(s.q) == 0 {
		select {
		case <-s.c.wake:
		case <-ctx.Done():
			t.Fatal("snapshot never queued")
		}
	}
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("cancelled send succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled sender blocked")
	}
}
