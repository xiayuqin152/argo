package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	"loom/internal/ptyd"
)

type statusPTYDResult struct {
	ops []string
	err error
}

func fakeStatusPTYD(t *testing.T, terminals []ptyd.Info) <-chan statusPTYDResult {
	t.Helper()
	socket, err := ptyd.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan statusPTYDResult, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		listener.Close()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("fake ptyd did not exit")
		}
	})
	go func() {
		defer close(finished)
		var got statusPTYDResult
		conn, err := listener.Accept()
		if err != nil {
			got.err = err
			result <- got
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		for len(got.ops) < 2 {
			kind, payload, err := ptyd.ReadFrame(conn)
			if err != nil {
				got.err = err
				result <- got
				return
			}
			if kind != ptyd.FrameJSON {
				got.err = fmt.Errorf("frame kind = %q", kind)
				result <- got
				return
			}
			var req ptyd.Request
			if err := json.Unmarshal(payload, &req); err != nil {
				got.err = err
				result <- got
				return
			}
			got.ops = append(got.ops, req.Op)
			switch req.Op {
			case "hello":
				err = ptyd.WriteJSON(conn, ptyd.Response{OK: true, PID: os.Getpid()})
			case "list":
				err = ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: terminals})
			default:
				err = fmt.Errorf("unexpected operation %q", req.Op)
			}
			if err != nil {
				got.err = err
				result <- got
				return
			}
		}
		result <- got
	}()
	return result
}

func statusPTYDFields(t *testing.T, out string) map[string]json.RawMessage {
	t.Helper()
	var raw struct {
		PTYD map[string]json.RawMessage `json:"ptyd"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("status JSON: %v\n%s", err, out)
	}
	for _, field := range []string{"running", "verified", "terminals", "alive"} {
		if _, ok := raw.PTYD[field]; !ok {
			t.Errorf("ptyd.%s is missing: %s", field, out)
		}
	}
	return raw.PTYD
}

func TestStatusJSONPTYDTerminalCounts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	result := fakeStatusPTYD(t, []ptyd.Info{{ID: "one", Alive: true}, {ID: "two", Alive: false}, {ID: "three", Alive: true}})
	out, err := capture(t, func() error { return statusCommand([]string{"--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	statusPTYDFields(t, out)
	var got statusView
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := statusPTYDView{Running: true, Verified: false, PID: os.Getpid(), Terminals: 3, Alive: 2}
	if got.PTYD != want {
		t.Fatalf("ptyd = %+v, want %+v", got.PTYD, want)
	}
	served := <-result
	if served.err != nil {
		t.Fatal(served.err)
	}
	if !reflect.DeepEqual(served.ops, []string{"hello", "list"}) {
		t.Fatalf("ptyd operations = %v, want one list handshake", served.ops)
	}
}

func TestStatusJSONPTYDUnavailable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	out, err := capture(t, func() error { return statusCommand([]string{"--json"}) })
	if err != nil {
		t.Fatalf("unavailable ptyd blocked status: %v", err)
	}
	fields := statusPTYDFields(t, out)
	if _, ok := fields["pid"]; ok {
		t.Errorf("an unavailable ptyd must omit pid: %s", out)
	}
	var got statusView
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.PTYD != (statusPTYDView{}) {
		t.Fatalf("unavailable ptyd = %+v, want zero status", got.PTYD)
	}
}
