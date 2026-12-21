package channel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/control"
)

// adb smart-socket requests are a 4-digit hex length and that many bytes
// ("000chost:version"); the server answers OKAY or FAIL<len><message>.
// Host requests ("host:…", "host-serial:<s>:…", …) may follow each other on
// one connection (host:transport… switches it to a device); the first
// device request ("shell:…", "tcp:…", "sync:") turns it into a raw stream.

const maxADBRequest = 64 << 10

// ErrKill is the FAIL message for a refused kill request.
const ErrKill = "Argo 不允许经通道结束 Mac 上的 adb server（host:kill）"

// readRequest reads one smart-socket request.
func readRequest(r io.Reader) (string, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(head[:]), 16, 16)
	if err != nil {
		return "", errors.New("adb 请求长度不是十六进制")
	}
	if n > maxADBRequest {
		return "", errors.New("adb 请求过长")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func encodeRequest(s string) []byte { return []byte(fmt.Sprintf("%04x%s", len(s), s)) }

func encodeFail(msg string) []byte { return []byte(fmt.Sprintf("FAIL%04x%s", len(msg), msg)) }

// isHost reports whether req is a host request (served by the adb server
// itself rather than a device).
func isHost(req string) bool {
	return strings.HasPrefix(req, "host:") || strings.HasPrefix(req, "host-")
}

// isKill reports whether req asks the adb server to exit: host:kill with
// any of the host prefixes adb accepts. host-serial serials may contain
// colons (127.0.0.1:5555), so there a trailing ":kill" is enough; that
// also refuses a forward to a socket literally named "kill", which is fine.
func isKill(req string) bool {
	switch {
	case strings.HasPrefix(req, "host:"):
		return req[len("host:"):] == "kill"
	case strings.HasPrefix(req, "host-usb:"):
		return req[len("host-usb:"):] == "kill"
	case strings.HasPrefix(req, "host-local:"):
		return req[len("host-local:"):] == "kill"
	case strings.HasPrefix(req, "host-serial:"), strings.HasPrefix(req, "host-transport-id:"):
		return strings.HasSuffix(req, ":kill")
	}
	return false
}

// lockedWriter serialises the proxy's own FAIL replies with the server's
// bytes going to the same client.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// proxyADB serves one adb client connection. The upstream (the Mac's adb
// server) is opened after the first request arrived, so a missing Mac is
// reported to adb as FAIL instead of a refused connection.
func proxyADB(client net.Conn, open func() (io.ReadWriteCloser, error)) {
	br := bufio.NewReaderSize(client, 4096)
	out := &lockedWriter{w: client}
	client.SetReadDeadline(time.Now().Add(requestWait))
	req, err := readRequest(br)
	if err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			out.Write(encodeFail(err.Error()))
		}
		return
	}
	client.SetReadDeadline(time.Time{})
	if isKill(req) {
		out.Write(encodeFail(ErrKill))
		return
	}
	up, err := open()
	if err != nil {
		out.Write(encodeFail(adbOpenError(err)))
		return
	}
	defer up.Close()
	done := make(chan struct{})
	go func() {
		copyPooled(out, up)
		client.Close() // the server ended: so does the client
		close(done)
	}()
	for {
		if _, err := up.Write(encodeRequest(req)); err != nil {
			break
		}
		if !isHost(req) {
			// A device service: the rest is that service's raw stream.
			copyPooled(up, br)
			break
		}
		if req, err = readRequest(br); err != nil {
			break
		}
		if isKill(req) {
			out.Write(encodeFail(ErrKill))
			break
		}
	}
	if cw, ok := up.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	} else {
		up.Close()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	up.Close()
	client.Close()
	<-done
}

// adbOpenError names why the Mac side could not serve the client, so a
// missing Mac, a refused channel and a dead Mac adb server are not all
// reported as "Loom client not connected".
func adbOpenError(err error) string {
	msg := err.Error()
	switch {
	case control.ExitCode(err) == control.CodeDisconnected:
		return "Argo 客户端未连接，手机不可用：" + msg
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "context deadline exceeded"):
		return "连接 Mac 超时，手机不可用：" + msg
	case strings.Contains(msg, "连不上本地") || strings.Contains(msg, "adb server"):
		return "Mac 上的 adb server 不可用：" + msg
	case strings.Contains(msg, macNoChannel):
		return "Mac 拒绝打开手机通道：" + msg
	default:
		// Anything else (a relay that dropped, a gateway that is stopping) did
		// not refuse the phone; it must not stop the pane's automatic retries.
		return "Mac 打开手机通道失败：" + msg
	}
}

// macNoChannel is the Mac's own refusal when it has no such channel open
// (mac/Sources/LoomKit/TunnelChannels.swift).
const macNoChannel = "Mac 上没有打开通道"

// adbFailure is an explicit smart-socket FAIL, distinct from transport errors.
type adbFailure string

func (e adbFailure) Error() string { return string(e) }

// readStatus reads OKAY, or FAIL and its message as an error.
func readStatus(r io.Reader) error {
	var st [4]byte
	if _, err := io.ReadFull(r, st[:]); err != nil {
		return err
	}
	switch string(st[:]) {
	case "OKAY":
		return nil
	case "FAIL":
		msg, err := readRequest(r)
		if err != nil {
			return errors.New("adb server 返回 FAIL")
		}
		return adbFailure(msg)
	}
	return fmt.Errorf("adb server 的回复无法识别：%q", st[:])
}

// Query sends one host request over the adb socket and returns its
// length-prefixed answer.
func Query(ctx context.Context, socket, req string) (string, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return "", err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline := time.Now().Add(requestWait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	c.SetDeadline(deadline)
	if _, err := c.Write(encodeRequest(req)); err != nil {
		return "", ctxIOError(ctx, err)
	}
	br := bufio.NewReader(c)
	if err := readStatus(br); err != nil {
		return "", ctxIOError(ctx, err)
	}
	s, err := readRequest(br)
	return s, ctxIOError(ctx, err)
}

// ctxIOError names the context as the cause of an I/O error once it is done.
// The AfterFunc that closes the connection and the read deadline fire at the
// same moment; when the close wins, the read sees net.ErrClosed and the
// timeout or cancellation would otherwise be lost.
func ctxIOError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w（%v）", ctxErr, err)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
			return fmt.Errorf("%w（%v）", context.DeadlineExceeded, err)
		}
	}
	return err
}

// ServerVersion asks the adb server behind socket for host:version.
func ServerVersion(ctx context.Context, socket string) (int, error) {
	s, err := Query(ctx, socket, "host:version")
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("adb server 版本无法识别：%q", s)
	}
	return int(v), nil
}

// phoneStream connects to a port on the phone through the adb channel,
// the way adb forward does: select the device, then open tcp:<port>.
func (m *Manager) phoneStream(ctx context.Context, s Spec) (io.ReadWriteCloser, error) {
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, reverseWait)
	defer cancel()
	socketPath, err := m.SocketPath(ADBName)
	if err != nil {
		return nil, err
	}
	c, err := d.DialContext(dctx, "unix", socketPath)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	fail := func(err error) (io.ReadWriteCloser, error) {
		stop()
		c.Close()
		return nil, ctxIOError(ctx, err)
	}
	deadline := time.Now().Add(requestWait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	c.SetDeadline(deadline)
	transport := "host:transport-any"
	if s.Serial != "" {
		transport = "host:transport:" + s.Serial
	}
	br := bufio.NewReader(c)
	for _, req := range []string{transport, "tcp:" + strconv.Itoa(s.Port)} {
		if _, err := c.Write(encodeRequest(req)); err != nil {
			return fail(err)
		}
		if err := readStatus(br); err != nil {
			return fail(err)
		}
	}
	c.SetDeadline(time.Time{})
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	return &cancelConn{bufferedConn: &bufferedConn{Conn: c, r: br}, stop: stop}, nil
}

// bufferedConn reads through the bufio.Reader that may hold early bytes.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *bufferedConn) CloseWrite() error {
	if cw, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return b.Conn.Close()
}
