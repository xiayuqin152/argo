// Package gateway is loomd's only network-facing entry (docs/api.md v1.14):
// a TLS 1.3 listener with a self-signed ECDSA P-256 certificate that the Mac
// pins by fingerprint. A Mac pairs once with a one-time code printed by
// `loomd pair` and gets a device token; after that every logical stream is
// its own TLS connection that starts with one JSON header line
//
//	{"v":1,"device":"<id>","token":"<device token>","op":"<op>", …op fields}
//
// answered by one JSON line {"ok":true,…} or {"ok":false,"error","code"}.
// For http, connect, attach and control, the connection then carries the
// op's bytes. Upgrade sends its entire body before the single result line;
// a rejected header can receive an immediate error without sending a body.
//
// The loomd HTTP API stays on 127.0.0.1; the http op is a byte pipe to it.
// The Mac's local listener is 127.0.0.1:<local port>, so the requests that
// arrive keep Host 127.0.0.1:<local port> and Origin http://127.0.0.1:<local
// port>: loomd's Host (loopback) and Origin (== http://<Host>) checks pass
// unchanged and the cookie is loom_<local port>. The gateway never parses or
// rewrites HTTP, and loomd's token is still required on every request.
package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/control"
	"loom/internal/preflight"
)

// Protocol is the header version this gateway speaks.
const Protocol = 1

const (
	headerTimeout = 10 * time.Second
	maxHeader     = 64 << 10
	dialTimeout   = 10 * time.Second
)

var osHostname = os.Hostname

// Options configure a Gateway.
type Options struct {
	afterVerify      func() // test hook: runs between Verify and tagging the stream
	afterClaim       func() // test hook: runs after an attach claimed its pending entry
	beforeControlAck func() // test hook: runs after registering a control session and before writing ok/hello
	Listen           string // <host>:<port>; DefaultListen when empty
	Dir              string // cert.pem, key.pem, devices.json
	API              string // loomd's HTTP address, e.g. 127.0.0.1:3430
	Token            string // loomd's HTTP token, returned by the token op
	Version          string
	Commit           string
	Build            int      // monotonic build number, 0 for development builds
	PTYD             int      // ptyd protocol version
	Capabilities     []string // extra capabilities announced on control
	// Upgrade installs into InstallRoot/<version>-<sha8>/loomd and points
	// Link at it; Restart then runs with the new binary's path.
	InstallRoot string
	Link        string
	Restart     func(exe, confirm string)
	// Preflight (D68) admits the uploaded binary before it is installed:
	// a *preflight.Error refuses it (state it cannot read, or live
	// terminals it would strand without their confirmation code).
	Preflight func(t preflight.Target, confirm string) error
	// RolledBack lists the binaries the supervisor rolled back (IN-06); the
	// hello names them and an upgrade with one of these sha256 is refused
	// before its upload is read. nil means none.
	RolledBack func() []RolledBack
	Logf       func(format string, args ...any)
	Now        func() time.Time
	Heartbeat  time.Duration // control ping interval; 15s when zero
	// WarmIdle is how long an unused warm http stream may wait for its first
	// byte before it is closed; DefaultWarmIdle when zero.
	WarmIdle time.Duration
}

// Gateway serves the TLS entry.
type Gateway struct {
	o       Options
	ln      net.Listener
	tlsConf *tls.Config
	fp      string
	devices *Devices
	pair    pairing
	limit   *limiter
	gate    *handshakeGate
	known   knownAddrs
	refused *refusals
	drops   *disconnects
	warm    *warmGate
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu        sync.Mutex
	streams   map[*stream]struct{}
	controls  []*session
	pending   map[string]*pendingStream
	upgrading bool
}

// New loads (or creates) the certificate in o.Dir. It does not listen yet.
func New(o Options) (*Gateway, error) {
	if o.Listen == "" {
		o.Listen = DefaultListen
	}
	if o.Dir == "" || o.API == "" {
		return nil, errors.New("gateway: Dir and API are required")
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Heartbeat <= 0 {
		o.Heartbeat = 15 * time.Second
	}
	if o.WarmIdle <= 0 {
		o.WarmIdle = DefaultWarmIdle
	}
	cert, fp, err := loadOrCreateCert(o.Dir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &Gateway{
		o:  o,
		fp: fp,
		tlsConf: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
		},
		devices: newDevices(o.Dir),
		limit:   newLimiter(),
		gate:    newHandshakeGate(),
		refused: newRefusals(),
		drops:   loadDisconnects(o.Dir, o.Logf),
		warm:    newWarmGate(),
		ctx:     ctx,
		cancel:  cancel,
		streams: map[*stream]struct{}{},
		pending: map[string]*pendingStream{},
	}
	return g, nil
}

// Fingerprint is the pinned certificate fingerprint (base64url SHA-256).
func (g *Gateway) Fingerprint() string { return g.fp }

// Devices is the device table.
func (g *Gateway) Devices() *Devices { return g.devices }

// Listen binds the listen address; a port in use is an error.
func (g *Gateway) Listen() error {
	ln, err := net.Listen("tcp", g.o.Listen)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("网关端口 %s 已被占用；在 ~/.config/loom/config.json 的 gateway.listen 换一个", g.o.Listen)
		}
		return fmt.Errorf("网关监听 %s：%w", g.o.Listen, err)
	}
	g.ln = ln
	return nil
}

// Addr is the bound address (after Listen).
func (g *Gateway) Addr() net.Addr { return g.ln.Addr() }

// Start listens and serves in the background until Close.
func (g *Gateway) Start() error {
	if err := g.Listen(); err != nil {
		return err
	}
	// The devices' recent addresses are known before they reconnect, so a
	// restart (an upgrade) does not put a paired Mac among the strangers.
	if list, err := g.devices.List(); err != nil {
		g.o.Logf("gateway: reading the device table for known addresses: %v", err)
	} else {
		for _, d := range list {
			for _, a := range d.Addrs {
				g.known.add(a.Addr, d.ID, a.Last)
			}
		}
	}
	g.wg.Add(2)
	go func() {
		defer g.wg.Done()
		g.serve()
	}()
	go func() {
		defer g.wg.Done()
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-g.ctx.Done():
				return
			case <-t.C:
				now := g.o.Now()
				g.limit.prune(now)
				g.known.prune(now)
				g.flushRefusals(now, false)
				g.refused.prune(now, func(key string) bool { return g.limit.banned(key, now) })
			}
		}
	}()
	g.o.Logf("gateway: listening on %s (TLS 1.3, fingerprint %s)", g.ln.Addr(), g.fp)
	return nil
}

func (g *Gateway) serve() {
	for {
		raw, err := g.ln.Accept()
		if err != nil {
			if g.ctx.Err() != nil {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			// EMFILE and the like: back off instead of spinning.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		ip := remoteIP(raw)
		key := ipKey(ip)
		now := g.o.Now()
		known := g.known.hasKey(key, now)
		banned := g.limit.bannedKey(key, now)
		if banned && !known {
			// A banned stranger gets no TLS handshake and no header read:
			// it costs one accept and one close, and takes no pre-auth slot.
			g.refuse(ip, RefusalBanned, "banned, closed before the TLS handshake", now)
			raw.Close()
			continue
		}
		// Whatever happens next, a connection that has not authenticated
		// within headerTimeout is cut (TLS handshake included).
		raw.SetDeadline(time.Now().Add(headerTimeout))
		release, ok := g.gate.acquireKey(key, known)
		if !ok {
			// The Mac only sees a connection that closes during its TLS
			// handshake; say why here, since nothing else will.
			g.refuse(ip, RefusalBusy, fmt.Sprintf("too many unauthenticated connections (limit %d per address, %d for addresses no paired device used, %d in all)", MaxHandshakesPerIP, MaxHandshakes-ReservedHandshakes, MaxHandshakes), now)
			raw.Close()
			continue
		}
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			g.handle(raw, ip, key, banned, release)
		}()
	}
}

// Close stops listening, ends every stream and waits for the handlers.
func (g *Gateway) Close() error {
	g.cancel()
	var err error
	if g.ln != nil {
		err = g.ln.Close()
	}
	g.mu.Lock()
	for s := range g.streams {
		s.Conn.Close()
	}
	g.mu.Unlock()
	g.wg.Wait()
	g.flushRefusals(g.o.Now(), true)
	return err
}

func remoteIP(c net.Conn) string {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.IP.String()
	}
	host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	return host
}

// header is the first line of every stream. Op fields are flat.
type header struct {
	V      int    `json:"v"`
	Device string `json:"device"`
	Token  string `json:"token"`
	Op     string `json:"op"`
	// pair
	Secret string `json:"secret,omitempty"`
	Name   string `json:"name,omitempty"`
	// connect
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	// attach
	Stream string `json:"stream,omitempty"`
	// upgrade
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	// Force is what Macs before D68 send after asking about a ptyd change;
	// it is no confirmation any more (see ConfirmTerminals).
	Force bool `json:"force,omitempty"`
	// ConfirmTerminals is the code a ptyd_mismatch refusal returned: the
	// user confirmed stranding exactly the terminals it listed.
	ConfirmTerminals string `json:"confirmTerminals,omitempty"`
	// AllowDowngrade accepts a loomd whose build is lower than the running
	// one. Only a newer Mac app sets it, after the user confirms a rollback.
	AllowDowngrade bool `json:"allowDowngrade,omitempty"`
	// ReplaceCommit accepts a loomd with the same build number but another
	// commit than the running one (IN-05) when it names the running commit:
	// the user confirmed replacing exactly that build. A confirmation for a
	// commit another Mac has replaced since does not count. Without it two
	// Macs with such builds would replace each other's loomd on every
	// connection.
	ReplaceCommit string `json:"replaceCommit,omitempty"`
	// http: the stream is opened ahead of the request that will use it (see
	// pipeWarm). A gateway that does not know the field serves it as a plain
	// http stream.
	Warm bool `json:"warm,omitempty"`
}

// Error codes in {"ok":false,"code"}.
const (
	CodeBadRequest  = "bad_request"
	CodeVersion     = "version"
	CodeAuth        = "auth"
	CodeBanned      = "banned"
	CodePair        = "pair"
	CodeUnavailable = "unavailable"
	CodeUnreachable = "unreachable"
	CodeUnknown     = "unknown_stream"
	CodeBusy        = "busy"
	CodeFailed      = "failed"
	CodePTYD        = "ptyd_mismatch"
	CodeState       = "state_incompatible"
)

var headerReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, maxHeader)
	},
}

var okReplyLine = []byte("{\"ok\":true}\n")

// stream is one authenticated connection after its header.
type stream struct {
	net.Conn     // *tls.Conn
	r            *bufio.Reader
	rPooled      bool
	rmu          sync.Mutex
	directRead   atomic.Bool
	firstBuf     []byte
	g            *Gateway
	device       string
	once         sync.Once
	serverClosed bool // guarded by g.mu; revoke closes before a reader can report its cause
}

func (s *stream) releaseReaderLocked() {
	if s.r != nil {
		if s.rPooled {
			s.r.Reset(nil)
			headerReaderPool.Put(s.r)
			s.rPooled = false
		}
		s.r = nil
	}
	if len(s.firstBuf) == 0 {
		s.directRead.Store(true)
	}
}

func (s *stream) releaseReader() {
	s.rmu.Lock()
	s.releaseReaderLocked()
	s.rmu.Unlock()
}

func (s *stream) Read(p []byte) (int, error) {
	if s.directRead.Load() {
		return s.Conn.Read(p)
	}
	s.rmu.Lock()
	if len(s.firstBuf) > 0 {
		if len(p) == 0 {
			s.rmu.Unlock()
			return 0, nil
		}
		n := copy(p, s.firstBuf)
		if n >= len(s.firstBuf) {
			s.firstBuf = nil
			if s.r == nil {
				s.directRead.Store(true)
			}
		} else {
			s.firstBuf = s.firstBuf[n:]
		}
		s.rmu.Unlock()
		return n, nil
	}
	if s.r != nil {
		if s.r.Buffered() > 0 {
			if len(p) == 0 {
				s.rmu.Unlock()
				return 0, nil
			}
			n, err := s.r.Read(p)
			if s.r.Buffered() == 0 {
				// Header bytes are fully drained; return the 64 KiB bufio.Reader
				// to the pool so subsequent tunnel reads go straight from TLS.
				s.releaseReaderLocked()
			}
			s.rmu.Unlock()
			return n, err
		}
		s.releaseReaderLocked()
	} else {
		s.directRead.Store(true)
	}
	s.rmu.Unlock()
	return s.Conn.Read(p)
}

// CloseWrite sends TLS close_notify: the peer reads EOF, writing still works.
func (s *stream) CloseWrite() error { return s.Conn.(*tls.Conn).CloseWrite() }

func (s *stream) Close() error {
	s.once.Do(func() {
		s.g.mu.Lock()
		delete(s.g.streams, s)
		s.g.mu.Unlock()
		s.releaseReader()
	})
	return s.Conn.Close()
}

func (s *stream) replyOK() error {
	_, err := s.Conn.Write(okReplyLine)
	return err
}

func (s *stream) reply(v map[string]any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.Conn.Write(append(b, '\n'))
	return err
}

func (s *stream) fail(code, msg string) {
	s.reply(map[string]any{"ok": false, "code": code, "error": msg})
}

// failure counts a failed attempt against ip (it may ban the address) and
// records the refusal. Failed TLS handshakes do not come here: they are what a
// paired Mac's own flaky network produces, so handle counts them only for
// strangers and against TLSFailLimit.
func (g *Gateway) failure(ip, kind, why string) {
	now := g.o.Now()
	if g.limit.fail(ip, now) {
		g.o.Logf("gateway: %s banned for %s after repeated failures", ip, BanTime)
	}
	g.refuse(ip, kind, why, now)
}

// refuse records a refused connection. The first refusal of each kind from
// a source in RefusalLogWindow is logged in full; the others are merged into
// one summary line when the window ends.
func (g *Gateway) refuse(ip, kind, why string, now time.Time) {
	first, summary := g.refused.add(ip, kind, now, func(key string) bool { return g.limit.banned(key, now) })
	if summary != "" {
		g.o.Logf("%s", summary)
	}
	if first {
		g.o.Logf("gateway: %s refused: %s", ip, why)
	}
}

func (g *Gateway) flushRefusals(now time.Time, all bool) {
	for _, line := range g.refused.flush(now, all) {
		g.o.Logf("%s", line)
	}
}

// RefusalReport is GET /api/gateway/refusals: the recently refused sources,
// most recent first, and the limits that ban them.
type RefusalReport struct {
	Listen         string          `json:"listen"`
	Sources        []RefusalSource `json:"sources"`
	FailLimit      int             `json:"failLimit"`
	TLSFailLimit   int             `json:"tlsFailLimit"` // strangers' failed TLS handshakes
	FailWindowSecs int             `json:"failWindowSeconds"`
	BanSecs        int             `json:"banSeconds"`
}

// Refusals reports the refused sources and their bans.
func (g *Gateway) Refusals() RefusalReport {
	now := g.o.Now()
	list := g.refused.list()
	for i := range list {
		if until := g.limit.bannedUntil(list[i].Address, now); !until.IsZero() {
			list[i].Banned, list[i].BannedUntil = true, until.UTC()
		}
	}
	return RefusalReport{Listen: g.ln.Addr().String(), Sources: list, FailLimit: FailLimit, TLSFailLimit: TLSFailLimit,
		FailWindowSecs: int(FailWindow / time.Second), BanSecs: int(BanTime / time.Second)}
}

// Disconnects is the Macs' recent drops (UD-08), most recent first, and
// whether the log on disk could be read (BG380-01).
func (g *Gateway) Disconnects() DisconnectReport { return g.drops.report() }

// ErrNotBanned is returned by Unban for an address that is not banned.
var ErrNotBanned = errors.New("这个地址没有被封禁")

// Unban lifts the ban of address (an IPv4 address or an IPv6 /64 as listed
// by Refusals) and forgets its failures.
func (g *Gateway) Unban(address string) error {
	if !g.limit.unban(address, g.o.Now()) {
		return ErrNotBanned
	}
	g.o.Logf("gateway: %s unbanned by the user", ipKey(address))
	return nil
}

// handle serves one connection. A banned stranger never gets here (serve
// closes it at accept). A banned known device address is refused only as an
// anonymous source: pairing gets CodeBanned. Credentials are checked as
// always: a device that passes Verify is served, so one noisy client behind a
// shared address cannot lock the paired Mac out, and a revoked device gets
// the definite CodeAuth the Mac stops retrying on (on a banned address no
// remaining device uses, it is closed at accept until the ban ends).
func (g *Gateway) handle(raw net.Conn, ip, ipkey string, banned bool, release func()) {
	defer release()
	tc := tls.Server(raw, g.tlsConf)
	tc.SetDeadline(time.Now().Add(headerTimeout))
	ctx, cancel := context.WithTimeout(g.ctx, headerTimeout)
	err := tc.HandshakeContext(ctx)
	cancel()
	if err != nil {
		now := g.o.Now()
		if !g.known.hasKey(ipkey, now) && g.limit.failTLS(ip, now) {
			g.o.Logf("gateway: %s banned for %s after repeated failed TLS handshakes", ip, BanTime)
		}
		g.refuse(ip, RefusalTLS, "TLS handshake failed", now)
		tc.Close()
		return
	}
	br := headerReaderPool.Get().(*bufio.Reader)
	br.Reset(tc)
	s := &stream{Conn: tc, r: br, rPooled: true, g: g}
	g.mu.Lock()
	if g.ctx.Err() != nil {
		g.mu.Unlock()
		s.releaseReader()
		tc.Close()
		return
	}
	g.streams[s] = struct{}{}
	g.mu.Unlock()
	line, err := s.r.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			s.fail(CodeBadRequest, "请求头过长")
		}
		g.failure(ip, RefusalNoHeader, "no header")
		s.Close()
		return
	}
	var h header
	if err := json.Unmarshal(line, &h); err != nil {
		s.fail(CodeBadRequest, "请求头不是合法的 JSON")
		g.failure(ip, RefusalMalformed, "malformed header")
		s.Close()
		return
	}
	if s.r.Buffered() == 0 {
		s.releaseReader()
	}
	if h.V != Protocol {
		s.reply(map[string]any{"ok": false, "code": CodeVersion, "error": fmt.Sprintf("网关协议版本 %d 不支持（支持 %d）", h.V, Protocol), "versions": []int{Protocol}})
		s.Close()
		return
	}
	if h.Op == "pair" {
		if banned {
			s.fail(CodeBanned, "这个地址失败次数过多，已被暂时封禁，请稍后再试")
			s.Close()
			return
		}
		g.handlePair(s, h, ip)
		return
	}
	// Tag s.device before Verify so Revoke never misses this stream without
	// ever holding g.mu across disk I/O in devices.Verify:
	// - If Revoke walked g.streams before we set s.device, it already removed
	//   the device from devices.json before unlocking g.mu, so Verify sees it.
	// - If Revoke walks g.streams after we set s.device, it marks s.serverClosed
	//   and closes s.Conn, which we observe under g.mu below before proceeding.
	if h.Device != "" {
		g.mu.Lock()
		s.device = h.Device
		g.mu.Unlock()
	}
	dev, ok, err := g.devices.Verify(h.Device, h.Token)
	if err != nil {
		// The device table is unreadable (permissions, damaged JSON, I/O).
		// CodeAuth would make every Mac treat this as a revoked credential and
		// stop reconnecting for good; CodeFailed is a non-fatal error the Mac
		// retries, and a server-side read failure is not this address's fault,
		// so it is not counted by the failure limiter.
		s.fail(CodeFailed, "远程暂时读不了设备表，请稍后重试")
		g.o.Logf("gateway: %s reading the device table: %v", ip, err)
		s.Close()
		return
	}
	if !ok {
		s.fail(CodeAuth, "设备凭据无效或已撤销，请重新配对")
		g.failure(ip, RefusalAuth, "bad device credentials for "+strconv.Quote(h.Device))
		s.Close()
		return
	}
	if g.o.afterVerify != nil {
		g.o.afterVerify()
		_, still, verifyErr := g.devices.Verify(h.Device, h.Token)
		if verifyErr != nil {
			s.fail(CodeFailed, "远程暂时读不了设备表，请稍后重试")
			g.o.Logf("gateway: %s re-reading the device table: %v", ip, verifyErr)
			s.Close()
			return
		}
		if !still {
			s.fail(CodeAuth, "设备凭据无效或已撤销，请重新配对")
			s.Close()
			return
		}
	}
	g.mu.Lock()
	revoked := s.serverClosed
	now := g.o.Now()
	var newAddr bool
	if !revoked {
		newAddr = !g.known.hasDeviceKey(ipkey, dev.ID, now)
		g.known.addKey(ipkey, dev.ID, now)
	}
	g.mu.Unlock()
	if revoked {
		s.fail(CodeAuth, "设备凭据无效或已撤销，请重新配对")
		s.Close()
		return
	}
	if newAddr {
		g.saveAddr(dev.ID, ip)
	}
	tc.SetDeadline(time.Time{})
	release() // authenticated: no longer counts as a pending handshake
	switch h.Op {
	case "http":
		if h.Warm {
			g.pipeWarm(s)
		} else {
			g.pipeTo(s, g.o.API, "http")
		}
	case "connect":
		if !validConnectHost(h.Host) || h.Port < 1 || h.Port > 65535 {
			s.fail(CodeBadRequest, "connect 需要合法的 host 和 1–65535 的 port")
			s.Close()
			return
		}
		g.pipeTo(s, net.JoinHostPort(h.Host, strconv.Itoa(h.Port)), "connect")
	case "token":
		s.reply(map[string]any{"ok": true, "token": g.o.Token})
		s.Close()
	case "control":
		g.handleControl(s, dev)
	case "attach":
		g.handleAttach(s, h.Stream)
	case "upgrade":
		g.handleUpgrade(s, h)
	default:
		s.fail(CodeBadRequest, fmt.Sprintf("未知操作 %q（Argo 版本可能不匹配）", h.Op))
		s.Close()
	}
}

// saveAddr writes an address new to device into devices.json, so it stays
// known after a restart; control streams refresh its time (Touch).
func (g *Gateway) saveAddr(device, ip string) {
	if err := g.devices.NoteAddr(device, ip, g.o.Now()); err != nil {
		g.o.Logf("gateway: recording address %s of %s: %v", ipKey(ip), device, err)
	}
}

func (g *Gateway) handlePair(s *stream, h header, ip string) {
	defer s.Close()
	if err := g.pair.consume(h.Secret, ip, g.o.Now()); err != nil {
		s.fail(CodePair, err.Error())
		g.failure(ip, RefusalPair, "pairing: "+err.Error())
		return
	}
	dev, token, err := g.devices.Add(h.Name, g.o.Now())
	if err != nil {
		s.fail(CodeFailed, "保存设备失败："+err.Error())
		g.o.Logf("gateway: %s pairing: saving device: %v", ip, err)
		return
	}
	g.known.add(ip, dev.ID, g.o.Now())
	g.saveAddr(dev.ID, ip)
	g.o.Logf("gateway: %s paired device %s (%s)", ip, dev.ID, dev.Name)
	s.reply(map[string]any{"ok": true, "device": dev.ID, "token": token, "fingerprint": g.fp})
}

// pipeTo dials addr and copies bytes both ways until both directions end.
// "connect" is browser egress and goes through the dev-machine proxy when one
// is configured; "http" is the local API and always stays direct.
func (g *Gateway) pipeTo(s *stream, addr, op string) {
	defer s.Close()
	up, err := g.dialUpstream(addr, op)
	if err != nil {
		code := CodeUnreachable
		if op == "http" {
			code = CodeUnavailable
		}
		s.fail(code, fmt.Sprintf("连接 %s 失败：%v", addr, err))
		return
	}
	defer up.Close()
	if err := s.replyOK(); err != nil {
		return
	}
	Pipe(g.ctx, s, up)
}

func (g *Gateway) dialUpstream(addr, op string) (net.Conn, error) {
	if op == "connect" {
		return dialBrowserTarget(g.ctx, addr)
	}
	d := net.Dialer{Timeout: dialTimeout}
	ctx, cancel := context.WithTimeout(g.ctx, dialTimeout)
	defer cancel()
	return d.DialContext(ctx, "tcp", addr)
}

var pipeBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

// writerOnly / readerOnly hide net.TCPConn's ReadFrom/WriteTo so io.CopyBuffer
// actually reuses pipeBufPool instead of falling back to genericReadFrom/WriteTo
// (which allocate a fresh 32 KiB buffer per direction when the peer is TLS).
type writerOnly struct{ io.Writer }
type readerOnly struct{ io.Reader }

// Pipe copies a→b and b→a; when one side ends its direction is half-closed
// on the other side, and both are closed once both directions are done.
// A copy error ends the whole connection: a closed or failed stream cannot
// consume the other direction, which may otherwise wait on an idle upstream.
// Cancelling ctx closes both directions and waits for the copies to exit.
func Pipe(ctx context.Context, a, b net.Conn) {
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		a.Close()
		b.Close()
		close(cancelled)
	})
	defer func() {
		if !stop() {
			<-cancelled
		}
	}()
	var wg sync.WaitGroup
	wg.Add(2)
	half := func(dst, src net.Conn) {
		defer wg.Done()
		bp := pipeBufPool.Get().(*[]byte)
		_, err := io.CopyBuffer(writerOnly{dst}, readerOnly{src}, *bp)
		pipeBufPool.Put(bp)
		if err != nil {
			a.Close()
			b.Close()
			return
		}
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
	}
	go half(a, b)
	go half(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}

// PairInfo is the result of a new pairing code.
type PairInfo struct {
	Code        string    `json:"code"`
	Host        string    `json:"host"`
	Port        int       `json:"port"`
	Fingerprint string    `json:"fingerprint"`
	Expires     time.Time `json:"expires"`
}

// NewPairing issues a pairing code valid for PairTTL, replacing any earlier
// one. host overrides the advertised address.
func (g *Gateway) NewPairing(host string) (PairInfo, error) {
	if host == "" {
		host = advertisedHost(g.ln.Addr())
	}
	host, err := normalizePairingHost(host)
	if err != nil {
		return PairInfo{}, err
	}
	secret, expires, err := g.pair.issue(g.o.Now())
	if err != nil {
		return PairInfo{}, err
	}
	port := g.ln.Addr().(*net.TCPAddr).Port
	c := Code{Host: host, Port: port, Fingerprint: g.fp, Secret: secret}
	return PairInfo{Code: c.String(), Host: host, Port: port, Fingerprint: g.fp, Expires: expires}, nil
}

// Revoke removes a device and ends its open streams.
func (g *Gateway) Revoke(id string) error {
	if err := g.devices.Revoke(id); err != nil {
		return err
	}
	g.mu.Lock()
	g.known.removeDevice(id)
	for s := range g.streams {
		if s.device == id {
			s.serverClosed = true
			s.Conn.Close()
		}
	}
	g.mu.Unlock()
	g.o.Logf("gateway: revoked device %s", id)
	return nil
}

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// DeviceView is a device in `loomd devices list`.
type DeviceView struct {
	Device
	Connected bool `json:"connected"`
}

// Register adds the gateway's methods to the control socket:
// gateway.pair {host?} → PairInfo, gateway.devices → []DeviceView,
// gateway.revoke {id}.
func (g *Gateway) Register(c *control.Server) {
	c.Handle("gateway.pair", func(ctx context.Context, req control.Request) (any, error) {
		var p struct {
			Host string `json:"host"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, &control.Error{Msg: "参数不是合法的 JSON", Code: control.CodeUsage}
			}
		}
		return g.NewPairing(p.Host)
	})
	c.Handle("gateway.devices", func(ctx context.Context, req control.Request) (any, error) {
		return g.DeviceViews()
	})
	c.Handle("gateway.revoke", func(ctx context.Context, req control.Request) (any, error) {
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.ID == "" {
			return nil, &control.Error{Msg: "需要设备 id", Code: control.CodeUsage}
		}
		if err := g.Revoke(p.ID); err != nil {
			return nil, err
		}
		return map[string]string{"revoked": p.ID}, nil
	})
}

// DeviceViews shares the gateway's paired-device connection snapshot.
func (g *Gateway) DeviceViews() ([]DeviceView, error) {
	list, err := g.devices.List()
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	live := map[string]bool{}
	for _, s := range g.controls {
		live[s.dev.ID] = true
	}
	g.mu.Unlock()
	out := make([]DeviceView, len(list))
	for i, d := range list {
		out[i] = DeviceView{Device: d, Connected: live[d.ID]}
	}
	return out, nil
}
