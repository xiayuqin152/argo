package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"
)

type streamZeros struct{}

func (streamZeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func TestReverseTLS300MiBDoesNotBlockSmallStreams(t *testing.T) {
	e := newEnv(t, nil)
	client := e.pair()
	ctl := client.mustOpen(map[string]any{"op": "control"})
	readMsg(t, ctl)
	sendMsg(ctl, map[string]any{"type": "ping", "t": 1})
	if m := readMsg(t, ctl); m["type"] != "pong" {
		t.Fatal(m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Every Mac attach is a distinct TLS 1.3 connection. The main goroutine
	// consumes one large response while issuing independent small reverse RPCs.
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		for {
			line, err := ctl.r.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg map[string]any
			if jsonError := json.Unmarshal(line, &msg); jsonError != nil {
				return
			}
			if msg["type"] != "open" {
				continue
			}
			go func(msg map[string]any) {
				at, err := client.open(map[string]any{"op": "attach", "stream": msg["stream"]})
				if err != nil {
					return
				}
				defer at.conn.Close()
				at.conn.SetDeadline(time.Now().Add(30 * time.Second))
				if msg["channel"] == "large" {
					io.CopyN(at, streamZeros{}, 300<<20)
				} else {
					fmt.Fprint(at, "OK")
				}
			}(msg)
		}
	}()
	defer func() { ctl.conn.Close(); <-hostDone }()
	large, err := e.g.OpenReverse(ctx, "large")
	if err != nil {
		t.Fatal(err)
	}
	defer large.Close()
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		n, err := io.Copy(io.Discard, large)
		if n != 300<<20 {
			err = fmt.Errorf("large stream: %d bytes %v", n, err)
		}
		done <- err
	}()
	for i := 0; i < 10; i++ {
		smallCtx, stop := context.WithTimeout(ctx, time.Second)
		small, err := e.g.OpenReverse(smallCtx, "small")
		stop()
		if err != nil {
			t.Fatal(err)
		}
		small.SetDeadline(time.Now().Add(time.Second))
		var data [2]byte
		_, err = io.ReadFull(small, data[:])
		small.Close()
		if err != nil || string(data[:]) != "OK" {
			t.Fatalf("small stream blocked: %q %v", data, err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	t.Logf("300 MiB over authenticated reverse TLS plus 10 small streams: %s", time.Since(start))
	// Live attached streams are removed with the control session as well.
}
