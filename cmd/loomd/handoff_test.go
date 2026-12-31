package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/drift"
	"loom/internal/ptyd"
	"loom/internal/server"
)

type handoffTestIdentity struct{}

func (handoffTestIdentity) Same(int) bool                 { return false }
func (handoffTestIdentity) Executable(int) (string, bool) { return "", false }

// fakeHandoffDaemon is a minimal ptyd protocol server for unit tests. Its
// terminals are External so VerifyHerdrCoreParity does not need a real
// herdr-core socket.
type fakeHandoffDaemon struct {
	t              *testing.T
	socket         string
	pid            int
	terminals      []ptyd.Info
	unclaimed      int
	listErr        string
	detachShutdown bool
	onDetach       func()

	mu          sync.Mutex
	ln          net.Listener
	detachCount atomic.Int32
}

func (f *fakeHandoffDaemon) start() error {
	ln, err := net.Listen("unix", f.socket)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.ln = ln
	f.mu.Unlock()
	f.t.Cleanup(f.stop)
	go f.acceptLoop(ln)
	return nil
}

func (f *fakeHandoffDaemon) acceptLoop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go f.serve(c)
	}
}

func (f *fakeHandoffDaemon) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	kind, payload, err := ptyd.ReadFrame(c)
	if err != nil || kind != ptyd.FrameJSON {
		return
	}
	var hello ptyd.Request
	if json.Unmarshal(payload, &hello) != nil || hello.Op != "hello" {
		return
	}
	f.mu.Lock()
	pid, detach := f.pid, f.detachShutdown
	f.mu.Unlock()
	if ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: pid, DetachShutdown: detach}) != nil {
		return
	}
	for {
		kind, payload, err := ptyd.ReadFrame(c)
		if err != nil || kind != ptyd.FrameJSON {
			return
		}
		var req ptyd.Request
		if json.Unmarshal(payload, &req) != nil {
			return
		}
		switch req.Op {
		case "hello":
			if ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: pid, DetachShutdown: detach}) != nil {
				return
			}
		case "list":
			f.mu.Lock()
			list := append([]ptyd.Info(nil), f.terminals...)
			unclaimed, listErr := f.unclaimed, f.listErr
			f.mu.Unlock()
			if listErr != "" {
				if ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: listErr}) != nil {
					return
				}
				continue
			}
			if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: pid, Terminals: list, Unclaimed: unclaimed}) != nil {
				return
			}
		case "detach-shutdown":
			f.detachCount.Add(1)
			if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: pid}) != nil {
				return
			}
			f.stop()
			if f.onDetach != nil {
				f.onDetach()
			}
			return
		default:
			_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "unexpected op " + req.Op})
			return
		}
	}
}

func (f *fakeHandoffDaemon) stop() {
	f.mu.Lock()
	ln := f.ln
	f.ln = nil
	f.mu.Unlock()
	if ln != nil {
		// net.Listen owns the Unix path. A second unlink after Close
		// could remove the replacement daemon's newly bound socket.
		_ = ln.Close()
	}
}

func handoffTerm(id, run string) ptyd.Info {
	info := ptyd.Info{ID: id, Alive: true, External: true}
	if run != "" {
		raw, _ := json.Marshal(map[string]string{"run": run, "launch": "launch-" + run})
		info.Agent = raw
	}
	return info
}

func newHandoffTestFeatures(t *testing.T, sock string, spawn func() error) *features {
	t.Helper()
	f := &features{drift: drift.New(handoffTestIdentity{}, "self")}
	f.srv.Store(&server.Server{PTY: &ptyd.Client{Socket: sock, Spawn: spawn}})
	return f
}

func shortenHandoffObservation(t *testing.T) {
	t.Helper()
	wait, poll := handoffAfterWait, handoffAfterPoll
	handoffAfterWait, handoffAfterPoll = 200*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { handoffAfterWait, handoffAfterPoll = wait, poll })
}

func TestRestartPTYDLosslessPreservesRealTerminalsAndAgents(t *testing.T) {
	shortenHandoffObservation(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "ptyd.sock")
	before := []ptyd.Info{handoffTerm("t1", "run-1"), handoffTerm("t2", "run-2"), handoffTerm("t3", "")}
	after := []ptyd.Info{handoffTerm("t1", "run-1"), handoffTerm("t2", "run-2"), handoffTerm("t3", "")}
	old := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid(), terminals: before, detachShutdown: true}
	if err := old.start(); err != nil {
		t.Fatal(err)
	}
	replacement := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid() + 1, terminals: after, detachShutdown: true}
	f := newHandoffTestFeatures(t, sock, replacement.start)
	f.setHandoff(drift.HandoffReport{Status: drift.HandoffQueued})

	if err := f.restartPTYD(context.Background()); err != nil {
		t.Fatalf("restartPTYD: %v", err)
	}
	h := f.drift.Handoff()
	if h == nil || h.Status != drift.HandoffPreserved || h.BeforeTerminals != 3 || h.KeptTerminals != 3 ||
		h.BeforeAgents != 2 || h.KeptAgents != 2 {
		t.Fatalf("handoff report = %+v", h)
	}
	if old.detachCount.Load() != 1 {
		t.Fatalf("old daemon detach count = %d, want 1", old.detachCount.Load())
	}
}

func TestRestartPTYDLosslessReportsPartialLoss(t *testing.T) {
	shortenHandoffObservation(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "ptyd.sock")
	before := []ptyd.Info{handoffTerm("t1", "run-1"), handoffTerm("t2", "run-2"), handoffTerm("t3", "")}
	// t2 (run-2) and t3 disappear across the handoff.
	after := []ptyd.Info{handoffTerm("t1", "run-1")}
	old := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid(), terminals: before, detachShutdown: true}
	if err := old.start(); err != nil {
		t.Fatal(err)
	}
	replacement := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid() + 1, terminals: after, detachShutdown: true}
	f := newHandoffTestFeatures(t, sock, replacement.start)
	f.setHandoff(drift.HandoffReport{Status: drift.HandoffQueued})

	if err := f.restartPTYD(context.Background()); err != nil {
		t.Fatalf("restartPTYD: %v", err)
	}
	h := f.drift.Handoff()
	if h == nil || h.Status != drift.HandoffPartial || h.BeforeTerminals != 3 || h.KeptTerminals != 1 ||
		h.BeforeAgents != 2 || h.KeptAgents != 1 {
		t.Fatalf("handoff report = %+v", h)
	}
}

func TestRestartPTYDLosslessReportsUnknownWhenAfterUnobservable(t *testing.T) {
	shortenHandoffObservation(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "ptyd.sock")
	before := []ptyd.Info{handoffTerm("t1", "run-1"), handoffTerm("t2", "")}
	old := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid(), terminals: before, detachShutdown: true}
	if err := old.start(); err != nil {
		t.Fatal(err)
	}
	// The replacement answers hello but never returns a settled list.
	replacement := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid() + 1, detachShutdown: true, unclaimed: 1}
	f := newHandoffTestFeatures(t, sock, replacement.start)
	f.setHandoff(drift.HandoffReport{Status: drift.HandoffQueued})

	if err := f.restartPTYD(context.Background()); err != nil {
		t.Fatalf("restartPTYD should succeed even when observation is unknown: %v", err)
	}
	h := f.drift.Handoff()
	if h == nil || h.Status != drift.HandoffUnknown || h.BeforeTerminals != 2 || h.BeforeAgents != 1 ||
		!strings.Contains(h.Reason, "无法确认") {
		t.Fatalf("handoff report = %+v", h)
	}
	if strings.Contains(h.Reason, "全部终端已结束") {
		t.Fatalf("unknown report claims all terminals ended: %q", h.Reason)
	}
}

func TestRestartPTYDLosslessRefusedBeforeHandoffReportsFailure(t *testing.T) {
	shortenHandoffObservation(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "ptyd.sock")
	// AwaitingViewer makes CheckTransientLaunchGuards refuse before detach.
	term := handoffTerm("t1", "run-1")
	term.AwaitingViewer = true
	old := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid(), terminals: []ptyd.Info{term}, detachShutdown: true}
	if err := old.start(); err != nil {
		t.Fatal(err)
	}
	f := newHandoffTestFeatures(t, sock, func() error { t.Fatal("spawn must not run"); return nil })
	f.setHandoff(drift.HandoffReport{Status: drift.HandoffQueued})

	err := f.restartPTYD(context.Background())
	if err == nil || !strings.Contains(err.Error(), "等待界面就绪") {
		t.Fatalf("restartPTYD error = %v", err)
	}
	if old.detachCount.Load() != 0 {
		t.Fatalf("detach-shutdown sent before refusal: %d", old.detachCount.Load())
	}
	h := f.drift.Handoff()
	if h == nil || h.Status != drift.HandoffFailed || !strings.Contains(h.Reason, "未执行无损交接") {
		t.Fatalf("handoff report = %+v", h)
	}
}

func TestRestartPTYDLosslessFailureAfterDetachIsUnknownNotEnded(t *testing.T) {
	shortenHandoffObservation(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "ptyd.sock")
	before := []ptyd.Info{handoffTerm("t1", "run-1")}
	old := &fakeHandoffDaemon{t: t, socket: sock, pid: os.Getpid(), terminals: before, detachShutdown: true}
	if err := old.start(); err != nil {
		t.Fatal(err)
	}
	f := newHandoffTestFeatures(t, sock, func() error { return errors.New("spawn failed") })
	f.setHandoff(drift.HandoffReport{Status: drift.HandoffQueued})

	err := f.restartPTYD(context.Background())
	if err == nil || !strings.Contains(err.Error(), "启动新版本 ptyd 失败") {
		t.Fatalf("restartPTYD error = %v", err)
	}
	h := f.drift.Handoff()
	if h == nil || h.Status != drift.HandoffUnknown || h.BeforeTerminals != 1 || h.BeforeAgents != 1 {
		t.Fatalf("handoff report = %+v", h)
	}
	if strings.Contains(h.Reason, "全部终端已结束") {
		t.Fatalf("failure report claims all terminals ended: %q", h.Reason)
	}
}

func TestPTYDRestartGateBlocksUnverifiableSupervisor(t *testing.T) {
	if why := (stackArgs{}).ptydRestartGate(); why != "" {
		t.Fatalf("unsupervised serve blocked: %q", why)
	}
	why := (stackArgs{supervisor: os.Getpid(), sdir: t.TempDir()}).ptydRestartGate()
	if !strings.Contains(why, "看护进程") {
		t.Fatalf("unverifiable supervisor gate = %q", why)
	}
}
