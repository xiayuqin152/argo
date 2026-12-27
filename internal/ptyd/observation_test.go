package ptyd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

// The existing control connection is deliberately authenticated before the
// fault. A fresh connection must not inherit either connection's authority.
func TestObservationStaysLiveWhenTaskRecordsBecomeUnreadable(t *testing.T) {
	if testisolate.Run(t) {
		return
	}
	home := shortTemp(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("LOOM_TASK_ID", "")
	c, daemon := startDaemon(t)
	closeObservation, err := c.Observe()
	if err != nil {
		t.Fatal(err)
	}
	defer closeObservation()
	control, hello, err := c.dialDaemon()
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	dir, _ := providers.TasksDir()
	member := filepath.Join(dir, "broken")
	if err := os.MkdirAll(member, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700); os.Chmod(member, 0700) })
	meta, _ := json.Marshal(providers.TaskMeta{ID: "broken", Autonomy: providers.AutonomyReadonly, Status: providers.TaskStarting, Created: time.Now()})
	if err := os.WriteFile(filepath.Join(member, "meta.json"), meta, 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{dir, member} {
		if err := os.Chmod(bad, 0); err != nil {
			t.Fatal(err)
		}
		controlCall := func(req Request) Response {
			t.Helper()
			resp, err := exchange(context.Background(), control, hello.PID, req)
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}
		resp := controlCall(Request{Op: "create", Spec: &CreateSpec{CWD: home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24}})
		id := resp.Terminal.ID
		controlCall(Request{Op: "rename", ID: id, Title: "fresh"})
		controlCall(Request{Op: "resize", ID: id, Cols: 91, Rows: 31})
		list, pid, err := c.ListWithPID()
		if err != nil || len(list) != 1 || list[0].ID != id || pid != daemon.Process.Pid {
			t.Fatalf("live list with %s unreadable: %v pid=%d err=%v", bad, list, pid, err)
		}
		info, getPID, err := c.GetWithPID(id)
		if err != nil || info.Title != "fresh" || info.Cols != 91 || getPID != pid {
			t.Fatalf("live get: %+v pid=%d err=%v", info, getPID, err)
		}
		screen, err := c.Screen(id)
		if err != nil || screen.Cols != 91 || screen.Rows != 31 {
			t.Fatalf("live screen: %+v err=%v", screen, err)
		}
		fresh := &Client{Socket: c.Socket}
		for name, call := range map[string]func() error{
			"list":   func() error { _, err := fresh.List(); return err },
			"input":  func() error { return c.Input(id, []byte("no")) },
			"search": func() error { _, err := c.Search(context.Background(), SearchOptions{Query: "x"}); return err },
			"subscribe": func() error {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				_, err := c.Subscribe(ctx)
				return err
			},
			"attach": func() error {
				s, _, err := c.Attach(id)
				if s != nil {
					s.Close()
				}
				return err
			},
			"observe": func() error {
				close, err := fresh.Observe()
				if close != nil {
					close()
				}
				return err
			},
		} {
			if err := call(); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Fatalf("new hello %s ignored unreadable authority: %v", name, err)
			}
		}
		if bad == member {
			c.invalidateObservation() // next read must perform a new hello
			if list, _, err := c.ListWithPID(); err == nil || list != nil {
				t.Fatalf("disconnected observation inherited authority: %v %v", list, err)
			}
		}
		if err := os.Chmod(bad, 0700); err != nil {
			t.Fatal(err)
		}
		controlCall(Request{Op: "kill", ID: id})
		if list, pid, err := c.ListWithPID(); err != nil || len(list) != 0 || pid != daemon.Process.Pid {
			t.Fatalf("recovered authority/live removal: %v %d %v", list, pid, err)
		}
	}
}

// Every handler owns and closes its accepted socket. Cleanup also interrupts
// stalled reads, and joins accept before waiting for the handler group.
func observationWire(t *testing.T, handle func(net.Conn)) *Client {
	t.Helper()
	socket := filepath.Join(shortTemp(t), "p.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	conns := map[net.Conn]bool{}
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[conn] = true
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { conn.Close(); mu.Lock(); delete(conns, conn); mu.Unlock() }()
				handle(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
		mu.Lock()
		for c := range conns {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return &Client{Socket: socket}
}

func observationHello(conn net.Conn, pid int) bool {
	var hello Request
	return readJSON(conn, &hello) == nil && hello.Op == "hello" && WriteJSON(conn, Response{OK: true, Version: Version, PID: pid}) == nil
}

func TestSubscribeContextCancellation(t *testing.T) {
	for _, stage := range []string{"hello", "response"} {
		t.Run(stage, func(t *testing.T) {
			entered := make(chan struct{})
			peerDone := make(chan struct{})
			c := observationWire(t, func(conn net.Conn) {
				defer close(peerDone)
				if stage == "hello" {
					var req Request
					if readJSON(conn, &req) != nil {
						return
					}
				} else {
					if !observationHello(conn, 101) {
						return
					}
					var req Request
					if readJSON(conn, &req) != nil {
						return
					}
					if req.Op != "subscribe" {
						t.Errorf("request op = %q, want subscribe", req.Op)
						return
					}
				}
				close(entered)
				ReadFrame(conn) // 对端保持握手不响应，直到客户端取消并关流。
			})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, err := c.Subscribe(ctx)
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				cancel()
				t.Fatal("subscription did not reach " + stage)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("caller cancellation did not interrupt subscribe " + stage)
			}
			select {
			case <-peerDone:
			case <-time.After(time.Second):
				t.Fatal("fake Unix peer did not exit after cancellation")
			}
		})
	}
}

func TestCreateExchangeKeepsCommittedReply(t *testing.T) {
	client, daemon := net.Pipe()
	defer client.Close()
	defer daemon.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var req Request
		if err := readJSON(daemon, &req); err != nil {
			done <- err
			return
		}
		cancel() // the daemon already received create and allocated the ID
		done <- WriteJSON(daemon, Response{OK: true, Terminal: &Info{ID: "created"}})
	}()
	resp, err := exchange(ctx, client, 1, Request{Op: "create", Spec: &CreateSpec{}})
	if err != nil || resp.Terminal == nil || resp.Terminal.ID != "created" {
		t.Fatalf("lost terminal after dispatch: %+v, %v", resp, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCallContextCancellation(t *testing.T) {
	for _, stage := range []string{"hello", "response", "ping", "repaint"} {
		t.Run(stage, func(t *testing.T) {
			entered := make(chan net.Conn, 1)
			closed := make(chan struct{})
			c := observationWire(t, func(conn net.Conn) {
				defer close(closed)
				if (stage == "response" || stage == "repaint") && !observationHello(conn, 101) {
					return
				}
				var req Request
				if readJSON(conn, &req) != nil {
					return
				}
				if stage == "repaint" && req.Op != "repaint" {
					t.Errorf("repaint sent %q", req.Op)
				}
				entered <- conn
				ReadFrame(conn)
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				switch stage {
				case "ping":
					var pid int
					pid, err = c.PingContext(ctx)
					if pid != 0 {
						t.Errorf("canceled ping returned pid %d", pid)
					}
				case "repaint":
					err = c.RepaintContext(ctx, "fixture")
				default:
					_, err = c.callContext(ctx, Request{Op: "get", ID: "fixture"})
				}
				done <- err
			}()
			conn := <-entered
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancel returned %v", err)
				}
			case <-time.After(time.Second):
				t.Error("caller cancellation did not interrupt " + stage)
				conn.Close()
				<-done
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Error("owned connection remained open")
			}
		})
	}
}

func TestObservationCanceledWaitingForStartup(t *testing.T) {
	c := &Client{Socket: filepath.Join(t.TempDir(), "missing.sock"), Spawn: func() error {
		t.Error("canceled reader tried to start another daemon")
		return ErrUnavailable
	}}
	c.spawnMu.Lock()
	defer c.spawnMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := c.GetWithPIDContext(ctx, "term")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("get during startup: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reader is still waiting for the other caller's daemon startup")
	}
	if _, err := c.PingContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired PID confirmation: %v", err)
	}
}

type observationWaitContext struct {
	context.Context
	waiting func()
}

func (ctx observationWaitContext) Done() <-chan struct{} {
	ctx.waiting()
	return ctx.Context.Done()
}

func TestObservationCallerCancellation(t *testing.T) {
	for _, op := range []string{"get", "screen", "list"} {
		t.Run("active/"+op, func(t *testing.T) {
			var hellos atomic.Int32
			entered := make(chan net.Conn, 1)
			c := observationWire(t, func(conn net.Conn) {
				if !observationHello(conn, 100+int(hellos.Add(1))) {
					return
				}
				if hellos.Load() != 1 {
					observationReplies(conn, 102)
					return
				}
				var req Request
				if readJSON(conn, &req) != nil {
					return
				}
				if req.Op != op {
					t.Errorf("request op = %q, want %q", req.Op, op)
				}
				entered <- conn
				ReadFrame(conn)
			})
			stop, err := c.Observe()
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				switch op {
				case "get":
					_, err = c.GetContext(ctx, "fixture")
				case "screen":
					_, err = c.ScreenContext(ctx, "fixture")
				case "list":
					var list []Info
					var pid int
					list, pid, err = c.ListWithPIDContext(ctx)
					if list != nil || pid != 0 {
						t.Errorf("canceled list returned %v, pid %d", list, pid)
					}
				}
				done <- err
			}()
			var conn net.Conn
			select {
			case conn = <-entered:
			case <-time.After(time.Second):
				t.Fatal("request did not reach the private daemon")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("active cancel returned %v", err)
				}
			case <-time.After(time.Second):
				t.Error("active observation ignored caller cancellation")
				conn.Close()
				<-done
			}
			if info, err := c.Get("next"); err != nil || info.Title != "102" {
				t.Errorf("cancelled connection retained or owner stopped: %+v %v", info, err)
			}
		})
	}
	t.Run("queued", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		c := observationWire(t, func(conn net.Conn) {
			if !observationHello(conn, 101) {
				return
			}
			var req Request
			if readJSON(conn, &req) != nil || req.Op != "list" {
				return
			}
			close(entered)
			<-release
			WriteJSON(conn, Response{OK: true, Terminals: []Info{}})
			observationReplies(conn, 101)
		})
		stop, err := c.Observe()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		active := make(chan error, 1)
		go func() { _, err := c.List(); active <- err }()
		<-entered
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		queued := make(chan error, 1)
		started := make(chan struct{})
		wait := observationWaitContext{ctx, sync.OnceFunc(func() { close(started) })}
		go func() { _, _, err := c.ListWithPIDContext(wait); queued <- err }()
		select {
		case <-started: // Done was evaluated while the active call owns ioGate.
		case <-time.After(time.Second):
			close(release)
			t.Fatal("list never checked queue cancellation")
		}
		cancel()
		returned := false
		select {
		case err := <-queued:
			returned = true
			if !errors.Is(err, context.Canceled) {
				t.Errorf("queued cancel returned %v", err)
			}
		case <-time.After(time.Second):
			t.Error("cancelled observation waited behind an unrelated active request")
		}
		close(release)
		if err := <-active; err != nil {
			t.Errorf("queued cancellation interrupted active request: %v", err)
		}
		if !returned {
			<-queued
		}
		if info, err := c.Get("next"); err != nil || info.Title != "101" {
			t.Errorf("queued cancellation lost the active connection: %+v %v", info, err)
		}
	})
	t.Run("reconnect", func(t *testing.T) {
		var hellos atomic.Int32
		entered := make(chan net.Conn, 1)
		c := observationWire(t, func(conn net.Conn) {
			if hellos.Add(1) == 2 {
				var req Request
				if readJSON(conn, &req) == nil {
					entered <- conn
					ReadFrame(conn)
				}
				return
			}
			if observationHello(conn, 101) {
				observationReplies(conn, 101)
			}
		})
		stop, err := c.Observe()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		c.invalidateObservation()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := c.observationSession().call(ctx, c, Request{Op: "get", ID: "fixture"}); done <- err }()
		conn := <-entered
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("reconnect cancel returned %v", err)
			}
		case <-time.After(time.Second):
			t.Error("caller cancellation did not interrupt observation reconnect")
			conn.Close()
			<-done
		}
		if _, err := c.Get("next"); err != nil {
			t.Errorf("observation owner did not survive cancelled call: %v", err)
		}
	})
}

func TestAttachWithContextCancellation(t *testing.T) {
	for _, stage := range []string{"hello", "attach", "stream"} {
		t.Run(stage, func(t *testing.T) {
			entered := make(chan net.Conn, 1)
			closed, reading := make(chan struct{}), make(chan struct{})
			c := observationWire(t, func(conn net.Conn) {
				defer close(closed)
				var req Request
				if stage == "hello" {
					if readJSON(conn, &req) != nil {
						return
					}
				} else {
					if !observationHello(conn, 101) || readJSON(conn, &req) != nil {
						return
					}
					if req.Op != "attach" {
						t.Errorf("request op = %q, want attach", req.Op)
					}
					if stage == "stream" && WriteJSON(conn, Response{OK: true, Terminal: &Info{ID: "fixture"}}) != nil {
						return
					}
				}
				entered <- conn
				ReadFrame(conn)
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				stream, _, err := c.AttachWithContext(ctx, "fixture", AttachOptions{})
				if err == nil {
					defer stream.Close()
					close(reading)
					_, _, err = stream.Next()
				}
				done <- err
			}()
			var conn net.Conn
			select {
			case conn = <-entered:
			case <-time.After(time.Second):
				t.Fatal("attach did not reach the private daemon")
			}
			if stage == "stream" {
				select {
				case <-reading:
				case <-time.After(time.Second):
					t.Fatal("attach did not return a stream")
				}
			}
			cancel()
			select {
			case err := <-done:
				if stage == "stream" && err == nil || stage != "stream" && !errors.Is(err, context.Canceled) {
					t.Errorf("cancel at %s returned %v", stage, err)
				}
			case <-time.After(time.Second):
				t.Error("attach ignored cancellation at " + stage)
				conn.Close()
				<-done
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Error("owned attach connection remained open")
			}
		})
	}
}

func TestObservationInvalidHelloIsNotRetained(t *testing.T) {
	for _, reply := range []Response{
		{OK: true, PID: 100},
		{OK: true, Version: Version},
	} {
		c := observationWire(t, func(conn net.Conn) {
			var hello Request
			if readJSON(conn, &hello) == nil {
				WriteJSON(conn, reply)
			}
		})
		if close, err := c.Observe(); err == nil {
			close()
			t.Fatalf("invalid hello accepted: %+v", reply)
		}
		if c.observationSession() != nil {
			t.Fatal("failed eager hello retained an observation owner")
		}
	}
}

func observationReplies(conn net.Conn, pid int) {
	for {
		var req Request
		if readJSON(conn, &req) != nil {
			return
		}
		resp := Response{OK: true}
		switch req.Op {
		case "list":
			resp.Terminals = []Info{{ID: strconv.Itoa(pid)}}
		case "get":
			resp.Terminal = &Info{ID: req.ID, Title: strconv.Itoa(pid)}
		case "screen":
			resp.Screen = &Screen{Cols: pid}
		}
		if WriteJSON(conn, resp) != nil {
			return
		}
	}
}

func TestObservationSerializesFramesAndBindsItsHelloPID(t *testing.T) {
	var hellos atomic.Int32
	c := observationWire(t, func(conn net.Conn) {
		pid := 100 + int(hellos.Add(1))
		if observationHello(conn, pid) {
			observationReplies(conn, pid)
		}
	})
	close, err := c.Observe()
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	if _, err := c.Observe(); err == nil || hellos.Load() != 1 {
		t.Fatal("second observation owner accepted")
	}
	var wg sync.WaitGroup
	for i := 0; i < 18; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprint(i)
			switch i % 3 {
			case 0:
				list, pid, err := c.ListWithPID()
				if err != nil || len(list) != 1 || list[0].ID != "101" || pid != 101 {
					t.Errorf("list mixed frames/PID: %v %d %v", list, pid, err)
				}
			case 1:
				info, pid, err := c.GetWithPID(id)
				if err != nil || info.ID != id || info.Title != "101" || pid != 101 {
					t.Errorf("get mixed frames/PID: %+v %d %v", info, pid, err)
				}
			case 2:
				screen, err := c.Screen(id)
				if err != nil || screen.Cols != 101 {
					t.Errorf("screen mixed frames: %+v %v", screen, err)
				}
			}
		}(i)
	}
	wg.Wait()
	if hellos.Load() != 1 {
		t.Fatalf("observations opened %d connections", hellos.Load())
	}
	if pid, err := c.Ping(); err != nil || pid != 102 {
		t.Fatalf("independent ping: %d %v", pid, err)
	}
	if _, pid, err := c.ListWithPID(); err != nil || pid != 101 {
		t.Fatalf("ping relabeled observation: %d %v", pid, err)
	}
	other := observationWire(t, func(conn net.Conn) {
		if observationHello(conn, 200) {
			observationReplies(conn, 200)
		}
	})
	c.Socket = other.Socket
	if list, pid, err := c.ListWithPID(); err != nil || len(list) != 1 || list[0].ID != "200" || pid != 200 {
		t.Fatalf("socket change reused old generation: %v %d %v", list, pid, err)
	}
}

func TestObservationDropsFailedFramesAndLateReplies(t *testing.T) {
	for _, mode := range []string{"timeout", "bad-json", "wrong-frame", "shutdown", "missing-terminal"} {
		t.Run(mode, func(t *testing.T) {
			var hellos atomic.Int32
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			c := observationWire(t, func(conn net.Conn) {
				pid := 100 + int(hellos.Add(1))
				if !observationHello(conn, pid) {
					return
				}
				if pid != 101 {
					observationReplies(conn, pid)
					return
				}
				var req Request
				if readJSON(conn, &req) != nil {
					return
				}
				switch mode {
				case "timeout":
					<-release
					WriteJSON(conn, Response{OK: true, Terminals: []Info{{ID: "late"}}})
				case "bad-json":
					WriteFrame(conn, FrameJSON, []byte("{"))
				case "wrong-frame":
					WriteFrame(conn, FrameData, []byte("not json"))
				case "shutdown":
					WriteJSON(conn, errResponse(ErrUnavailable))
				case "missing-terminal":
					WriteJSON(conn, Response{OK: true})
				}
			})
			closeObservation, err := c.Observe()
			if err != nil {
				t.Fatal(err)
			}
			defer closeObservation()
			ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
			defer cancel()
			req := Request{Op: "list"}
			if mode == "missing-terminal" {
				req = Request{Op: "get", ID: "x"}
			}
			o := c.observationSession()
			resp, err := o.call(ctx, c, req)
			unblock()
			if err == nil || resp.Terminals != nil || resp.PID != 0 {
				t.Fatalf("failed read returned data: %+v %v", resp, err)
			}
			list, pid, err := c.ListWithPID()
			if err != nil || pid != 102 || len(list) != 1 || list[0].ID != "102" {
				t.Fatalf("late reply/old generation reused: %v %d %v", list, pid, err)
			}
		})
	}
}

func TestObservationCloseInterruptsReadAndReconnect(t *testing.T) {
	for _, during := range []string{"read", "hello"} {
		t.Run(during, func(t *testing.T) {
			var hellos atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			c := observationWire(t, func(conn net.Conn) {
				n := int(hellos.Add(1))
				if during == "hello" && n == 2 {
					var req Request
					if readJSON(conn, &req) != nil {
						return
					}
					close(entered)
					<-release
					WriteJSON(conn, Response{OK: true, Version: Version, PID: 102})
					return
				}
				if !observationHello(conn, 100+n) {
					return
				}
				if during == "read" && n == 1 {
					var req Request
					if readJSON(conn, &req) != nil {
						return
					}
					close(entered)
					<-release
					WriteJSON(conn, Response{OK: true})
					return
				}
				observationReplies(conn, 100+n)
			})
			closeObservation, err := c.Observe()
			if err != nil {
				t.Fatal(err)
			}
			o := c.observationSession()
			if during == "hello" {
				c.invalidateObservation()
			}
			done := make(chan error, 1)
			go func() { _, err := o.call(context.Background(), c, Request{Op: "list"}); done <- err }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("request did not reach barrier")
			}
			closeObservation()
			closeObservation()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("closed observation returned success")
				}
			case <-time.After(time.Second):
				t.Fatal("Close waited on IO lock")
			}
			unblock()
			if c.observationSession() != nil {
				t.Fatal("old dial reinstalled an owner")
			}
			o.mu.Lock()
			retained := o.conn != nil
			o.mu.Unlock()
			if retained {
				t.Fatal("closed owner retained a connection")
			}
			if _, err := o.call(context.Background(), c, Request{Op: "list"}); err == nil {
				t.Fatal("closed owner reopened")
			}
			if list, err := c.List(); err != nil || len(list) != 1 {
				t.Fatalf("shared Client cleanup disabled: %v %v", list, err)
			}
		})
	}
}

func TestObservationDoesNotReplayMutations(t *testing.T) {
	var mutations, hellos atomic.Int32
	c := observationWire(t, func(conn net.Conn) {
		if !observationHello(conn, 100+int(hellos.Add(1))) {
			return
		}
		for {
			var req Request
			if readJSON(conn, &req) != nil {
				return
			}
			if req.Op != "list" {
				mutations.Add(1)
				return
			}
			if WriteJSON(conn, Response{OK: true}) != nil {
				return
			}
		}
	})
	closeObservation, err := c.Observe()
	if err != nil {
		t.Fatal(err)
	}
	defer closeObservation()
	if err := c.Input("x", []byte("once")); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("mutation disconnect: %v", err)
	}
	if mutations.Load() != 1 || hellos.Load() != 2 {
		t.Fatalf("mutation reused observation or replayed: mutations=%d hellos=%d", mutations.Load(), hellos.Load())
	}
	if _, err := c.List(); err != nil || hellos.Load() != 2 {
		t.Fatalf("mutation consumed observation: %v hellos=%d", err, hellos.Load())
	}
}

func TestPrepareObserveSingleHelloAdoption(t *testing.T) {
	var hellos atomic.Int32
	c := observationWire(t, func(conn net.Conn) {
		pid := 300 + int(hellos.Add(1))
		if observationHello(conn, pid) {
			observationReplies(conn, pid)
		}
	})
	cancelWarm := c.PrepareObserve()
	defer cancelWarm()

	closeObs, err := c.Observe()
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	defer closeObs()

	// Calling cancelWarm after adoption must be a no-op.
	cancelWarm()

	list, pid, err := c.ListWithPID()
	if err != nil || pid != 301 || len(list) != 1 || list[0].ID != "301" {
		t.Fatalf("ListWithPID after PrepareObserve: list=%v pid=%d err=%v", list, pid, err)
	}
	if n := hellos.Load(); n != 1 {
		t.Fatalf("PrepareObserve + Observe sent %d hellos, want 1", n)
	}
}

func TestPrepareObserveUnusedCleanup(t *testing.T) {
	accepted := make(chan struct{})
	closed := make(chan struct{})
	c := observationWire(t, func(conn net.Conn) {
		defer close(closed)
		if !observationHello(conn, 401) {
			return
		}
		close(accepted)
		ReadFrame(conn)
	})
	cancelWarm := c.PrepareObserve()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		cancelWarm()
		t.Fatal("PrepareObserve did not connect")
	}
	cancelWarm()
	cancelWarm() // idempotent
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("unused warm connection was not closed by cancel")
	}
}

func TestPrepareObserveEagerErrorPropagation(t *testing.T) {
	wantErr := errors.New("spawn boom")
	var spawns atomic.Int32
	c := &Client{
		Socket: filepath.Join(shortTemp(t), "missing.sock"),
		Spawn: func() error {
			spawns.Add(1)
			return wantErr
		},
	}
	cancelWarm := c.PrepareObserve()
	defer cancelWarm()

	closeObs, err := c.Observe()
	if err == nil || !errors.Is(err, wantErr) {
		if closeObs != nil {
			closeObs()
		}
		t.Fatalf("Observe err = %v, want %v", err, wantErr)
	}
	if n := spawns.Load(); n != 1 {
		t.Fatalf("spawns = %d, want 1 (error should propagate without retry)", n)
	}
	if c.observationSession() != nil {
		t.Fatal("failed Observe retained observation owner")
	}
}

func TestPrepareObserveSocketMutationFallback(t *testing.T) {
	acceptedA := make(chan struct{})
	closedA := make(chan struct{})
	a := observationWire(t, func(conn net.Conn) {
		defer close(closedA)
		if !observationHello(conn, 501) {
			return
		}
		close(acceptedA)
		ReadFrame(conn)
	})
	b := observationWire(t, func(conn net.Conn) {
		if observationHello(conn, 502) {
			observationReplies(conn, 502)
		}
	})

	cancelWarm := a.PrepareObserve()
	defer cancelWarm()
	select {
	case <-acceptedA:
	case <-time.After(time.Second):
		t.Fatal("PrepareObserve did not connect to original socket")
	}

	a.Socket = b.Socket
	closeObs, err := a.Observe()
	if err != nil {
		t.Fatalf("Observe on mutated socket: %v", err)
	}
	defer closeObs()

	select {
	case <-closedA:
	case <-time.After(time.Second):
		t.Fatal("stale warm connection on old socket was not closed")
	}
	list, pid, err := a.ListWithPID()
	if err != nil || pid != 502 || len(list) != 1 || list[0].ID != "502" {
		t.Fatalf("Observe did not fall back to new socket: list=%v pid=%d err=%v", list, pid, err)
	}
}
