// Package channel holds Loom's port channels on the dev machine (docs/api.md
// v1.13 正式版, v1.14): loomd listens on a private, length-bounded Unix
// socket alias (directory 0700, socket 0600, same-uid peers only) for as long
// as the channel is open, also while the
// Mac is away, and hands every accepted connection to the gateway's reverse
// stream (Reverse) to the Mac's local target. The adb channel parses the adb
// smart-socket requests and refuses host:kill; when the Mac is not there it
// answers FAIL, so adb never starts its own server on the dev machine.
// The optional 127.0.0.1 TCP listener (for tools that only speak TCP) is
// reachable by every user of the machine, so each TCP connection is checked
// too: the kernel's owner of the client socket must be loomd's uid.
// Opening and closing a channel is announced to the Mac app (Mac), which
// asks the user where needed (any TCP binding) and keeps its side open
// across sleep and network changes.
package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/acceptloop"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// Reverse opens a stream from the dev machine to the Mac's target of the
// named channel (the gateway's control {type:"open", stream, channel} and
// the Mac's attach stream). The gateway implements it.
type Reverse interface {
	OpenReverse(ctx context.Context, channel string) (io.ReadWriteCloser, error)
}

// Mac announces channels to the Mac app (ops "channel.open" with a Spec and
// "channel.close" with {name}); *mac.Hub implements it. The Mac answers an
// error when it refuses (the user said no to a TCP binding, the switch is
// off) or is not connected.
type Mac interface {
	Request(ctx context.Context, op string, args any) error
	RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error)
}

type hostEpochMac interface {
	RequestEpoch(ctx context.Context, op string, args any) (json.RawMessage, uint64, error)
	CurrentHostEpoch() (epoch uint64, connected bool)
	ActiveCallbackEpoch() uint64
}

// Channel kinds.
const (
	FromMac = "from-mac" // dev machine → Mac service (unix socket here, optional TCP)
	ToMac   = "to-mac"   // Mac → dev machine service (the Mac listens on its 127.0.0.1)
	ADB     = "adb"      // the Mac's adb server, host:kill filtered
	Phone   = "phone"    // a port on the phone, through the adb channel
)

// ADB defaults.
const (
	ADBName   = "adb"
	ADBTarget = "127.0.0.1:5037"
	ADBTCP    = 15037
)

// Limits.
var requestWait = 30 * time.Second // a var so tests can shorten a stuck handshake

// AnnounceWait is how long channel.open may wait for the user to answer a Mac
// authorization card. The live pane reuses it instead of its own 15 s.
const AnnounceWait = announceWait

const (
	maxChannels  = 32
	maxConns     = 64
	reverseWait  = 10 * time.Second
	announceWait = 2 * time.Minute // the Mac may ask the user first
)

// Spec is what a channel is; it is stored and announced to the Mac.
type Spec struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Target    string `json:"target,omitempty"`    // reverse: Mac host:port; to-mac: dev-machine host:port
	Port      int    `json:"port,omitempty"`      // to-mac: dev-machine port; phone: phone port
	Serial    string `json:"serial,omitempty"`    // phone: device serial ("" = the only device)
	TCP       int    `json:"tcp,omitempty"`       // from-mac, adb, phone: also listen on 127.0.0.1:<tcp>
	LocalPort int    `json:"localPort,omitempty"` // to-mac: Mac listener; 0 = Port, -1 = allocate on Mac
	Label     string `json:"label,omitempty"`
	autoTCP   bool   // UI request only; bind resolves it before saving or announcing the Spec.
}

// Info is a channel as `loomd channel list` shows it.
type Info struct {
	Spec
	Socket    string    `json:"socket,omitempty"`
	Created   time.Time `json:"created"`
	Conns     int       `json:"conns"`
	State     string    `json:"state"`
	BytesIn   int64     `json:"bytesIn"`  // Mac → dev machine
	BytesOut  int64     `json:"bytesOut"` // dev machine → Mac
	LastError string    `json:"lastError,omitempty"`
	Error     string    `json:"error,omitempty"` // a restored listener that could not bind
	// Refused counts the connections checkPeer turned away (BG90-02). Unlike
	// LastError, no later success or Mac report clears it.
	Refused *Refused `json:"refused,omitempty"`
}

// Refused is a channel's record of refused connections.
type Refused struct {
	Count  int       `json:"count"`
	Last   time.Time `json:"last"`
	Reason string    `json:"reason"`
	Peer   string    `json:"peer,omitempty"`
}

// Options configure a Manager.
type Options struct {
	Dir     string // default $XDG_STATE_HOME/loom/channels
	Reverse Reverse
	Mac     Mac
	// ADBVersion is the dev machine's adb client protocol version (41 for
	// "Android Debug Bridge version 1.0.41"); phone enable compares it with
	// the Mac's server.
	ADBVersion func() (int, error)
	// ADBTCP is the TCP port of phone enable --tcp (default 15037).
	ADBTCP    int
	Connected func() bool
	Probe     func(context.Context) (map[string]json.RawMessage, error)
	Listeners func() []Listener
}

type Listener struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Kind    string `json:"kind"`
}

// Manager owns the channels of one serve.
type Manager struct {
	opts Options
	uid  int

	opMu          sync.Mutex // serializes lifecycle and atomic persistence
	mu            sync.Mutex
	open          map[string]*live
	pendingUnbind []*live // revoked channels awaiting unbind under opMu
	closed        bool
	revision      uint64 // revocation invalidates pending edits and their rollback
	phoneRevision uint64
	// foreign are saved entries a newer build wrote (a kind this build does
	// not know, or past its limit): never restored, written back verbatim.
	foreign      []json.RawMessage
	foreignNames map[string]bool
}

type live struct {
	preparedTCP net.Listener // an edit reserves its new TCP port before changing the Mac

	info       Info
	ln         []net.Listener
	socketPath string      // bound unix socket path; read by unbind without mutating info.Socket
	socketInfo os.FileInfo // bound unix socket inode identity for safe unlink
	conns      map[net.Conn]struct{}
	wg         sync.WaitGroup
	stop       chan struct{}
	stopOnce   sync.Once
	unbindOnce sync.Once
	bytesIn    atomic.Int64
	bytesOut   atomic.Int64
	cancel     context.CancelFunc
	opening    bool // true only while openLocked is initially announcing a new channel
	// stateEpoch is the highest Mac host epoch that authoritatively confirmed or
	// reported l.info.State, preventing queued HostChanged(true) or late older-epoch
	// open completions from regressing state already reported by the current host.
	stateEpoch uint64
	// refusedLog is when a refusal was last logged and how many came since:
	// another user's process can retry at will, the log gets one line a minute.
	refusedLog    time.Time
	refusedSilent int
}

// refusedLogEvery bounds how often refusals of one channel are logged.
const refusedLogEvery = time.Minute

var (
	namePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	serialPatern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	errNoReverse = errors.New("远程网关未连接到 Argo 客户端")
)

func usage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

// DefaultDir is $XDG_STATE_HOME/loom/channels.
func DefaultDir() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "channels"), nil
}

// New returns a manager; Start restores the channels left open.
func New(opts Options) (*Manager, error) {
	if opts.Dir == "" {
		dir, err := DefaultDir()
		if err != nil {
			return nil, err
		}
		opts.Dir = dir
	}
	if opts.ADBTCP == 0 {
		opts.ADBTCP = ADBTCP
	}
	return &Manager{opts: opts, uid: os.Getuid(), open: map[string]*live{}}, nil
}

// SocketPath is the short private unix socket of channel name. The state
// file stays in m.opts.Dir; only the sun_path-bounded socket moves.
func (m *Manager) SocketPath(name string) (string, error) {
	return paths.EnsureSocketPath(filepath.Join(m.opts.Dir, name+".sock"))
}

func (m *Manager) stateFile() string { return filepath.Join(m.opts.Dir, "channels.json") }

// stateKind is channels.json (D68): the bare list A2 wrote, kept as
// version 0. Every build before D68 reads exactly that and exits on any other
// shape, so wrapping it would leave a rolled-back serve unable to start
// (BG53-01). New entry semantics use a new storage kind instead: older
// readers preserve unknown kinds verbatim (BG54-02).
var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "channels", Class: "channels", Label: "通道记录",
	Root: statefile.StateRoot, Glob: "channels/channels.json", Current: 0, Legacy: 0,
})

func knownKind(kind string) bool {
	switch kind {
	case FromMac, ADB, HDC, USBMux, ToMac, Phone:
		return true
	}
	return false
}

// storageKind versions only the entries that need the new fields. In 1.0.10
// a to-mac Target is invalid, and LocalPort/Label are discarded on save.
// A new kind makes that reader retain the entire entry without restoring it.
// Live Specs and Mac announcements keep their original kinds.
func storageKind(s Spec) string {
	if s.Label != "" || s.Kind == ToMac && (s.Target != "" || s.LocalPort != 0) {
		return s.Kind + "-v2"
	}
	return s.Kind
}

func liveKind(kind string) string {
	switch kind {
	case FromMac + "-v2", ToMac + "-v2", ADB + "-v2", HDC + "-v2", USBMux + "-v2", Phone + "-v2":
		return strings.TrimSuffix(kind, "-v2")
	}
	return kind
}

// loadSaved returns the channels to restore. An entry that cannot be
// restored (invalid, duplicate) is set aside on its own; an unreadable file
// is set aside whole. An entry of a kind this build does not know, or past
// its limit, was written by a newer build: it is skipped and kept in the
// file (BG54-02). All are reported, none stops loomd.
func (m *Manager) loadSaved() ([]Info, error) {
	path := m.stateFile()
	doc, err := stateKind.Load(path)
	if err != nil || doc.Data == nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(doc.Data, &items); err != nil {
		_, err = stateKind.Reject(path, doc, err)
		return nil, err
	}
	var keep []Info
	var bad, foreign []json.RawMessage
	var reasons, foreignNames []string
	names := map[string]bool{}
	for _, raw := range items {
		var info Info
		reason := ""
		err := json.Unmarshal(raw, &info)
		info.Kind = liveKind(info.Kind)
		switch {
		case err != nil:
			reason = fmt.Sprintf("不是通道记录（%v）", err)
		case !namePattern.MatchString(info.Name):
			reason = fmt.Sprintf("通道名无效 %q", info.Name)
		case names[info.Name]:
			reason = fmt.Sprintf("通道名称重复 %q", info.Name)
		case !knownKind(info.Kind) || CheckSpec(info.Spec) == nil && len(keep) >= maxChannels:
			names[info.Name] = true
			foreign = append(foreign, raw)
			foreignNames = append(foreignNames, info.Name)
			continue
		default:
			if err := CheckSpec(info.Spec); err != nil {
				reason = fmt.Sprintf("通道 %q 无效（%v）", info.Name, err)
			}
		}
		if reason == "" {
			names[info.Name] = true
			keep = append(keep, info)
			continue
		}
		bad = append(bad, raw)
		reasons = append(reasons, reason)
	}
	m.mu.Lock()
	m.foreign, m.foreignNames = foreign, map[string]bool{}
	for _, name := range foreignNames {
		m.foreignNames[name] = true
	}
	m.mu.Unlock()
	if len(foreign) > 0 {
		msg := fmt.Sprintf("通道记录里有 %d 条由更新版本的 Argo 写入的通道（%s），本版本不恢复它们，文件里原样保留", len(foreign), strings.Join(foreignNames, "、"))
		if statefile.Report(statefile.Warning{Component: stateKind.Name, Reason: "newer-entries", Message: msg}) {
			log.Print(msg)
		}
	}
	if len(bad) > 0 && !doc.ReadOnly {
		if _, err := stateKind.QuarantineItems(path, bad, strings.Join(reasons, "；")); err != nil {
			return nil, err
		}
		if err := m.write(keepSpecs(keep)); err != nil {
			return nil, err
		}
	}
	return keep, nil
}

// write saves list followed by the newer build's entries.
func (m *Manager) write(list []Info) error {
	m.mu.Lock()
	out := make([]any, 0, len(list)+len(m.foreign))
	for _, info := range list {
		info.Kind = storageKind(info.Spec)
		out = append(out, info)
	}
	for _, raw := range m.foreign {
		out = append(out, raw)
	}
	m.mu.Unlock()
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return stateKind.WriteRaw(m.stateFile(), b)
}

func keepSpecs(list []Info) []Info {
	out := make([]Info, 0, len(list))
	for _, info := range list {
		out = append(out, Info{Spec: info.Spec, Created: info.Created})
	}
	return out
}

// Start creates the private directory and listens again on every channel
// that was open when serve stopped (the Mac restores its side on its own).
func (m *Manager) Start() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.drainPendingUnbind()
	if err := paths.PrivateDir(m.opts.Dir); err != nil {
		return err
	}
	saved, err := m.loadSaved()
	if err != nil {
		return err
	}
	for _, info := range saved {
		l := &live{info: Info{Spec: info.Spec, Created: info.Created, State: "restoring"}, conns: map[net.Conn]struct{}{}, stop: make(chan struct{})}
		if err := m.bind(l); err != nil {
			l.info.Error = err.Error()
			log.Printf("channel %q: %v", info.Name, err)
		}
		m.mu.Lock()
		m.open[info.Name] = l
		m.mu.Unlock()
		m.serve(l)
	}
	return m.writeEnvironment()
}

// CheckSpec validates a channel before anything listens.
func CheckSpec(s Spec) error {
	if !utf8.ValidString(s.Label) || len(s.Label) > 160 || strings.IndexFunc(s.Label, unicode.IsControl) >= 0 {
		return usage("标签最多 160 字节，不能包含控制字符")
	}
	if s.Kind != ToMac && s.LocalPort != 0 {
		return usage("localPort 仅用于 to-mac")
	}
	if !namePattern.MatchString(s.Name) {
		return usage("通道名只能用小写字母、数字和 -（最多 32 个字符）：%q", s.Name)
	}
	if s.TCP != 0 && (s.TCP < 1024 || s.TCP > 65535) {
		return usage("TCP 端口应在 1024–65535：%d", s.TCP)
	}
	if s.autoTCP && (s.TCP != 0 || s.Kind != FromMac && s.Kind != ADB && s.Kind != HDC && s.Kind != USBMux) {
		return usage("自动分配端口只用于反向通道，不能同时指定 TCP 端口")
	}
	switch s.Kind {
	case FromMac, ADB, HDC:
		if err := CheckMacTarget(s.Target); err != nil {
			return err
		}
		if s.Port != 0 || s.Serial != "" {
			return usage("反向通道不接受 port 或 serial")
		}
		if s.Kind == ADB && s.Target != ADBTarget {
			return usage("adb 通道只连接 Mac 127.0.0.1:5037")
		}
		if s.Kind == HDC && (s.Name != HDC || s.Target != "127.0.0.1:8710") {
			return usage("hdc 通道只连接 Mac 127.0.0.1:8710")
		}
		if (s.Kind == ADB) != (s.Name == ADBName) {
			return usage("通道名 adb 只用于手机 adb 通道")
		}
	case USBMux:
		if s.Name != USBMux || s.Target != USBMuxTarget || s.Port != 0 || s.Serial != "" {
			return usage("usbmux 只连接 Mac /var/run/usbmuxd")
		}
	case ToMac:
		if s.Port < 1 || s.Port > 65535 || s.TCP != 0 || s.Serial != "" || s.LocalPort < -1 || s.LocalPort > 65535 || s.LocalPort > 0 && s.LocalPort < 1024 {
			return usage("--to-mac 需要 1–65535 的远程端口")
		}
		if s.Target != "" {
			host, port, err := net.SplitHostPort(s.Target)
			if err != nil || !validTargetHost(host) || port != strconv.Itoa(s.Port) {
				return usage("远程目标应为合法 host:port")
			}
		}
	case Phone:
		if s.Port < 1 || s.Port > 65535 || s.Target != "" {
			return usage("手机端口应在 1–65535")
		}
		if s.Serial != "" && !serialPatern.MatchString(s.Serial) {
			return usage("设备序列号无效：%q", s.Serial)
		}
	default:
		return usage("未知的通道类型 %q", s.Kind)
	}
	if (s.Name == HDC && s.Kind != HDC) || (s.Name == USBMux && s.Kind != USBMux) {
		return usage("设备桥名称为保留名称")
	}
	if s.Name == ADBName && s.Kind != ADB {
		return usage("通道名 adb 只用于手机 adb 通道")
	}
	return nil
}

// CheckMacTarget allows only the Mac's own loopback services.
func CheckMacTarget(t string) error {
	host, port, err := net.SplitHostPort(t)
	if err != nil {
		return usage("Mac 目标应为 host:port：%q", t)
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return usage("Mac 目标只能是本地回环地址（127.0.0.1、localhost、::1）：%q", t)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 || port != strconv.Itoa(p) {
		return usage("Mac 目标端口无效：%q", t)
	}
	return nil
}

// Open opens a channel: it binds the dev-machine side first (so a busy
// port fails before the Mac asks the user), then announces it to the Mac,
// and serves connections only once the Mac agreed. Opening the same spec
// again returns the open channel.
func (m *Manager) Open(ctx context.Context, s Spec) (Info, error) {
	info, _, err := m.openWithLive(ctx, s)
	return info, err
}

func (m *Manager) openWithLive(ctx context.Context, s Spec) (Info, *live, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.openLocked(ctx, s, nil, nil)
}

func (m *Manager) openLocked(ctx context.Context, s Spec, revision *editRevision, prepared net.Listener) (Info, *live, error) {
	defer func() {
		if prepared != nil {
			prepared.Close()
		}
	}()
	if err := CheckSpec(s); err != nil {
		return Info{}, nil, err
	}
	// Drain any revoked channels that deleted themselves from m.open before
	// taking m.opMu, and hold m.mu with m.pendingUnbind empty until we either
	// inspect m.open[s.Name] or reserve the new *live. This avoids an AB-BA
	// deadlock with Revoke (which waits on m.opMu) while ensuring old Unix and
	// fixed-port TCP listeners close before a replacement binds.
	for {
		m.mu.Lock()
		if len(m.pendingUnbind) > 0 {
			pending := m.pendingUnbind
			m.pendingUnbind = nil
			m.mu.Unlock()
			for _, old := range pending {
				m.unbind(old)
			}
			continue
		}
		break
	}
	if revision != nil && m.editRevoked(*revision) {
		m.mu.Unlock()
		return Info{}, nil, control.Disconnected("通道授权已撤销")
	}
	if m.closed {
		m.mu.Unlock()
		return Info{}, nil, errors.New("Argo 正在停止")
	}
	if m.foreignNames[s.Name] {
		m.mu.Unlock()
		return Info{}, nil, usage("通道名 %s 已被更新版本的 Argo 保存的通道使用，换一个名称", s.Name)
	}
	if l, ok := m.open[s.Name]; ok {
		info := m.snapshot(l)
		m.mu.Unlock()
		if s.autoTCP {
			s.TCP, s.autoTCP = info.TCP, false
		}
		if s.Kind == ToMac && s.LocalPort == -1 {
			s.LocalPort = info.LocalPort
		}
		if info.Spec == s && info.Error == "" {
			if m.opts.Connected != nil && !m.opts.Connected() {
				return Info{}, nil, control.Disconnected("通道")
			}
			if info.State != "ready" {
				if m.opts.Mac == nil {
					return Info{}, nil, control.Disconnected("通道")
				}
				reopen, cancel := context.WithTimeout(ctx, announceWait)
				defer cancel()
				revokeCtx, revokeCancel := context.WithCancel(context.Background())
				defer revokeCancel()
				stopRevoke := context.AfterFunc(revokeCtx, cancel)
				defer stopRevoke()
				m.mu.Lock()
				if m.closed {
					m.mu.Unlock()
					return Info{}, nil, errors.New("Argo 正在停止")
				}
				if m.open[s.Name] != l {
					m.mu.Unlock()
					return Info{}, nil, control.Disconnected("通道授权已撤销")
				}
				l.cancel = revokeCancel
				m.mu.Unlock()
				rollbackRevoked := func() {
					m.mu.Lock()
					revoked := !m.closed && m.open[s.Name] != l
					m.mu.Unlock()
					if revoked && m.opts.Mac != nil {
						rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
						_ = m.opts.Mac.Request(rbCtx, "channel.close", map[string]string{"name": s.Name})
						rbCancel()
					}
				}
				var (
					reopenEpoch uint64
					err         error
				)
				if em, ok := m.opts.Mac.(hostEpochMac); ok {
					_, reopenEpoch, err = em.RequestEpoch(reopen, "channel.open", s)
				} else {
					err = m.opts.Mac.Request(reopen, "channel.open", s)
				}
				if err != nil {
					m.mu.Lock()
					closed := m.closed
					revoked := !closed && (m.open[s.Name] != l || revokeCtx.Err() != nil)
					m.mu.Unlock()
					rollbackRevoked()
					if closed {
						return Info{}, nil, errors.New("Argo 正在停止")
					}
					if revoked {
						return Info{}, nil, control.Disconnected("通道授权已撤销")
					}
					return Info{}, nil, err
				}
				m.mu.Lock()
				if m.closed {
					m.mu.Unlock()
					return Info{}, nil, errors.New("Argo 正在停止")
				}
				if m.open[s.Name] != l || revokeCtx.Err() != nil {
					needClose := m.open[s.Name] != l
					m.mu.Unlock()
					if needClose && m.opts.Mac != nil {
						rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
						_ = m.opts.Mac.Request(rbCtx, "channel.close", map[string]string{"name": s.Name})
						rbCancel()
					}
					return Info{}, nil, control.Disconnected("通道授权已撤销")
				}
				m.setOpenedStateLocked(l, reopenEpoch)
				info = m.snapshot(l)
				m.mu.Unlock()
				if err := ctx.Err(); err != nil {
					return Info{}, nil, err
				}
			}
			return info, nil, nil
		}
		return Info{}, nil, usage("通道 %s 已存在（%s）；先 argo channel close %s", s.Name, describe(info.Spec), s.Name)
	}
	if len(m.open) >= maxChannels {
		m.mu.Unlock()
		return Info{}, nil, usage("最多同时开 %d 条通道", maxChannels)
	}
	l := &live{info: Info{Spec: s, Created: time.Now().UTC(), State: "opening"}, opening: true, conns: map[net.Conn]struct{}{}, stop: make(chan struct{}), preparedTCP: prepared}
	prepared = nil
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l.cancel = cancel
	m.open[s.Name] = l // reserve the name
	m.mu.Unlock()
	announced := false
	saveAttempted := false
	fail := func(err error) (Info, *live, error) {
		m.mu.Lock()
		closed := m.closed
		l.opening = false
		if m.open[s.Name] == l {
			delete(m.open, s.Name)
		}
		m.mu.Unlock()
		m.unbind(l)
		if saveAttempted {
			if cleanupErr := m.save(); cleanupErr != nil {
				log.Printf("channel %q: saving failed-open rollback: %v", s.Name, cleanupErr)
			}
		}
		if announced && !closed && m.opts.Mac != nil {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			if cleanupErr := m.opts.Mac.Request(rollback, "channel.close", map[string]string{"name": s.Name}); cleanupErr != nil {
				log.Printf("channel %q: opening rollback: %v", s.Name, cleanupErr)
			}
			cancel()
		}
		return Info{}, nil, err
	}
	if err := paths.PrivateDir(m.opts.Dir); err != nil {
		return fail(err)
	}
	if err := m.bind(l); err != nil {
		return fail(err)
	}
	s = l.info.Spec // Automatic allocation must reach the Mac as its actual bound port.
	if m.opts.Mac == nil {
		return fail(control.Disconnected("端口通道"))
	}
	actx, cancel := context.WithTimeout(ctx, announceWait)
	announced = true
	var (
		result    json.RawMessage
		openEpoch uint64
		err       error
	)
	if em, ok := m.opts.Mac.(hostEpochMac); ok {
		result, openEpoch, err = em.RequestEpoch(actx, "channel.open", s)
	} else {
		result, err = m.opts.Mac.RequestResult(actx, "channel.open", s)
	}
	cancel()
	if err != nil {
		return fail(err)
	}
	if s.Kind == ToMac && s.LocalPort != 0 {
		var allocated struct {
			LocalPort int `json:"localPort"`
		}
		if json.Unmarshal(result, &allocated) != nil || allocated.LocalPort < 1024 || allocated.LocalPort > 65535 || s.LocalPort > 0 && s.LocalPort != allocated.LocalPort {
			return fail(errors.New("Mac 未返回已分配的本地端口，请更新 Mac 客户端"))
		}
		m.mu.Lock()
		l.info.LocalPort = allocated.LocalPort
		m.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return fail(&control.Error{Msg: "通道打开已取消（权限已撤销或调用方断开）", Code: control.CodeDisconnected})
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return fail(errors.New("Argo 正在停止"))
	}
	if m.open[s.Name] != l || ctx.Err() != nil {
		m.mu.Unlock()
		return fail(&control.Error{Msg: "通道打开已取消（权限已撤销或调用方断开）", Code: control.CodeDisconnected})
	}
	l.opening = false
	m.setOpenedStateLocked(l, openEpoch)
	m.mu.Unlock()
	saveAttempted = true
	if err := m.save(); err != nil {
		return fail(err)
	}
	m.serve(l)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshot(l), l, nil
}

func (m *Manager) setOpenedStateLocked(l *live, openEpoch uint64) {
	if em, ok := m.opts.Mac.(hostEpochMac); ok {
		curEpoch, liveHost := em.CurrentHostEpoch()
		if !liveHost {
			l.stateEpoch = 0
			l.info.State = "disconnected"
			return
		}
		if curEpoch > openEpoch {
			if l.stateEpoch >= curEpoch && (l.info.State == "ready" || l.info.State == "error") {
				return
			}
			if openEpoch > l.stateEpoch {
				l.stateEpoch = openEpoch
			}
			l.info.State = "restoring"
			return
		}
	}
	l.stateEpoch = openEpoch
	l.info.State = "ready"
}

// Close ends a channel: listeners and live connections close and the
// socket is removed at once; the Mac is told when it is connected.
func (m *Manager) Close(ctx context.Context, name string) error {
	m.mu.Lock()
	pending := m.open[name]
	opening := pending != nil && pending.opening
	if pending != nil && pending.cancel != nil {
		pending.cancel()
	}
	m.mu.Unlock()
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.drainPendingUnbind()
	m.mu.Lock()
	l, ok := m.open[name]
	if ok {
		delete(m.open, name)
	}
	m.mu.Unlock()
	if !ok && !opening {
		return &control.Error{Msg: "没有这条通道：" + name, Code: control.CodeFailed, Err: errNoChannel}
	}
	if l != nil {
		m.unbind(l)
	}
	saveErr := m.save()
	if m.opts.Mac != nil {
		actx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := m.opts.Mac.Request(actx, "channel.close", map[string]string{"name": name}); err != nil {
			log.Printf("channel %q: telling the Mac: %v", name, err)
		}
		cancel()
	}
	return saveErr
}

// rollbackCreated closes a newly created channel instance on setup failure
// without affecting pre-existing or concurrently replaced channels, and skips
// local removal and Mac RPCs once shutdown has begun.
func (m *Manager) rollbackCreated(ctx context.Context, name string, created *live) bool {
	if created == nil {
		return false
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.drainPendingUnbind()
	m.mu.Lock()
	if m.closed || m.open[name] != created {
		m.mu.Unlock()
		return false
	}
	delete(m.open, name)
	m.mu.Unlock()
	m.unbind(created)
	if err := m.save(); err != nil {
		log.Printf("channel %q: saving rollback: %v", name, err)
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if !closed && m.opts.Mac != nil {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		if err := m.opts.Mac.Request(rbCtx, "channel.close", map[string]string{"name": name}); err != nil {
			log.Printf("channel %q: telling the Mac: %v", name, err)
		}
		cancel()
	}
	return true
}

// errNoChannel is Close's cause for a name that is not open.
var errNoChannel = errors.New("no such channel")

// closeIfOpen is Close for a sweep over a List snapshot (BG124-01): a channel
// another close got to first (the Mac menu at the same time, a second click,
// a phone-* forward ending on its own) is closed, not a failure.
func (m *Manager) closeIfOpen(ctx context.Context, name string) error {
	if err := m.Close(ctx, name); err != nil && !errors.Is(err, errNoChannel) {
		return err
	}
	return nil
}

// List returns the open channels by name.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.open))
	for _, l := range m.open {
		out = append(out, m.snapshot(l))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get returns one open channel.
func (m *Manager) Get(name string) (Info, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.open[name]
	if !ok {
		return Info{}, false
	}
	return m.snapshot(l), true
}

// BeginShutdown marks the manager as stopping and cancels pending open/consent
// waits without taking opMu, so callers draining control/HTTP handlers before
// Shutdown do not trigger rollback opens or close RPCs.
func (m *Manager) BeginShutdown() {
	m.mu.Lock()
	m.closed = true
	for _, l := range m.open {
		if l.cancel != nil {
			l.cancel()
		}
	}
	m.mu.Unlock()
}

// Shutdown stops listening (serve is exiting) but keeps the channels
// recorded, so the next serve listens again.
func (m *Manager) Shutdown() {
	m.BeginShutdown()
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.drainPendingUnbind()
	m.mu.Lock()
	m.closed = true
	ls := make([]*live, 0, len(m.open))
	for _, l := range m.open {
		ls = append(ls, l)
	}
	m.mu.Unlock()
	for _, l := range ls {
		m.unbind(l)
	}
	m.drainPendingUnbind()
}

// snapshot copies l's info; m.mu is held.
func (m *Manager) snapshot(l *live) Info {
	info := l.info
	if info.Refused != nil {
		r := *info.Refused
		info.Refused = &r
	}
	if info.Kind != ToMac {
		info.Conns = len(l.conns)
	}
	info.BytesIn, info.BytesOut = l.bytesIn.Load(), l.bytesOut.Load()
	if info.Error != "" {
		info.State = "error"
	} else if m.opts.Connected != nil && !m.opts.Connected() {
		info.State = "disconnected"
	} else if info.State == "" {
		info.State = "ready"
	}
	// Mac statistics and local stream cleanup can lag a disconnect event. These
	// states have no observed live connections; keep only cumulative byte totals.
	if info.State == "disconnected" || info.State == "restoring" {
		info.Conns = 0
	}
	return info
}

func (m *Manager) save() error {
	m.mu.Lock()
	list := make([]Info, 0, len(m.open))
	for _, l := range m.open {
		list = append(list, Info{Spec: l.info.Spec, Created: l.info.Created})
	}
	m.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if err := m.write(list); err != nil {
		return err
	}
	return m.writeEnvironment()
}

// drainPendingUnbind unbinds every channel removed by Revoke under m.mu before
// taking m.opMu. Callers must hold m.opMu and must not hold m.mu.
func (m *Manager) drainPendingUnbind() {
	for {
		m.mu.Lock()
		if len(m.pendingUnbind) == 0 {
			m.mu.Unlock()
			return
		}
		pending := m.pendingUnbind
		m.pendingUnbind = nil
		m.mu.Unlock()
		for _, l := range pending {
			m.unbind(l)
		}
	}
}

func removeOwnedSocket(path string, expected os.FileInfo) {
	if path == "" || expected == nil {
		return
	}
	if cur, err := os.Lstat(path); err == nil && os.SameFile(cur, expected) {
		_ = os.Remove(path)
	}
}

// bind creates the listeners of l (none for to-mac).
func (m *Manager) bind(l *live) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if liveStopped(l) {
		return &control.Error{Msg: "通道打开已取消（权限已撤销或调用方断开）", Code: control.CodeDisconnected}
	}
	s := l.info.Spec
	if s.Kind == ToMac {
		return nil
	}
	path, err := m.SocketPath(s.Name)
	if err != nil {
		return err
	}
	// A socket left by a previous serve (or squatted by a stray adb
	// server) is replaced; the directory is ours alone.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	uln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	// Unlink only our own socket inode in unbind/error cleanup so a stale
	// listener can never unlink a replacement channel's live socket by pathname.
	uln.SetUnlinkOnClose(false)
	sockInfo, err := os.Lstat(path)
	if err != nil {
		uln.Close()
		_ = os.Remove(path)
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		uln.Close()
		removeOwnedSocket(path, sockInfo)
		return err
	}
	l.ln = append(l.ln, uln)
	l.info.Socket = path
	l.socketPath = path
	l.socketInfo = sockInfo
	if s.TCP != 0 || s.autoTCP {
		tln := l.preparedTCP
		if tln == nil {
			tln, err = listenTCP(s.TCP)
		}
		if err != nil {
			uln.Close()
			removeOwnedSocket(path, sockInfo)
			l.ln = nil
			l.info.Socket = ""
			l.socketPath = ""
			l.socketInfo = nil
			return err
		}
		l.preparedTCP = nil
		l.ln = append(l.ln, tln)
		l.info.TCP = tln.Addr().(*net.TCPAddr).Port
		l.info.Spec.autoTCP = false
	}
	return nil
}

// unbind closes the listeners and every live connection, then waits.
// It is idempotent and never acquires m.opMu or mutates l.info.Socket.
func (m *Manager) unbind(l *live) {
	if l == nil {
		return
	}
	l.unbindOnce.Do(func() {
		m.mu.Lock()
		prepared := l.preparedTCP
		l.preparedTCP = nil
		lns := l.ln
		sockPath := l.socketPath
		sockInfo := l.socketInfo
		m.mu.Unlock()
		if prepared != nil {
			prepared.Close()
		}
		if l.stop != nil {
			l.stopOnce.Do(func() { close(l.stop) })
		}
		for _, ln := range lns {
			ln.Close()
		}
		m.mu.Lock()
		for c := range l.conns {
			c.Close()
		}
		m.mu.Unlock()
		l.wg.Wait()
		removeOwnedSocket(sockPath, sockInfo)
	})
}

// serve starts accepting on l's listeners.
func (m *Manager) serve(l *live) {
	for _, ln := range l.ln {
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			m.accept(l, ln)
		}()
	}
}

func (m *Manager) accept(l *live, ln net.Listener) {
	for {
		c, err := acceptloop.Next(ln, "channel "+l.info.Spec.Name)
		if err != nil {
			return
		}
		if err := checkPeer(c, m.uid); err != nil {
			// Recorded before the close: whoever sees the connection end
			// already finds the reason in the channel's state.
			m.refused(l, c, refusal(err))
			c.Close()
			continue
		}
		m.mu.Lock()
		if len(l.conns) >= maxConns {
			m.mu.Unlock()
			c.Close()
			continue
		}
		l.conns[c] = struct{}{}
		m.mu.Unlock()
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			defer func() {
				m.mu.Lock()
				delete(l.conns, c)
				m.mu.Unlock()
				c.Close()
			}()
			m.handle(l, c)
		}()
	}
}

// refused records a connection checkPeer turned away: in LastError (the
// channel's current problem), in Refused (kept until the channel closes,
// BG90-02), and in the log at most once per refusedLogEvery.
func (m *Manager) refused(l *live, c net.Conn, reason string) {
	now := time.Now()
	peer := ""
	if c.RemoteAddr() != nil && c.RemoteAddr().Network() == "tcp" {
		peer = c.RemoteAddr().String()
	}
	m.mu.Lock()
	l.info.LastError = reason
	r := l.info.Refused
	if r == nil {
		r = &Refused{}
		l.info.Refused = r
	}
	r.Count++
	r.Last, r.Reason, r.Peer = now, reason, peer
	logNow := now.Sub(l.refusedLog) >= refusedLogEvery
	silent := l.refusedSilent
	if logNow {
		l.refusedLog, l.refusedSilent = now, 0
	} else {
		l.refusedSilent++
	}
	name := l.info.Spec.Name
	m.mu.Unlock()
	if !logNow {
		return
	}
	from := peer
	if from == "" {
		from = "the unix socket"
	}
	if silent > 0 {
		log.Printf("channel %q: refused a connection from %s: %s (%d more since the last line)", name, from, reason, silent)
	} else {
		log.Printf("channel %q: refused a connection from %s: %s", name, from, reason)
	}
}

func (m *Manager) handle(l *live, c net.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-l.stop:
			cancel()
			c.Close()
		case <-ctx.Done():
		}
	}()
	m.mu.Lock()
	s := l.info.Spec
	m.mu.Unlock()
	switch s.Kind {
	case FromMac, HDC:
		if targetPort(s.Target) == 5037 {
			proxyADB(c, func() (io.ReadWriteCloser, error) { return m.reverseLive(ctx, l, s.Name) })
			return
		}
		up, err := m.reverseLive(ctx, l, s.Name)
		if err != nil {
			return
		}
		pipeContext(ctx, c, up)
	case USBMux:
		proxyUSBMux(ctx, c, func(callCtx context.Context) (io.ReadWriteCloser, error) { return m.reverseLive(callCtx, l, s.Name) }, func(callCtx context.Context, id string) error {
			if m.opts.Mac == nil {
				return control.Disconnected("配对记录授权")
			}
			return m.opts.Mac.Request(callCtx, "device.pair-record", map[string]string{"pairRecordID": id})
		})
	case ADB:
		proxyADB(c, func() (io.ReadWriteCloser, error) { return m.reverseLive(ctx, l, s.Name) })
	case Phone:
		up, err := m.phoneStream(ctx, s)
		if err != nil {
			return
		}
		pipeContext(ctx, c, &meteredStream{ReadWriteCloser: up, in: &l.bytesIn, out: &l.bytesOut})
	}
}

func liveStopped(l *live) bool {
	if l == nil || l.stop == nil {
		return false
	}
	select {
	case <-l.stop:
		return true
	default:
		return false
	}
}

func (m *Manager) reverse(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	m.mu.Lock()
	orig := m.open[name]
	m.mu.Unlock()
	return m.reverseLive(ctx, orig, name)
}

func (m *Manager) reverseLive(ctx context.Context, orig *live, name string) (io.ReadWriteCloser, error) {
	lifetime := ctx
	if m.opts.Reverse == nil {
		return nil, errNoReverse
	}
	if err := lifetime.Err(); err != nil {
		return nil, err
	}
	var (
		hasEpoch   bool
		startEpoch uint64
		startLive  bool
	)
	m.mu.Lock()
	if m.closed || liveStopped(orig) || (orig != nil && m.open[name] != nil && m.open[name] != orig) {
		m.mu.Unlock()
		return nil, context.Canceled
	}
	registered := orig != nil && m.open[name] == orig
	if em, ok := m.opts.Mac.(hostEpochMac); ok {
		startEpoch, startLive = em.CurrentHostEpoch()
		hasEpoch = true
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, reverseWait)
	defer cancel()
	up, err := m.opts.Reverse.OpenReverse(ctx, name)
	m.mu.Lock()
	sameLive := orig != nil && m.open[name] == orig
	stale := m.closed || lifetime.Err() != nil || liveStopped(orig) || (registered && !sameLive) || (m.open[name] != nil && m.open[name] != orig)
	if sameLive && !stale && !orig.opening {
		allowState := true
		var curEpoch uint64
		if hasEpoch {
			em := m.opts.Mac.(hostEpochMac)
			var curLive bool
			curEpoch, curLive = em.CurrentHostEpoch()
			allowState = startLive && curLive && curEpoch == startEpoch && orig.stateEpoch <= curEpoch
		}
		if allowState {
			if err != nil {
				orig.info.LastError = err.Error()
				orig.info.State = "error"
			} else {
				orig.info.LastError = ""
				orig.info.State = "ready"
			}
			if hasEpoch {
				orig.stateEpoch = curEpoch
			}
		}
	}
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if stale {
		up.Close()
		if lifetime.Err() != nil {
			return nil, lifetime.Err()
		}
		return nil, context.Canceled
	}
	stream := up
	if sameLive {
		stream = &meteredStream{ReadWriteCloser: up, in: &orig.bytesIn, out: &orig.bytesOut}
	}
	return &managedStream{ReadWriteCloser: stream, stop: context.AfterFunc(lifetime, func() { up.Close() })}, nil
}

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

// writerOnly / readerOnly hide ReaderFrom/WriterTo (e.g. *net.TCPConn.ReadFrom
// and *bufio.Reader.WriteTo) so io.CopyBuffer reuses copyBufPool instead of
// falling back to genericReadFrom (32 KiB alloc) or 4 KiB bufio chunks.
type writerOnly struct{ io.Writer }
type readerOnly struct{ io.Reader }

func copyPooled(dst io.Writer, src io.Reader) (int64, error) {
	bp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bp)
	return io.CopyBuffer(writerOnly{dst}, readerOnly{src}, *bp)
}

// pipe copies both ways until both directions end, then closes both.
func pipe(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	cp := func(dst, src io.ReadWriteCloser) {
		copyPooled(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}

func describe(s Spec) string {
	switch s.Kind {
	case ToMac:
		return fmt.Sprintf("Mac 127.0.0.1:%d → 远程 %s", s.MacPort(), s.Destination())
	case Phone:
		dev := s.Serial
		if dev == "" {
			dev = "手机"
		}
		return fmt.Sprintf("远程 → %s 端口 %d", dev, s.Port)
	}
	return "远程 → Mac " + s.Target
}

// TerminalEnv is what serve adds to the environment of every new terminal
// and agent: while the adb channel is open, adb on the dev machine talks to
// the Mac's adb server through it (TCP form when the TCP listener is on,
// for tools that only speak TCP). Nothing when the channel is closed, so
// adb is never pointed at a socket nobody listens on.
func (m *Manager) TerminalEnv() []string {
	var env []string
	if info, ok := m.Get(ADBName); ok && info.Error == "" {
		if info.TCP != 0 {
			p := strconv.Itoa(info.TCP)
			env = append(env, "ADB_SERVER_SOCKET=tcp:127.0.0.1:"+p, "ANDROID_ADB_SERVER_PORT="+p, "ANDROID_ADB_SERVER_HOST=127.0.0.1")
		} else {
			env = append(env, "ADB_SERVER_SOCKET=localfilesystem:"+info.Socket)
		}
	}
	if info, ok := m.Get(USBMux); ok && info.Error == "" {
		env = append(env, "USBMUXD_SOCKET_ADDRESS=UNIX:"+info.Socket)
	}
	// hdc's remote-server environment contract is unverified; expose its port
	// channel explicitly instead of inventing an environment variable.
	return env
}
