package herdrcore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func encodeTestFrame(ch uint32, kind uint8, payload []byte) []byte {
	buf := make([]byte, FrameHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], ch)
	buf[4] = kind
	binary.LittleEndian.PutUint32(buf[5:9], uint32(len(payload)))
	copy(buf[FrameHeaderSize:], payload)
	return buf
}

func readTestFrame(r io.Reader) (uint32, uint8, []byte, error) {
	var hdr [FrameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	ch := binary.LittleEndian.Uint32(hdr[0:4])
	kind := hdr[4]
	n := binary.LittleEndian.Uint32(hdr[5:9])
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, 0, nil, err
		}
	}
	return ch, kind, payload, nil
}

// TestFramedBufferedHelloBytesAndEarlyAttachFrames verifies wire rules (a), (b),
// (c), (d), and (e) deterministically:
//   - (a) Bytes written immediately after hello's '\n' in the same packet are preserved.
//   - (b) RESIZE and DATA frames arriving BEFORE the channel-0 AttachResult are stashed and replayed in order.
//   - (c) CREDIT(kind=1, u32 LE) is sent only when the caller consumes DATA.
//   - (d) WriteInput(user=true) sends DATA(0) and WriteInput(user=false) sends AUTOMATIC_INPUT(6).
//   - (e) Resize(3), Focus(4), and server Close(2) exit JSON decode accurately.
func TestFramedBufferedHelloBytesAndEarlyAttachFrames(t *testing.T) {
	client, conn := net.Pipe()
	defer client.Close()

	creditCh := make(chan uint32, 4)
	clientFrames := make(chan rawFrame, 8)
	serverErr := make(chan error, 1)

	go func() {
		defer conn.Close()

		br := bufio.NewReader(conn)
		helloLine, err := br.ReadBytes('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var helloReq struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(helloLine, &helloReq); err != nil {
			serverErr <- err
			return
		}

		// Wait for the client's first channel-0 request after switching to framed?
		// Actually client waits for hello response BEFORE sending attach!
		// To test rule (a) (bytes buffered past '\n' of hello reply), coalesce an
		// unsolicited frame on ch=99 immediately in the SAME Write() as hello's '\n'!
		helloReply := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(helloReq.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"mock"},"framed":true,"methods":["hello","terminal.attach"],"features":["framed","attach","automatic_input"]}}` + "\n"
		coalescedDummy := encodeTestFrame(99, FrameData, []byte("buffered-past-newline"))
		if _, err := conn.Write(append([]byte(helloReply), coalescedDummy...)); err != nil {
			serverErr <- err
			return
		}

		// Read terminal.attach request on channel 0.
		ch, kind, payload, err := readTestFrame(br)
		if err != nil {
			serverErr <- err
			return
		}
		if ch != 0 || kind != FrameData {
			serverErr <- errors.New("expected channel 0 attach request")
			return
		}
		var attReq struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(payload, &attReq); err != nil || attReq.Method != "terminal.attach" {
			serverErr <- errors.New("unexpected method: " + attReq.Method)
			return
		}

		// Rule (b): Send early RESIZE(ch=7) and early DATA(ch=7) BEFORE sending (0,0) AttachResult!
		var resizePayload [4]byte
		binary.LittleEndian.PutUint16(resizePayload[0:2], 132)
		binary.LittleEndian.PutUint16(resizePayload[2:4], 43)
		earlyResize := encodeTestFrame(7, FrameResize, resizePayload[:])
		earlyData := encodeTestFrame(7, FrameData, []byte("early-paint:"))
		attRespJSON := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(attReq.ID)) + `,"result":{"channel":7,"automatic_input":true,"resize_notifications":true,"terminal":{"address":"t7","labels":{},"argv":["/bin/sh"],"cwd":"/tmp","state":"live","created_ms":1,"screen":"exact","cols":132,"rows":43}}}`
		attResp := encodeTestFrame(0, FrameData, []byte(attRespJSON))
		liveData := encodeTestFrame(7, FrameData, []byte("live-tail"))
		if _, err := conn.Write(bytes.Join([][]byte{earlyResize, earlyData, attResp, liveData}, nil)); err != nil {
			serverErr <- err
			return
		}

		// Collect frames from client: 2 credits + DATA + AUTOMATIC_INPUT + RESIZE + FOCUS, then send server CLOSE.
		for range 6 {
			fch, fkind, fpay, err := readTestFrame(br)
			if err != nil {
				serverErr <- err
				return
			}
			if fkind == FrameCredit && len(fpay) == 4 {
				creditCh <- binary.LittleEndian.Uint32(fpay)
			} else {
				clientFrames <- rawFrame{channel: fch, kind: fkind, payload: fpay}
			}
		}

		closeJSON := `{"exit_code":9,"signal":null,"reason":"exited","finished_ms":1700000000123}`
		if _, err := conn.Write(encodeTestFrame(7, FrameClose, []byte(closeJSON))); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	fc, err := NewFramedClient(ClientOptions{
		Socket:   "/tmp/hc-wire-unit.sock",
		DialFunc: func(context.Context, string) (net.Conn, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	att, err := fc.Attach(ctx, AttachParams{
		Terminal:            "t7",
		Cols:                80,
		Rows:                24,
		ResizeNotifications: true,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if !att.Result.AutomaticInput || att.Result.Channel != 7 {
		t.Fatalf("unexpected AttachResult: %+v", att.Result)
	}

	// No credit should have been sent before Next() consumes DATA.
	select {
	case c := <-creditCh:
		t.Fatalf("premature CREDIT(%d) sent before caller consumed DATA", c)
	default:
	}

	ev1, err := att.Next(ctx)
	if err != nil || ev1.Kind != FrameResize || ev1.Cols != 132 || ev1.Rows != 43 {
		t.Fatalf("ev1 = %+v, err=%v; want RESIZE 132x43", ev1, err)
	}
	ev2, err := att.Next(ctx)
	if err != nil || ev2.Kind != FrameData || string(ev2.Data) != "early-paint:" {
		t.Fatalf("ev2 = %+v, err=%v; want DATA 'early-paint:'", ev2, err)
	}
	if got := <-creditCh; got != uint32(len("early-paint:")) {
		t.Fatalf("credit 1 = %d, want %d", got, len("early-paint:"))
	}

	ev3, err := att.Next(ctx)
	if err != nil || ev3.Kind != FrameData || string(ev3.Data) != "live-tail" {
		t.Fatalf("ev3 = %+v, err=%v; want DATA 'live-tail'", ev3, err)
	}
	if got := <-creditCh; got != uint32(len("live-tail")) {
		t.Fatalf("credit 2 = %d, want %d", got, len("live-tail"))
	}

	if err := att.WriteInput([]byte("human"), true); err != nil {
		t.Fatal(err)
	}
	if err := att.WriteInput([]byte("auto"), false); err != nil {
		t.Fatal(err)
	}
	if err := att.Resize(100, 50); err != nil {
		t.Fatal(err)
	}
	if err := att.Focus(true); err != nil {
		t.Fatal(err)
	}

	f1 := <-clientFrames
	if f1.channel != 7 || f1.kind != FrameData || string(f1.payload) != "human" {
		t.Fatalf("human input frame = %+v", f1)
	}
	f2 := <-clientFrames
	if f2.channel != 7 || f2.kind != FrameAutomaticInput || string(f2.payload) != "auto" {
		t.Fatalf("auto input frame = %+v, want kind=%d", f2, FrameAutomaticInput)
	}
	f3 := <-clientFrames
	if f3.channel != 7 || f3.kind != FrameResize || binary.LittleEndian.Uint16(f3.payload[0:2]) != 100 || binary.LittleEndian.Uint16(f3.payload[2:4]) != 50 {
		t.Fatalf("resize frame = %+v", f3)
	}
	f4 := <-clientFrames
	if f4.channel != 7 || f4.kind != FrameFocus || len(f4.payload) != 1 || f4.payload[0] != 1 {
		t.Fatalf("focus frame = %+v", f4)
	}

	evClose, err := att.Next(ctx)
	if err != nil || evClose.Kind != FrameClose || evClose.Close == nil {
		t.Fatalf("close event = %+v, err=%v", evClose, err)
	}
	if evClose.Close.ExitCode == nil || *evClose.Close.ExitCode != 9 || evClose.Close.Reason != "exited" || evClose.Close.FinishedMs == nil || *evClose.Close.FinishedMs != 1700000000123 {
		t.Fatalf("decoded CloseInfo = %+v", evClose.Close)
	}
	if _, err := att.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("Next after Close = %v, want io.EOF", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("mock server error: %v", err)
	}
}

func TestFramedInitialHelloDuringStop(t *testing.T) {
	for _, autoStart := range []bool{false, true} {
		var dials atomic.Int32
		fc, err := NewFramedClient(ClientOptions{
			Socket:    t.TempDir() + "/hello.sock",
			AutoStart: autoStart,
			DialFunc: func(context.Context, string) (net.Conn, error) {
				client, server := net.Pipe()
				first := dials.Add(1) == 1
				go func() {
					defer server.Close()
					var hello rpcRequest
					if err := json.NewDecoder(server).Decode(&hello); err != nil || hello.Method != "hello" {
						t.Errorf("hello = %+v, err = %v", hello, err)
						return
					}
					if first {
						_, _ = io.WriteString(server, `{"jsonrpc":"2.0","id":null,"error":{"message":"the core is stopping","data":{"kind":"unavailable"}}}`+"\n")
						return
					}
					_ = json.NewEncoder(server).Encode(map[string]any{"id": hello.ID, "result": HelloResult{Framed: true}})
					_, _ = io.Copy(io.Discard, server)
				}()
				return client, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = fc.Connect(t.Context())
		_ = fc.Close()
		if autoStart {
			if err != nil || dials.Load() != 2 {
				t.Errorf("initial hello during stop: dials=%d err=%v", dials.Load(), err)
			}
		} else if !IsKind(err, "unavailable") || dials.Load() != 1 {
			t.Errorf("read-only hello: dials=%d err=%v", dials.Load(), err)
		}
	}
}

func TestBusySocketNeverSpawnsDuplicateServer(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "hc-busy-unit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "busy.sock")

	var startCalls atomic.Int32
	client, err := NewClient(ClientOptions{
		Socket:       sockPath,
		AutoStart:    true,
		HelloTimeout: 120 * time.Millisecond,
		DialFunc: func(context.Context, string) (net.Conn, error) {
			// Accept hello and stall until the probe closes the connection.
			c, peer := net.Pipe()
			go func() {
				defer peer.Close()
				_, _ = io.Copy(io.Discard, peer)
			}()
			return c, nil
		},
		StartFunc: func(ctx context.Context, bin, sock string, owned bool) error {
			startCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if _, err := client.ServerStatus(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("ServerStatus on stalled socket = %v, want ErrBusy", err)
	}
	if err := client.EnsureServer(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("EnsureServer on stalled socket = %v, want ErrBusy", err)
	}
	if got := startCalls.Load(); got != 0 {
		t.Fatalf("StartFunc called %d times on busy socket, want 0", got)
	}

	// Read-only probe (AutoStart: false) on missing socket returns ErrNoSocket without starting.
	missingSock := filepath.Join(sockDir, "missing.sock")
	roClient, err := NewClient(ClientOptions{
		Socket:    missingSock,
		AutoStart: false,
		DialFunc:  func(context.Context, string) (net.Conn, error) { return nil, os.ErrNotExist },
		StartFunc: func(ctx context.Context, bin, sock string, owned bool) error {
			startCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roClient.ServerStatus(ctx); !errors.Is(err, ErrNoSocket) {
		t.Fatalf("read-only ServerStatus on missing socket = %v, want ErrNoSocket", err)
	}
	if got := startCalls.Load(); got != 0 {
		t.Fatalf("StartFunc called %d times on read-only probe, want 0", got)
	}
}

func TestBuildServerStartEnvSanitization(t *testing.T) {
	t.Setenv("HERDR_SOCKET_PATH", "/bad/herdr.sock")
	t.Setenv("ORCA_PANE_KEY", "pane-1")
	t.Setenv("LOOM_RUN_ID", "run-123")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", "/bad/claude")
	t.Setenv("CODEX_HOME", "/bad/codex")
	t.Setenv("HC_TERMINAL_ID", "t99")
	t.Setenv("ARGO_PORT_RANGE", "30000-30009")
	t.Setenv("ARGO_ROOT_PATH", "/other")

	sock := filepath.Join(t.TempDir(), "owned.sock")
	ownedEnv, err := buildServerStartEnv(sock, true)
	if err != nil {
		t.Fatalf("buildServerStartEnv(owned=true): %v", err)
	}
	envMap := map[string]string{}
	for _, kv := range ownedEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for _, forbidden := range []string{"HERDR_SOCKET_PATH", "ORCA_PANE_KEY", "LOOM_RUN_ID", "CLAUDECODE", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "HC_TERMINAL_ID"} {
		if v, exists := envMap[forbidden]; exists {
			t.Errorf("forbidden variable %s=%q leaked into server start env", forbidden, v)
		}
	}
	if envMap["HC_SOCKET"] != sock || envMap["HC_SESSION"] != "argo" {
		t.Fatalf("owned env HC_SOCKET=%q HC_SESSION=%q", envMap["HC_SOCKET"], envMap["HC_SESSION"])
	}
	if envMap["XDG_RUNTIME_DIR"] == "" {
		t.Fatal("owned env missing XDG_RUNTIME_DIR")
	}
	cfgToml, err := os.ReadFile(filepath.Join(envMap["XDG_CONFIG_HOME"], "herdr-core", "config.toml"))
	if err != nil || !strings.Contains(string(cfgToml), "notes = false") {
		t.Fatalf("owned config.toml = %q, err=%v; want notes = false", cfgToml, err)
	}

	// Shared (!owned) strips LocalRuntime's ~/Library/Application Support/Argo/runtime XDG paths.
	argoRun := filepath.Join(os.Getenv("HOME"), "Library", "Application Support", "Argo", "runtime", "run")
	t.Setenv("XDG_RUNTIME_DIR", argoRun)
	sharedEnv, err := buildServerStartEnv("/Users/alice/.local/state/herdr-core/default/default.sock", false)
	if err != nil {
		t.Fatalf("buildServerStartEnv(owned=false): %v", err)
	}
	for _, kv := range sharedEnv {
		if strings.HasPrefix(kv, "ARGO_PORT_RANGE=") || strings.HasPrefix(kv, "ARGO_ROOT_PATH=") {
			t.Errorf("shared core inherited launch worktree: %s", kv)
		}
		if strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") {
			t.Fatalf("Argo LocalRuntime XDG_RUNTIME_DIR leaked into shared herdr-core env: %s", kv)
		}
	}
}

func TestFrameDataPoolBucketsAndRelease(t *testing.T) {
	for _, tc := range []struct {
		n       int
		wantCap int
		pooled  bool
	}{
		{1, 1 << 10, true},
		{1 << 10, 1 << 10, true},
		{(1 << 10) + 1, 4 << 10, true},
		{4 << 10, 4 << 10, true},
		{(4 << 10) + 1, 16 << 10, true},
		{16 << 10, 16 << 10, true},
		{(16 << 10) + 1, 64 << 10, true},
		{64 << 10, 64 << 10, true},
		{(64 << 10) + 1, (64 << 10) + 1, false},
	} {
		buf, bp := getFrameDataBuf(tc.n)
		if len(buf) != tc.n || cap(buf) != tc.wantCap {
			t.Fatalf("n=%d: len=%d cap=%d wantCap=%d", tc.n, len(buf), cap(buf), tc.wantCap)
		}
		if (bp != nil) != tc.pooled {
			t.Fatalf("n=%d: pooled=%v want=%v", tc.n, bp != nil, tc.pooled)
		}
		ev := AttachEvent{Kind: FrameData, Data: buf, poolBuf: bp}
		ev.Release()
		// Idempotent second release and nil receiver.
		ev.Release()
		var nilEv *AttachEvent
		nilEv.Release()
	}
}

func TestAttachmentReadPoolReuseReadBufCapAndRace(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var seq atomic.Int64
	fc := newFramedConn(c1, bufio.NewReaderSize(c1, 64<<10), HelloResult{}, &seq, nil)
	defer fc.shutdown(net.ErrClosed)

	att := &Attachment{
		Result:       AttachResult{Channel: 3},
		conn:         fc,
		manualCredit: true,
		notify:       make(chan struct{}, 1),
	}
	fc.mu.Lock()
	fc.channels[3] = att
	fc.mu.Unlock()

	// 1. Send a >64 KiB frame whose unread tail exceeds maxRetainedReadBufCap, read in small pieces,
	// and verify readBuf releases its backing array on full drain.
	huge := bytes.Repeat([]byte("H"), (128<<10)+4096)
	done := make(chan error, 1)
	go func() {
		if _, err := c2.Write(encodeTestFrame(3, FrameData, huge)); err != nil {
			done <- err
			return
		}
		// 2. Send multiple 12 KiB frames to verify partial drains retain <=64 KiB readBuf without shrinking cap.
		chunk := bytes.Repeat([]byte("M"), 12<<10)
		for range 8 {
			if _, err := c2.Write(encodeTestFrame(3, FrameData, chunk)); err != nil {
				done <- err
				return
			}
		}
		// 3. Send frames on an unknown channel (sink == nil) and verify no panic/leak.
		if _, err := c2.Write(encodeTestFrame(999, FrameData, bytes.Repeat([]byte("U"), 512))); err != nil {
			done <- err
			return
		}
		// 4. Send frames for TryNextDataEventWithManualCredit coalescing under -race.
		for range 16 {
			if _, err := c2.Write(encodeTestFrame(3, FrameData, bytes.Repeat([]byte("C"), 2048))); err != nil {
				done <- err
				return
			}
		}
		if _, err := c2.Write(encodeTestFrame(3, FrameClose, []byte(`{"reason":"exited"}`))); err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	var gotHuge []byte
	tmp := make([]byte, 8<<10)
	for len(gotHuge) < len(huge) {
		n, err := att.Read(tmp)
		if err != nil {
			t.Fatalf("Read huge: %v", err)
		}
		gotHuge = append(gotHuge, tmp[:n]...)
	}
	if !bytes.Equal(gotHuge, huge) {
		t.Fatalf("huge payload mismatch: got %d bytes", len(gotHuge))
	}
	att.mu.Lock()
	if att.readBuf != nil || att.readOff != 0 {
		att.mu.Unlock()
		t.Fatalf("oversize readBuf not released after full drain: cap=%d off=%d", cap(att.readBuf), att.readOff)
	}
	att.mu.Unlock()

	// Read the 8 * 12 KiB frames with 4 KiB reads so readBuf stays <= 64 KiB and keeps its cap.
	wantM := bytes.Repeat([]byte("M"), 8*(12<<10))
	var gotM []byte
	small := make([]byte, 4<<10)
	for len(gotM) < len(wantM) {
		n, err := att.Read(small)
		if err != nil {
			t.Fatalf("Read M: %v", err)
		}
		gotM = append(gotM, small[:n]...)
	}
	if !bytes.Equal(gotM, wantM) {
		t.Fatalf("medium payload mismatch: got %d want %d", len(gotM), len(wantM))
	}
	att.mu.Lock()
	retainedCap := cap(att.readBuf)
	retainedLen := len(att.readBuf)
	retainedOff := att.readOff
	att.mu.Unlock()
	if retainedCap == 0 || retainedCap > maxRetainedReadBufCap || retainedLen != 0 || retainedOff != 0 {
		t.Fatalf("unexpected retained readBuf state: len=%d cap=%d off=%d", retainedLen, retainedCap, retainedOff)
	}

	// Drain the 16 * 2048 B frames via NextWithManualCredit + TryNextDataEventWithManualCredit + Release.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	totalC := 0
	for {
		ev, err := att.NextWithManualCredit(ctx)
		if err != nil {
			t.Fatalf("NextWithManualCredit: %v", err)
		}
		if ev.Kind == FrameClose {
			break
		}
		totalC += len(ev.Data)
		ev.Release()
		for {
			more, ok := att.TryNextDataEventWithManualCredit()
			if !ok {
				break
			}
			totalC += len(more.Data)
			more.Release()
		}
	}
	if totalC != 16*2048 {
		t.Fatalf("coalesced total = %d, want %d", totalC, 16*2048)
	}
	if err := <-done; err != nil {
		t.Fatalf("writer error: %v", err)
	}
}

func TestSubscriptionDeliverReleasesPooledFrames(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var seq atomic.Int64
	fc := newFramedConn(c1, bufio.NewReaderSize(c1, 16<<10), HelloResult{}, &seq, nil)
	defer fc.shutdown(net.ErrClosed)

	sub := &Subscription{
		conn:   fc,
		chID:   5,
		notify: make(chan struct{}, 1),
	}
	fc.mu.Lock()
	fc.channels[5] = sub
	fc.mu.Unlock()

	go func() {
		_, _ = io.Copy(io.Discard, c2)
	}()
	go func() {
		line := []byte(`{"jsonrpc":"2.0","method":"event","params":{"seq":1,"type":"exited","terminal":"t1"}}` + "\n")
		for range 10 {
			_, _ = c2.Write(encodeTestFrame(5, FrameData, line))
		}
		_, _ = c2.Write(encodeTestFrame(5, FrameClose, nil))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	count := 0
	for {
		ev, err := sub.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("sub.Next: %v", err)
		}
		if ev.Type != "exited" || ev.Terminal != "t1" {
			t.Fatalf("unexpected event: %+v", ev)
		}
		count++
	}
	if count != 10 {
		t.Fatalf("count = %d, want 10", count)
	}
}

func TestFrameDataPoolAllocs(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("sync.Pool intentionally discards items under -race")
	}
	// Warm pool.
	b, bp := getFrameDataBuf(4096)
	ev := AttachEvent{Kind: FrameData, Data: b, poolBuf: bp}
	ev.Release()

	allocs := testing.AllocsPerRun(100, func() {
		buf, p := getFrameDataBuf(4096)
		e := AttachEvent{Kind: FrameData, Data: buf, poolBuf: p}
		e.Release()
	})
	if allocs != 0 {
		t.Fatalf("pool get/release allocs = %.1f, want 0", allocs)
	}
}

func TestRPCWireJSONParityAndReqEncoderPool(t *testing.T) {
	cases := []struct {
		name   string
		method string
		params any
		legacy map[string]any
	}{
		{
			name:   "nil params defaults to empty object",
			method: "server.status",
			params: nil,
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "server.status", "params": struct{}{}},
		},
		{
			name:   "server.restart empty env omits environment",
			method: "server.restart",
			params: serverRestartParam{},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "server.restart", "params": struct{}{}},
		},
		{
			name:   "server.restart non-empty env",
			method: "server.restart",
			params: serverRestartParam{Environment: map[string]string{"FOO": "bar"}},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "server.restart", "params": map[string]any{"environment": map[string]string{"FOO": "bar"}}},
		},
		{
			name:   "terminal.get",
			method: "terminal.get",
			params: terminalParam{Terminal: "t7"},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "terminal.get", "params": map[string]any{"terminal": "t7"}},
		},
		{
			name:   "terminal.read zero lines kept",
			method: "terminal.read",
			params: terminalReadParam{Terminal: "t7", Lines: 0},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "terminal.read", "params": map[string]any{"terminal": "t7", "lines": 0}},
		},
		{
			name:   "terminal.label emptyStringMap marshals as {}",
			method: "terminal.label",
			params: terminalLabelParam{Terminal: "t7", Labels: emptyStringMap},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "terminal.label", "params": map[string]any{"terminal": "t7", "labels": map[string]string{}}},
		},
		{
			name:   "terminal.label populated",
			method: "terminal.label",
			params: terminalLabelParam{Terminal: "t7", Labels: map[string]string{"where": "a / b"}},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "terminal.label", "params": map[string]any{"terminal": "t7", "labels": map[string]string{"where": "a / b"}}},
		},
		{
			name:   "doc.get",
			method: "doc.get",
			params: docGetParam{Name: "herdr-app"},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "doc.get", "params": map[string]any{"name": "herdr-app"}},
		},
		{
			name:   "doc.set zero version and nil value kept",
			method: "doc.set",
			params: docSetParam{Name: "herdr-app", Value: nil, Version: 0},
			legacy: map[string]any{"jsonrpc": "2.0", "id": int64(1), "method": "doc.set", "params": map[string]any{"name": "herdr-app", "value": nil, "version": uint64(0)}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantBytes, err := json.Marshal(tc.legacy)
			if err != nil {
				t.Fatal(err)
			}
			gotMarshal, err := marshalRequest(1, tc.method, tc.params)
			if err != nil {
				t.Fatalf("marshalRequest: %v", err)
			}
			gotNoNL, enc1, err := encodeRequest(1, tc.method, tc.params, false)
			if err != nil {
				t.Fatalf("encodeRequest(false): %v", err)
			}
			gotNoNLCopy := append([]byte(nil), gotNoNL...)
			putReqEncoder(enc1)

			gotWithNL, enc2, err := encodeRequest(1, tc.method, tc.params, true)
			if err != nil {
				t.Fatalf("encodeRequest(true): %v", err)
			}
			gotWithNLCopy := append([]byte(nil), gotWithNL...)
			putReqEncoder(enc2)

			if len(gotWithNLCopy) == 0 || gotWithNLCopy[len(gotWithNLCopy)-1] != '\n' {
				t.Fatalf("encodeRequest(true) missing trailing newline: %q", gotWithNLCopy)
			}
			if !bytes.Equal(gotNoNLCopy, gotMarshal) || !bytes.Equal(gotWithNLCopy[:len(gotWithNLCopy)-1], gotMarshal) {
				t.Fatalf("encodeRequest mismatch: marshal=%s noNL=%s withNL=%s", gotMarshal, gotNoNLCopy, gotWithNLCopy)
			}

			var wantObj, gotObj map[string]any
			if err := json.Unmarshal(wantBytes, &wantObj); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(gotMarshal, &gotObj); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotObj, wantObj) {
				t.Fatalf("wire JSON mismatch:\n got: %s\nwant: %s", gotMarshal, wantBytes)
			}
		})
	}

	// Oversize payload (>64 KiB) must not be pooled back, and Params must be cleared.
	big := strings.Repeat("A", maxPooledReqBufCap+1024)
	req, enc, err := encodeRequest(2, "doc.set", docSetParam{Name: "big", Value: big, Version: 1}, false)
	if err != nil || len(req) <= maxPooledReqBufCap {
		t.Fatalf("big encodeRequest: len=%d err=%v", len(req), err)
	}
	putReqEncoder(enc)
	if enc.req.Params != nil {
		t.Fatal("putReqEncoder did not clear req.Params")
	}

	// Unmarshalable payload (chan) returns error and discards encoder cleanly.
	if _, encErr, err := encodeRequest(3, "doc.set", docSetParam{Name: "bad", Value: make(chan int)}, false); err == nil || encErr != nil {
		t.Fatalf("expected error and nil encoder for chan param, got enc=%v err=%v", encErr, err)
	}
}

func TestReadPlainLineFastAndMultiChunkPaths(t *testing.T) {
	// 1. Single-chunk LF, CRLF, and non-empty EOF.
	br := bufio.NewReaderSize(strings.NewReader("{\"a\":1}\n{\"b\":2}\r\n{\"c\":3}"), 64)
	line1, err := readPlainLine(br, 1024)
	if err != nil || string(line1) != `{"a":1}` {
		t.Fatalf("line1 = %q, err=%v", line1, err)
	}
	line2, err := readPlainLine(br, 1024)
	if err != nil || string(line2) != `{"b":2}` {
		t.Fatalf("line2 = %q, err=%v", line2, err)
	}
	line3, err := readPlainLine(br, 1024)
	if err != nil || string(line3) != `{"c":3}` {
		t.Fatalf("line3 = %q, err=%v", line3, err)
	}
	if _, err := readPlainLine(br, 1024); !errors.Is(err, io.EOF) {
		t.Fatalf("after EOF = %v, want io.EOF", err)
	}

	// 2. Multi-chunk ErrBufferFull with small reader buffer.
	longLine := strings.Repeat("x", 100)
	brSmall := bufio.NewReaderSize(strings.NewReader(longLine+"\r\n"+longLine), 16)
	got1, err := readPlainLine(brSmall, 200)
	if err != nil || string(got1) != longLine {
		t.Fatalf("multi-chunk LF: len=%d err=%v", len(got1), err)
	}
	got2, err := readPlainLine(brSmall, 200)
	if err != nil || string(got2) != longLine {
		t.Fatalf("multi-chunk EOF: len=%d err=%v", len(got2), err)
	}

	// 3. Exceeding maxBytes on single chunk and on multi-chunk.
	brOver1 := bufio.NewReaderSize(strings.NewReader("123456\n"), 64)
	if _, err := readPlainLine(brOver1, 5); err == nil || !strings.Contains(err.Error(), "exceeds 5") {
		t.Fatalf("single-chunk over maxBytes: %v", err)
	}
	brOver2 := bufio.NewReaderSize(strings.NewReader(strings.Repeat("y", 40)+"\n"), 16)
	if _, err := readPlainLine(brOver2, 30); err == nil || !strings.Contains(err.Error(), "exceeds 30") {
		t.Fatalf("multi-chunk over maxBytes: %v", err)
	}

	// 4. Zero-alloc single-chunk fast path.
	payload := `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}` + "\n"
	sr := strings.NewReader(payload)
	brFast := bufio.NewReaderSize(sr, 4096)
	allocs := testing.AllocsPerRun(100, func() {
		sr.Reset(payload)
		brFast.Reset(sr)
		line, err := readPlainLine(brFast, 4096)
		if err != nil || len(line) == 0 {
			t.Fatalf("readPlainLine fast path: %q %v", line, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("readPlainLine single-chunk allocs = %.1f, want 0", allocs)
	}
}

func TestPlainPoolsConcurrentRaceAndSubscribeThrottle(t *testing.T) {
	// Concurrent stress on reqEncoderPool and plainReaderPool under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				req, enc, err := encodeRequest(int64(id*1000+i), "terminal.get", terminalParam{Terminal: "t1"}, i%2 == 0)
				if err != nil || len(req) == 0 {
					t.Errorf("encodeRequest failed: %v", err)
					return
				}
				var env map[string]any
				if err := json.Unmarshal(req, &env); err != nil {
					t.Errorf("invalid json from pool: %v", err)
					return
				}
				putReqEncoder(enc)

				br := getPlainReader(strings.NewReader("{\"ok\":true}\n"))
				line, err := readPlainLine(br, 1024)
				if err != nil || string(line) != `{"ok":true}` {
					t.Errorf("pooled reader failed: %q %v", line, err)
					putPlainReader(br)
					return
				}
				putPlainReader(br)
			}
		}(g)
	}
	wg.Wait()
}

type countingDeadlineConn struct {
	net.Conn
	readDeadlines atomic.Int32
}

func (c *countingDeadlineConn) SetReadDeadline(t time.Time) error {
	c.readDeadlines.Add(1)
	return c.Conn.SetReadDeadline(t)
}

func TestPlainClientSubscribeDeadlineThrottleAndPoolRelease(t *testing.T) {
	cClient, cServer := net.Pipe()
	wrapped := &countingDeadlineConn{Conn: cClient}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewClient(ClientOptions{
		Socket: "/tmp/unused-subscribe-test.sock",
		DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
			return wrapped, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	serverDone := make(chan error, 1)
	go func() {
		defer cServer.Close()
		br := bufio.NewReader(cServer)
		// 1. hello
		line, err := br.ReadBytes('\n')
		if err != nil {
			serverDone <- err
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			serverDone <- err
			return
		}
		_, err = cServer.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":false}}` + "\n"))
		if err != nil {
			serverDone <- err
			return
		}
		// 2. events.subscribe
		line, err = br.ReadBytes('\n')
		if err != nil {
			serverDone <- err
			return
		}
		if err := json.Unmarshal(line, &req); err != nil {
			serverDone <- err
			return
		}
		_, err = cServer.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"seq":1,"terminals":[]}}` + "\n"))
		if err != nil {
			serverDone <- err
			return
		}
		// 3. Rapid burst of 50 events within milliseconds.
		evLine := []byte(`{"jsonrpc":"2.0","method":"event","params":{"seq":2,"type":"title","terminal":"t1"}}` + "\n")
		for range 50 {
			if _, err := cServer.Write(evLine); err != nil {
				serverDone <- err
				return
			}
		}
		serverDone <- nil
	}()

	var gotEvents int
	err = client.Subscribe(ctx, SubscribeParams{}, func(SubscribeResult) {}, func(Event) {
		gotEvents++
	})
	if !errors.Is(err, ErrDisconnected) {
		t.Fatalf("Subscribe err = %v, want ErrDisconnected", err)
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("mock server: %v", err)
	}
	if gotEvents != 50 {
		t.Fatalf("gotEvents = %d, want 50", gotEvents)
	}
	// Only 1 initial SetReadDeadline on live=true (possibly +1 if scheduler delayed >1s), never 51.
	if calls := wrapped.readDeadlines.Load(); calls > 3 {
		t.Fatalf("SetReadDeadline called %d times for 50 rapid events, want throttled <= 3", calls)
	}
}

func TestPlainPoolsSteadyStateAllocs(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("sync.Pool intentionally discards items under -race")
	}
	// Warm pools.
	br := getPlainReader(nil)
	putPlainReader(br)
	_, enc, err := encodeRequest(1, "terminal.get", terminalParam{Terminal: "t1"}, true)
	if err != nil {
		t.Fatal(err)
	}
	putReqEncoder(enc)

	readerAllocs := testing.AllocsPerRun(100, func() {
		r := getPlainReader(nil)
		putPlainReader(r)
	})
	if readerAllocs != 0 {
		t.Fatalf("plainReaderPool get/put allocs = %.1f, want 0", readerAllocs)
	}

	var p any = terminalParam{Terminal: "t1"}
	encAllocs := testing.AllocsPerRun(100, func() {
		b, e, err := encodeRequest(42, "terminal.get", p, true)
		if err != nil || len(b) == 0 {
			t.Fatal(err)
		}
		putReqEncoder(e)
	})
	if encAllocs > 2 {
		t.Fatalf("reqEncoderPool steady-state allocs = %.1f, want <= 2", encAllocs)
	}
}

// BUG-01: a short-timeout or canceled caller entering FramedClient.ensureConn
// during a hot-restart reconnect window must never abort or poison concurrent
// waiters that still have live contexts.
func TestFramedClientEnsureConnShortOrCanceledCallerDoesNotPoisonReconnect(t *testing.T) {
	serveFramedConn := func(srv net.Conn, dropAfterHello bool) {
		defer srv.Close()
		br := bufio.NewReader(srv)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		_, err = srv.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
		if err != nil {
			return
		}
		if dropAfterHello {
			// Immediately drop after hello to simulate hot restart disconnect.
			return
		}
		for {
			ch, kind, payload, err := readTestFrame(br)
			if err != nil {
				return
			}
			if ch == 0 && kind == FrameData {
				var rpc struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if err := json.Unmarshal(payload, &rpc); err != nil {
					return
				}
				resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"result":{"version":"0.1.22","pid":123,"core":{"id":"c1","name":"m"}}}`
				if _, err := srv.Write(encodeTestFrame(0, FrameData, []byte(resp))); err != nil {
					return
				}
			}
		}
	}

	runCase := func(t *testing.T, cancelCallerA bool) {
		var allowResume atomic.Bool
		var dialCount atomic.Int32
		var initialSrv net.Conn
		var srvMu sync.Mutex

		fc, err := NewFramedClient(ClientOptions{
			Socket: "/tmp/unused-bug01-test.sock",
			DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
				n := dialCount.Add(1)
				if n == 1 {
					c, s := net.Pipe()
					srvMu.Lock()
					initialSrv = s
					srvMu.Unlock()
					go serveFramedConn(s, false)
					return c, nil
				}
				if !allowResume.Load() {
					return nil, ErrNoSocket
				}
				c, s := net.Pipe()
				go serveFramedConn(s, false)
				return c, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer fc.Close()

		// Establish initial connection so everConnected=true.
		initCtx, initCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer initCancel()
		if _, err := fc.Connect(initCtx); err != nil {
			t.Fatalf("initial Connect: %v", err)
		}

		// Simulate hot-restart disconnect: close server side and wait until active clears.
		srvMu.Lock()
		_ = initialSrv.Close()
		srvMu.Unlock()
		deadline := time.Now().Add(2 * time.Second)
		for {
			fc.mu.Lock()
			active := fc.active
			fc.mu.Unlock()
			if active == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("active connection did not clear after server disconnect")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Resume server after 350ms (well after caller A's 80ms timeout/cancel).
		go func() {
			time.Sleep(350 * time.Millisecond)
			allowResume.Store(true)
		}()

		errA := make(chan error, 1)
		errB := make(chan error, 1)
		start := time.Now()

		// Caller A enters first with short timeout or explicit cancellation.
		go func() {
			var ctxA context.Context
			var cancelA context.CancelFunc
			if cancelCallerA {
				ctxA, cancelA = context.WithCancel(context.Background())
				go func() {
					time.Sleep(80 * time.Millisecond)
					cancelA()
				}()
			} else {
				ctxA, cancelA = context.WithTimeout(context.Background(), 80*time.Millisecond)
			}
			defer cancelA()
			_, err := fc.ServerStatus(ctxA)
			errA <- err
		}()

		// Caller B joins concurrently with a 3s timeout (like reattachAfterDisconnect).
		go func() {
			time.Sleep(15 * time.Millisecond)
			ctxB, cancelB := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancelB()
			_, err := fc.ServerStatus(ctxB)
			errB <- err
		}()

		gotA := <-errA
		elapsedA := time.Since(start)
		wantErrA := context.DeadlineExceeded
		if cancelCallerA {
			wantErrA = context.Canceled
		}
		if !errors.Is(gotA, wantErrA) {
			t.Fatalf("caller A err = %v, want %v", gotA, wantErrA)
		}
		if elapsedA > 300*time.Millisecond {
			t.Fatalf("caller A took %v, expected prompt exit near 80ms", elapsedA)
		}

		if gotB := <-errB; gotB != nil {
			t.Fatalf("caller B poisoned by caller A: err = %v, want nil", gotB)
		}
	}

	t.Run("short_timeout", func(t *testing.T) { runCase(t, false) })
	t.Run("canceled_initiator", func(t *testing.T) { runCase(t, true) })
}

func TestAttachmentDrainDataIntoOrderingOverflowAndPool(t *testing.T) {
	att := &Attachment{
		Result: AttachResult{Channel: 7},
		notify: make(chan struct{}, 1),
	}
	deliverData := func(s string) {
		buf, bp := getFrameDataBuf(len(s))
		copy(buf, s)
		att.deliver(rawFrame{channel: 7, kind: FrameData, payload: buf, poolBuf: bp})
	}
	deliverData("hel")
	deliverData("lo ")
	deliverData("world!")
	var rz [4]byte
	binary.LittleEndian.PutUint16(rz[0:2], 100)
	binary.LittleEndian.PutUint16(rz[2:4], 30)
	att.deliver(rawFrame{channel: 7, kind: FrameResize, payload: rz[:]})
	deliverData("after")
	att.deliver(rawFrame{channel: 7, kind: FrameClose, payload: []byte(`{"reason":"exited"}`)})

	dst := make([]byte, 8)
	n, overflow := att.DrainDataInto(dst, nil)
	if n != 8 || string(dst[:n]) != "hello wo" || string(overflow) != "rld!" {
		t.Fatalf("DrainDataInto #1: n=%d dst=%q overflow=%q", n, dst[:n], overflow)
	}
	if !att.HasQueued() {
		t.Fatal("expected RESIZE/after/CLOSE still queued")
	}
	ev, err := att.NextWithManualCredit(context.Background())
	if err != nil || ev.Kind != FrameResize || ev.Cols != 100 || ev.Rows != 30 {
		t.Fatalf("expected FrameResize(100,30), got kind=%d cols=%d rows=%d err=%v", ev.Kind, ev.Cols, ev.Rows, err)
	}
	n2, overflow2 := att.DrainDataInto(dst, overflow)
	if n2 != 5 || string(dst[:n2]) != "after" || overflow2 != nil {
		t.Fatalf("DrainDataInto #2: n=%d dst=%q overflow=%q", n2, dst[:n2], overflow2)
	}
	ev2, err := att.NextWithManualCredit(context.Background())
	if err != nil || ev2.Kind != FrameClose {
		t.Fatalf("expected FrameClose, got kind=%d err=%v", ev2.Kind, err)
	}
	if att.HasQueued() {
		t.Fatal("expected empty queue after FrameClose")
	}
}

func TestFramedRPCInterruptedWriteClosesPartialFrame(t *testing.T) {
	for _, name := range []string{"deadline", "cancel"} {
		t.Run(name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer peer.Close()
			var seq atomic.Int64
			fc := newFramedConn(client, bufio.NewReader(client), HelloResult{}, &seq, nil)
			defer fc.shutdown(net.ErrClosed)
			if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}

			pending := make(chan error, 1)
			go func() { pending <- fc.call(context.Background(), 5*time.Second, "pending", nil, nil) }()
			if _, _, _, err := readTestFrame(peer); err != nil {
				t.Fatalf("read pending RPC: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout, want := 250*time.Millisecond, context.DeadlineExceeded
			if name == "cancel" {
				timeout, want = 5*time.Second, context.Canceled
			}
			interrupted := make(chan error, 1)
			go func() { interrupted <- fc.call(ctx, timeout, "interrupted", strings.Repeat("x", 512), nil) }()
			var partial [FrameHeaderSize + 1]byte
			if _, err := io.ReadFull(peer, partial[:]); err != nil {
				t.Fatalf("read partial frame: %v", err)
			}
			if n := binary.LittleEndian.Uint32(partial[5:9]); n <= 256 || partial[FrameHeaderSize] != '{' {
				t.Fatalf("expected a partial large RPC frame, got length %d and first byte %q", n, partial[FrameHeaderSize])
			}
			queued := make(chan error, 1)
			go func() { queued <- fc.writeFrame(7, FrameClose, nil) }()
			if name == "cancel" {
				cancel()
			}
			select {
			case err := <-interrupted:
				if !errors.Is(err, want) {
					t.Fatalf("interrupted RPC = %v, want %v", err, want)
				}
			case <-time.After(time.Second):
				t.Fatal("interrupted RPC remained blocked in frame write")
			}
			for _, waiter := range []struct {
				name string
				err  <-chan error
			}{{"pending RPC", pending}, {"queued writer", queued}} {
				select {
				case err := <-waiter.err:
					if !errors.Is(err, ErrDisconnected) {
						t.Fatalf("%s = %v, want ErrDisconnected", waiter.name, err)
					}
				case <-time.After(time.Second):
					t.Fatalf("%s remained blocked after a partial frame", waiter.name)
				}
			}
			if n, err := peer.Read(partial[:]); n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("bytes after partial frame = (%d, %v), want EOF", n, err)
			}
		})
	}
}

func TestFramedQueuedRPCTimeoutLeavesInFlightWriteIntact(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	var seq atomic.Int64
	fc := newFramedConn(client, bufio.NewReader(client), HelloResult{}, &seq, nil)
	defer fc.shutdown(net.ErrClosed)
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}

	payload := []byte("in-flight terminal input")
	frame := encodeTestFrame(7, FrameData, payload)
	first := make(chan error, 1)
	go func() { first <- fc.writeFrame(7, FrameData, payload) }()
	got := make([]byte, len(frame))
	if _, err := io.ReadFull(peer, got[:1]); err != nil {
		t.Fatalf("start partial frame read: %v", err)
	}

	queued := make(chan error, 1)
	go func() { queued <- fc.call(context.Background(), 30*time.Millisecond, "queued", nil, nil) }()
	select {
	case err := <-queued:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued RPC = %v, want DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued RPC waited for a stalled terminal frame")
	}
	if _, err := io.ReadFull(peer, got[1:]); err != nil || !bytes.Equal(got, frame) {
		t.Fatalf("in-flight frame = (%x, %v), want %x", got, err, frame)
	}
	if err := <-first; err != nil {
		t.Fatalf("write in-flight terminal frame: %v", err)
	}

	next := make(chan error, 1)
	go func() { next <- fc.writeFrame(7, FrameFocus, []byte{1}) }()
	ch, kind, data, err := readTestFrame(peer)
	if err != nil || ch != 7 || kind != FrameFocus || !bytes.Equal(data, []byte{1}) {
		t.Fatalf("next frame = (%d, %d, %x, %v), want terminal focus", ch, kind, data, err)
	}
	if err := <-next; err != nil {
		t.Fatalf("write frame after queued timeout: %v", err)
	}
}

func TestFramedChannelWriteUsesDefaultTimeout(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	var seq atomic.Int64
	fc := newFramedConn(client, bufio.NewReader(client), HelloResult{}, &seq, nil)
	defer fc.shutdown(net.ErrClosed)

	stalled := make(chan error, 1)
	go func() { stalled <- fc.writeFrame(7, FrameData, []byte("unread terminal input")) }()
	select {
	case err := <-stalled:
		if !errors.Is(err, ErrDisconnected) || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("stalled channel write = %v, want disconnect caused by write timeout", err)
		}
	case <-time.After(defaultCallTimeout + time.Second):
		t.Fatal("channel frame write outlived the default call timeout")
	}
}

type delayedFrameDeadlineConn struct {
	net.Conn
	firstWrite       sync.Once
	cancel           context.CancelFunc
	interruptStarted chan struct{}
	releaseInterrupt chan struct{}
	writeDeadlineSet chan struct{}
}

func (c *delayedFrameDeadlineConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.firstWrite.Do(func() {
		c.cancel()
		select {
		case <-c.interruptStarted:
		case <-c.releaseInterrupt:
		}
	})
	return n, err
}

func (c *delayedFrameDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	if deadline.Before(time.Now()) {
		close(c.interruptStarted)
		<-c.releaseInterrupt
	} else {
		c.writeDeadlineSet <- struct{}{}
	}
	return c.Conn.SetWriteDeadline(deadline)
}

func TestFramedWriteCancellationDoesNotPoisonNextFrame(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracked := &delayedFrameDeadlineConn{
		Conn:             client,
		cancel:           cancel,
		interruptStarted: make(chan struct{}),
		releaseInterrupt: make(chan struct{}),
		writeDeadlineSet: make(chan struct{}, 2),
	}
	var seq atomic.Int64
	fc := newFramedConn(tracked, bufio.NewReader(tracked), HelloResult{}, &seq, nil)
	defer fc.shutdown(net.ErrClosed)
	release := sync.OnceFunc(func() { close(tracked.releaseInterrupt) })
	defer release()
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}

	first := make(chan error, 1)
	go func() { first <- fc.call(ctx, 5*time.Second, "cancel_after_write", nil, nil) }()
	if _, _, _, err := readTestFrame(peer); err != nil {
		t.Fatalf("read first RPC frame: %v", err)
	}
	select {
	case <-tracked.interruptStarted:
	case <-time.After(time.Second):
		t.Fatal("write cancellation callback did not start")
	}
	<-tracked.writeDeadlineSet

	next := make(chan error, 1)
	go func() { next <- fc.writeFrame(7, FrameFocus, []byte{1}) }()
	select {
	case <-tracked.writeDeadlineSet:
		t.Fatal("next frame set its deadline before the preceding cancellation finished")
	case <-time.After(30 * time.Millisecond):
	}
	release()
	ch, kind, data, err := readTestFrame(peer)
	if err != nil || ch != 7 || kind != FrameFocus || !bytes.Equal(data, []byte{1}) {
		t.Fatalf("next frame = (%d, %d, %x, %v), want terminal focus", ch, kind, data, err)
	}
	if err := <-next; err != nil {
		t.Fatalf("write after cancellation race: %v", err)
	}
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first RPC = %v, want Canceled", err)
	}
}

type discardConn struct{ net.Conn }

func (discardConn) Write(p []byte) (int, error)      { return len(p), nil }
func (discardConn) Close() error                     { return nil }
func (discardConn) SetWriteDeadline(time.Time) error { return nil }

type recordingFrameConn struct {
	discardConn
	wire     bytes.Buffer
	onWrite  func()
	detached chan struct{}
}

func (c *recordingFrameConn) Write(p []byte) (int, error) {
	if fn := c.onWrite; fn != nil {
		c.onWrite = nil
		fn()
	}
	n, err := c.wire.Write(p)
	if c.detached != nil && len(p) == FrameHeaderSize && p[4] == FrameClose {
		close(c.detached)
	}
	return n, err
}

func TestFramedSharedObserver(t *testing.T) {
	conn := &recordingFrameConn{}
	fc := &framedConn{
		conn: conn, seq: &atomic.Int64{}, done: make(chan struct{}), writeSlot: make(chan struct{}, 1),
		pending: map[string]*pendingRPC{}, stashed: map[uint32][]rawFrame{}, channels: map[uint32]channelSink{},
	}
	client := &FramedClient{active: fc}
	defer client.Close()
	active := &Attachment{conn: fc, Result: AttachResult{Channel: 7}}
	fc.channels[7] = active
	open := func(ch uint32, early ...rawFrame) (*Attachment, error) {
		conn.wire.Reset()
		// Deliver the paint and reply before the request write returns.
		conn.onWrite = func() {
			for _, f := range early {
				fc.dispatch(f)
			}
			reply, _ := json.Marshal(map[string]any{"id": fc.seq.Load(), "result": AttachResult{Channel: ch, ResizeNotifications: true}})
			fc.dispatch(rawFrame{kind: FrameData, payload: reply})
		}
		return client.Attach(t.Context(), AttachParams{Terminal: "t1", Cols: 1, Rows: 1, Observe: true, ResizeNotifications: true})
	}
	for _, ch := range []uint32{0, 7} {
		if _, err := open(ch); err == nil {
			t.Errorf("accepted reserved or occupied channel %d", ch)
		}
	}
	// A maximum-size DATA must fit. A larger burst must fail the open
	// because the reader cannot return credit for missing bytes.
	full := rawFrame{channel: 8, kind: FrameData, payload: make([]byte, MaxFrameSize)}
	large, err := open(8, full)
	if err != nil {
		t.Fatal(err)
	}
	ev, ok := large.TryNextDataEventWithManualCredit()
	if !ok || len(ev.Data) != MaxFrameSize {
		t.Fatalf("early DATA length = %d, want %d", len(ev.Data), MaxFrameSize)
	}
	ev.Release()
	if err := large.Close(); err != nil {
		t.Fatal(err)
	}
	conn.detached = make(chan struct{})
	if _, err := open(8, full, rawFrame{channel: 8, kind: FrameData, payload: []byte("x")}); err == nil || fc.stashedBytes != 0 {
		t.Fatalf("overflow: err=%v, retained=%d", err, fc.stashedBytes)
	}
	select {
	case <-conn.detached:
		conn.detached = nil
	case <-time.After(time.Second):
		t.Fatal("overflow did not detach")
	}
	if !bytes.HasSuffix(conn.wire.Bytes(), encodeTestFrame(8, FrameClose, nil)) {
		t.Fatalf("overflow closed the wrong channel: %x", conn.wire.Bytes())
	}
	paint := []byte("\x1b]2;东标题\x07\x1b[31m共享\x1b[0m")
	a, err := open(8, rawFrame{channel: 8, kind: FrameResize, payload: []byte{143, 0, 40, 0}},
		rawFrame{channel: 8, kind: FrameData, payload: paint[:6]})
	if err != nil {
		t.Fatal(err)
	}
	_, _, req, err := readTestFrame(&conn.wire)
	if err != nil || !bytes.Contains(req, []byte(`"history":0`)) || !bytes.Contains(req, []byte(`"observe":true`)) ||
		!bytes.Contains(req, []byte(`"resize_notifications":true`)) {
		t.Fatalf("observer request %s: %v", req, err)
	}
	fc.dispatch(rawFrame{channel: 8, kind: FrameData, payload: paint[6:]})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if ev, err := a.Next(ctx); err != nil || ev.Kind != FrameResize || ev.Cols != 143 || ev.Rows != 40 {
		t.Fatalf("observer resize: %+v, %v", ev, err)
	}
	for _, want := range [][]byte{paint[:6], paint[6:]} {
		ev, err := a.Next(ctx)
		if err != nil || ev.Kind != FrameData || !bytes.Equal(ev.Data, want) {
			t.Fatalf("split title and paint: %q, %v", ev.Data, err)
		}
		ev.Release()
	}
	for _, err := range []error{a.WriteInput(paint, true), a.WriteInput(paint, false), a.Focus(true), a.Resize(45, 20), a.Facts(Display{})} {
		if !errors.Is(err, ErrReadOnly) {
			t.Fatalf("observer write: %v", err)
		}
	}
	fc.dispatch(rawFrame{channel: 8, kind: FrameData, payload: []byte("tail")})
	if err := a.Detach(); err != nil {
		t.Fatal(err)
	}
	var first [1]byte
	if _, err := io.ReadFull(a, first[:]); err != nil || first[0] != 't' {
		t.Fatalf("first detached byte: %q, %v", first, err)
	}
	if rest, err := io.ReadAll(a); err != nil || string(rest) != "ail" {
		t.Fatalf("lost detached frame suffix: %q, %v", rest, err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := active.Resize(45, 20); err != nil {
		t.Fatal(err)
	}
	want := bytes.Join([][]byte{
		encodeTestFrame(8, FrameCredit, []byte{6, 0, 0, 0}),
		encodeTestFrame(8, FrameCredit, []byte{byte(len(paint) - 6), 0, 0, 0}),
		encodeTestFrame(8, FrameClose, nil),
		encodeTestFrame(7, FrameResize, []byte{45, 0, 20, 0}),
	}, nil)
	if !bytes.Equal(conn.wire.Bytes(), want) {
		t.Fatalf("viewer frames = %x, want %x", conn.wire.Bytes(), want)
	}
}

func TestAttachmentCannotWriteToReusedChannel(t *testing.T) {
	conn := &recordingFrameConn{}
	fc := &framedConn{conn: conn, done: make(chan struct{}), writeSlot: make(chan struct{}, 1)}
	old := &Attachment{conn: fc, Result: AttachResult{Channel: 7}}
	next := &Attachment{conn: fc, Result: AttachResult{Channel: 7}}
	fc.channels = map[uint32]channelSink{7: next}
	for _, err := range []error{old.WriteInput([]byte("x"), true), old.Credit(1), old.Resize(120, 40), old.Focus(true), old.Facts(Display{})} {
		if !errors.Is(err, ErrDisconnected) {
			t.Fatalf("stale attachment write: %v", err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	sub := &Subscription{conn: fc, chID: 7, events: []Event{{Type: "pending"}}, pendingCredit: 3}
	sub.flushCredit(3)
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	if sub.events != nil || sub.pendingCredit != 0 {
		t.Fatal("closed subscription retained unread events or credit")
	}
	fc.reapOpenedChannel(rpcEnvelope{Result: json.RawMessage(`{"channel":7}`)})
	if conn.wire.Len() != 0 {
		t.Fatalf("stale frames sent to replacement: %x", conn.wire.Bytes())
	}
	if err := next.WriteInput([]byte("ok"), true); err != nil {
		t.Fatalf("replacement channel: %v", err)
	}
}

type gatedFrameWriteReturn struct {
	net.Conn
	resume <-chan struct{}
}

func (c gatedFrameWriteReturn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil {
		<-c.resume
	}
	return n, err
}

func TestFramedAttachDrainsConfirmedTailOnDisconnect(t *testing.T) {
	for _, name := range []string{"terminal-close", "transport-eof"} {
		t.Run(name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			client, err := NewFramedClient(ClientOptions{
				Socket: "/tmp/unused-confirmed-tail.sock",
				DialFunc: func(context.Context, string) (net.Conn, error) {
					return nil, errors.New("unexpected reconnect after confirmed attach")
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			wire := newFramedConn(gatedFrameWriteReturn{local, resume}, bufio.NewReader(local), HelloResult{}, &client.base.seq, nil)
			client.active = wire
			defer client.Close()
			deadline := time.Now().Add(3 * time.Second)
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			if err := peer.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}

			type opened struct {
				att *Attachment
				err error
			}
			result := make(chan opened, 1)
			go func() {
				a, err := client.Attach(ctx, AttachParams{Terminal: "fixture", ManualCredit: true})
				result <- opened{a, err}
			}()
			ch, kind, payload, err := readTestFrame(peer)
			var req rpcEnvelope
			if err != nil || ch != 0 || kind != FrameData || json.Unmarshal(payload, &req) != nil || req.Method != "terminal.attach" {
				t.Fatalf("attach request: channel=%d kind=%d payload=%q error=%v", ch, kind, payload, err)
			}
			const tail = "last output"
			response := []byte("{\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"channel\":7}}")
			frames := [][]byte{
				encodeTestFrame(7, FrameData, []byte(tail)),
				encodeTestFrame(0, FrameData, response),
			}
			if name == "terminal-close" {
				frames = append(frames, encodeTestFrame(7, FrameClose, []byte("{\"reason\":\"exited\",\"exit_code\":7}")))
			}
			if _, err := peer.Write(bytes.Join(frames, nil)); err != nil {
				t.Fatal(err)
			}
			peer.Close()
			// Both the attach reply and transport EOF reach the read loop
			// before the request writer returns to select on them.
			select {
			case <-wire.done:
			case <-ctx.Done():
				t.Fatal("transport did not shut down")
			}
			release()
			var a *Attachment
			select {
			case got := <-result:
				if got.err != nil {
					t.Fatal(got.err)
				}
				a = got.att
			case <-ctx.Done():
				t.Fatal("attach did not return")
			}
			defer a.Close()
			ev, err := a.Next(ctx)
			data := string(ev.Data)
			ev.Release()
			if err != nil || ev.Kind != FrameData || data != tail {
				t.Fatalf("tail = %q, frame kind = %d, error = %v", data, ev.Kind, err)
			}
			if name == "terminal-close" {
				ev, err := a.Next(ctx)
				if err != nil || ev.Kind != FrameClose || ev.Close == nil || ev.Close.ExitCode == nil || *ev.Close.ExitCode != 7 {
					t.Fatalf("final frame = %+v, error = %v, want exit code 7", ev, err)
				}
				if _, err := a.Next(ctx); !errors.Is(err, io.EOF) {
					t.Fatalf("after CLOSE: %v, want EOF", err)
				}
			} else if _, err := a.Next(ctx); !errors.Is(err, ErrDisconnected) {
				t.Fatalf("after tail: %v, want ErrDisconnected", err)
			}
		})
	}
}

func TestWriteFrameLargeZeroAllocs(t *testing.T) {
	fc := &framedConn{
		conn:      discardConn{},
		done:      make(chan struct{}),
		writeSlot: make(chan struct{}, 1),
	}
	payload := make([]byte, 4096)
	allocs := testing.AllocsPerRun(100, func() {
		if err := fc.writeFrame(3, FrameData, payload); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("writeFrame(4096) allocs = %.1f, want 0", allocs)
	}
}

func TestAbandonedChannelOpenReapsLateServerChannel(t *testing.T) {
	closedCh := make(chan uint32, 1)
	replyGate := make(chan struct{})

	fc, err := NewFramedClient(ClientOptions{
		Socket: "/tmp/unused-reap-test.sock",
		DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
			c, s := net.Pipe()
			go func() {
				defer s.Close()
				br := bufio.NewReader(s)
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				_, _ = s.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
				for {
					ch, kind, payload, err := readTestFrame(br)
					if err != nil {
						return
					}
					if ch == 0 && kind == FrameData {
						var rpc struct {
							ID     json.RawMessage `json:"id"`
							Method string          `json:"method"`
						}
						if json.Unmarshal(payload, &rpc) != nil {
							return
						}
						if rpc.Method == "terminal.attach" {
							go func(id string) {
								<-replyGate
								_, _ = s.Write(encodeTestFrame(42, FrameData, []byte("early")))
								resp := `{"jsonrpc":"2.0","id":` + id + `,"result":{"channel":42,"terminal":"t1"}}`
								_, _ = s.Write(encodeTestFrame(0, FrameData, []byte(resp)))
							}(string(bytes.TrimSpace(rpc.ID)))
						}
					} else if kind == FrameClose {
						select {
						case closedCh <- ch:
						default:
						}
					}
				}
			}()
			return c, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	initCtx, initCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer initCancel()
	if _, err := fc.Connect(initCtx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	attCtx, attCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer attCancel()
	if _, err := fc.Attach(attCtx, AttachParams{Terminal: "t1"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Attach err = %v, want DeadlineExceeded", err)
	}
	close(replyGate)

	select {
	case ch := <-closedCh:
		if ch != 42 {
			t.Fatalf("closed channel = %d, want 42", ch)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for late channel 42 FrameClose")
	}
}

type deadlineRaceConn struct {
	net.Conn
	onHelloRead func()
	readOnce    sync.Once
	mu          sync.Mutex
	last        time.Time
	hit1970     chan struct{}
	hitOnce     sync.Once
}

func (c *deadlineRaceConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.onHelloRead != nil {
		c.readOnce.Do(c.onHelloRead)
	}
	return n, err
}

func (c *deadlineRaceConn) SetDeadline(t time.Time) error {
	if t.Equal(time.Unix(1, 0)) {
		c.hitOnce.Do(func() { close(c.hit1970) })
		time.Sleep(40 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = t
	return c.Conn.SetDeadline(t)
}

func TestPerformHelloAfterFuncRaceDoesNotPoisonConnDeadline(t *testing.T) {
	clientRaw, srv := net.Pipe()
	defer clientRaw.Close()
	defer srv.Close()

	go func() {
		br := bufio.NewReader(srv)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		_, _ = srv.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
		// Echo one post-hello byte to prove the returned conn is usable and not timed out.
		buf := make([]byte, 4)
		if _, err := io.ReadFull(br, buf); err == nil {
			_, _ = srv.Write(buf)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tracked := &deadlineRaceConn{
		Conn:    clientRaw,
		hit1970: make(chan struct{}),
	}
	tracked.onHelloRead = func() {
		// Trigger AfterFunc right as hello finishes reading and wait until the
		// AfterFunc goroutine enters SetDeadline(time.Unix(1, 0)).
		cancel()
		<-tracked.hit1970
	}

	c, err := NewClient(ClientOptions{Socket: "/tmp/unused-hello-race.sock"})
	if err != nil {
		t.Fatal(err)
	}
	br, res, err := c.performHello(ctx, tracked, true)
	if err != nil {
		t.Fatalf("performHello err = %v, want nil", err)
	}
	if res == nil || !res.Framed {
		t.Fatalf("performHello result = %+v", res)
	}

	// Even after the AfterFunc delay window, the connection deadline must remain cleared.
	time.Sleep(60 * time.Millisecond)
	tracked.mu.Lock()
	last := tracked.last
	tracked.mu.Unlock()
	if !last.IsZero() {
		t.Fatalf("conn deadline poisoned after performHello: last=%v, want zero time", last)
	}

	if _, err := tracked.Write([]byte("ping")); err != nil {
		t.Fatalf("post-hello Write failed (deadline poisoned): %v", err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(br, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("post-hello Read = (%q, %v), want (\"ping\", nil)", echo, err)
	}
}

func TestDispatchAndCallOpeningChannelTimeoutNeverLeaksChannel(t *testing.T) {
	t.Run("dispatch_sends_waiter_reply_before_releasing_pendingMu", func(t *testing.T) {
		const rounds = 200
		for i := 1; i <= rounds; i++ {
			clientConn, srvConn := net.Pipe()
			closedCh := make(chan uint32, 1)
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				br := bufio.NewReader(srvConn)
				ch, kind, _, err := readTestFrame(br)
				if err == nil && kind == FrameClose {
					closedCh <- ch
				}
			}()

			fc := &framedConn{
				conn:      clientConn,
				done:      make(chan struct{}),
				writeSlot: make(chan struct{}, 1),
				pending:   map[string]*pendingRPC{},
				channels:  map[uint32]channelSink{},
				stashed:   map[uint32][]rawFrame{},
			}
			idStr := strconv.Itoa(i)
			chID := uint32(100 + i)
			waiter := &pendingRPC{ch: make(chan rpcEnvelope, 1)}
			fc.pending[idStr] = waiter

			frame := rawFrame{
				channel: 0,
				kind:    FrameData,
				payload: []byte(`{"jsonrpc":"2.0","id":` + idStr + `,"result":{"channel":` + strconv.Itoa(int(chID)) + `}}`),
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			var callerGotEnv bool
			go func() {
				defer wg.Done()
				<-start
				fc.dispatch(frame)
			}()
			go func() {
				defer wg.Done()
				<-start
				fc.pendingMu.Lock()
				if cur := fc.pending[idStr]; cur == waiter {
					waiter.reap = true
				}
				fc.pendingMu.Unlock()
				select {
				case <-waiter.ch:
					callerGotEnv = true
				default:
				}
			}()
			close(start)
			wg.Wait()

			if !callerGotEnv {
				// If caller missed waiter.ch, dispatch MUST have observed waiter.reap == true
				// and launched reapOpenedChannel to send FrameClose for chID.
				select {
				case got := <-closedCh:
					if got != chID {
						clientConn.Close()
						srvConn.Close()
						<-readDone
						t.Fatalf("round %d: closed channel = %d, want %d", i, got, chID)
					}
				case <-time.After(2 * time.Second):
					clientConn.Close()
					srvConn.Close()
					<-readDone
					t.Fatalf("round %d: channel %d leaked (neither caller received env nor dispatch sent FrameClose)", i, chID)
				}
			}
			clientConn.Close()
			srvConn.Close()
			<-readDone
		}
	})

	t.Run("end_to_end_attach_timeout_reaps_every_opened_channel", func(t *testing.T) {
		var mu sync.Mutex
		opened := map[uint32]bool{}
		closed := map[uint32]bool{}
		allClosed := make(chan struct{}, 1)
		var nextCh atomic.Uint32

		fc, err := NewFramedClient(ClientOptions{
			Socket: "/tmp/unused-b08-e2e.sock",
			DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
				c, s := net.Pipe()
				go func() {
					defer s.Close()
					br := bufio.NewReader(s)
					line, err := br.ReadBytes('\n')
					if err != nil {
						return
					}
					var req struct {
						ID json.RawMessage `json:"id"`
					}
					if err := json.Unmarshal(line, &req); err != nil {
						return
					}
					_, _ = s.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
					var writeMu sync.Mutex
					for {
						ch, kind, payload, err := readTestFrame(br)
						if err != nil {
							return
						}
						if ch == 0 && kind == FrameData {
							var rpc struct {
								ID     json.RawMessage `json:"id"`
								Method string          `json:"method"`
							}
							if json.Unmarshal(payload, &rpc) != nil {
								return
							}
							if rpc.Method == "terminal.attach" {
								id := string(bytes.TrimSpace(rpc.ID))
								chID := nextCh.Add(1)
								mu.Lock()
								opened[chID] = true
								mu.Unlock()
								go func() {
									time.Sleep(time.Duration(chID%3) * time.Millisecond)
									resp := `{"jsonrpc":"2.0","id":` + id + `,"result":{"channel":` + strconv.Itoa(int(chID)) + `,"terminal":{"id":"t1"}}}`
									writeMu.Lock()
									_, _ = s.Write(encodeTestFrame(0, FrameData, []byte(resp)))
									writeMu.Unlock()
								}()
							}
						} else if kind == FrameClose {
							mu.Lock()
							closed[ch] = true
							if len(closed) >= len(opened) {
								select {
								case allClosed <- struct{}{}:
								default:
								}
							}
							mu.Unlock()
						}
					}
				}()
				return c, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer fc.Close()

		initCtx, initCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer initCancel()
		if _, err := fc.Connect(initCtx); err != nil {
			t.Fatalf("Connect: %v", err)
		}

		for i := range 40 {
			attCtx, attCancel := context.WithTimeout(context.Background(), time.Duration(i%4)*time.Millisecond)
			att, err := fc.Attach(attCtx, AttachParams{Terminal: "t1"})
			attCancel()
			if err == nil {
				_ = att.Close()
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Attach iter %d unexpected err: %v", i, err)
			}
		}

		deadline := time.Now().Add(3 * time.Second)
		for {
			mu.Lock()
			var leaked []uint32
			for ch := range opened {
				if !closed[ch] {
					leaked = append(leaked, ch)
				}
			}
			openN, closeN := len(opened), len(closed)
			mu.Unlock()
			if len(leaked) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d/%d opened server channel(s) never received FrameClose (closed=%d, leaked=%v)", len(leaked), openN, closeN, leaked)
			}
			select {
			case <-allClosed:
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
}

func BenchmarkWriteFrameLarge(b *testing.B) {
	fc := &framedConn{
		conn:      discardConn{},
		done:      make(chan struct{}),
		writeSlot: make(chan struct{}, 1),
	}
	payload := make([]byte, 4096)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := fc.writeFrame(3, FrameData, payload); err != nil {
			b.Fatal(err)
		}
	}
}

func shortHotRestartSocket(t *testing.T) string {
	t.Helper()
	// Unix sockaddr_un.sun_path is limited to 104 bytes on macOS (108 on Linux);
	// t.TempDir() embeds long test/subtest names under TMPDIR and can overflow it.
	dir, err := os.MkdirTemp("/tmp", "hc-hotrestart-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "hc.sock")
}

type fakeHotRestartServer struct {
	ln     net.Listener
	pid    atomic.Uint32
	closed atomic.Bool
	onStop func()
	wg     sync.WaitGroup
}

func startFakeHotRestartServer(t *testing.T, sock string, pid uint32, onStop func()) *fakeHotRestartServer {
	t.Helper()
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen %s: %v", sock, err)
	}
	s := &fakeHotRestartServer{ln: ln, onStop: onStop}
	s.pid.Store(pid)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveConn(conn)
		}
	}()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *fakeHotRestartServer) Close() {
	if s.closed.Swap(true) {
		return
	}
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *fakeHotRestartServer) serveConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		id := string(bytes.TrimSpace(req.ID))
		var resp string
		switch req.Method {
		case "hello":
			resp = `{"jsonrpc":"2.0","id":` + id + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"test"},"framed":false}}`
		case "server.status":
			resp = `{"jsonrpc":"2.0","id":` + id + `,"result":{"version":"0.1.22","pid":` + strconv.FormatUint(uint64(s.pid.Load()), 10) + `,"core":{"id":"c1","name":"test"}}}`
		case "server.restart":
			resp = `{"jsonrpc":"2.0","id":` + id + `,"result":{"ok":true}}`
			_, _ = conn.Write([]byte(resp + "\n"))
			if s.onStop != nil {
				s.onStop()
			}
			return
		default:
			resp = `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32601,"message":"unknown method"}}`
		}
		if _, err := conn.Write([]byte(resp + "\n")); err != nil {
			return
		}
	}
}

// Regression (schp-4): HotRestart must wait beyond 600ms for slow shutdowns,
// fail on shutdown timeout instead of returning (true, nil) against the old
// daemon, honor ctx cancellation promptly, detect supervisor replacement, and
// reject a post-spawn server still serving the old PID.
func TestHotRestartShutdownWaitCancelAndPIDVerification(t *testing.T) {
	const (
		fakeOldPID uint32 = 0x3fffffff
		fakeNewPID uint32 = 0x3ffffffe
	)

	t.Run("slow_shutdown_over_600ms_succeeds", func(t *testing.T) {
		sock := shortHotRestartSocket(t)
		var oldSrv *fakeHotRestartServer
		oldSrv = startFakeHotRestartServer(t, sock, fakeOldPID, func() {
			go func() {
				time.Sleep(750 * time.Millisecond)
				oldSrv.Close()
			}()
		})

		var spawnedAfterClose atomic.Bool
		var spawnCalls atomic.Int32
		c, err := NewClient(ClientOptions{
			Socket: sock,
			StartFunc: func(context.Context, string, string, bool) error {
				spawnCalls.Add(1)
				if oldSrv.closed.Load() {
					spawnedAfterClose.Store(true)
				}
				startFakeHotRestartServer(t, sock, fakeNewPID, nil)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		restarted, err := c.HotRestart(context.Background(), "/fake/herdr-core")
		if err != nil || !restarted {
			t.Fatalf("HotRestart = (%v, %v), want (true, nil)", restarted, err)
		}
		if !spawnedAfterClose.Load() || spawnCalls.Load() != 1 {
			t.Fatalf("spawnedAfterClose=%v spawnCalls=%d, want true and 1", spawnedAfterClose.Load(), spawnCalls.Load())
		}
	})

	t.Run("shutdown_timeout_returns_error_instead_of_accepting_old_server", func(t *testing.T) {
		orig := hotRestartShutdownTimeout
		hotRestartShutdownTimeout = 250 * time.Millisecond
		t.Cleanup(func() { hotRestartShutdownTimeout = orig })

		sock := shortHotRestartSocket(t)
		startFakeHotRestartServer(t, sock, fakeOldPID, nil)

		var spawnCalls atomic.Int32
		c, err := NewClient(ClientOptions{
			Socket: sock,
			StartFunc: func(context.Context, string, string, bool) error {
				spawnCalls.Add(1)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		restarted, err := c.HotRestart(context.Background(), "/fake/herdr-core")
		if err == nil || restarted {
			t.Fatalf("HotRestart = (%v, %v), want (false, timeout error)", restarted, err)
		}
		if !strings.Contains(err.Error(), "did not shut down") {
			t.Fatalf("unexpected error: %v", err)
		}
		if spawnCalls.Load() != 0 {
			t.Fatalf("StartFunc called %d times despite shutdown timeout, want 0", spawnCalls.Load())
		}
	})

	t.Run("ctx_cancel_aborts_immediately", func(t *testing.T) {
		sock := shortHotRestartSocket(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		startFakeHotRestartServer(t, sock, fakeOldPID, func() {
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
		})

		c, err := NewClient(ClientOptions{
			Socket: sock,
			StartFunc: func(context.Context, string, string, bool) error {
				t.Error("StartFunc should not be called when ctx is canceled")
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		restarted, err := c.HotRestart(ctx, "/fake/herdr-core")
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) || restarted {
			t.Fatalf("HotRestart = (%v, %v), want (false, context.Canceled)", restarted, err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("HotRestart took %v after ctx cancel, want prompt abort (<300ms)", elapsed)
		}
	})

	t.Run("post_spawn_same_pid_rejected", func(t *testing.T) {
		sock := shortHotRestartSocket(t)
		var oldSrv *fakeHotRestartServer
		oldSrv = startFakeHotRestartServer(t, sock, fakeOldPID, func() {
			go oldSrv.Close()
		})

		c, err := NewClient(ClientOptions{
			Socket: sock,
			StartFunc: func(context.Context, string, string, bool) error {
				// Simulate a daemon returning the exact same old PID after spawn.
				startFakeHotRestartServer(t, sock, fakeOldPID, nil)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		restarted, err := c.HotRestart(context.Background(), "/fake/herdr-core")
		if err == nil || restarted {
			t.Fatalf("HotRestart = (%v, %v), want (false, same-PID verification error)", restarted, err)
		}
		if !strings.Contains(err.Error(), strconv.FormatUint(uint64(fakeOldPID), 10)) {
			t.Fatalf("expected error mentioning old pid %d, got: %v", fakeOldPID, err)
		}
	})

	t.Run("real_pid_exits_and_supervisor_already_replaced", func(t *testing.T) {
		cmd := exec.Command("/bin/sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var stopChildOnce sync.Once
		stopChild := func() {
			stopChildOnce.Do(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
		}
		t.Cleanup(stopChild)

		sock := shortHotRestartSocket(t)
		var srv *fakeHotRestartServer
		srv = startFakeHotRestartServer(t, sock, uint32(cmd.Process.Pid), func() {
			go func() {
				stopChild()
				// External supervisor replaced the server on the same socket
				// with a new PID without leaving an ErrNoSocket window.
				srv.pid.Store(fakeNewPID)
			}()
		})

		var spawnCalls atomic.Int32
		c, err := NewClient(ClientOptions{
			Socket: sock,
			StartFunc: func(context.Context, string, string, bool) error {
				spawnCalls.Add(1)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		restarted, err := c.HotRestart(context.Background(), "/fake/herdr-core")
		if err != nil || !restarted {
			t.Fatalf("HotRestart = (%v, %v), want (true, nil)", restarted, err)
		}
		if spawnCalls.Load() != 0 {
			t.Fatalf("StartFunc called %d times when supervisor already replaced daemon, want 0", spawnCalls.Load())
		}
	})
}
