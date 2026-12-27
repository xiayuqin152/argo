package herdrcore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/hostenv"
	"loom/internal/paths"
	"loom/internal/procid"
)

// Error is herdr-core's JSON-RPC 2.0 error, carrying its stable data.kind.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Kind    string `json:"kind,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

func (e *Error) Error() string {
	if e.Kind != "" && e.Kind != e.Message {
		return "herdr-core: " + e.Kind + ": " + e.Message
	}
	return "herdr-core: " + e.Message
}

// IsKind reports whether err is a herdr-core JSON-RPC error with Kind == kind.
func IsKind(err error, kind string) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

var (
	// ErrNoSocket indicates herdr-core's socket does not exist or refuses connections.
	ErrNoSocket = errors.New("herdr-core is not running")
	// ErrBusy indicates herdr-core accepted or stalled on its socket without answering in time.
	// Callers MUST NEVER spawn a duplicate server when ErrBusy is returned.
	ErrBusy = errors.New("herdr-core is busy")
	// ErrDisconnected indicates an established stream/connection closed cleanly or transiently.
	ErrDisconnected = errors.New("herdr-core connection closed")
)

const (
	defaultDialTimeout  = 2 * time.Second
	defaultHelloTimeout = 3 * time.Second
	defaultCallTimeout  = 5 * time.Second
	defaultListTimeout  = 3 * time.Second
	defaultRunTimeout   = 15 * time.Second
	defaultKillTimeout  = 12 * time.Second
	defaultStartTimeout = 20 * time.Second
	heartbeatGap        = 45 * time.Second
	maxPlainLine        = 64 << 20
	plainReaderBufSize  = 64 << 10
	maxPooledReqBufCap  = 64 << 10
)

var (
	requiredGenerationVal     = uint32(RequiredGeneration)
	emptyStringMap            = map[string]string{}
	hotRestartShutdownTimeout = 5 * time.Second
)

// CoreInfo identifies a herdr-core instance.
type CoreInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// LoginSession describes the OS login inherited by a core.
type LoginSession struct {
	ID   uint32 `json:"id"`
	User uint32 `json:"user"`
	GUI  *bool  `json:"gui,omitempty"`
}

// HelloParams are the parameters to the hello handshake.
type HelloParams struct {
	Framed     bool      `json:"framed,omitempty"`
	Generation *uint32   `json:"generation,omitempty"`
	Features   []string  `json:"features,omitempty"`
	Core       *CoreInfo `json:"core,omitempty"`
	CallsYou   string    `json:"calls_you,omitempty"`
}

// HelloResult is the server's response to hello.
type HelloResult struct {
	Generation              uint32        `json:"generation"`
	Version                 string        `json:"version"`
	Core                    CoreInfo      `json:"core"`
	Framed                  bool          `json:"framed"`
	Methods                 []string      `json:"methods"`
	Features                []string      `json:"features"`
	LoginSession            *LoginSession `json:"login_session,omitempty"`
	KeepsRunningAfterLogout *bool         `json:"keeps_running_after_logout,omitempty"`
	LogoutLingerUser        *string       `json:"logout_linger_user,omitempty"`
}

// HolderInfo describes one terminal holder process managed by herdr-core.
type HolderInfo struct {
	PID       uint32 `json:"pid"`
	Instance  string `json:"instance"`
	Current   bool   `json:"current"`
	Terminals uint   `json:"terminals"`
}

// StatusResult is the response of server.status.
type StatusResult struct {
	Core                    CoreInfo     `json:"core"`
	Version                 string       `json:"version"`
	PID                     uint32       `json:"pid"`
	UptimeMs                uint64       `json:"uptime_ms"`
	Holder                  *HolderInfo  `json:"holder,omitempty"`
	Holders                 []HolderInfo `json:"holders"`
	Live                    uint         `json:"live"`
	Finished                uint         `json:"finished"`
	InstalledBy             *string      `json:"installed_by,omitempty"`
	KeepsRunningAfterLogout *bool        `json:"keeps_running_after_logout,omitempty"`
	LogoutLingerUser        *string      `json:"logout_linger_user,omitempty"`
}

// StopResult is the response of server.stop and server.restart.
type StopResult struct {
	Stopped bool `json:"stopped"`
}

// Status is an OSC 7501 status record emitted by a terminal program.
type Status struct {
	App      string `json:"app,omitempty"`
	State    string `json:"state"`
	Kind     string `json:"kind,omitempty"`
	Msg      string `json:"msg,omitempty"`
	Title    string `json:"title,omitempty"`
	Progress *uint8 `json:"progress,omitempty"`
}

// Foreground describes the foreground process group leader inside a terminal.
type Foreground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// FirstMessage records whether a template launch's initial message was delivered.
type FirstMessage struct {
	Sent    bool    `json:"sent"`
	Reason  *string `json:"reason,omitempty"`
	Started *bool   `json:"started,omitempty"`
	Turn    *uint64 `json:"turn,omitempty"`
}

// InitialSize sets initial terminal dimensions on terminal.run.
type InitialSize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// Display reports viewer colors and cell dimensions for terminal queries.
type Display struct {
	FG     *string   `json:"fg,omitempty"`
	BG     *string   `json:"bg,omitempty"`
	Cursor *string   `json:"cursor,omitempty"`
	Cell   *[2]int32 `json:"cell,omitempty"`
}

// Terminal represents a live or finished terminal in herdr-core.
type Terminal struct {
	Address       string             `json:"address"`
	Name          *string            `json:"name,omitempty"`
	Labels        map[string]string  `json:"labels"`
	Argv          []string           `json:"argv"`
	Cwd           string             `json:"cwd"`
	State         string             `json:"state"` // "live" | "finished"
	PID           *int               `json:"pid,omitempty"`
	CreatedMs     int64              `json:"created_ms"`
	FinishedMs    *int64             `json:"finished_ms,omitempty"`
	ExitCode      *int               `json:"exit_code,omitempty"`
	Signal        *int               `json:"signal,omitempty"`
	Reason        *string            `json:"reason,omitempty"`
	Cols          int                `json:"cols"`
	Rows          int                `json:"rows"`
	Screen        string             `json:"screen"`
	Title         string             `json:"title"`
	Identity      string             `json:"identity"`
	Keep          bool               `json:"keep"`
	Notify        bool               `json:"notify"`
	Rm            bool               `json:"rm"`
	DieWithParent bool               `json:"die_with_parent"`
	Reported      bool               `json:"reported"`
	Turn          uint64             `json:"turn"`
	Status        *Status            `json:"status,omitempty"`
	StatusMs      *int64             `json:"status_ms,omitempty"`
	Records       map[string]*Status `json:"records,omitempty"`
	Foreground    *Foreground        `json:"foreground,omitempty"`
	Parent        *string            `json:"parent,omitempty"`
	Template      *string            `json:"template,omitempty"`
	FirstMessage  *FirstMessage      `json:"first_message,omitempty"`
	Output        *string            `json:"output,omitempty"`
}

// Remote reports whether t belongs to another machine ("machine/t7").
func (t Terminal) Remote() bool {
	return strings.Contains(t.Address, "/")
}

// RunParams are the parameters to terminal.run.
type RunParams struct {
	Argv          []string          `json:"argv,omitempty"`
	Line          string            `json:"line,omitempty"`
	Cwd           string            `json:"cwd,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Name          string            `json:"name,omitempty"`
	Keep          bool              `json:"keep,omitempty"`
	NoParent      bool              `json:"no_parent,omitempty"`
	NoNotify      bool              `json:"no_notify,omitempty"`
	OutliveParent bool              `json:"outlive_parent,omitempty"`
	Rm            bool              `json:"rm,omitempty"`
	Parent        string            `json:"parent,omitempty"`
	Caller        string            `json:"caller,omitempty"`
	On            string            `json:"on,omitempty"`
	Size          *InitialSize      `json:"size,omitempty"`
	Display       *Display          `json:"display,omitempty"`
	Wait          bool              `json:"wait,omitempty"`
	Timeout       *float64          `json:"timeout,omitempty"`
}

// Initialize Argo's unread flag at creation, before a peer can see the
// terminal. Placement cannot safely initialize it later without a label CAS.
func (p RunParams) withInitialSeen() RunParams {
	if _, set := p.Labels[LabelHerdrSeen]; !set && p.Labels["argo.owned"] == "1" {
		p.Labels = maps.Clone(p.Labels)
		p.Labels[LabelHerdrSeen] = "0"
	}
	return p
}

// ListParams are the parameters to terminal.list.
type ListParams struct {
	All    bool              `json:"all,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

// MachineView is one entry in terminal.list's machines array.
type MachineView struct {
	Name    string  `json:"name"`
	Target  string  `json:"target"`
	ID      string  `json:"id"`
	Host    string  `json:"host"`
	Version string  `json:"version"`
	State   string  `json:"state"`
	Why     *string `json:"why,omitempty"`
}

// ListResult is the response of terminal.list.
type ListResult struct {
	Terminals      []Terminal    `json:"terminals"`
	HiddenFinished uint          `json:"hidden_finished"`
	Machines       []MachineView `json:"machines"`
}

// ReadResult is the response of terminal.read.
type ReadResult struct {
	Text     string  `json:"text"`
	Complete bool    `json:"complete"`
	How      string  `json:"how"`
	Why      *string `json:"why,omitempty"`
}

// RemoveResult is the response of terminal.rm.
type RemoveResult struct {
	Removed string `json:"removed"`
}

// DocGetResult is the response of doc.get.
type DocGetResult struct {
	Value   json.RawMessage `json:"value"`
	Version uint64          `json:"version"`
}

// DocSetResult is the response of doc.set.
type DocSetResult struct {
	Version uint64 `json:"version"`
}

// AttachParams are the parameters to terminal.attach.
type AttachParams struct {
	Terminal            string   `json:"terminal"`
	Cols                uint16   `json:"cols"`
	Rows                uint16   `json:"rows"`
	History             uint     `json:"history"`           // zero requests no scrollback
	Observe             bool     `json:"observe,omitempty"` // read-only viewer, sends only CREDIT and CLOSE
	ResizeNotifications bool     `json:"resize_notifications,omitempty"`
	Resumed             bool     `json:"resumed,omitempty"`
	Display             *Display `json:"display,omitempty"`
	Caller              *string  `json:"caller,omitempty"`

	// ManualCredit disables automatic CREDIT frames on Next/Read so the caller
	// can acknowledge consumed bytes explicitly via Attachment.Credit(n).
	ManualCredit bool `json:"-"`
}

// AttachResult is the response of terminal.attach.
type AttachResult struct {
	Channel             uint32   `json:"channel"`
	Terminal            Terminal `json:"terminal"`
	ResizeNotifications bool     `json:"resize_notifications"`
	AutomaticInput      bool     `json:"automatic_input"`
}

// CloseInfo is the JSON payload sent by herdr-core in a CLOSE (kind=2) frame.
type CloseInfo struct {
	ExitCode   *int   `json:"exit_code"`
	Signal     *int   `json:"signal"`
	Reason     string `json:"reason"`
	FinishedMs *int64 `json:"finished_ms"`
}

// SubscribeParams are the parameters to events.subscribe.
type SubscribeParams struct {
	Terminal   string            `json:"terminal,omitempty"`
	ChildrenOf string            `json:"children_of,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Docs       []string          `json:"docs,omitempty"`
}

// SubscribeResult is the response of events.subscribe.
type SubscribeResult struct {
	Channel   *uint32    `json:"channel,omitempty"`
	Seq       uint64     `json:"seq"`
	Terminals []Terminal `json:"terminals"`
}

// Event is one change delivered over events.subscribe.
type Event struct {
	Seq       uint64          `json:"seq"`
	Type      string          `json:"type"`
	Terminal  string          `json:"terminal,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Terminals []Terminal      `json:"terminals,omitempty"` // populated on "missed"
}

// ClientOptions configures a plain or framed herdr-core client.
type ClientOptions struct {
	// Socket overrides ResolveSocket() when non-empty.
	Socket string
	// Owned sets whether Argo owns this socket; nil uses ResolveSocket()'s value
	// (or true when Socket was explicitly given).
	Owned *bool
	// AutoStart allows starting `<resolvedBin> server start --json` ONLY when
	// dial returns ENOENT or ECONNREFUSED. Read-only probes leave this false.
	AutoStart bool
	// Bin overrides Resolve() when auto-starting or hot-restarting.
	Bin string
	// DialTimeout bounds Unix socket connect (default 2s).
	DialTimeout time.Duration
	// HelloTimeout bounds the hello handshake once connected (default 3s).
	HelloTimeout time.Duration
	// Log receives optional diagnostic messages.
	Log func(format string, args ...any)

	// DialFunc overrides net.Dialer for unit tests (e.g. simulating stalled hello).
	DialFunc func(ctx context.Context, sock string) (net.Conn, error)
	// StartFunc overrides spawning `<bin> server start --json` in unit tests.
	StartFunc func(ctx context.Context, bin, sock string, owned bool) error
}

// Client speaks plain line-delimited JSON-RPC 2.0 to herdr-core and manages
// Busy-vs-Dead probing and safe auto-start.
type Client struct {
	Socket       string
	Owned        bool
	AutoStart    bool
	Bin          string
	DialTimeout  time.Duration
	HelloTimeout time.Duration
	Log          func(format string, args ...any)

	dialFn  func(ctx context.Context, sock string) (net.Conn, error)
	startFn func(ctx context.Context, bin, sock string, owned bool) error

	seq     atomic.Int64
	startMu sync.Mutex
}

// HasCustomDial reports whether c uses an injected test dial function.
func (c *Client) HasCustomDial() bool {
	return c != nil && c.dialFn != nil
}

// NewClient constructs a Client from opts, resolving the socket via ResolveSocket()
// when opts.Socket is empty.
func NewClient(opts ClientOptions) (*Client, error) {
	sock := strings.TrimSpace(opts.Socket)
	var owned bool
	if sock == "" {
		var err error
		sock, owned, err = ResolveSocket()
		if err != nil {
			return nil, err
		}
	} else {
		owned = true
		if opts.Owned != nil {
			owned = *opts.Owned
		}
		if owned {
			short, err := shortenOwnedSocket(sock)
			if err != nil {
				return nil, err
			}
			sock = short
		}
	}
	if opts.Owned != nil {
		owned = *opts.Owned
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	helloTimeout := opts.HelloTimeout
	if helloTimeout <= 0 {
		helloTimeout = defaultHelloTimeout
	}
	return &Client{
		Socket:       sock,
		Owned:        owned,
		AutoStart:    opts.AutoStart,
		Bin:          opts.Bin,
		DialTimeout:  dialTimeout,
		HelloTimeout: helloTimeout,
		Log:          opts.Log,
		dialFn:       opts.DialFunc,
		startFn:      opts.StartFunc,
	}, nil
}

// NewDefaultClient constructs a Client for ResolveSocket() with the given AutoStart policy.
func NewDefaultClient(autoStart bool) (*Client, error) {
	return NewClient(ClientOptions{AutoStart: autoStart})
}

func (c *Client) logf(format string, args ...any) {
	if c != nil && c.Log != nil {
		c.Log(format, args...)
	}
}

func (c *Client) rawDial(ctx context.Context) (net.Conn, error) {
	if c.Socket == "" {
		return nil, ErrNoSocket
	}
	dctx, cancel := context.WithTimeout(ctx, c.effectiveDialTimeout())
	defer cancel()
	if c.dialFn != nil {
		return c.dialFn(dctx, c.Socket)
	}
	return (&net.Dialer{}).DialContext(dctx, "unix", c.Socket)
}

func (c *Client) effectiveDialTimeout() time.Duration {
	if c.DialTimeout > 0 {
		return c.DialTimeout
	}
	return defaultDialTimeout
}

func (c *Client) effectiveHelloTimeout() time.Duration {
	if c.HelloTimeout > 0 {
		return c.HelloTimeout
	}
	return defaultHelloTimeout
}

func isDeadSocketErr(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist)
}

func isTimeoutLikeErr(parentCtx context.Context, err error) bool {
	if parentCtx != nil && parentCtx.Err() != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// dialAndHandshake dials c.Socket and sends hello (with framed=wantFramed).
//
// Busy vs Dead safety:
//   - If net.Dial succeeds on sockPath and hello times out, returns ErrBusy and
//     NEVER spawns a second server.
//   - Only when net.Dial fails with ENOENT or ECONNREFUSED AND allowAutoStart is
//     true does it auto-start `<resolvedBin> server start --json`.
func (c *Client) dialAndHandshake(ctx context.Context, wantFramed bool, allowAutoStart bool) (net.Conn, *bufio.Reader, *HelloResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	conn, err := c.rawDial(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		if !isDeadSocketErr(err) {
			if isTimeoutLikeErr(ctx, err) {
				return nil, nil, nil, fmt.Errorf("%w: dial timeout on %s: %v", ErrBusy, c.Socket, err)
			}
			return nil, nil, nil, fmt.Errorf("herdr-core dial %s: %w", c.Socket, err)
		}
		if !allowAutoStart {
			return nil, nil, nil, fmt.Errorf("%w: %v", ErrNoSocket, err)
		}
		if err := c.EnsureServer(ctx); err != nil {
			return nil, nil, nil, err
		}
		conn, err = c.rawDial(ctx)
		if err != nil {
			if isDeadSocketErr(err) {
				return nil, nil, nil, fmt.Errorf("%w: %v", ErrNoSocket, err)
			}
			if isTimeoutLikeErr(ctx, err) {
				return nil, nil, nil, fmt.Errorf("%w: dial timeout after start: %v", ErrBusy, err)
			}
			return nil, nil, nil, err
		}
	}

	br, helloRes, err := c.performHello(ctx, conn, wantFramed)
	if err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	return conn, br, helloRes, nil
}

func (c *Client) performHello(ctx context.Context, conn net.Conn, wantFramed bool) (*bufio.Reader, *HelloResult, error) {
	hctx, cancel := context.WithTimeout(ctx, c.effectiveHelloTimeout())
	defer cancel()
	done := make(chan struct{})
	stop := context.AfterFunc(hctx, func() {
		defer close(done)
		_ = conn.SetDeadline(time.Unix(1, 0))
	})
	defer func() {
		if !stop() {
			<-done
		}
		_ = conn.SetDeadline(time.Time{})
	}()

	params := HelloParams{Framed: wantFramed, Generation: &requiredGenerationVal}
	id := c.seq.Add(1)
	idStr := strconv.FormatInt(id, 10)
	if err := writePlainRequest(conn, id, "hello", params); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if isTimeoutLikeErr(ctx, err) || hctx.Err() != nil {
			return nil, nil, fmt.Errorf("%w: hello write timeout: %v", ErrBusy, err)
		}
		return nil, nil, fmt.Errorf("herdr-core hello write: %w", err)
	}

	// CRITICAL wire rule (a): keep this exact *bufio.Reader across the transition
	// to binary framed reading so any bytes read past '\n' of the hello JSON line
	// remain buffered and are read first as the initial 9-byte frame header!
	// Pool ONLY plain (!wantFramed) readers; framed connections keep a dedicated
	// unpooled reader owned by framedConn.readLoop.
	var br *bufio.Reader
	keepReader := wantFramed
	if wantFramed {
		br = bufio.NewReaderSize(conn, plainReaderBufSize)
	} else {
		br = getPlainReader(conn)
		defer func() {
			if !keepReader {
				putPlainReader(br)
			}
		}()
	}
	for {
		line, err := readPlainLine(br, maxPlainLine)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if isTimeoutLikeErr(ctx, err) || hctx.Err() != nil {
				return nil, nil, fmt.Errorf("%w: hello timed out on %s: %v", ErrBusy, c.Socket, err)
			}
			if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) {
				return nil, nil, fmt.Errorf("%w: hello %v", ErrDisconnected, err)
			}
			return nil, nil, fmt.Errorf("herdr-core hello read: %w", err)
		}
		var env rpcEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return nil, nil, fmt.Errorf("herdr-core hello decode: %w", err)
		}
		if env.Method != "" {
			continue
		}
		rawID := bytes.TrimSpace(env.ID)
		if env.Error != nil && (len(rawID) == 0 || string(rawID) == "null") {
			return nil, nil, env.decode(nil)
		}
		if string(rawID) != idStr {
			continue
		}
		var out HelloResult
		if err := env.decode(&out); err != nil {
			return nil, nil, err
		}
		// Generation 0 is a legacy hello that omits the field; any server
		// naming another generation cannot speak this protocol.
		if out.Generation > 0 && out.Generation != requiredGenerationVal {
			return nil, nil, fmt.Errorf("herdr-core protocol generation %d != %d", out.Generation, requiredGenerationVal)
		}
		if wantFramed && !out.Framed {
			return nil, nil, errors.New("herdr-core refused framed transport")
		}
		keepReader = true
		return br, &out, nil
	}
}

// Probe checks whether herdr-core is reachable via hello without auto-starting.
// Returns (*HelloResult, nil) when alive, ErrNoSocket when ENOENT/ECONNREFUSED,
// and ErrBusy when net.Dial succeeds or stalls without completing hello.
func (c *Client) Probe(ctx context.Context) (*HelloResult, error) {
	conn, br, res, err := c.dialAndHandshake(ctx, false, false)
	if err != nil {
		return nil, err
	}
	_ = conn.Close()
	putPlainReader(br)
	return res, nil
}

// EnsureServer ensures herdr-core is listening and answering hello on c.Socket,
// starting `<resolvedBin> server start --json` ONLY when ENOENT or ECONNREFUSED.
// If the socket connects yet hello times out, EnsureServer returns ErrBusy and
// never spawns a second server.
func (c *Client) EnsureServer(ctx context.Context) error {
	if _, err := c.Probe(ctx); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSocket) {
		return err
	}

	c.startMu.Lock()
	defer c.startMu.Unlock()

	if _, err := c.Probe(ctx); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSocket) {
		return err
	}

	unlock, err := c.lockSocketStart()
	if err != nil {
		return err
	}
	defer unlock()

	if _, err := c.Probe(ctx); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSocket) {
		return err
	}

	return c.spawnServer(ctx, c.Bin)
}

// StartLockPath returns the per-directory start/hot-restart lock file path for sock.
func StartLockPath(sock string) string {
	if sock == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(sock), ".argo-hc-start.lock")
}

// StartLockHeld reports whether EnsureServer or HotRestart currently holds an
// exclusive flock on StartLockPath(sock). Never creates directories or files.
func StartLockHeld(sock string) bool {
	lockPath := StartLockPath(sock)
	if lockPath == "" {
		return false
	}
	f, err := os.Open(lockPath)
	if err != nil {
		return false
	}
	defer f.Close()
	err = flockRetry(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func (c *Client) lockSocketStart() (func(), error) {
	if c.Socket == "" {
		return nil, ErrNoSocket
	}
	dir := filepath.Dir(c.Socket)
	if err := os.MkdirAll(dir, 0700); err != nil {
		// On shared /run/user/<uid>/herdr-core before first start, MkdirAll creates it;
		// if parent isn't writable yet, let herdr-core handle its own lock.
		return func() {}, nil
	}
	lockPath := StartLockPath(c.Socket)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return func() {}, nil
	}
	if err := flockRetry(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func (c *Client) spawnServer(ctx context.Context, explicitBin string) error {
	return c.spawnServerWithEnv(ctx, explicitBin, nil, false, "")
}

func (c *Client) spawnServerWithEnv(ctx context.Context, explicitBin string, preserved map[string]string, hasPreserved bool, liveSession string) error {
	bin := strings.TrimSpace(explicitBin)
	if bin == "" {
		var err error
		bin, err = Resolve()
		if err != nil {
			return err
		}
	}
	sctx, cancel := context.WithTimeout(ctx, defaultStartTimeout)
	defer cancel()

	if c.startFn != nil {
		if err := c.startFn(sctx, bin, c.Socket, c.Owned); err != nil {
			return err
		}
	} else {
		env, err := buildServerStartEnvForRestart(c.Socket, c.Owned, preserved, hasPreserved, liveSession)
		if err != nil {
			return err
		}
		if c.Owned {
			if err := os.MkdirAll(filepath.Dir(c.Socket), 0700); err != nil {
				return fmt.Errorf("prepare herdr-core socket dir: %w", err)
			}
		}
		cmd := exec.CommandContext(sctx, bin, "server", "start", "--json")
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if out, err := cmd.Output(); err != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = strings.TrimSpace(string(out))
			}
			if detail != "" {
				return fmt.Errorf("herdr-core server start (%s): %w: %s", bin, err, detail)
			}
			return fmt.Errorf("herdr-core server start (%s): %w", bin, err)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := c.Probe(sctx); err == nil {
			return nil
		} else if errors.Is(err, ErrBusy) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("herdr-core started (%s) yet did not answer hello on %s", bin, c.Socket)
		}
		select {
		case <-sctx.Done():
			return sctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// buildServerStartEnv builds the sanitized environment for `herdr-core server start --json`.
//
// Rules:
//   - Always strip HERDR_*, ORCA_*, LOOM_RUN_*, CLAUDE*, CODEX_*, and nested HC_TERMINAL_*.
//   - If owned == true: pass HC_SOCKET=<sockPath>, HC_SESSION=argo, HC_LAUNCHD_DIRECT=1 (on Darwin),
//     private XDG_CONFIG_HOME with `notes = false` in herdr-core/config.toml, and non-empty
//     XDG_RUNTIME_DIR; also strip DBUS_SESSION_BUS_ADDRESS/INVOCATION_ID so an owned/test instance
//     never registers transient units in the user's host systemd --user session.
//   - If owned == false: pass user real HOME and user env while stripping any XDG_* redirected
//     into ~/Library/Application Support/Argo/runtime/ so shared herdr-core serves both Argo and Persona.
func buildServerStartEnv(sockPath string, owned bool) ([]string, error) {
	base := os.Environ()
	filtered := make([]string, 0, len(base)+8)
	var hasPath bool
	var existingRuntimeDir string

	for _, kv := range base {
		key, val, ok := strings.Cut(kv, "=")
		if !ok || key == "" {
			continue
		}
		if shouldStripForServerStart(key, val, owned) {
			continue
		}
		if key == "PATH" && val != "" {
			hasPath = true
		}
		if key == "XDG_RUNTIME_DIR" && val != "" {
			existingRuntimeDir = val
		}
		filtered = append(filtered, kv)
	}

	if !hasPath {
		filtered = append(filtered, "PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")
	}

	if owned {
		cfgHome, stateHome, runDir, err := ensureOwnedRuntimeDirs(sockPath, existingRuntimeDir)
		if err != nil {
			return nil, err
		}
		filtered = setEnvKV(filtered, "HC_SOCKET", sockPath)
		filtered = setEnvKV(filtered, "HC_SESSION", "argo")
		filtered = setEnvKV(filtered, "XDG_CONFIG_HOME", cfgHome)
		filtered = setEnvKV(filtered, "XDG_STATE_HOME", stateHome)
		filtered = setEnvKV(filtered, "XDG_RUNTIME_DIR", runDir)
		if runtime.GOOS == "darwin" || os.Getenv("HC_LAUNCHD_DIRECT") != "" {
			filtered = setEnvKV(filtered, "HC_LAUNCHD_DIRECT", "1")
		}
		return filtered, nil
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		filtered = setEnvKV(filtered, "HOME", home)
	}
	return filtered, nil
}

func shouldStripForServerStart(key, val string, owned bool) bool {
	upper := strings.ToUpper(key)
	if upper == "CLAUDE_CONFIG_DIR" || upper == "CODEX_HOME" {
		if owned {
			return true
		}
		// A shared core serves the user's own terminals too, so keep a
		// user-level CLI config home only outside Agent/Task runs and away
		// from Argo's own isolated runtime/state/config trees.
		return !sharedServerKeepsNativeHome(val)
	}
	for _, prefix := range []string{"HERDR_", "ORCA_", "LOOM_RUN_", "CLAUDE", "CODEX_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	if upper == "NO_COLOR" || upper == "TERM" || upper == "COLORTERM" ||
		upper == "LOOM_TERMINAL_ID" || upper == "LOOM_CONTEXT" || upper == "LOOM_USER_ZDOTDIR" {
		return true
	}
	if hostenv.Inherited(key, val) || slices.Contains(hostenv.WorktreeKeys(), key) {
		return true
	}
	if upper == "HC_TERMINAL_ID" || upper == "HC_TERMINAL_SOCKET" || upper == "HC_SCOPE" || upper == "ARGO_HC_SOCKET" {
		return true
	}
	if owned {
		if upper == "HC_SOCKET" || upper == "HC_SESSION" || upper == "XDG_CONFIG_HOME" ||
			upper == "XDG_STATE_HOME" || upper == "DBUS_SESSION_BUS_ADDRESS" || upper == "INVOCATION_ID" {
			return true
		}
		return false
	}
	// Shared (!owned): strip empty HC_SOCKET and any Argo LocalRuntime XDG redirections.
	if upper == "HC_SOCKET" && strings.TrimSpace(val) == "" {
		return true
	}
	if strings.HasPrefix(upper, "XDG_") && IsArgoLocalRuntimePath(val) {
		return true
	}
	return false
}

// sharedServerKeepsNativeHome reports whether a shared (!owned) herdr-core
// may inherit a process-level native CLI config home. Agent/Task runs carry
// per-run or per-profile homes that must not leak to the global shared core,
// and Argo's own runtime/state/config trees are isolated for the same reason.
func sharedServerKeepsNativeHome(val string) bool {
	if strings.TrimSpace(val) == "" {
		return false
	}
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TASK_ID", "LOOM_RUN_DIR", "LOOM_LAUNCH_ID", "ARGO_CLI_COMMAND"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return false
		}
	}
	return !isArgoIsolatedNativeHome(val)
}

// isArgoIsolatedNativeHome reports whether p is a native CLI config home
// inside Argo's own runtime, state or config trees (for example a profile or
// run isolated home) rather than a user-level directory.
func isArgoIsolatedNativeHome(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	if IsArgoLocalRuntimePath(p) {
		return true
	}
	var roots []string
	addRoot := func(dir string) {
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		if !slices.Contains(roots, dir) {
			roots = append(roots, dir)
		}
		if canon := paths.Canonical(dir); canon != "" {
			canon = filepath.Clean(canon)
			if !slices.Contains(roots, canon) {
				roots = append(roots, canon)
			}
		}
	}
	for _, fn := range []func() (string, error){paths.StateDir, paths.ConfigDir, paths.DataDir} {
		if dir, err := fn(); err == nil && dir != "" {
			addRoot(dir)
			parent := filepath.Dir(filepath.Clean(dir))
			addRoot(filepath.Join(parent, "loom"))
			addRoot(filepath.Join(parent, "argo"))
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, rel := range []string{
			filepath.Join(home, ".local", "state", "loom"),
			filepath.Join(home, ".local", "state", "argo"),
			filepath.Join(home, ".local", "share", "loom"),
			filepath.Join(home, ".local", "share", "argo"),
			filepath.Join(home, ".config", "loom"),
			filepath.Join(home, ".config", "argo"),
			filepath.Join(home, "Library", "Application Support", "loom"),
			filepath.Join(home, "Library", "Application Support", "Argo"),
		} {
			addRoot(rel)
		}
	}
	candidates := []string{filepath.Clean(p)}
	if canon := paths.Canonical(p); canon != "" {
		canon = filepath.Clean(canon)
		if canon != candidates[0] {
			candidates = append(candidates, canon)
		}
	}
	for _, c := range candidates {
		for _, root := range roots {
			if pathWithinRoot(c, root) {
				return true
			}
		}
		if hasArgoIsolatedNativePathSegment(c) {
			return true
		}
	}
	return false
}

func pathWithinRoot(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hasArgoIsolatedNativePathSegment(path string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(path)), "/")
	for i, part := range parts {
		switch part {
		case "profiles", "runs":
			return true
		case "loom", "argo":
			if i+1 < len(parts) {
				switch parts[i+1] {
				case "profiles", "runs", "state", "config":
					return true
				}
			}
		}
	}
	return false
}

func ensureOwnedRuntimeDirs(sockPath, existingRuntimeDir string) (cfgHome, stateHome, runDir string, err error) {
	sum := sha256.Sum256([]byte(filepath.Clean(sockPath)))
	instKey := hex.EncodeToString(sum[:6])

	// Co-locate owned runtime/state dirs beside sockPath whenever possible so
	// every process targeting the same owned socket (e.g. ptyd and `argo hc restart`)
	// resolves the exact same holder state directory regardless of XDG_STATE_HOME.
	var hcState string
	sockDir := filepath.Dir(filepath.Clean(sockPath))
	coLocated := filepath.Join(sockDir, ".hc-"+instKey)
	if os.MkdirAll(sockDir, 0700) == nil && paths.PrivateDir(coLocated) == nil {
		hcState = coLocated
	} else {
		stateDir, serr := paths.StateDir()
		if serr != nil {
			return "", "", "", serr
		}
		hcBase := filepath.Join(stateDir, "herdr-core")
		if err := paths.PrivateDir(hcBase); err != nil {
			return "", "", "", err
		}
		hcState = filepath.Join(hcBase, instKey)
		if err := paths.PrivateDir(hcState); err != nil {
			return "", "", "", err
		}
	}
	_ = existingRuntimeDir
	cfgHome = filepath.Join(hcState, "xdg-config")
	stateHome = filepath.Join(hcState, "xdg-state")
	runDir = filepath.Join(hcState, "run")
	hcCfgDir := filepath.Join(cfgHome, "herdr-core")
	for _, d := range []string{cfgHome, stateHome, runDir, hcCfgDir} {
		if err := paths.PrivateDir(d); err != nil {
			return "", "", "", err
		}
	}
	cfgFile := filepath.Join(hcCfgDir, "config.toml")
	const wantCfg = "notes = false\n"
	if cur, rerr := os.ReadFile(cfgFile); rerr != nil || !strings.Contains(string(cur), "notes = false") {
		tmp := cfgFile + ".tmp." + randHex(4)
		if err := os.WriteFile(tmp, []byte(wantCfg), 0600); err != nil {
			return "", "", "", err
		}
		if err := os.Rename(tmp, cfgFile); err != nil {
			_ = os.Remove(tmp)
			return "", "", "", err
		}
	}
	return cfgHome, stateHome, runDir, nil
}

func setEnvKV(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func unsetEnvKV(env []string, key string) []string {
	prefix := key + "="
	out := env[:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// buildServerStartEnvForRestart preserves the running herdr-core daemon's
// exact XDG dirs and HC_SESSION/HC_SOCKET across a planned HotRestart so live
// holders are always adopted even when an owned socket was started externally
// outside ensureOwnedRuntimeDirs.
func buildServerStartEnvForRestart(sockPath string, owned bool, preserved map[string]string, hasPreserved bool, liveSession string) ([]string, error) {
	if !hasPreserved {
		if owned && liveSession != "" && liveSession != "argo" {
			env, err := buildServerStartEnv(sockPath, false)
			if err != nil {
				return nil, err
			}
			env = unsetEnvKV(env, "CLAUDE_CONFIG_DIR")
			env = unsetEnvKV(env, "CODEX_HOME")
			env = unsetEnvKV(env, "DBUS_SESSION_BUS_ADDRESS")
			env = unsetEnvKV(env, "INVOCATION_ID")
			env = setEnvKV(env, "HC_SOCKET", sockPath)
			env = setEnvKV(env, "HC_SESSION", liveSession)
			return env, nil
		}
		return buildServerStartEnv(sockPath, owned)
	}
	env, err := buildServerStartEnv(sockPath, false)
	if err != nil {
		return nil, err
	}
	if owned {
		env = unsetEnvKV(env, "CLAUDE_CONFIG_DIR")
		env = unsetEnvKV(env, "CODEX_HOME")
		env = unsetEnvKV(env, "DBUS_SESSION_BUS_ADDRESS")
		env = unsetEnvKV(env, "INVOCATION_ID")
	}
	keys := []string{"HOME", "HC_SOCKET", "HC_SESSION", "HC_LAUNCHD_DIRECT", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"}
	if !owned {
		keys = append(keys, "CLAUDE_CONFIG_DIR", "CODEX_HOME")
	}
	for _, key := range keys {
		if key == "CLAUDE_CONFIG_DIR" || key == "CODEX_HOME" {
			v := strings.TrimSpace(preserved[key])
			if v != "" && !isArgoIsolatedNativeHome(v) {
				env = setEnvKV(env, key, preserved[key])
			} else {
				env = unsetEnvKV(env, key)
			}
			continue
		}
		if v, ok := preserved[key]; ok && v != "" {
			env = setEnvKV(env, key, v)
		} else {
			env = unsetEnvKV(env, key)
		}
	}
	if owned {
		if v := strings.TrimSpace(preserved["HC_SOCKET"]); v == "" {
			env = setEnvKV(env, "HC_SOCKET", sockPath)
		}
		if v := strings.TrimSpace(preserved["HC_SESSION"]); v == "" && liveSession != "" && liveSession != "default" {
			env = setEnvKV(env, "HC_SESSION", liveSession)
		}
	}
	return env, nil
}

// Call executes one line-delimited JSON-RPC 2.0 request over a plain connection.
func (c *Client) Call(ctx context.Context, timeout time.Duration, method string, params, out any) error {
	return c.callWithAutoStart(ctx, timeout, c.AutoStart, method, params, out)
}

func (c *Client) callWithAutoStart(ctx context.Context, timeout time.Duration, autoStart bool, method string, params, out any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("herdr-core %s: %w", method, err)
	}
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, br, _, err := c.dialAndHandshake(cctx, false, autoStart)
	if err != nil {
		return err
	}
	defer putPlainReader(br)
	defer conn.Close()

	if method == "hello" {
		// If caller specifically requested custom hello params, send it; otherwise
		// dialAndHandshake already verified hello, yet running the explicit call
		// preserves caller-supplied HelloParams cleanly.
	}

	stop := context.AfterFunc(cctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	id := c.seq.Add(1)
	idStr := strconv.FormatInt(id, 10)
	if err := writePlainRequest(conn, id, method, params); err != nil {
		if cctx.Err() != nil {
			return fmt.Errorf("herdr-core %s: %w", method, cctx.Err())
		}
		return fmt.Errorf("herdr-core %s: %w", method, err)
	}

	for {
		line, err := readPlainLine(br, maxPlainLine)
		if err != nil {
			if cctx.Err() != nil {
				return fmt.Errorf("herdr-core %s: %w", method, cctx.Err())
			}
			return fmt.Errorf("herdr-core %s: %w", method, err)
		}
		var env rpcEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return fmt.Errorf("herdr-core %s decode: %w", method, err)
		}
		if env.Method != "" {
			continue
		}
		rawID := bytes.TrimSpace(env.ID)
		if env.Error != nil && (len(rawID) == 0 || string(rawID) == "null") {
			return env.decode(out)
		}
		if string(rawID) != idStr {
			continue
		}
		return env.decode(out)
	}
}

// Hello executes the hello RPC on a plain connection.
func (c *Client) Hello(ctx context.Context, params HelloParams) (*HelloResult, error) {
	params.Framed = false
	var out HelloResult
	if err := c.Call(ctx, defaultHelloTimeout, "hello", params, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ServerStatus calls server.status.
func (c *Client) ServerStatus(ctx context.Context) (*StatusResult, error) {
	var out StatusResult
	if err := c.Call(ctx, defaultCallTimeout, "server.status", struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ServerRestart sends server.restart (stopping the core while keeping holders
// and live terminals running for the next core to adopt). See HotRestart to
// both send server.restart and launch the replacement core immediately.
func (c *Client) ServerRestart(ctx context.Context, environment map[string]string) (*StopResult, error) {
	var out StopResult
	if err := c.Call(ctx, defaultCallTimeout, "server.restart", serverRestartParam{Environment: environment}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func sameLiveProcess(pid int, start string) bool {
	if pid <= 0 || start == "" {
		return false
	}
	info, ok := procid.StatMeta(pid)
	return ok && !info.Zombie && info.Start == start
}

// HotRestart performs a planned zero-drop restart of a running herdr-core on
// c.Socket: sends server.restart so screens/holders are preserved, then spawns
// `<bin> server start --json` to adopt all live terminals immediately.
// If herdr-core is not currently running (ErrNoSocket), HotRestart returns (false, nil).
func (c *Client) HotRestart(ctx context.Context, newBin string) (bool, error) {
	c.startMu.Lock()
	defer c.startMu.Unlock()

	if _, err := c.Probe(ctx); err != nil {
		if errors.Is(err, ErrNoSocket) {
			return false, nil
		}
		return false, err
	}

	unlock, err := c.lockSocketStart()
	if err != nil {
		return false, err
	}
	defer unlock()

	// Capture the live server's session name, PID/start identity, and XDG/HC env
	// BEFORE stopping it so the replacement core starts against the exact same
	// holder state dir and we can verify the old incarnation actually exited.
	var preservedEnv map[string]string
	var hasPreservedEnv bool
	var liveSession string
	var oldPID uint32
	var oldStart string
	var st StatusResult
	if serr := c.callWithAutoStart(ctx, defaultCallTimeout, false, "server.status", struct{}{}, &st); serr == nil {
		liveSession = strings.TrimSpace(st.Core.Name)
		oldPID = st.PID
		if oldPID > 0 {
			oldStart = procid.Start(int(oldPID))
			if oldStart != "" {
				if env, ok := procid.Env(int(oldPID), oldStart,
					"HOME", "HC_SOCKET", "HC_SESSION", "HC_LAUNCHD_DIRECT",
					"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
					"CLAUDE_CONFIG_DIR", "CODEX_HOME",
				); ok {
					preservedEnv = env
					hasPreservedEnv = true
				}
			}
		}
	}

	sameOldCore := func(pid uint32) bool {
		if oldPID == 0 || pid != oldPID {
			return false
		}
		if oldStart == "" {
			return true
		}
		return sameLiveProcess(int(pid), oldStart)
	}

	// Send server.restart without AutoStart.
	var stopOut StopResult
	if err := c.callWithAutoStart(ctx, defaultCallTimeout, false, "server.restart", struct{}{}, &stopOut); err != nil {
		if errors.Is(err, ErrNoSocket) {
			return false, nil
		}
		return false, err
	}

	// Wait for the old core to release its socket and exit before launching the
	// replacement, respecting caller cancellation and detecting external
	// supervisor auto-restart.
	shutdownTimeout := hotRestartShutdownTimeout
	waitCtx, waitCancel := context.WithTimeout(ctx, shutdownTimeout)
	defer waitCancel()

	oldStopped := false
	alreadyReplaced := false
	var pollTimer *time.Timer
	defer func() {
		if pollTimer != nil {
			pollTimer.Stop()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		_, err := c.Probe(waitCtx)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		oldAlive := sameLiveProcess(int(oldPID), oldStart)
		if errors.Is(err, ErrNoSocket) && !oldAlive {
			oldStopped = true
			break
		}
		if err == nil && oldPID > 0 && oldStart != "" && !oldAlive {
			var curSt StatusResult
			if serr := c.callWithAutoStart(waitCtx, defaultCallTimeout, false, "server.status", struct{}{}, &curSt); serr == nil {
				if curSt.PID > 0 && !sameOldCore(curSt.PID) {
					alreadyReplaced = true
					break
				}
			}
		}
		if waitCtx.Err() != nil {
			break
		}
		if pollTimer == nil {
			pollTimer = time.NewTimer(15 * time.Millisecond)
		} else {
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			pollTimer.Reset(15 * time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-waitCtx.Done():
			goto waitDone
		case <-pollTimer.C:
		}
	}
waitDone:
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !oldStopped && !alreadyReplaced {
		return false, fmt.Errorf("herdr-core did not shut down within %s after server.restart", shutdownTimeout)
	}

	if !alreadyReplaced {
		if err := c.spawnServerWithEnv(ctx, newBin, preservedEnv, hasPreservedEnv, liveSession); err != nil {
			return false, err
		}
	}

	if oldPID > 0 {
		var newSt StatusResult
		if err := c.callWithAutoStart(ctx, defaultCallTimeout, false, "server.status", struct{}{}, &newSt); err != nil {
			return false, fmt.Errorf("verify restarted herdr-core status: %w", err)
		}
		if sameOldCore(newSt.PID) {
			return false, fmt.Errorf("herdr-core restart verification failed: old daemon pid %d is still serving", oldPID)
		}
	}
	return true, nil
}

// ServerStop calls server.stop.
func (c *Client) ServerStop(ctx context.Context) (*StopResult, error) {
	var out StopResult
	if err := c.Call(ctx, defaultCallTimeout, "server.stop", struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalRun calls terminal.run.
func (c *Client) TerminalRun(ctx context.Context, params RunParams) (*Terminal, error) {
	timeout := defaultRunTimeout
	if params.Wait && params.Timeout != nil && *params.Timeout > 0 {
		timeout = time.Duration(*params.Timeout*float64(time.Second)) + 10*time.Second
	}
	var out Terminal
	if err := c.Call(ctx, timeout, "terminal.run", params.withInitialSeen(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalList calls terminal.list.
func (c *Client) TerminalList(ctx context.Context, params ListParams) (*ListResult, error) {
	var out *ListResult
	if err := c.Call(ctx, defaultListTimeout, "terminal.list", params, &out); err != nil {
		return nil, err
	}
	// Startup and shutdown use an empty list as evidence that nothing is
	// alive. Missing/null RPC results provide no such evidence.
	if out == nil {
		return nil, errors.New("herdr-core terminal.list: missing result")
	}
	return out, nil
}

// TerminalGet calls terminal.get.
func (c *Client) TerminalGet(ctx context.Context, terminal string) (*Terminal, error) {
	var out Terminal
	if err := c.Call(ctx, defaultCallTimeout, "terminal.get", terminalParam{Terminal: terminal}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalRead calls terminal.read (lines <= 0 defaults to 0 for visible screen;
// pass explicit positive lines for scrollback on finished or idle terminals).
func (c *Client) TerminalRead(ctx context.Context, terminal string, lines int) (*ReadResult, error) {
	if lines < 0 {
		lines = 0
	}
	var out ReadResult
	if err := c.Call(ctx, defaultCallTimeout, "terminal.read", terminalReadParam{Terminal: terminal, Lines: lines}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalLabel calls terminal.label.
func (c *Client) TerminalLabel(ctx context.Context, terminal string, labels map[string]string) (*Terminal, error) {
	if labels == nil {
		labels = emptyStringMap
	}
	var out Terminal
	if err := c.Call(ctx, defaultCallTimeout, "terminal.label", terminalLabelParam{Terminal: terminal, Labels: labels}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalKill calls terminal.kill.
func (c *Client) TerminalKill(ctx context.Context, terminal string) (*Terminal, error) {
	var out Terminal
	if err := c.Call(ctx, defaultKillTimeout, "terminal.kill", terminalParam{Terminal: terminal}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalRm calls terminal.rm to remove a finished terminal.
func (c *Client) TerminalRm(ctx context.Context, terminal string) (*RemoveResult, error) {
	var out RemoveResult
	if err := c.Call(ctx, defaultCallTimeout, "terminal.rm", terminalParam{Terminal: terminal}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DocGet calls doc.get.
func (c *Client) DocGet(ctx context.Context, name string) (*DocGetResult, error) {
	var out DocGetResult
	if err := c.Call(ctx, defaultListTimeout, "doc.get", docGetParam{Name: name}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DocSet calls doc.set with optimistic concurrency control at version.
func (c *Client) DocSet(ctx context.Context, name string, value any, version uint64) (*DocSetResult, error) {
	var out DocSetResult
	if err := c.Call(ctx, defaultCallTimeout, "doc.set", docSetParam{Name: name, Value: value, Version: version}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Subscribe opens a plain events.subscribe stream, invokes onReady with the
// initial snapshot once subscribed, and calls onEvent for every event until ctx
// is canceled or the connection closes.
func (c *Client) Subscribe(ctx context.Context, params SubscribeParams, onReady func(SubscribeResult), onEvent func(Event)) error {
	conn, br, _, err := c.dialAndHandshake(ctx, false, c.AutoStart)
	if err != nil {
		return err
	}
	defer putPlainReader(br)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	_ = conn.SetDeadline(time.Now().Add(defaultCallTimeout))
	id := c.seq.Add(1)
	idStr := strconv.FormatInt(id, 10)
	if err := writePlainRequest(conn, id, "events.subscribe", params); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("herdr-core events.subscribe: %w", err)
	}

	live := false
	var lastDeadlineRefresh time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := readPlainLine(br, maxPlainLine)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("%w: %v", ErrDisconnected, err)
			}
			return fmt.Errorf("herdr-core events: %w", err)
		}
		var env rpcEnvelope
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if !live {
			if env.Method != "" {
				continue
			}
			rawID := bytes.TrimSpace(env.ID)
			if env.Error != nil && (len(rawID) == 0 || string(rawID) == "null") {
				return env.decode(nil)
			}
			if string(rawID) != idStr {
				continue
			}
			var sub SubscribeResult
			if err := env.decode(&sub); err != nil {
				return err
			}
			_ = conn.SetWriteDeadline(time.Time{})
			now := time.Now()
			_ = conn.SetReadDeadline(now.Add(heartbeatGap))
			lastDeadlineRefresh = now
			live = true
			if onReady != nil {
				onReady(sub)
			}
			continue
		}
		if now := time.Now(); now.Sub(lastDeadlineRefresh) >= time.Second {
			_ = conn.SetReadDeadline(now.Add(heartbeatGap))
			lastDeadlineRefresh = now
		}
		if onEvent != nil {
			if ev, ok := decodeNotificationEvent(env); ok {
				onEvent(ev)
			}
		}
	}
}

func decodeNotificationEvent(env rpcEnvelope) (Event, bool) {
	switch env.Method {
	case "event":
		var ev Event
		if json.Unmarshal(env.Params, &ev) == nil {
			return ev, true
		}
	case "missed":
		var m struct {
			Seq       uint64     `json:"seq"`
			Terminals []Terminal `json:"terminals"`
		}
		if json.Unmarshal(env.Params, &m) == nil {
			return Event{Type: "missed", Seq: m.Seq, Terminals: m.Terminals}, true
		}
		return Event{Type: "missed"}, true
	}
	return Event{}, false
}

type rpcEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func (r rpcEnvelope) decode(out any) error {
	if r.Error != nil {
		var data struct {
			Kind string `json:"kind"`
			Hint string `json:"hint"`
		}
		if len(r.Error.Data) > 0 {
			_ = json.Unmarshal(r.Error.Data, &data)
		}
		return &Error{
			Code:    r.Error.Code,
			Message: r.Error.Message,
			Kind:    data.Kind,
			Hint:    data.Hint,
		}
	}
	if out == nil || len(r.Result) == 0 {
		return nil
	}
	return json.Unmarshal(r.Result, out)
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type serverRestartParam struct {
	Environment map[string]string `json:"environment,omitempty"`
}

type terminalParam struct {
	Terminal string `json:"terminal"`
}

type terminalReadParam struct {
	Terminal string `json:"terminal"`
	Lines    int    `json:"lines"`
}

type terminalLabelParam struct {
	Terminal string            `json:"terminal"`
	Labels   map[string]string `json:"labels"`
}

type docGetParam struct {
	Name string `json:"name"`
}

type docSetParam struct {
	Name    string `json:"name"`
	Value   any    `json:"value"`
	Version uint64 `json:"version"`
}

type reqEncoder struct {
	buf bytes.Buffer
	enc *json.Encoder
	req rpcRequest
}

var reqEncoderPool = sync.Pool{
	New: func() any {
		e := &reqEncoder{}
		e.buf.Grow(512)
		e.enc = json.NewEncoder(&e.buf)
		return e
	},
}

func encodeRequest(id int64, method string, params any, trailingNewline bool) ([]byte, *reqEncoder, error) {
	if params == nil {
		params = struct{}{}
	}
	e := reqEncoderPool.Get().(*reqEncoder)
	e.buf.Reset()
	e.req = rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := e.enc.Encode(&e.req); err != nil {
		e.req = rpcRequest{}
		return nil, nil, err
	}
	b := e.buf.Bytes()
	if !trailingNewline && len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, e, nil
}

func putReqEncoder(e *reqEncoder) {
	if e == nil {
		return
	}
	e.req = rpcRequest{}
	if e.buf.Cap() > maxPooledReqBufCap {
		return
	}
	e.buf.Reset()
	reqEncoderPool.Put(e)
}

var plainReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, plainReaderBufSize)
	},
}

func getPlainReader(r io.Reader) *bufio.Reader {
	br := plainReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putPlainReader(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(nil)
	plainReaderPool.Put(br)
}

func marshalRequest(id int64, method string, params any) ([]byte, error) {
	if params == nil {
		params = struct{}{}
	}
	return json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
}

func writePlainRequest(w io.Writer, id int64, method string, params any) error {
	req, enc, err := encodeRequest(id, method, params, true)
	if err != nil {
		return err
	}
	_, err = w.Write(req)
	putReqEncoder(enc)
	return err
}

func readPlainLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	chunk, err := r.ReadSlice('\n')
	if len(chunk) > maxBytes {
		return nil, fmt.Errorf("herdr-core line exceeds %d bytes", maxBytes)
	}
	switch {
	case err == nil:
		return bytes.TrimRight(chunk, "\r\n"), nil
	case len(chunk) > 0 && errors.Is(err, io.EOF):
		return bytes.TrimRight(chunk, "\r\n"), nil
	case !errors.Is(err, bufio.ErrBufferFull):
		return nil, err
	}

	capHint := len(chunk) * 2
	if capHint > maxBytes || capHint < len(chunk) {
		capHint = maxBytes
	}
	buf := make([]byte, len(chunk), capHint)
	copy(buf, chunk)
	for {
		chunk, err = r.ReadSlice('\n')
		if len(buf)+len(chunk) > maxBytes {
			return nil, fmt.Errorf("herdr-core line exceeds %d bytes", maxBytes)
		}
		buf = append(buf, chunk...)
		switch {
		case err == nil:
			return bytes.TrimRight(buf, "\r\n"), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case len(buf) > 0 && errors.Is(err, io.EOF):
			return bytes.TrimRight(buf, "\r\n"), nil
		default:
			return nil, err
		}
	}
}
