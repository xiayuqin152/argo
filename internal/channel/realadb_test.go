package channel

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The phone tools hinge on two adb server behaviours: a client half-close ends
// the whole stream and kills the command on the phone, and the shell v2 service
// is what carries exit codes and binary-safe output. The fake adb servers
// elsewhere in this package model both; this test checks the model against a
// real adb server (ARGO_TEST_ADB=<path to adb>) with fake adbd phones behind
// it: one with shell v2 and one without, each killing a command when the server
// closes its stream, as adbd does. A pty shell is modelled too: it turns \n into
// \r\n, which corrupts a PNG.
func TestOneShotCommandsAgainstARealADBServer(t *testing.T) {
	adb := os.Getenv("ARGO_TEST_ADB")
	if adb == "" {
		t.Skip("set ARGO_TEST_ADB to an adb binary to run against a real adb server")
	}
	modern := newFakeAdbd(t, false)
	old := newFakeAdbd(t, true)
	port := freePort(t)
	// adb keeps its key and pid files under $HOME/.android.
	env := append(os.Environ(), "HOME="+t.TempDir(), "TMPDIR="+t.TempDir(), "ADB_MDNS=0", "ADB_MDNS_OPENSCREEN=0")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(adb, append([]string{"-P", strconv.Itoa(port)}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("adb %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("start-server")
	t.Cleanup(func() { exec.Command(adb, "-P", strconv.Itoa(port), "kill-server").Run() })
	run("connect", modern.addr)
	run("connect", old.addr)

	e := newTestEnv(t, 41)
	e.rev.set(ADBName, "127.0.0.1:"+strconv.Itoa(port))
	st, err := e.m.EnablePhone(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	socket := st.Channel.Socket
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var devices []Device
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		ready := 0
		if devices, err = Devices(ctx, socket); err == nil {
			for _, d := range devices {
				if d.State == "device" && d.Error == "" {
					ready++
				}
			}
		}
		if ready == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake phones never became devices: %+v %v", devices, err)
		}
	}
	for _, d := range devices {
		if d.Android != "15" {
			t.Fatalf("device probe lost the phone's answer: %+v", d)
		}
	}

	t.Run("shell v2 phone", func(t *testing.T) {
		serial := modern.addr
		if out, err := Run(ctx, socket, serial, "date"); err != nil || out != (Output{Stdout: "external output\n", ExitKnown: true}) {
			t.Fatalf("run lost its output or exit code: %+v %v", out, err)
		}
		out, err := Run(ctx, socket, serial, "pm uninstall com.example")
		if err != nil || out.Exit != 3 || out.Stdout != "partial\n" || out.Stderr != "Failure [DELETE_FAILED_INTERNAL_ERROR]\n" || out.Err("卸载失败") == nil {
			t.Fatalf("a failing command lost its exit code or stderr: %+v %v", out, err)
		}
		if _, err := Run(ctx, socket, serial, "dropped"); err == nil || !strings.Contains(err.Error(), "没有返回退出码") || !strings.Contains(err.Error(), "half") {
			t.Fatalf("a stream cut before the exit packet must be an error: %v", err)
		}
		if out, err := Run(ctx, socket, serial, "waitstdin"); err != nil || out.Stdout != "stdin closed\n" {
			t.Fatalf("stdin was not closed in-band: %+v %v", out, err)
		}
		shot, _, w, h, err := ScreenshotPNG(ctx, socket, serial)
		if err != nil || w != 300 || h != 300 {
			t.Fatalf("screenshot: %dx%d %v", w, h, err)
		}
		if !bytes.Equal(shot, fakeScreenshot()) {
			t.Fatalf("the PNG changed on its way through shell v2 (%d bytes, want %d): a pty shell would turn \\n into \\r\\n", len(shot), len(fakeScreenshot()))
		}
		if tree, err := DumpUITree(ctx, socket, serial, 100); err != nil || !strings.Contains(tree, "android.widget.Button") {
			t.Fatalf("ui tree: %q %v", tree, err)
		}
		if _, err := DumpUITree(ctx, socket, serial, 100); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("phone without shell v2", func(t *testing.T) {
		serial := old.addr
		out, err := Run(ctx, socket, serial, "date")
		if err != nil || out.Stdout != "external output\n" || out.ExitKnown || out.Failed() {
			t.Fatalf("legacy run: %+v %v", out, err)
		}
		if shot, _, w, h, err := ScreenshotPNG(ctx, socket, serial); err != nil || w != 300 || h != 300 || !bytes.Equal(shot, fakeScreenshot()) {
			t.Fatalf("legacy screenshot: %dx%d %v", w, h, err)
		}
	})

	for _, p := range []*fakeAdbd{modern, old} {
		if killed := p.killedCommands(); len(killed) > 0 {
			t.Fatalf("the adb server closed streams before the phone finished: %v", killed)
		}
	}
}

// fakeAdbd is a phone: it accepts an adb server's transport connection, runs
// commands that take time, and drops a command whose stream the server closed.
type fakeAdbd struct {
	t      *testing.T
	addr   string
	legacy bool // no shell_v2 feature
	mu     sync.Mutex
	killed []string
}

func (f *fakeAdbd) killedCommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.killed...)
}

const (
	adbCNXN = 0x4e584e43
	adbOPEN = 0x4e45504f
	adbOKAY = 0x59414b4f
	adbCLSE = 0x45534c43
	adbWRTE = 0x45545257
)

func newFakeAdbd(t *testing.T, legacy bool) *fakeAdbd {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAdbd{t: t, addr: ln.Addr().String(), legacy: legacy}
	var conns sync.WaitGroup
	t.Cleanup(func() { ln.Close(); conns.Wait() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() { defer conns.Done(); f.serve(c) }()
		}
	}()
	return f
}

type adbdStream struct {
	closed chan struct{}
	acks   chan struct{}
	stdin  chan struct{} // closed by the shell v2 close-stdin packet
	once   sync.Once
}

func (f *fakeAdbd) serve(c net.Conn) {
	defer c.Close()
	var wmu sync.Mutex
	send := func(cmd, arg0, arg1 uint32, data []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		var h [24]byte
		binary.LittleEndian.PutUint32(h[0:], cmd)
		binary.LittleEndian.PutUint32(h[4:], arg0)
		binary.LittleEndian.PutUint32(h[8:], arg1)
		binary.LittleEndian.PutUint32(h[12:], uint32(len(data)))
		var sum uint32
		for _, b := range data {
			sum += uint32(b)
		}
		binary.LittleEndian.PutUint32(h[16:], sum)
		binary.LittleEndian.PutUint32(h[20:], cmd^0xffffffff)
		c.Write(h[:])
		c.Write(data)
	}
	var smu sync.Mutex
	streams := map[uint32]*adbdStream{}
	for {
		var h [24]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return
		}
		cmd, arg0 := binary.LittleEndian.Uint32(h[0:]), binary.LittleEndian.Uint32(h[4:])
		data := make([]byte, binary.LittleEndian.Uint32(h[12:]))
		if _, err := io.ReadFull(c, data); err != nil {
			return
		}
		smu.Lock()
		s := streams[arg0]
		smu.Unlock()
		switch cmd {
		case adbCNXN:
			features := "features=shell_v2,cmd"
			if f.legacy {
				features = "features=cmd"
			}
			send(adbCNXN, 0x01000001, 256<<10, []byte("device::ro.product.model=FakePhone;ro.product.device=fake;"+features))
		case adbOPEN:
			service := strings.TrimRight(string(data), "\x00")
			s = &adbdStream{closed: make(chan struct{}), acks: make(chan struct{}, 64), stdin: make(chan struct{})}
			smu.Lock()
			streams[arg0] = s
			smu.Unlock()
			remote := arg0 + 1000
			send(adbOKAY, remote, arg0, nil)
			go func() {
				chunks := f.serviceReply(service, s)
				if chunks == nil {
					f.mu.Lock()
					f.killed = append(f.killed, service)
					f.mu.Unlock()
					return
				}
				for _, chunk := range chunks {
					send(adbWRTE, remote, arg0, chunk)
					select {
					case <-s.acks:
					case <-s.closed:
						return
					case <-time.After(5 * time.Second):
						return
					}
				}
				send(adbCLSE, remote, arg0, nil)
			}()
		case adbOKAY:
			if s != nil {
				s.acks <- struct{}{}
			}
		case adbWRTE:
			if s != nil && len(data) > 0 && data[0] == shellIDCloseStdin {
				s.once.Do(func() { close(s.stdin) })
			}
			send(adbOKAY, arg0+1000, arg0, nil)
		case adbCLSE:
			if s != nil {
				select {
				case <-s.closed:
				default:
					close(s.closed)
				}
			}
		}
	}
}

// adbdResult is what a command printed and how it ended.
type adbdResult struct {
	stdout, stderr []byte
	exit           byte
	noExit         bool // the stream ends without an exit packet
}

// serviceReply answers one service as adbd would: the legacy services stream
// merged output and end; shell,v2 frames stdout, stderr and the exit code; a
// pty shell (shell,v2 without raw) also rewrites \n to \r\n. nil means the
// stream was closed before the command finished.
func (f *fakeAdbd) serviceReply(service string, s *adbdStream) [][]byte {
	kind, command, _ := strings.Cut(service, ":")
	select {
	case <-time.After(40 * time.Millisecond):
	case <-s.closed:
		return nil
	}
	if command == "waitstdin" && strings.HasPrefix(kind, "shell,v2") {
		select {
		case <-s.stdin:
		case <-s.closed:
			return nil
		case <-time.After(3 * time.Second):
			return nil
		}
	}
	r := f.command(command)
	split := func(id byte, b []byte) (out [][]byte) {
		for len(b) > 0 {
			n := min(len(b), 16<<10)
			h := []byte{id, 0, 0, 0, 0}
			binary.LittleEndian.PutUint32(h[1:], uint32(n))
			out, b = append(out, append(h, b[:n]...)), b[n:]
		}
		return out
	}
	switch kind {
	case "shell,v2,raw", "shell,v2,pty":
		stdout, stderr := r.stdout, r.stderr
		if kind == "shell,v2,pty" {
			stdout = bytes.ReplaceAll(append(append([]byte(nil), stdout...), stderr...), []byte("\n"), []byte("\r\n"))
			stderr = nil
		}
		chunks := append(split(shellIDStdout, stdout), split(shellIDStderr, stderr)...)
		if !r.noExit {
			chunks = append(chunks, []byte{shellIDExit, 1, 0, 0, 0, r.exit})
		}
		return chunks
	case "shell,v2":
		return f.serviceReply("shell,v2,pty:"+command, s)
	}
	var chunks [][]byte
	for p := append(append([]byte(nil), r.stdout...), r.stderr...); len(p) > 0; {
		n := min(len(p), 16<<10)
		chunks, p = append(chunks, p[:n]), p[n:]
	}
	return chunks
}

func (f *fakeAdbd) command(command string) adbdResult {
	switch {
	case strings.HasPrefix(command, "screencap"):
		return adbdResult{stdout: fakeScreenshot()}
	case strings.HasPrefix(command, "getprop"):
		return adbdResult{stdout: []byte("FakePhone\n15\n")}
	case strings.HasPrefix(command, "uiautomator"):
		return adbdResult{stdout: []byte("<hierarchy rotation=\"0\"><node class=\"android.widget.FrameLayout\" bounds=\"[0,0][10,20]\">" +
			"<node class=\"android.widget.Button\" text=\"ok\" clickable=\"true\" bounds=\"[1,2][3,4]\"/></node></hierarchy>")}
	case strings.HasPrefix(command, "pm uninstall"):
		return adbdResult{stdout: []byte("partial\n"), stderr: []byte("Failure [DELETE_FAILED_INTERNAL_ERROR]\n"), exit: 3}
	case command == "dropped":
		return adbdResult{stdout: []byte("half"), noExit: true}
	case command == "waitstdin":
		return adbdResult{stdout: []byte("stdin closed\n")}
	}
	return adbdResult{stdout: []byte("external output\n")}
}

// fakeScreenshot is a 300x300 PNG whose bytes include \r\n and NUL.
func fakeScreenshot() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 300, 300))
	for y := 0; y < 300; y++ {
		for x := 0; x < 300; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), uint8(x * y), 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
