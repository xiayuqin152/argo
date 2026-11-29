package channel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePhoneADB answers adb smart-socket requests directly on a private unix
// socket, the shape the Mac's adb server has behind the channel. By default it
// is a phone with shell v2 (Android 7+); legacy makes it one without.
type fakePhoneADB struct {
	t    *testing.T
	path string
	mu   sync.Mutex
	got  []string
	// legacy is a phone that does not advertise shell_v2: one-shot commands go
	// through exec:, which has no exit code and merges stderr into stdout.
	legacy bool
	// sync receives the last pushed file.
	syncPath string
	syncData []byte
	// syncFail makes a sync push answer FAIL with this text after DONE.
	syncFail string
	// syncFailEarly answers FAIL right after SEND, before DATA/DONE, so the
	// client's write fails and must still read the device reason.
	syncFailEarly string
	// failTransport refuses host:transport and the features query (no device).
	failTransport bool
	// featuresError / featuresDisconnect emulate old servers and broken queries.
	featuresError      string
	featuresDisconnect bool
	// installOut overrides pm install output.
	installOut string
	// rmFail makes `rm` print this on stderr and exit 1 (cleanup failure).
	rmFail string
	// shot overrides screencap; empty means a 2x3 PNG.
	shot []byte
	// latency is how long a one-shot command takes on the phone. Like the real
	// adb server, the fake treats a client half-close as the end of the whole
	// stream: a command still running then is killed and its output never
	// arrives (verified against adb 1.0.41 / platform-tools 37).
	latency time.Duration
	// hang blocks the `hang` command until the test closes it (device stuck).
	hang chan struct{}
	// dumpFail replaces the uiautomator output with this failure text; dump
	// exits 1 after printing it.
	dumpFail string
	// silent ends screencap and uiautomator without a byte of output and
	// without an exit packet.
	silent bool
	// script overrides what a command does; nil falls through to the defaults.
	script func(command string) *phoneCmd
}

// phoneCmd is what a command does on the phone.
type phoneCmd struct {
	stdout, stderr []byte
	exit           int
	// noExit ends the stream after the output without an exit packet (the phone
	// went away, or the adb server closed the stream).
	noExit bool
}

func newFakePhoneADB(t *testing.T) *fakePhoneADB {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "adb.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakePhoneADB{t: t, path: path, hang: make(chan struct{})}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakePhoneADB) record(s string) {
	f.mu.Lock()
	f.got = append(f.got, s)
	f.mu.Unlock()
}

func (f *fakePhoneADB) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.got...)
}

// commands are the commands the phone was asked to run, whichever service
// carried them.
func (f *fakePhoneADB) commands() []string {
	var cmds []string
	for _, r := range f.requests() {
		for _, prefix := range []string{"shell,v2,raw:", "exec:"} {
			if c, ok := strings.CutPrefix(r, prefix); ok {
				cmds = append(cmds, c)
			}
		}
	}
	return cmds
}

func (f *fakePhoneADB) features() string {
	if f.legacy {
		return "cmd,stat_v2"
	}
	return "cmd,stat_v2,shell_v2"
}

func (f *fakePhoneADB) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		req, err := readRequest(br)
		if err != nil {
			return
		}
		f.record(req)
		switch {
		case req == "host:features" || (strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features")):
			if f.featuresDisconnect {
				return
			}
			if f.featuresError != "" {
				c.Write(encodeFail(f.featuresError))
				return
			}
			if f.failTransport {
				msg := "device offline"
				fmt.Fprintf(c, "FAIL%04x%s", len(msg), msg)
				return
			}
			fmt.Fprintf(c, "OKAY%04x%s", len(f.features()), f.features())
			return
		case strings.HasPrefix(req, "host:transport"):
			if f.failTransport {
				msg := "device offline"
				fmt.Fprintf(c, "FAIL%04x%s", len(msg), msg)
				return
			}
			c.Write([]byte("OKAY"))
		case req == "sync:":
			c.Write([]byte("OKAY"))
			f.readSync(br, c)
			return
		case strings.HasPrefix(req, "shell,v2,raw:") && !f.legacy:
			f.runCommand(c, br, strings.TrimPrefix(req, "shell,v2,raw:"), true)
			return
		case strings.HasPrefix(req, "exec:") && f.legacy:
			f.runCommand(c, br, strings.TrimPrefix(req, "exec:"), false)
			return
		default:
			// Any other service (the old shell:, a pty shell, exec: on a v2
			// phone) is not what the client is meant to send.
			f.t.Errorf("unexpected adb service %q (legacy=%v)", req, f.legacy)
			msg := "closed"
			fmt.Fprintf(c, "FAIL%04x%s", len(msg), msg)
			return
		}
	}
}

// behave is what the phone does for command.
func (f *fakePhoneADB) behave(command string) phoneCmd {
	if f.script != nil {
		if r := f.script(command); r != nil {
			return *r
		}
	}
	switch {
	case f.silent && (strings.HasPrefix(command, "screencap") || strings.HasPrefix(command, "uiautomator")):
		return phoneCmd{noExit: true}
	case strings.HasPrefix(command, "screencap"):
		if len(f.shot) > 0 {
			return phoneCmd{stdout: f.shot}
		}
		var b bytes.Buffer
		png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3)))
		return phoneCmd{stdout: b.Bytes()}
	case strings.HasPrefix(command, "big"):
		return phoneCmd{stdout: bytes.Repeat([]byte("x"), MaxExecOutput+16)}
	case strings.HasPrefix(command, "uiautomator"):
		if f.dumpFail != "" {
			return phoneCmd{stdout: []byte(f.dumpFail), exit: 1}
		}
		return phoneCmd{stdout: []byte("<hierarchy rotation=\"0\"><node class=\"android.widget.FrameLayout\" bounds=\"[0,0][10,20]\">" +
			"<node class=\"android.widget.Button\" text=\"好\" resource-id=\"id/ok\" clickable=\"true\" bounds=\"[1,2][3,4]\"/></node></hierarchy>")}
	case strings.HasPrefix(command, "pm install"):
		out := f.installOut
		if out == "" {
			out = "Success"
		}
		return phoneCmd{stdout: []byte(out)}
	case strings.HasPrefix(command, "input"):
		return phoneCmd{}
	case strings.HasPrefix(command, "rm "):
		if f.rmFail != "" {
			return phoneCmd{stderr: []byte(f.rmFail), exit: 1}
		}
		return phoneCmd{}
	case strings.HasPrefix(command, "waitstdin"):
		return phoneCmd{stdout: []byte("stdin closed\n")}
	}
	return phoneCmd{stdout: []byte("echo")}
}

func (f *fakePhoneADB) runCommand(c net.Conn, br *bufio.Reader, command string, v2 bool) {
	io.WriteString(c, "OKAY")
	// Drain what the client sends. A shell v2 client closes stdin with a
	// packet; either way the stream is over for the phone only when the client
	// closes its side, which kills the command.
	gone := make(chan struct{})
	stdinClosed := make(chan struct{})
	go func() {
		defer close(gone)
		if !v2 {
			io.Copy(io.Discard, br)
			return
		}
		var head [5]byte
		for {
			if _, err := io.ReadFull(br, head[:]); err != nil {
				return
			}
			io.CopyN(io.Discard, br, int64(binary.LittleEndian.Uint32(head[1:])))
			if head[0] == shellIDCloseStdin {
				close(stdinClosed)
			}
		}
	}()
	if strings.HasPrefix(command, "hang") {
		<-f.hang
		return
	}
	if f.latency > 0 {
		select {
		case <-gone:
			f.record("killed:" + command)
			return
		case <-time.After(f.latency):
		}
	}
	r := f.behave(command)
	if v2 {
		// A shell v2 client closes stdin right after the request; adbd consumes
		// that packet before the command can see EOF on stdin.
		select {
		case <-stdinClosed:
		default:
			select {
			case <-stdinClosed:
			case <-gone:
				f.record("killed:" + command)
				return
			case <-time.After(3 * time.Second):
				f.record("stdin never closed:" + command)
				return
			}
		}
	}
	if !v2 {
		// exec: merges stderr into stdout and has no exit code.
		c.Write(r.stdout)
		c.Write(r.stderr)
		return
	}
	packet := func(id byte, data []byte) {
		for first := true; first || len(data) > 0; first = false {
			n := min(len(data), 32<<10)
			var h [5]byte
			h[0] = id
			binary.LittleEndian.PutUint32(h[1:], uint32(n))
			c.Write(append(h[:], data[:n]...))
			data = data[n:]
		}
	}
	if len(r.stdout) > 0 {
		packet(shellIDStdout, r.stdout)
	}
	if len(r.stderr) > 0 {
		packet(shellIDStderr, r.stderr)
	}
	if !r.noExit {
		packet(shellIDExit, []byte{byte(r.exit)})
	}
}

func (f *fakePhoneADB) readSync(br *bufio.Reader, c net.Conn) {
	var hdr [8]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return
	}
	id := string(hdr[:4])
	n := binary.LittleEndian.Uint32(hdr[4:])
	name := make([]byte, n)
	if _, err := io.ReadFull(br, name); err != nil {
		return
	}
	if id != "SEND" {
		return
	}
	f.mu.Lock()
	early := f.syncFailEarly
	f.mu.Unlock()
	if early != "" {
		var reply [8]byte
		copy(reply[:4], "FAIL")
		binary.LittleEndian.PutUint32(reply[4:], uint32(len(early)))
		c.Write(reply[:])
		c.Write([]byte(early))
		return
	}
	var data bytes.Buffer
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		id, n = string(hdr[:4]), binary.LittleEndian.Uint32(hdr[4:])
		if id == "DONE" {
			break
		}
		if id != "DATA" {
			return
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return
		}
		data.Write(chunk)
	}
	f.mu.Lock()
	f.syncPath, f.syncData = string(name), data.Bytes()
	fail := f.syncFail
	f.mu.Unlock()
	if fail != "" {
		var reply [8]byte
		copy(reply[:4], "FAIL")
		binary.LittleEndian.PutUint32(reply[4:], uint32(len(fail)))
		c.Write(reply[:])
		c.Write([]byte(fail))
		return
	}
	c.Write([]byte("OKAY\x00\x00\x00\x00"))
}

func TestRunAndScreenshotSpeakShellV2(t *testing.T) {
	f := newFakePhoneADB(t)
	out, err := Run(context.Background(), f.path, "", "input tap 100 200")
	if err != nil || out != (Output{ExitKnown: true}) {
		t.Fatalf("run: %+v %v", out, err)
	}
	pngBytes, img, w, h, err := ScreenshotPNG(context.Background(), f.path, "")
	if err != nil || img == nil || w != 2 || h != 3 || len(pngBytes) == 0 {
		t.Fatalf("screenshot: %d×%d %v", w, h, err)
	}
	if string(pngBytes[1:4]) != "PNG" {
		t.Fatalf("not a PNG: %q", pngBytes[:4])
	}
	got := strings.Join(f.requests(), ",")
	if !strings.Contains(got, "host:features") || !strings.Contains(got, "host:transport-any") ||
		!strings.Contains(got, "shell,v2,raw:input tap 100 200") || !strings.Contains(got, "shell,v2,raw:screencap -p") {
		t.Fatalf("requests: %s", got)
	}
}

// A phone without shell_v2 (adb before Android 7) gets the legacy exec: service,
// and the result says its exit code is unknown instead of pretending success.
func TestLegacyPhoneRunsThroughExecWithoutAnExitCode(t *testing.T) {
	f := newFakePhoneADB(t)
	f.legacy = true
	out, err := Run(context.Background(), f.path, "", "input tap 100 200")
	if err != nil || out.ExitKnown || out.Failed() || out.Err("点按失败") != nil {
		t.Fatalf("legacy run: %+v %v", out, err)
	}
	if _, _, w, h, err := ScreenshotPNG(context.Background(), f.path, ""); err != nil || w != 2 || h != 3 {
		t.Fatalf("legacy screenshot: %dx%d %v", w, h, err)
	}
	if got := strings.Join(f.requests(), ","); !strings.Contains(got, "exec:input tap 100 200") || strings.Contains(got, "shell,v2") {
		t.Fatalf("requests: %s", got)
	}
}

// The exit code is the command's own: stdout, stderr and a non-zero exit stay
// separate, and Err turns them into one error that carries the phone's words.
func TestRunReturnsTheExitCodeAndStderr(t *testing.T) {
	f := newFakePhoneADB(t)
	f.script = func(command string) *phoneCmd {
		switch command {
		case "pm uninstall com.example":
			return &phoneCmd{stdout: []byte("partial\n"), stderr: []byte("Failure [DELETE_FAILED_INTERNAL_ERROR]\n"), exit: 1}
		case "exit 255":
			return &phoneCmd{exit: 255}
		}
		return nil
	}
	out, err := Run(context.Background(), f.path, "", "pm uninstall com.example")
	if err != nil {
		t.Fatal(err)
	}
	if !out.ExitKnown || out.Exit != 1 || !out.Failed() || out.Stdout != "partial\n" || out.Stderr != "Failure [DELETE_FAILED_INTERNAL_ERROR]\n" {
		t.Fatalf("output: %+v", out)
	}
	e := out.Err("卸载失败")
	if e == nil || !strings.Contains(e.Error(), "退出码 1") || !strings.Contains(e.Error(), "DELETE_FAILED_INTERNAL_ERROR") || !strings.Contains(e.Error(), "partial") {
		t.Fatalf("error: %v", e)
	}
	if out, err = Run(context.Background(), f.path, "", "exit 255"); err != nil || out.Exit != 255 || !out.Failed() {
		t.Fatalf("exit 255: %+v %v", out, err)
	}
	if ok, err := Run(context.Background(), f.path, "", "echo ready"); err != nil || ok.Failed() || ok.Err("x") != nil {
		t.Fatalf("zero exit: %+v %v", ok, err)
	}
}

// A shell v2 stream that ends without the exit packet means the command did
// not finish (the phone went away, the adb server closed the stream). It is an
// error with whatever was printed, not a success with an unknown exit code.
func TestRunWithoutAnExitPacketIsAnError(t *testing.T) {
	f := newFakePhoneADB(t)
	f.script = func(command string) *phoneCmd {
		return &phoneCmd{stdout: []byte("half"), stderr: []byte("log: working"), noExit: true}
	}
	_, err := Run(context.Background(), f.path, "", "settings put system x 1")
	if err == nil || !strings.Contains(err.Error(), "没有返回退出码") || !strings.Contains(err.Error(), "half") || !strings.Contains(err.Error(), "adb devices") {
		t.Fatalf("cut stream: %v", err)
	}
	var de *DeviceOutputError
	if !errors.As(err, &de) {
		t.Fatalf("cut stream must be a DeviceOutputError so explain keeps the output: %T", err)
	}
}

// Stdin is closed in-band, not by a half-close: the phone gets the close-stdin
// packet, and commands that read stdin (`cat`) see EOF and finish while the adb
// server is not told the stream is over.
func TestRunClosesStdinInBand(t *testing.T) {
	f := newFakePhoneADB(t)
	out, err := Run(context.Background(), f.path, "", "waitstdin")
	if err != nil || out.Stdout != "stdin closed\n" || out.Exit != 0 {
		t.Fatalf("stdin close: %+v %v", out, err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "stdin never closed") || strings.HasPrefix(r, "killed:") {
			t.Fatal(r)
		}
	}
}

// The phone's feature list picks the service; a malformed serial never reaches
// the adb server, and the empty serial uses the any-device forms.
func TestRunNegotiatesFeaturesPerSerial(t *testing.T) {
	f := newFakePhoneADB(t)
	if _, err := Run(context.Background(), f.path, "R58M123", "echo ready"); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), f.path, "a b", "echo ready"); err == nil || !strings.Contains(err.Error(), "序列号无效") {
		t.Fatalf("bad serial: %v", err)
	}
	got := strings.Join(f.requests(), ",")
	if !strings.Contains(got, "host-serial:R58M123:features,host:transport:R58M123,shell,v2,raw:echo ready") {
		t.Fatalf("requests: %s", got)
	}
	if strings.Contains(got, "a b") {
		t.Fatalf("bad serial reached the adb server: %s", got)
	}
	if _, err := Run(context.Background(), f.path, "", " \t"); err == nil || !strings.Contains(err.Error(), "命令不能为空") {
		t.Fatalf("empty command: %v", err)
	}
	if _, err := Run(context.Background(), f.path, "", strings.Repeat("a", MaxCommandBytes+1)); err == nil || !strings.Contains(err.Error(), "手机命令过长") {
		t.Fatalf("long command: %v", err)
	}
	// The longest allowed command still fits one adb request (4 hex digits).
	if _, err := Run(context.Background(), f.path, "", strings.Repeat("a", MaxCommandBytes)); err != nil {
		t.Fatalf("longest command: %v", err)
	}
}

// Frames from the phone that do not parse (not shell protocol v2) are an error,
// never silently dropped or treated as output.
func TestReadShellV2RejectsBrokenFrames(t *testing.T) {
	frame := func(id byte, data string) []byte {
		h := []byte{id, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(h[1:], uint32(len(data)))
		return append(h, data...)
	}
	cases := map[string][]byte{
		"unknown id":       frame(9, "x"),
		"huge frame":       {1, 0xff, 0xff, 0xff, 0x7f},
		"two-byte exit":    frame(shellIDExit, "ab"),
		"truncated header": {1, 1},
		"truncated body":   frame(shellIDStdout, "abcd")[:7],
	}
	for name, in := range cases {
		if _, err := readShellV2(bytes.NewReader(in), 1<<20); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A clean end after whole frames is not an error here; Run turns the missing
	// exit packet into one.
	res, err := readShellV2(bytes.NewReader(frame(shellIDStdout, "ab")), 1<<20)
	if err != nil || res.exitKnown || string(res.stdout) != "ab" {
		t.Fatalf("clean end: %+v %v", res, err)
	}
	// stdout past the limit is cut at the limit; stderr is capped separately.
	res, err = readShellV2(bytes.NewReader(append(frame(shellIDStdout, "abcdef"), frame(shellIDExit, "\x00")...)), 4)
	if err != nil || !res.tooLong || string(res.stdout) != "abcd" {
		t.Fatalf("limit: %+v %v", res, err)
	}
	long := strings.Repeat("e", maxStderrBytes+10)
	res, err = readShellV2(bytes.NewReader(append(frame(shellIDStderr, long), frame(shellIDExit, "\x01")...)), 1<<20)
	if err != nil || !res.stderrCut || len(res.stderr) != maxStderrBytes || res.exit != 1 {
		t.Fatalf("stderr cap: cut=%v len=%d exit=%d %v", res.stderrCut, len(res.stderr), res.exit, err)
	}
	if !strings.Contains(res.output().Stderr, "stderr 超过 64 KiB") {
		t.Fatalf("truncated stderr is not marked: %q", res.output().Stderr[len(res.output().Stderr)-40:])
	}
}

// proxiedADB serves the fake phone's adb server through proxyADB on a unix
// socket, the path every channel client takes to the Mac's adb server.
func proxiedADB(t *testing.T, f *fakePhoneADB) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "proxy.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				proxyADB(c, func() (io.ReadWriteCloser, error) { return net.Dial("unix", f.path) })
			}()
		}
	}()
	return socket
}

// A one-shot command that takes time on the phone (any external binary: fork,
// exec, app_process for `input`) must not be cut short by the client. The
// adb server ends the whole stream when the client half-closes, so the command
// was killed and every external command answered with zero bytes, while shell
// builtins that finish at once still printed.
func TestOneShotCommandsRunToCompletionThroughTheADBProxy(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) { oneShotCommandsRunToCompletion(t, legacy) })
	}
}

func oneShotCommandsRunToCompletion(t *testing.T, legacy bool) {
	f := newFakePhoneADB(t)
	f.legacy = legacy
	f.latency = 40 * time.Millisecond
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	f.shot = append([]byte("Warning: multiple displays found; using default display\n"), pngData.Bytes()...)
	socket := proxiedADB(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := Run(ctx, socket, "", "echo ready"); err != nil || out.Stdout != "echo" || out.ExitKnown == legacy {
		t.Fatalf("run lost its output: %+v %v", out, err)
	}
	if out, err := Run(ctx, socket, "", "date"); err != nil || out.Stdout != "echo" {
		t.Fatalf("run lost its output: %+v %v", out, err)
	}
	shot, _, width, height, err := ScreenshotPNG(ctx, socket, "")
	if err != nil || width != 2 || height != 3 || !bytes.Equal(shot, pngData.Bytes()) {
		t.Fatalf("screenshot with diagnostic prefix: %dx%d, %v", width, height, err)
	}
	if tree, err := DumpUITree(ctx, socket, "", 100); err != nil || !strings.Contains(tree, "android.widget.Button") {
		t.Fatalf("ui tree lost its output: %q %v", tree, err)
	}
	if _, err := Run(ctx, socket, "", "input tap 1 2"); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "killed:") {
			t.Fatalf("the client ended the stream before the phone finished: %s", r)
		}
	}
}

func TestRunHonoursADeviceSerial(t *testing.T) {
	f := newFakePhoneADB(t)
	if _, err := Run(context.Background(), f.path, "R58M123", "input keyevent 4"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.requests(), ","); !strings.Contains(got, "host:transport:R58M123") {
		t.Fatalf("requests: %s", got)
	}
}

func TestDumpUITreeTrimmed(t *testing.T) {
	f := newFakePhoneADB(t)
	tree, err := DumpUITree(context.Background(), f.path, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"android.widget.FrameLayout bounds=[0,0][10,20]", "android.widget.Button id=id/ok text=好 bounds=[1,2][3,4] clickable"} {
		if !strings.Contains(tree, want) {
			t.Fatalf("tree missing %q:\n%s", want, tree)
		}
	}
	if strings.Contains(tree, "<hierarchy") {
		t.Fatalf("tree was not trimmed: %s", tree)
	}
}

func TestPushFileSendsSyncFrames(t *testing.T) {
	f := newFakePhoneADB(t)
	local := filepath.Join(t.TempDir(), "app.apk")
	content := bytes.Repeat([]byte("apk"), 30000)
	if err := os.WriteFile(local, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := PushFile(context.Background(), f.path, "", local, "/data/local/tmp/app.apk"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	path, data := f.syncPath, append([]byte(nil), f.syncData...)
	f.mu.Unlock()
	if path != "/data/local/tmp/app.apk,0644" {
		t.Fatalf("remote path %q", path)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("pushed %d bytes, want %d", len(data), len(content))
	}
}

func TestInstallAPKPushesAndInstalls(t *testing.T) {
	f := newFakePhoneADB(t)
	local := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(local, []byte("apk"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := InstallAPK(context.Background(), f.path, "", local)
	if err != nil || !strings.Contains(out, "Success") {
		t.Fatalf("install: %q %v", out, err)
	}
	got := strings.Join(f.requests(), ",")
	if !strings.Contains(got, "sync:") || !strings.Contains(got, "shell,v2,raw:pm install -r '/data/local/tmp/argo-") || !strings.Contains(got, "rm -f") {
		t.Fatalf("requests: %s", got)
	}
}

func TestRunCancelled(t *testing.T) {
	f := newFakePhoneADB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, f.path, "", "input tap 1 2"); err == nil {
		t.Fatal("cancelled run succeeded")
	}
}

func TestDeviceErrorExplainsUnauthorized(t *testing.T) {
	err := DeviceError(fmt.Errorf("device unauthorized"))
	if !strings.Contains(err.Error(), "允许 USB 调试") {
		t.Fatalf("unauthorized: %v", err)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":             "''",
		"a b":          "'a b'",
		"$HOME `id`":   "'$HOME `id`'",
		"a'b":          `'a'\''b'`,
		"line1\nline2": "'line1\nline2'",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidSerial(t *testing.T) {
	for _, ok := range []string{"R58M123", "emulator-5554", "127.0.0.1:5555", "a_b.c-d:e", strings.Repeat("a", 64)} {
		if !ValidSerial(ok) {
			t.Errorf("valid serial rejected: %q", ok)
		}
	}
	for _, bad := range []string{"", "a b", "a;id", "a/b", strings.Repeat("a", 65)} {
		if ValidSerial(bad) {
			t.Errorf("invalid serial accepted: %q", bad)
		}
	}
	f := newFakePhoneADB(t)
	if _, err := DeviceStream(context.Background(), f.path, "a b", "exec:true"); err == nil || !strings.Contains(err.Error(), "序列号无效") {
		t.Fatalf("invalid serial reached the device: %v", err)
	}
}

func TestRunOutputLimit(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		f := newFakePhoneADB(t)
		f.legacy = legacy
		_, err := Run(context.Background(), f.path, "", "big")
		if err == nil || !strings.Contains(err.Error(), "超过 1024 KiB") {
			t.Fatalf("limit (legacy=%v): %v", legacy, err)
		}
	}
}

func TestScreenshotLimits(t *testing.T) {
	f := newFakePhoneADB(t)
	f.shot = bytes.Repeat([]byte("x"), MaxScreenshotPNG+1)
	if _, _, _, _, err := ScreenshotPNG(context.Background(), f.path, ""); err == nil || !strings.Contains(err.Error(), "超过 8 MiB") {
		t.Fatalf("byte limit: %v", err)
	}
	// 36 Mpx but a small file: the pixel cap must reject it before decode.
	var huge bytes.Buffer
	if err := png.Encode(&huge, image.NewGray(image.Rect(0, 0, 6000, 6000))); err != nil {
		t.Fatal(err)
	}
	if huge.Len() > MaxScreenshotPNG {
		t.Fatalf("test PNG is too large: %d", huge.Len())
	}
	f.shot = huge.Bytes()
	if _, _, _, _, err := ScreenshotPNG(context.Background(), f.path, ""); err == nil || !strings.Contains(err.Error(), "32 百万像素") {
		t.Fatalf("pixel limit: %v", err)
	}
}

func TestScreenshotNonPNGKeepsDeviceText(t *testing.T) {
	f := newFakePhoneADB(t)
	f.shot = []byte("screencap: device is locked, unlock and retry")
	_, _, _, _, err := ScreenshotPNG(context.Background(), f.path, "")
	if err == nil || !strings.Contains(err.Error(), "解锁并点亮屏幕") || !strings.Contains(err.Error(), "device is locked") {
		t.Fatalf("non-PNG: %v", err)
	}
}

// A connection that ends before screencap or uiautomator printed anything is
// not a locked screen; the message must not send the user to unlock the phone.
func TestSilentScreencapAndDumpAreReportedAsAnEndedConnection(t *testing.T) {
	// Legacy exec: has no exit code, so silence is all there is to see; with
	// shell v2 the missing exit packet says the same thing.
	for _, tc := range []struct {
		legacy     bool
		shot, dump string
	}{
		{true, "没有返回任何截图数据", "没有任何输出"},
		{false, "没有返回退出码", "没有返回退出码"},
	} {
		f := newFakePhoneADB(t)
		f.legacy = tc.legacy
		f.silent = true
		_, _, _, _, err := ScreenshotPNG(context.Background(), f.path, "")
		if err == nil || !strings.Contains(err.Error(), tc.shot) || !strings.Contains(err.Error(), "adb devices") || strings.Contains(err.Error(), "解锁") {
			t.Fatalf("silent screencap (legacy=%v): %v", tc.legacy, err)
		}
		_, err = DumpUITree(context.Background(), f.path, "", 100)
		if err == nil || !strings.Contains(err.Error(), tc.dump) || !strings.Contains(err.Error(), "adb devices") || strings.Contains(err.Error(), "解锁") {
			t.Fatalf("silent dump (legacy=%v): %v", tc.legacy, err)
		}
	}
}

// With shell v2 a screencap failure is its exit code plus stderr, and the PNG is
// stdout alone: diagnostics on stderr never reach the image, and a clean exit
// with no bytes is a different error from a dropped connection.
func TestScreencapUsesTheExitCodeAndKeepsStderrOutOfThePNG(t *testing.T) {
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 4, 5))); err != nil {
		t.Fatal(err)
	}
	f := newFakePhoneADB(t)
	f.script = func(command string) *phoneCmd {
		return &phoneCmd{stdout: pngData.Bytes(), stderr: []byte("Warning: multiple displays found\n")}
	}
	shot, _, w, h, err := ScreenshotPNG(context.Background(), f.path, "")
	if err != nil || w != 4 || h != 5 || !bytes.Equal(shot, pngData.Bytes()) {
		t.Fatalf("stderr leaked into the PNG: %dx%d %v", w, h, err)
	}

	f.script = func(command string) *phoneCmd {
		return &phoneCmd{stderr: []byte("screencap: unable to get the display (Permission denied)\n"), exit: 1}
	}
	_, _, _, _, err = ScreenshotPNG(context.Background(), f.path, "")
	if err == nil || !strings.Contains(err.Error(), "退出码 1") || !strings.Contains(err.Error(), "Permission denied") || !strings.Contains(err.Error(), "解锁并点亮屏幕") {
		t.Fatalf("failed screencap: %v", err)
	}

	f.script = func(command string) *phoneCmd { return &phoneCmd{} }
	_, _, _, _, err = ScreenshotPNG(context.Background(), f.path, "")
	if err == nil || !strings.Contains(err.Error(), "退出码 0") || strings.Contains(err.Error(), "adb devices") {
		t.Fatalf("clean exit without data: %v", err)
	}
}

func TestPushFileFailedReply(t *testing.T) {
	f := newFakePhoneADB(t)
	f.syncFail = "No space left on device"
	local := filepath.Join(t.TempDir(), "app.apk")
	// Large enough that the fake's early close makes a DATA write fail; a tiny
	// file would fit in the socket buffer and take the normal DONE path.
	if err := os.WriteFile(local, bytes.Repeat([]byte("a"), 4<<20), 0600); err != nil {
		t.Fatal(err)
	}
	err := PushFile(context.Background(), f.path, "", local, "/data/local/tmp/app.apk")
	if err == nil || !strings.Contains(err.Error(), "手机拒绝了 APK") || !strings.Contains(err.Error(), "No space left on device") {
		t.Fatalf("FAIL reply: %v", err)
	}
}

func TestInstallAPKCleansUpAfterPushFailure(t *testing.T) {
	f := newFakePhoneADB(t)
	f.syncFail = "Read-only file system"
	local := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(local, []byte("PK\x03\x04apk"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAPK(context.Background(), f.path, "", local); err == nil {
		t.Fatal("push failure was reported as success")
	}
	got := strings.Join(f.requests(), "\n")
	if !strings.Contains(got, "sync:") || !strings.Contains(got, "shell,v2,raw:rm -f") {
		t.Fatalf("partial APK was not cleaned up:\n%s", got)
	}
	if strings.Contains(got, "pm install") {
		t.Fatalf("install ran without a pushed APK:\n%s", got)
	}
}

func TestRunCancelWhileDeviceIsStuck(t *testing.T) {
	f := newFakePhoneADB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, f.path, "", "hang")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "超时") {
			t.Fatalf("stuck device: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after its deadline")
	}
	close(f.hang)
}

func TestDumpUITreeKeepsStderrAndUsesUniqueFiles(t *testing.T) {
	f := newFakePhoneADB(t)
	f.dumpFail = "ERROR: could not get idle state."
	_, err := DumpUITree(context.Background(), f.path, "", 100)
	if err == nil || !strings.Contains(err.Error(), "could not get idle state") || !strings.Contains(err.Error(), "解锁并点亮屏幕") {
		t.Fatalf("dump failure: %v", err)
	}
	f.dumpFail = ""
	if _, err := DumpUITree(context.Background(), f.path, "", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := DumpUITree(context.Background(), f.path, "", 100); err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`uiautomator dump (/data/local/tmp/argo-ui-[0-9]+\.xml)`)
	var paths []string
	for _, cmd := range f.commands() {
		if m := re.FindStringSubmatch(cmd); m != nil {
			paths = append(paths, m[1])
		}
	}
	if len(paths) != 3 {
		t.Fatalf("dump requests: %v", paths)
	}
	if paths[1] == paths[2] {
		t.Fatalf("concurrent dumps share a temporary file: %s", paths[1])
	}
	for _, cmd := range f.commands() {
		if strings.HasPrefix(cmd, "uiautomator dump") && (!strings.Contains(cmd, "2>&1") || strings.Contains(cmd, ">/dev/null") || !strings.HasSuffix(cmd, "exit $rc")) {
			t.Fatalf("dump discards stderr or the exit code of dump itself, so failures lose their reason: %s", cmd)
		}
	}
}

// The exit code of the dump command line is dump's own, not the status of the
// `rm -f` that cleans up after it. Run the real command line through a local sh
// with stand-ins for uiautomator.
func TestDumpCommandLineExitsWithDumpsStatus(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	f := newFakePhoneADB(t)
	if _, err := DumpUITree(context.Background(), f.path, "", 100); err != nil {
		t.Fatal(err)
	}
	cmds := f.commands()
	if len(cmds) != 1 {
		t.Fatalf("commands: %v", cmds)
	}
	remote := regexp.MustCompile(`/data/local/tmp/argo-ui-[0-9]+\.xml`).FindString(cmds[0])
	dir := t.TempDir()
	local := filepath.Join(dir, "dump.xml")
	line := strings.ReplaceAll(cmds[0], remote, local)
	for _, tc := range []struct {
		name, script string
		wantExit     int
		wantOut      string
	}{
		{"dump fails", "echo 'ERROR: could not get idle state.'; exit 1", 1, "could not get idle state"},
		{"dump works", "printf '<hierarchy/>' > \"$2\"; echo \"UI hierarchy dumped to: $2\"", 0, "<hierarchy/>"},
	} {
		if err := os.WriteFile(filepath.Join(dir, "uiautomator"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", line)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		out, err := cmd.Output()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != tc.wantExit || !strings.Contains(string(out), tc.wantOut) {
			t.Errorf("%s: exit %d, output %q", tc.name, code, out)
		}
		if _, err := os.Stat(local); err == nil {
			t.Errorf("%s: the temporary dump file was not removed", tc.name)
		}
	}
}

// F-P1: a cleanup failure must stay visible in the DeviceOutputError itself,
// because explain() formats that type directly.
func TestInstallAPKCleanupFailureKeepsBoth(t *testing.T) {
	f := newFakePhoneADB(t)
	f.installOut = "Failure [INSTALL_FAILED_INVALID_APK]"
	f.rmFail = "Permission denied"
	local := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(local, []byte("PK\x03\x04apk"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := InstallAPK(context.Background(), f.path, "", local)
	if err == nil {
		t.Fatal("failed install reported success")
	}
	for _, want := range []string{"安装失败", "INSTALL_FAILED_INVALID_APK", "清理手机上的临时 APK 失败", "Permission denied"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error lost %q:\n%v", want, err)
		}
	}
	var de *DeviceOutputError
	if !errors.As(err, &de) || de.Cleanup == "" {
		t.Fatalf("cleanup must live on the DeviceOutputError so explain keeps it: %T %+v", err, de)
	}
}

// F-P1: no cleanup when the push never connected to a device.
func TestInstallAPKNoCleanupWhenNotConnected(t *testing.T) {
	f := newFakePhoneADB(t)
	f.failTransport = true
	local := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(local, []byte("PK\x03\x04apk"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAPK(context.Background(), f.path, "", local); err == nil {
		t.Fatal("push without a device reported success")
	}
	// With no connection the cleanup must not even try: each attempt costs one
	// host:transport request, so the push attempt is the only one.
	transports := 0
	for _, req := range f.requests() {
		if strings.HasPrefix(req, "host:transport") {
			transports++
		}
		if strings.HasPrefix(req, "shell,v2,raw:rm ") {
			t.Fatalf("cleanup ran without a device connection: %v", f.requests())
		}
	}
	if transports != 1 {
		t.Fatalf("cleanup attempted a connection without a device: %d transport requests: %v", transports, f.requests())
	}
}

// F-P7: a FAIL sent before DONE must still reach the caller through the
// write-error path (failWrite).
func TestPushFileReadsFailBeforeDone(t *testing.T) {
	f := newFakePhoneADB(t)
	f.syncFailEarly = "Read-only file system"
	local := filepath.Join(t.TempDir(), "app.apk")
	// Large enough that the fake's early close makes a DATA write fail; a tiny
	// file would fit in the socket buffer and take the normal DONE path.
	if err := os.WriteFile(local, bytes.Repeat([]byte("a"), 4<<20), 0600); err != nil {
		t.Fatal(err)
	}
	err := PushFile(context.Background(), f.path, "", local, "/data/local/tmp/app.apk")
	if err == nil || !strings.Contains(err.Error(), "手机拒绝了 APK") || !strings.Contains(err.Error(), "Read-only file system") {
		t.Fatalf("early FAIL reply: %v", err)
	}
}
