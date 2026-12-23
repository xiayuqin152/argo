package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func assertUnixEcho(t *testing.T, sock, msg string) {
	t.Helper()
	c, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial unix %s: %v", sock, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write unix: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("read unix = (%q, %v), want %q", buf, err, msg)
	}
}

func assertTCPEcho(t *testing.T, port int, msg string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp %d: %v", port, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write tcp: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("read tcp = (%q, %v), want %q", buf, err, msg)
	}
}

type blockingOpenMac struct {
	*fakeMac
	entered chan struct{}
}

func (b *blockingOpenMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	if op == "channel.open" {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.fakeMac.RequestResult(ctx, op, args)
}

func TestRevokeDoesNotUnlinkConcurrentlyReopenedSocket(t *testing.T) {
	t.Run("revoke-between-delete-and-opMu-keeps-reopened-unix-socket", func(t *testing.T) {
		e := newTestEnv(t, 41)
		e.rev.set("reopen", echoServer(t))
		spec := Spec{Name: "reopen", Kind: FromMac, Target: "127.0.0.1:8080"}
		info1, err := e.m.Open(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		assertUnixEcho(t, info1.Socket, "first")

		// Hold opMu so Revoke deletes m.open["reopen"] under m.mu before taking opMu,
		// then openLocked acquires the lifecycle slot ahead of Revoke's unbind loop.
		e.m.opMu.Lock()
		revokeDone := make(chan struct{})
		go func() {
			e.m.Revoke(false)
			close(revokeDone)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, ok := e.m.Get("reopen"); !ok {
				break
			}
			if time.Now().After(deadline) {
				e.m.opMu.Unlock()
				t.Fatal("Revoke did not delete channel under m.mu")
			}
			time.Sleep(time.Millisecond)
		}

		info2, _, err := e.m.openLocked(context.Background(), spec, nil, nil)
		e.m.opMu.Unlock()
		if err != nil {
			t.Fatalf("reopen while Revoke pending opMu failed: %v", err)
		}
		select {
		case <-revokeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Revoke did not finish")
		}

		got, ok := e.m.Get("reopen")
		if !ok || got.State != "ready" {
			t.Fatalf("reopened channel missing or not ready: ok=%v got=%+v", ok, got)
		}
		if _, err := os.Lstat(info2.Socket); err != nil {
			t.Fatalf("reopened socket was unlinked by Revoke: %v", err)
		}
		assertUnixEcho(t, info2.Socket, "second")
	})

	t.Run("fixed-port-tcp-reopen-drains-revoked-listener-before-bind", func(t *testing.T) {
		e := newTestEnv(t, 41)
		e.rev.set("tcp-reopen", echoServer(t))
		port := freePort(t)
		spec := Spec{Name: "tcp-reopen", Kind: FromMac, Target: "127.0.0.1:8080", TCP: port}
		info1, err := e.m.Open(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		assertTCPEcho(t, info1.TCP, "one")

		e.m.opMu.Lock()
		revokeDone := make(chan struct{})
		go func() {
			e.m.Revoke(false)
			close(revokeDone)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, ok := e.m.Get("tcp-reopen"); !ok {
				break
			}
			if time.Now().After(deadline) {
				e.m.opMu.Unlock()
				t.Fatal("Revoke did not delete fixed-port channel")
			}
			time.Sleep(time.Millisecond)
		}

		info2, _, err := e.m.openLocked(context.Background(), spec, nil, nil)
		e.m.opMu.Unlock()
		if err != nil {
			t.Fatalf("reopen on same fixed TCP port failed: %v", err)
		}
		select {
		case <-revokeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Revoke did not finish")
		}
		assertUnixEcho(t, info2.Socket, "unix-ok")
		assertTCPEcho(t, info2.TCP, "tcp-ok")
	})

	t.Run("revoke-during-in-flight-open-and-inode-guarded-unbind", func(t *testing.T) {
		e := newTestEnv(t, 41)
		e.rev.set("inflight", echoServer(t))
		bm := &blockingOpenMac{fakeMac: e.mac, entered: make(chan struct{}, 1)}
		e.m.opts.Mac = bm
		spec := Spec{Name: "inflight", Kind: FromMac, Target: "127.0.0.1:8080"}

		openErr := make(chan error, 1)
		go func() {
			_, err := e.m.Open(context.Background(), spec)
			openErr <- err
		}()
		select {
		case <-bm.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight open never reached Mac")
		}

		e.m.mu.Lock()
		l1 := e.m.open["inflight"]
		e.m.mu.Unlock()
		if l1 == nil {
			t.Fatal("expected in-flight live entry")
		}

		revokeDone := make(chan struct{})
		go func() {
			e.m.Revoke(false)
			close(revokeDone)
		}()
		select {
		case err := <-openErr:
			if err == nil {
				t.Fatal("revoked in-flight open unexpectedly succeeded")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight open did not abort on Revoke")
		}
		select {
		case <-revokeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Revoke did not finish")
		}

		// Restore normal Mac and reopen the same channel name.
		e.m.opts.Mac = e.mac
		info2, err := e.m.Open(context.Background(), spec)
		if err != nil {
			t.Fatalf("reopen after revoked in-flight open: %v", err)
		}
		// Even a direct late unbind of l1 (or a stale unbind with another FileInfo)
		// must not unlink l2's live socket.
		e.m.unbind(l1)
		removeOwnedSocket(info2.Socket, l1.socketInfo)
		assertUnixEcho(t, info2.Socket, "still-live")
	})

	t.Run("bind-tcp-error-cleans-up-newly-created-unix-socket", func(t *testing.T) {
		e := newTestEnv(t, 41)
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		port := busy.Addr().(*net.TCPAddr).Port
		sockPath, err := e.m.SocketPath("busy-tcp")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.Open(context.Background(), Spec{Name: "busy-tcp", Kind: FromMac, Target: "127.0.0.1:8080", TCP: port}); err == nil {
			t.Fatal("expected busy TCP port error")
		}
		if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed bind leaked unix socket %s: %v", sockPath, err)
		}
	})

	t.Run("shutdown-drains-pending-revoked-unbind-and-is-race-clean", func(t *testing.T) {
		e := newTestEnv(t, 41)
		info, err := e.m.Open(context.Background(), Spec{Name: "shut", Kind: FromMac, Target: "127.0.0.1:8080"})
		if err != nil {
			t.Fatal(err)
		}
		stopReaders := make(chan struct{})
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = e.m.List()
					_, _ = e.m.Get("shut")
				}
			}
		}()

		e.m.opMu.Lock()
		revokeDone := make(chan struct{})
		go func() {
			e.m.Revoke(false)
			close(revokeDone)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, ok := e.m.Get("shut"); !ok {
				break
			}
			if time.Now().After(deadline) {
				e.m.opMu.Unlock()
				t.Fatal("Revoke did not delete channel")
			}
			time.Sleep(time.Millisecond)
		}
		e.m.opMu.Unlock()
		e.m.Shutdown()
		<-revokeDone
		close(stopReaders)
		<-readerDone

		if _, err := os.Lstat(info.Socket); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socket still exists after Shutdown: %v", err)
		}
	})
}
