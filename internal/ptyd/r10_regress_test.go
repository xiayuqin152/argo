package ptyd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

// BUG-02: endGroup() with PID <= 0 must be a complete no-op and never call
// syscall.Kill(-0, SIGHUP/SIGKILL), which would kill ptyd's own process group.
func TestEndGroupIgnoresZeroAndNegativePID(t *testing.T) {
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	prevGrace := killGrace
	killGrace = 50 * time.Millisecond
	defer func() { killGrace = prevGrace }()

	for _, pid := range []int{0, -1, -42} {
		term := &terminal{meta: Info{PID: pid}}
		term.endGroup()
	}

	// Also verify a fast-exit terminal with PID == 0 running waitLoop() does not
	// signal our process group.
	term := &terminal{
		server:   NewServer(),
		meta:     Info{ID: "fast-exit-zero-pid", PID: 0, Alive: true},
		replay:   newRing(1024),
		vt:       newVT(),
		clients:  map[*client]struct{}{},
		exited:   make(chan struct{}),
		killDone: make(chan struct{}),
		readDone: make(chan struct{}),
		sess:     &pipeSession{}, // PID() == 0, Wait() == 0
	}
	term.cond = sync.NewCond(&term.mu)
	close(term.readDone)
	term.waitLoop()

	select {
	case sig := <-sigCh:
		t.Fatalf("endGroup with PID<=0 delivered %v to test process group!", sig)
	case <-time.After(150 * time.Millisecond):
	}
}

// BUG-02: for PID > 0, endGroup() still SIGKILLs an orphaned process group that
// ignores SIGHUP after killGrace, and exits its poll loop promptly when a group
// exits on SIGHUP without waiting the full killGrace.
func TestEndGroupCleansUpOrphanedGroupAndStopsEarlyOnExit(t *testing.T) {
	t.Run("ignores_sighup_cleaned_up_by_sigkill", func(t *testing.T) {
		prevGrace := killGrace
		killGrace = 200 * time.Millisecond
		defer func() { killGrace = prevGrace }()

		cmd := exec.Command("/bin/sh", "-c", "trap '' HUP; echo ready; exec sleep 30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}()
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || line != "ready\n" {
			t.Fatalf("child did not become ready: %q %v", line, err)
		}

		term := &terminal{meta: Info{PID: cmd.Process.Pid}}
		term.endGroup()

		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("orphaned SIGHUP-ignoring process group was not SIGKILLed after killGrace")
		}
	})

	t.Run("exits_on_sighup_immediately", func(t *testing.T) {
		prevGrace := killGrace
		killGrace = 3 * time.Second
		defer func() { killGrace = prevGrace }()

		cmd := exec.Command("/bin/sh", "-c", "echo ready; exec sleep 30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}()
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || line != "ready\n" {
			t.Fatalf("child did not become ready: %q %v", line, err)
		}

		start := time.Now()
		term := &terminal{meta: Info{PID: cmd.Process.Pid}}
		term.endGroup()

		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("child did not exit on SIGHUP")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("child took %v to exit on SIGHUP", elapsed)
		}
		if err := syscall.Kill(-cmd.Process.Pid, 0); !os.IsNotExist(err) && err != syscall.ESRCH {
			t.Fatalf("expected ESRCH for exited process group, got %v", err)
		}
	})
}

type noopConn struct{ net.Conn }

func (noopConn) Write(p []byte) (int, error) { return len(p), nil }
func (noopConn) Close() error                { return nil }

func TestStreamAckZeroAllocsAndFastParse(t *testing.T) {
	s := &Stream{conn: noopConn{}}
	allocs := testing.AllocsPerRun(100, func() {
		if err := s.Ack(65536); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("Stream.Ack allocs = %.1f, want 0", allocs)
	}

	// Verify wire round-trip matches parseFastAck and Event JSON unmarshaling.
	srv, cli := net.Pipe()
	defer srv.Close()
	defer cli.Close()
	st := &Stream{conn: cli}
	go func() {
		_ = st.Ack(123456)
	}()
	kind, payload, err := ReadFrame(srv)
	if err != nil || kind != FrameJSON {
		t.Fatalf("ReadFrame: kind=%v err=%v", kind, err)
	}
	n, ok := parseFastAck(payload)
	if !ok || n != 123456 {
		t.Fatalf("parseFastAck(%q) = (%d, %v), want (123456, true)", payload, n, ok)
	}
	var ev Event
	if err := json.Unmarshal(payload, &ev); err != nil || ev.Type != "ack" || ev.N != 123456 {
		t.Fatalf("json.Unmarshal(%q) = %+v err=%v", payload, ev, err)
	}
	// Non-canonical JSON and huge numbers safely reject fast path for fallback.
	for _, bad := range []string{
		`{"type":"ack","n":1234567890}`,
		`{"type":"ack","n":-1}`,
		`{"type":"ack", "n": 5}`,
		`{"type":"resize","cols":80,"rows":24}`,
		`{"type":"ack","n":}`,
	} {
		if _, ok := parseFastAck([]byte(bad)); ok {
			t.Fatalf("parseFastAck(%q) unexpectedly matched", bad)
		}
	}
}

// perf-ptyd-burst-fanout-locks: verify streaming many 256 B chunks to 4 attached
// clients (2 flow=true, 2 flow=false) preserves exact byte order under -race.
func TestBurstFanoutFourClientsFlowAndRaw(t *testing.T) {
	const (
		chunkSize  = 256
		numChunks  = 2048 // 512 KiB total (stays under 1 MiB ring while exercising flowHigh & coalescing)
		totalBytes = chunkSize * numChunks
	)
	expected := make([]byte, totalBytes)
	for i := 0; i < numChunks; i++ {
		off := i * chunkSize
		copy(expected[off:off+chunkSize], bytes.Repeat([]byte{byte('a' + (i % 26))}, chunkSize))
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()

	s := NewServer()
	term := &terminal{
		server:   s,
		meta:     Info{ID: "fanout-1", Cols: 80, Rows: 24, Alive: true},
		replay:   newRing(ReplaySize),
		vt:       newVT(),
		clients:  map[*client]struct{}{},
		exited:   make(chan struct{}),
		killDone: make(chan struct{}),
		readDone: make(chan struct{}),
		ptmx:     pr,
	}
	term.cond = sync.NewCond(&term.mu)
	s.terms[term.meta.ID] = term

	type cliState struct {
		flow bool
		got  []byte
		gaps int
		err  error
	}
	flows := []bool{true, true, false, false}
	states := make([]*cliState, len(flows))
	var attachWG sync.WaitGroup
	var clientWG sync.WaitGroup

	for i, flow := range flows {
		st := &cliState{flow: flow}
		states[i] = st
		srvConn, cliConn := net.Pipe()
		attachWG.Add(1)
		go func(conn net.Conn, fl bool) {
			defer attachWG.Done()
			defer conn.Close()
			s.attach(conn, Request{ID: term.meta.ID, Flow: fl})
		}(srvConn, flow)

		// Read initial OK + snapshot before starting producer so all 4 clients start at offset 0.
		var resp Response
		if err := readJSON(cliConn, &resp); err != nil || !resp.OK {
			t.Fatalf("client %d attach resp: %+v %v", i, resp, err)
		}
		stream := &Stream{conn: cliConn, br: bufio.NewReaderSize(cliConn, 64<<10)}
		_, snap, err := stream.Next()
		if err != nil || snap == nil || snap.Type != "snapshot" {
			t.Fatalf("client %d initial snapshot: %+v %v", i, snap, err)
		}

		clientWG.Add(1)
		go func(idx int, st *cliState, str *Stream, conn net.Conn) {
			defer clientWG.Done()
			defer conn.Close()
			buf := make([]byte, 64<<10)
			for len(st.got) < totalBytes {
				data, ev, err := str.NextInto(buf)
				if err != nil {
					st.err = err
					return
				}
				if ev != nil {
					if ev.Type == "gap" {
						st.gaps++
					}
					continue
				}
				st.got = append(st.got, data...)
				if st.flow {
					if err := str.Ack(len(data)); err != nil {
						st.err = err
						return
					}
				}
			}
		}(i, st, stream, cliConn)
	}

	go term.readLoop()
	go func() {
		for off := 0; off < totalBytes; off += chunkSize {
			_, _ = pw.Write(expected[off : off+chunkSize])
		}
		_ = pw.Close()
	}()

	clientWG.Wait()
	<-term.readDone
	term.close()
	attachWG.Wait()

	for i, st := range states {
		if st.err != nil {
			t.Fatalf("client %d (flow=%v) err: %v", i, st.flow, st.err)
		}
		if st.gaps != 0 {
			t.Fatalf("client %d (flow=%v) saw %d gaps, want 0", i, st.flow, st.gaps)
		}
		if !bytes.Equal(st.got, expected) {
			t.Fatalf("client %d (flow=%v) byte mismatch: got len=%d want len=%d", i, st.flow, len(st.got), len(expected))
		}
	}
}

func BenchmarkBurstFanout256B(b *testing.B) {
	for _, attachments := range []int{1, 4, 16} {
		b.Run("attachments="+strconv.Itoa(attachments), func(b *testing.B) {
			benchmarkBurstFanout256B(b, attachments)
		})
	}
}

func benchmarkBurstFanout256B(b *testing.B, attachments int) {
	const total = 256 * 512 // 128 KiB of continuous PTY output per op
	chunk := bytes.Repeat([]byte("x"), 256)
	b.ReportAllocs()
	b.SetBytes(int64(total * attachments))
	for b.Loop() {
		pr, pw, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		s := NewServer()
		term := &terminal{
			server:   s,
			meta:     Info{ID: "bench", Cols: 80, Rows: 24, Alive: true},
			replay:   newRing(ReplaySize),
			vt:       newVT(),
			clients:  map[*client]struct{}{},
			exited:   make(chan struct{}),
			killDone: make(chan struct{}),
			readDone: make(chan struct{}),
			ptmx:     pr,
		}
		term.cond = sync.NewCond(&term.mu)
		s.terms["bench"] = term

		var attachWG, clientWG sync.WaitGroup
		for range attachments {
			srvConn, cliConn := net.Pipe()
			attachWG.Add(1)
			go func() {
				defer attachWG.Done()
				defer srvConn.Close()
				s.attach(srvConn, Request{ID: "bench", Flow: true})
			}()
			var resp Response
			if err := readJSON(cliConn, &resp); err != nil || !resp.OK {
				b.Fatalf("attach response: %+v, %v", resp, err)
			}
			str := &Stream{conn: cliConn, br: bufio.NewReaderSize(cliConn, 64<<10)}
			if _, ev, err := str.Next(); err != nil || ev == nil || ev.Type != "snapshot" {
				b.Fatalf("initial snapshot: %+v, %v", ev, err)
			}
			clientWG.Add(1)
			go func() {
				defer clientWG.Done()
				defer cliConn.Close()
				buf := make([]byte, 64<<10)
				got := 0
				for got < total {
					data, ev, err := str.NextInto(buf)
					if err != nil {
						b.Errorf("stream ended after %d bytes: %v", got, err)
						return
					}
					if ev != nil {
						if ev.Type == "gap" || ev.Type == "output-error" {
							b.Errorf("stream event after %d bytes: %+v", got, ev)
							return
						}
						continue
					}
					got += len(data)
					if err := str.Ack(len(data)); err != nil {
						b.Errorf("acknowledge %d bytes: %v", got, err)
						return
					}
				}
				if got != total {
					b.Errorf("got %d bytes, want %d", got, total)
				}
			}()
		}
		go term.readLoop()
		go func() {
			defer pw.Close()
			for written := 0; written < total; written += len(chunk) {
				if _, err := pw.Write(chunk); err != nil {
					b.Errorf("produce output after %d bytes: %v", written, err)
					return
				}
			}
		}()
		clientWG.Wait()
		<-term.readDone
		term.close()
		attachWG.Wait()
		pr.Close()
	}
}

// Helper: framed wire codec for mock herdr-core server tests in internal/ptyd.
func encodeMockHCFrame(ch uint32, kind uint8, payload []byte) []byte {
	out := make([]byte, herdrcore.FrameHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(out[0:4], ch)
	out[4] = kind
	binary.LittleEndian.PutUint32(out[5:9], uint32(len(payload)))
	copy(out[herdrcore.FrameHeaderSize:], payload)
	return out
}

func readMockHCFrame(r io.Reader) (uint32, uint8, []byte, error) {
	var hdr [herdrcore.FrameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	ch := binary.LittleEndian.Uint32(hdr[0:4])
	kind := hdr[4]
	n := binary.LittleEndian.Uint32(hdr[5:9])
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, 0, nil, err
		}
	}
	return ch, kind, payload, nil
}

// perf-ptyd-hc-writeinput-pacing: pasting 64 KiB into a plain shell executes
// 0 TerminalGet fences, 0 unreadSlaveInput probes, and writes a single 64 KiB
// FrameData chunk; an Agent terminal still paces multi-chunk pastes AND runs
// unreadSlaveInput outside terminal.mu.
func TestHCWriteInputPlainShellSkipsPacingAndFences(t *testing.T) {
	var termGetCalls atomic.Int32
	var dataFrames atomic.Int32
	var receivedBytes atomic.Int64
	dataAck := make(chan struct{}, 64)

	cClient, cServer := net.Pipe()
	defer cServer.Close()

	go func() {
		defer cServer.Close()
		br := bufio.NewReader(cServer)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(line, &req)
		_, _ = cServer.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
		for {
			ch, kind, payload, err := readMockHCFrame(br)
			if err != nil {
				return
			}
			if ch == 0 && kind == herdrcore.FrameData {
				var rpc struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				_ = json.Unmarshal(payload, &rpc)
				switch rpc.Method {
				case "terminal.attach":
					resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"result":{"channel":11,"terminal":{"address":"t1","state":"live","pid":1234},"automatic_input":true}}`
					_, _ = cServer.Write(encodeMockHCFrame(0, herdrcore.FrameData, []byte(resp)))
				case "terminal.get":
					termGetCalls.Add(1)
					resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"result":{"address":"t1","state":"live","pid":1234}}`
					_, _ = cServer.Write(encodeMockHCFrame(0, herdrcore.FrameData, []byte(resp)))
				}
			} else if ch == 11 && kind == herdrcore.FrameData {
				dataFrames.Add(1)
				receivedBytes.Add(int64(len(payload)))
				select {
				case dataAck <- struct{}{}:
				default:
				}
			}
		}
	}()

	fc, err := herdrcore.NewFramedClient(herdrcore.ClientOptions{
		Socket: "/tmp/unused-hc-writeinput.sock",
		DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
			return cClient, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	att, err := fc.Attach(ctx, herdrcore.AttachParams{Terminal: "t1", Cols: 80, Rows: 24, ManualCredit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close()

	var unreadCalls atomic.Int32
	var lockHeldDuringUnread atomic.Bool
	var curTerm *terminal
	prevUnread := unreadSlaveInput
	unreadSlaveInput = func(pid int, start string) int {
		unreadCalls.Add(1)
		if curTerm != nil {
			if curTerm.mu.TryLock() {
				curTerm.mu.Unlock()
			} else {
				lockHeldDuringUnread.Store(true)
			}
		}
		return 0
	}
	defer func() { unreadSlaveInput = prevUnread }()

	sCtx, sCancel := context.WithCancel(context.Background())
	defer sCancel()
	sess := &hcSession{
		fc:        fc,
		addr:      "t1",
		att:       att,
		pid:       1234,
		ctx:       sCtx,
		cancel:    sCancel,
		exitDone:  make(chan struct{}),
		flushWake: make(chan struct{}, 1),
	}

	// 1. Plain shell (len(meta.Agent) == 0): 64 KiB paste -> 0 TerminalGet, 0 unread probes, 1 chunk.
	plainTerm := &terminal{
		meta:   Info{ID: "plain", Alive: true},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
	}
	curTerm = plainTerm
	paste := bytes.Repeat([]byte("A"), 64<<10)
	if err := sess.WriteInput(plainTerm, paste, true, 0, nil); err != nil {
		t.Fatalf("plain shell WriteInput: %v", err)
	}
	select {
	case <-dataAck:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to account plain shell FrameData")
	}
	if unreadCalls.Load() != 0 {
		t.Fatalf("plain shell ran unreadSlaveInput %d times, want 0", unreadCalls.Load())
	}
	if termGetCalls.Load() != 0 {
		t.Fatalf("plain shell ran TerminalGet fence %d times, want 0", termGetCalls.Load())
	}
	if dataFrames.Load() != 1 || receivedBytes.Load() != int64(len(paste)) {
		t.Fatalf("plain shell frames=%d bytes=%d, want 1 frame of %d bytes", dataFrames.Load(), receivedBytes.Load(), len(paste))
	}

	// 2. Agent terminal (len(meta.Agent) > 0): 5 KiB paste -> paces at 2 KiB chunks,
	// runs unreadSlaveInput WITHOUT holding terminal.mu.
	agentTerm := &terminal{
		meta:   Info{ID: "agent", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
	}
	curTerm = agentTerm
	agentPaste := bytes.Repeat([]byte("B"), 5<<10)
	if err := sess.WriteInput(agentTerm, agentPaste, true, 0, nil); err != nil {
		t.Fatalf("agent WriteInput: %v", err)
	}
	if unreadCalls.Load() == 0 {
		t.Fatal("agent terminal did not run unreadSlaveInput pacing")
	}
	if lockHeldDuringUnread.Load() {
		t.Fatal("agent WriteInput held terminal.mu while calling unreadSlaveInput")
	}
	if termGetCalls.Load() == 0 {
		t.Fatal("agent terminal did not fence with TerminalGet on multi-chunk paste")
	}
}

// perf-herdrcore-framed-credit-contention: verify hcSession batches small
// manual FrameCredit grants up to hcCreditBatchBytes and immediately flushes
// remaining credit before blocking in NextWithManualCredit so a small-window
// server never stalls.
func TestHCSessionCreditBatchingAndSmallWindowFlush(t *testing.T) {
	var creditFrames atomic.Int32
	var creditTotal atomic.Int64
	creditUpdated := make(chan struct{}, 16)
	burstQueued := make(chan struct{})

	cClient, cServer := net.Pipe()
	defer cClient.Close()

	serverErr := make(chan error, 1)
	go func() {
		defer cServer.Close()
		br := bufio.NewReader(cServer)
		line, err := br.ReadBytes('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(line, &req)
		_, _ = cServer.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))

		// Wait for terminal.attach RPC.
		ch, kind, payload, err := readMockHCFrame(br)
		if err != nil || ch != 0 || kind != herdrcore.FrameData {
			serverErr <- err
			return
		}
		var rpc struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(payload, &rpc)
		resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"result":{"channel":5,"terminal":{"address":"t1","state":"live","pid":1},"automatic_input":true}}`
		if _, err := cServer.Write(encodeMockHCFrame(0, herdrcore.FrameData, []byte(resp))); err != nil {
			serverErr <- err
			return
		}

		// Background reader for incoming FrameCredit frames from hcSession.
		go func() {
			for {
				fch, fkind, fp, err := readMockHCFrame(br)
				if err != nil {
					return
				}
				if fch == 5 && fkind == herdrcore.FrameCredit && len(fp) == 4 {
					n := binary.LittleEndian.Uint32(fp)
					creditFrames.Add(1)
					creditTotal.Add(int64(n))
					select {
					case creditUpdated <- struct{}{}:
					default:
					}
				}
			}
		}()

		// Phase 1: send a burst of 64 x 512 B = 32 KiB frames into the pipe
		// before signaling the reader, simulating a real PTY output burst buffered in flight.
		chunk512 := bytes.Repeat([]byte("a"), 512)
		for range 64 {
			if _, err := cServer.Write(encodeMockHCFrame(5, herdrcore.FrameData, chunk512)); err != nil {
				serverErr <- err
				return
			}
		}
		close(burstQueued)

		// Wait for full 32 KiB credit before Phase 2.
		deadline := time.After(5 * time.Second)
		for creditTotal.Load() < 32<<10 {
			select {
			case <-creditUpdated:
			case <-deadline:
				serverErr <- io.ErrShortWrite
				return
			}
		}

		// Phase 2: strict 100-byte flow window (server refuses to send next 100 B
		// until previous 100 B is credited) — proves flush-before-block prevents deadlock.
		chunk100 := bytes.Repeat([]byte("b"), 100)
		wantCredit := int64(32 << 10)
		for range 5 {
			if _, err := cServer.Write(encodeMockHCFrame(5, herdrcore.FrameData, chunk100)); err != nil {
				serverErr <- err
				return
			}
			wantCredit += 100
			for creditTotal.Load() < wantCredit {
				select {
				case <-creditUpdated:
				case <-deadline:
					serverErr <- io.ErrShortWrite
					return
				}
			}
		}
		_, _ = cServer.Write(encodeMockHCFrame(5, herdrcore.FrameClose, []byte(`{"reason":"exited","exit_code":0}`)))
		serverErr <- nil
	}()

	fc, err := herdrcore.NewFramedClient(herdrcore.ClientOptions{
		Socket: shortTemp(t) + "/hc-credit.sock",
		DialFunc: func(context.Context, string) (net.Conn, error) {
			return cClient, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	att, err := fc.Attach(ctx, herdrcore.AttachParams{Terminal: "t1", Cols: 80, Rows: 24, ManualCredit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close()

	<-burstQueued

	sCtx, sCancel := context.WithCancel(context.Background())
	defer sCancel()
	sess := &hcSession{
		fc:        fc,
		addr:      "t1",
		att:       att,
		ctx:       sCtx,
		cancel:    sCancel,
		exitDone:  make(chan struct{}),
		flushWake: make(chan struct{}, 1),
	}

	// Read with a 4 KiB buffer (8 calls for 32 KiB) until EOF.
	readBuf := make([]byte, 4<<10)
	totalRead := 0
	var phase1Credits int32
	for {
		n, err := sess.Read(readBuf)
		totalRead += n
		if phase1Credits == 0 && totalRead >= 32<<10 {
			phase1Credits = creditFrames.Load()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("sess.Read err: %v", err)
		}
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("mock server err: %v", err)
	}
	if totalRead != (32<<10)+500 {
		t.Fatalf("totalRead = %d, want %d", totalRead, (32<<10)+500)
	}
	// Phase 1 was 64 x 512 B frames read in 4 KiB chunks; batching at 16 KiB
	// should emit <= 4 credit frames instead of 64 (or 8).
	if phase1Credits > 4 {
		t.Fatalf("Phase 1 emitted %d credit frames for 32 KiB burst, want <= 4 (batched)", phase1Credits)
	}
}
