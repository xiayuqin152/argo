package phone

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/channel"
)

// fakeChannelMac is the Mac side of channel.open. It can block the first
// request so the test can observe the channel's opening state.
type fakeChannelMac struct {
	mu       sync.Mutex
	requests int
	block    bool
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (f *fakeChannelMac) Request(ctx context.Context, op string, args any) error {
	f.mu.Lock()
	f.requests++
	block := f.block
	f.block = false
	f.mu.Unlock()
	if block {
		f.once.Do(func() { close(f.entered) })
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// RequestResult is the channel.open path since persistent port forwards: the
// phone channels never ask the Mac to allocate a port, so the result is empty.
func (f *fakeChannelMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), f.Request(ctx, op, args)
}

func (f *fakeChannelMac) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// fakeReverse answers the one host:version request phone enable makes after
// opening the channel.
type fakeReverse struct{}

func (fakeReverse) OpenReverse(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		var head [4]byte
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return
		}
		var n int
		if _, err := fmt.Sscanf(string(head[:]), "%04x", &n); err != nil {
			return
		}
		req := make([]byte, n)
		if _, err := io.ReadFull(br, req); err != nil || string(req) != "host:version" {
			fmt.Fprint(server, "FAIL0004bad")
			return
		}
		fmt.Fprint(server, "OKAY00040029")
	}()
	return client, nil
}

func newChannelManager(t *testing.T, mac channel.Mac) *channel.Manager {
	t.Helper()
	m, err := channel.New(channel.Options{
		Dir:        t.TempDir(),
		Mac:        mac,
		Reverse:    fakeReverse{},
		ADBVersion: func() (int, error) { return 41, nil },
		Connected:  func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return m
}

func adbSpec() channel.Spec {
	return channel.Spec{Name: channel.ADBName, Kind: channel.ADB, Target: channel.ADBTarget}
}

// P-1: a second call while the first is still opening must not use the
// reserved socket; it waits on the channel's serialization instead.
func TestSocketDoesNotUseAnOpeningChannel(t *testing.T) {
	mac := &fakeChannelMac{block: true, entered: make(chan struct{}), release: make(chan struct{})}
	m := newChannelManager(t, mac)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		_, err := m.Open(ctx, adbSpec())
		opened <- err
	}()
	<-mac.entered
	info, ok := m.Get(channel.ADBName)
	if !ok || info.State != "opening" || info.Socket == "" {
		t.Fatalf("channel state: %+v", info)
	}

	svc := &Service{Channels: m}
	done := make(chan error, 1)
	go func() {
		_, err := svc.socket(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("socket returned while the channel was still opening: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(mac.release)
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("socket after open: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("socket did not return after the channel became ready")
	}
}

// P-1: a restored/disconnected channel must be announced to the Mac again
// (this is where a "每次询问" grant gets its card), not used as-is.
func TestSocketReopensARestoringChannel(t *testing.T) {
	mac := &fakeChannelMac{}
	m := newChannelManager(t, mac)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := m.Open(ctx, adbSpec()); err != nil {
		t.Fatal(err)
	}
	if mac.count() != 1 {
		t.Fatalf("requests after open: %d", mac.count())
	}
	m.HostChanged(true)
	if info, _ := m.Get(channel.ADBName); info.State != "restoring" {
		t.Fatalf("state: %+v", info)
	}
	svc := &Service{Channels: m}
	if _, err := svc.socket(ctx); err != nil {
		t.Fatal(err)
	}
	if mac.count() != 2 {
		t.Fatalf("restoring channel did not ask the Mac again: %d requests", mac.count())
	}
	if info, _ := m.Get(channel.ADBName); info.State != "ready" {
		t.Fatalf("state after reopen: %+v", info)
	}
}

func TestMultiDeviceHintNamesBothInterfaces(t *testing.T) {
	err := channel.DeviceError(fmt.Errorf("error: more than one device/emulator"))
	msg := err.Error()
	if !strings.Contains(msg, "serial") || !strings.Contains(msg, "-s") {
		t.Fatalf("multi-device hint: %s", msg)
	}
}

// F-P3: reopening a channel that `phone enable --tcp` created must inherit
// its TCP listener instead of asking the Agent to close it.
func TestSocketReopensTheExistingTCPSpec(t *testing.T) {
	mac := &fakeChannelMac{}
	m := newChannelManager(t, mac)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	spec := adbSpec()
	spec.TCP = tcp
	if _, err := m.Open(ctx, spec); err != nil {
		t.Fatal(err)
	}
	m.HostChanged(true)
	if info, _ := m.Get(channel.ADBName); info.State != "restoring" || info.Spec.TCP != tcp {
		t.Fatalf("setup: %+v", info)
	}
	svc := &Service{Channels: m}
	if _, err := svc.socket(ctx); err != nil {
		t.Fatalf("reopen with the existing TCP spec: %v", err)
	}
	info, ok := m.Get(channel.ADBName)
	if !ok || info.State != "ready" || info.Spec.TCP != tcp {
		t.Fatalf("after reopen: %+v", info)
	}
	// The TCP listener is still there (a real tool using ADB_SERVER_SOCKET=tcp works).
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", tcp), time.Second)
	if err != nil {
		t.Fatalf("TCP listener lost: %v", err)
	}
	c.Close()
}

// F-P4: a FIFO path must be rejected by Stat, never opened (which would block
// the handler goroutine forever).
func TestValidateAPKRejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- validateAPK(fifo) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "普通文件") {
			t.Fatalf("FIFO: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("validateAPK blocked on a FIFO")
	}
}
