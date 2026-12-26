package channel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func androidPeer(t *testing.T, service func(string, net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	live := map[net.Conn]bool{}
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for c := range live {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			mu.Lock()
			live[c] = true
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { mu.Lock(); delete(live, c); mu.Unlock(); c.Close() }()
				service("", c)
			}()
		}
	}()
	return ln.Addr().String()
}

// shellV2Reply is a finished shell v2 command as the phone sends it.
func shellV2Reply(stdout, stderr string, exit byte) []byte {
	var b []byte
	for _, p := range []struct {
		id   byte
		data string
	}{{shellIDStdout, stdout}, {shellIDStderr, stderr}, {shellIDExit, string([]byte{exit})}} {
		if p.data == "" {
			continue
		}
		h := []byte{p.id, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(h[1:], uint32(len(p.data)))
		b = append(append(b, h...), p.data...)
	}
	return b
}

func TestAndroidDevicesMetadataAndStates(t *testing.T) {
	e := newTestEnv(t, 41)
	addr := androidPeer(t, func(_ string, c net.Conn) {
		r := bufio.NewReader(c)
		for {
			q, err := readRequest(r)
			if err != nil {
				return
			}
			switch q {
			case "host:devices-l":
				v := "a device model:Old\nb unauthorized\nc offline\nd device\n"
				fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
				return
			case "host-serial:a:features":
				v := "cmd,shell_v2"
				fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
				return
			case "host-serial:d:features":
				v := "cmd" // Android 6: no shell v2
				fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
				return
			case "host:transport:a", "host:transport:d":
				c.Write([]byte("OKAY"))
			case "shell,v2,raw:getprop ro.product.model; getprop ro.build.version.release":
				c.Write([]byte("OKAY"))
				c.Write(shellV2Reply("Pixel 9\n15\n", "", 0))
				return
			case "exec:getprop ro.product.model; getprop ro.build.version.release":
				c.Write([]byte("OKAYNexus 5\n6.0.1\n"))
				return
			default:
				t.Errorf("unexpected %q", q)
				return
			}
		}
	})
	e.rev.set(ADB, addr)
	info, err := e.m.Open(context.Background(), Spec{Name: ADB, Kind: ADB, Target: ADBTarget})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Devices(context.Background(), info.Socket)
	if err != nil || len(got) != 4 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0].Model != "Pixel 9" || got[0].Android != "15" || got[1].State != "unauthorized" || got[1].Error == "" || got[2].State != "offline" || got[3].Serial != "d" {
		t.Fatalf("%+v", got)
	}
	if got[3].Model != "Nexus 5" || got[3].Android != "6.0.1" || got[3].Error != "" {
		t.Fatalf("a phone without shell v2 must still be probed: %+v", got[3])
	}
}

// The metadata probe runs two external getprop calls; the adb server ends the
// stream when the client half-closes, so a probe that half-closes after
// sending its request gets nothing back and the phone shows up with 「设备信息不完整」.
// The shell v2 close-stdin packet is data, not a half-close, so it must not
// end the stream.
func TestDevicesProbeReadsAPhoneThatTakesTimeToAnswer(t *testing.T) {
	e := newTestEnv(t, 41)
	addr := androidPeer(t, func(_ string, c net.Conn) {
		r := bufio.NewReader(c)
		for {
			q, err := readRequest(r)
			if err != nil {
				return
			}
			switch q {
			case "host:devices-l":
				v := "a device model:Old\n"
				fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
				return
			case "host-serial:a:features":
				v := "cmd,shell_v2"
				fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
				return
			case "host:transport:a":
				c.Write([]byte("OKAY"))
			case "shell,v2,raw:getprop ro.product.model; getprop ro.build.version.release":
				c.Write([]byte("OKAY"))
				gone := make(chan struct{})
				go func() { io.Copy(io.Discard, r); close(gone) }()
				select {
				case <-gone:
					return // the stream ended before getprop finished: killed
				case <-time.After(40 * time.Millisecond):
				}
				c.Write(shellV2Reply("Pixel 9\n15\n", "", 0))
				return
			default:
				t.Errorf("unexpected %q", q)
				return
			}
		}
	})
	e.rev.set(ADB, addr)
	info, err := e.m.Open(context.Background(), Spec{Name: ADB, Kind: ADB, Target: ADBTarget})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Devices(context.Background(), info.Socket)
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0].Model != "Pixel 9" || got[0].Android != "15" || got[0].Error != "" {
		t.Fatalf("probe lost the phone's answer: %+v", got[0])
	}
}

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func TestADBConcurrent300MiBAndSmallRequestsAndCancellation(t *testing.T) {
	e := newTestEnv(t, 41)
	const total = 300 << 20
	logClosed := make(chan struct{})
	addr := androidPeer(t, func(_ string, c net.Conn) {
		r := bufio.NewReader(c)
		for {
			q, err := readRequest(r)
			if err != nil {
				return
			}
			switch {
			case q == "host:version":
				c.Write([]byte("OKAY00040029"))
				return
			case strings.HasPrefix(q, "host:transport:"):
				c.Write([]byte("OKAY"))
			case q == "exec:bulk":
				c.Write([]byte("OKAY"))
				io.CopyN(c, zeroReader{}, total)
				return
			case q == "sync:":
				c.Write([]byte("OKAY"))
				n, _ := io.CopyN(io.Discard, r, total)
				if n == total {
					c.Write([]byte("done"))
				}
				return
			case q == "shell:logcat":
				c.Write([]byte("OKAY"))
				io.Copy(io.Discard, r)
				close(logClosed)
				return
			default:
				t.Errorf("unexpected %q", q)
				return
			}
		}
	})
	e.rev.set(ADB, addr)
	info, err := e.m.Open(context.Background(), Spec{Name: ADB, Kind: ADB, Target: ADBTarget})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var peak atomic.Uint64
	peak.Store(before.HeapAlloc)
	sampleDone := make(chan struct{})
	defer close(sampleDone)
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-sampleDone:
				return
			case <-tick.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if m.HeapAlloc > peak.Load() {
					peak.Store(m.HeapAlloc)
				}
			}
		}
	}()
	start := time.Now()
	out, err := DeviceStream(ctx, info.Socket, "one", "exec:bulk")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	up, err := DeviceStream(ctx, info.Socket, "two", "sync:")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	lctx, lcancel := context.WithCancel(ctx)
	defer lcancel()
	log, err := DeviceStream(lctx, info.Socket, "one", "shell:logcat")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	errs := make(chan error, 2)
	go func() {
		n, e := io.Copy(io.Discard, out)
		if n != total {
			e = fmt.Errorf("download %d: %v", n, e)
		}
		errs <- e
	}()
	go func() {
		_, e := io.CopyN(up, zeroReader{}, total)
		if e == nil {
			var ack [4]byte
			_, e = io.ReadFull(up, ack[:])
			if string(ack[:]) != "done" {
				e = fmt.Errorf("upload ack %q", ack)
			}
		}
		errs <- e
	}()
	for i := 0; i < 10; i++ {
		q, c := context.WithTimeout(ctx, time.Second)
		v, err := ServerVersion(q, info.Socket)
		c()
		if err != nil || v != 41 {
			t.Fatalf("small request blocked: %d %v", v, err)
		}
	}
	lcancel()
	select {
	case <-logClosed:
	case <-time.After(time.Second):
		t.Fatal("logcat cancellation did not reach server")
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if delta := int64(peak.Load()) - int64(before.HeapAlloc); delta > 64<<20 {
		t.Fatalf("unbounded buffering: heap delta %d", delta)
	}
	t.Logf("600 MiB bidirectional, 10 small probes; elapsed=%s peak heap delta=%d", time.Since(start), int64(peak.Load())-int64(before.HeapAlloc))
}
func muxFrame(op string) []byte {
	payload := []byte(`<?xml version="1.0"?><plist version="1.0"><dict><key>MessageType</key><string>` + op + `</string><key>PairRecordID</key><string>device-a</string></dict></plist>`)
	h := make([]byte, 16)
	binary.LittleEndian.PutUint32(h, uint32(16+len(payload)))
	binary.LittleEndian.PutUint32(h[4:], 1)
	binary.LittleEndian.PutUint32(h[8:], 8)
	binary.LittleEndian.PutUint32(h[12:], 77)
	return append(h, payload...)
}
func TestUSBMuxReadPairRecordRequiresSeparateConsent(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			client, proxy := net.Pipe()
			up, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			var asked atomic.Int32
			var reached atomic.Bool
			done := make(chan struct{})
			go func() {
				proxyUSBMux(context.Background(), proxy, func(context.Context) (io.ReadWriteCloser, error) { return up, nil }, func(_ context.Context, id string) error {
					asked.Add(1)
					if id != "device-a" {
						t.Errorf("id %s", id)
					}
					if !allow {
						return fmt.Errorf("用户拒绝")
					}
					return nil
				})
				close(done)
			}()
			go func() {
				frame, e := readMux(server)
				if e == nil {
					reached.Store(true)
					server.Write(frame)
				}
			}()
			client.SetDeadline(time.Now().Add(time.Second))
			client.Write(muxFrame("ReadPairRecord"))
			reply, err := readMux(client)
			if err != nil {
				t.Fatal(err)
			}
			if asked.Load() != 1 || reached.Load() != allow || (!allow && !bytes.Contains(reply[16:], []byte("<integer>1"))) {
				t.Fatalf("asked=%d reached=%v body=%s", asked.Load(), reached.Load(), reply[16:])
			}
			client.Close()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("proxy leaked")
			}
		})
	}
}
func TestBridgeSpecsAndEnvironment(t *testing.T) {
	e := newTestEnv(t, 41)
	for _, name := range []string{HDC, USBMux} {
		s, err := bridgeSpec(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.m.Open(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	env := strings.Join(e.m.TerminalEnv(), "\n")
	if !strings.Contains(env, "USBMUXD_SOCKET_ADDRESS=UNIX:") {
		t.Fatal(env)
	}
	if strings.Contains(strings.ToLower(env), "hdc") {
		t.Fatal("invented hdc env")
	}
	if _, err := bridgeSpec("unknown", 0); err == nil {
		t.Fatal("unknown bridge")
	}
	e.m.Revoke(true)
	if len(e.m.List()) != 0 {
		t.Fatal("bridges survive phone revoke")
	}
}

func muxResult(number int) []byte {
	payload := []byte(fmt.Sprintf(`<?xml version="1.0"?><plist version="1.0"><dict><key>MessageType</key><string>Result</string><key>Number</key><integer>%d</integer></dict></plist>`, number))
	h := make([]byte, 16)
	binary.LittleEndian.PutUint32(h, uint32(16+len(payload)))
	binary.LittleEndian.PutUint32(h[4:], 1)
	binary.LittleEndian.PutUint32(h[8:], 8)
	binary.LittleEndian.PutUint32(h[12:], 77)
	return append(h, payload...)
}
func TestUSBMuxFailedConnectCannotBypassPairRecordGate(t *testing.T) {
	client, proxy := net.Pipe()
	up, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	reached := make(chan bool, 1)
	go func() {
		defer server.Close()
		_, err := readMux(server)
		if err != nil {
			reached <- false
			return
		}
		server.Write(muxResult(2))
		frame, err := readMux(server)
		reached <- err == nil && bytes.Contains(frame[16:], []byte("ReadPairRecord"))
	}()
	done := make(chan struct{})
	go func() {
		proxyUSBMux(context.Background(), proxy, func(context.Context) (io.ReadWriteCloser, error) { return up, nil }, func(context.Context, string) error { return fmt.Errorf("默认拒绝") })
		close(done)
	}()
	client.SetDeadline(time.Now().Add(time.Second))
	client.Write(muxFrame("Connect"))
	if _, err := readMux(client); err != nil {
		t.Fatal(err)
	}
	client.Write(muxFrame("ReadPairRecord"))
	client.Close()
	select {
	case got := <-reached:
		if got {
			t.Error("ReadPairRecord bypassed authorization after failed Connect")
		}
	case <-time.After(time.Second):
		t.Error("server connection did not end")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("proxy did not end")
	}
}

// F-P5: a handshake that never answers must remain a typed deadline error so
// the phone layer can turn it into the Chinese timeout message.
func TestDeviceStreamHandshakeTimeoutKeepsItWrapped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "adb.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		// Read the request but never answer it.
		io.Copy(io.Discard, c)
		c.Close()
	}()
	old := requestWait
	requestWait = 150 * time.Millisecond
	defer func() { requestWait = old }()
	_, err = DeviceStream(context.Background(), path, "", "exec:true")
	if err == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("handshake timeout lost its cause: %v", err)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("handshake timeout is not a net timeout: %v", err)
	}
}

func tcpConnPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan *net.TCPConn, 1)
	go func() {
		c, err := ln.AcceptTCP()
		if err == nil {
			accepted <- c
		}
	}()
	client, err := net.DialTCP("tcp", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return client, server
}

func TestUSBMuxHalfCloseControlRequestStillReceivesReply(t *testing.T) {
	for _, op := range []string{"ListDevices", "ReadBUID"} {
		t.Run(op, func(t *testing.T) {
			client, proxy := tcpConnPair(t)
			up, server := tcpConnPair(t)

			var openCtxErr atomic.Value
			serverSawPrematureEOF := make(chan bool, 1)
			go func() {
				defer server.Close()
				frame, err := readMux(server)
				if err != nil {
					serverSawPrematureEOF <- true
					return
				}
				// Verify proxyUSBMux does NOT half-close up before the control reply is read.
				server.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
				var probe [1]byte
				_, rerr := server.Read(probe[:])
				server.SetReadDeadline(time.Time{})
				serverSawPrematureEOF <- errors.Is(rerr, io.EOF)
				_, _ = server.Write(frame)
			}()

			done := make(chan struct{})
			go func() {
				proxyUSBMux(context.Background(), proxy, func(ctx context.Context) (io.ReadWriteCloser, error) {
					// Delay open slightly so client CloseWrite() has already arrived.
					time.Sleep(20 * time.Millisecond)
					if err := ctx.Err(); err != nil {
						openCtxErr.Store(err)
						return nil, err
					}
					return up, nil
				}, nil)
				close(done)
			}()

			client.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := client.Write(muxFrame(op)); err != nil {
				t.Fatal(err)
			}
			if err := client.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			reply, err := readMux(client)
			if err != nil {
				t.Fatalf("half-closed %s failed to read reply: %v", op, err)
			}
			if !bytes.Contains(reply[16:], []byte(op)) {
				t.Fatalf("unexpected reply body: %s", reply[16:])
			}
			if v := openCtxErr.Load(); v != nil {
				t.Fatalf("open(ctx) observed premature cancel on client CloseWrite: %v", v)
			}
			if <-serverSawPrematureEOF {
				t.Fatal("upstream received premature CloseWrite before control reply")
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("proxyUSBMux did not exit after half-closed control exchange")
			}
		})
	}
}

func TestUSBMuxHalfClosePostConnectAndListenTeardown(t *testing.T) {
	t.Run("post-connect-client-half-close-receives-full-response", func(t *testing.T) {
		client, proxy := tcpConnPair(t)
		up, server := tcpConnPair(t)

		serverDone := make(chan error, 1)
		go func() {
			defer server.Close()
			if _, err := readMux(server); err != nil {
				serverDone <- err
				return
			}
			if _, err := server.Write(muxResult(0)); err != nil {
				serverDone <- err
				return
			}
			// Read until client half-closes its write side.
			req, err := io.ReadAll(server)
			if err != nil {
				serverDone <- err
				return
			}
			if string(req) != "GET /device HTTP/1.0\r\n\r\n" {
				serverDone <- fmt.Errorf("server got %q", req)
				return
			}
			// Simulate device taking a moment to respond after client SHUT_WR.
			time.Sleep(30 * time.Millisecond)
			_, err = server.Write([]byte("HTTP/1.0 200 OK\r\n\r\ncomplete-ios-payload"))
			serverDone <- err
		}()

		done := make(chan struct{})
		go func() {
			proxyUSBMux(context.Background(), proxy, func(context.Context) (io.ReadWriteCloser, error) {
				return up, nil
			}, nil)
			close(done)
		}()

		client.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := client.Write(muxFrame("Connect")); err != nil {
			t.Fatal(err)
		}
		if _, err := readMux(client); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Write([]byte("GET /device HTTP/1.0\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		if err := client.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		resp, err := io.ReadAll(client)
		if err != nil {
			t.Fatalf("client read after CloseWrite failed: %v", err)
		}
		if string(resp) != "HTTP/1.0 200 OK\r\n\r\ncomplete-ios-payload" {
			t.Fatalf("truncated post-Connect response: %q", resp)
		}
		if err := <-serverDone; err != nil {
			t.Fatalf("server error: %v", err)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("proxyUSBMux did not finish after bidirectional half-close")
		}
	})

	t.Run("listen-ends-on-client-eof-without-leak", func(t *testing.T) {
		client, proxy := tcpConnPair(t)
		up, server := tcpConnPair(t)

		serverClosed := make(chan struct{})
		go func() {
			defer close(serverClosed)
			defer server.Close()
			if _, err := readMux(server); err != nil {
				return
			}
			_, _ = server.Write(muxResult(0))
			_, _ = io.Copy(io.Discard, server)
		}()

		done := make(chan struct{})
		go func() {
			proxyUSBMux(context.Background(), proxy, func(context.Context) (io.ReadWriteCloser, error) {
				return up, nil
			}, nil)
			close(done)
		}()

		client.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := client.Write(muxFrame("Listen")); err != nil {
			t.Fatal(err)
		}
		if _, err := readMux(client); err != nil {
			t.Fatal(err)
		}
		client.Close()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Listen leaked after client disconnect")
		}
		select {
		case <-serverClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("Listen upstream was not closed on client disconnect")
		}
	})
}
