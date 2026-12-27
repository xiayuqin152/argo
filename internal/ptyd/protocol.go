// Package ptyd is loomd's terminal daemon: one long-lived process that owns
// every PTY, its child process and its replay buffer, so terminals survive
// loomd serve restarts, upgrades and disconnects (the same split as Orca's
// daemon-entry --socket).
//
// Protocol (version 1, socket ptyd-v1.sock). Every message is a frame:
//
//	type   1 byte   'J' control JSON, 'D' raw terminal bytes
//	length 4 bytes  big-endian payload length (at most MaxFrame)
//	payload
//
// A connection starts with the client's {"op":"hello","version":1}; the
// server answers {"ok":true,"version":1,"pid":N}. Then the client sends one
// request per frame and reads one response each:
//
//	{"op":"list"}                          → {"ok":true,"terminals":[Info]}
//	{"op":"get","id":ID}                   → {"ok":true,"terminal":Info}
//
// Info carries cwdNow (the shell's latest OSC 7 directory while the shell is
// in the foreground, else the working directory of the foreground process
// group leader) and context (opaque, given at create). Both were added
// within version 1: they are optional, and an older peer ignores them.
// Every terminal's environment has LOOM_TERMINAL_ID and LOOM_CONTEXT.
// startupTrust/startupTrustAt (a create with a trust spec: pending, then
// confirmed once the daemon wrote the Enter) were added the same way.
//
//	{"op":"create","spec":CreateSpec}      → {"ok":true,"terminal":Info}
//	{"op":"create-await-viewer","spec":CreateSpec} → same, native Codex waits
//	    hello.awaitViewer advertises support. No fallback to create.
//	    An opted-in _agent alone calls await-viewer (run/launch + peer PID/start),
//	    then viewer-started with the timestamp after cmd.Start succeeds.
//	    After the wrapper waits, a flow snapshot or viewer-request carries
//	    viewer:{run,launch,connection}; only that live
//	    stream may send {type:"viewer-ready",viewer:{…}} after parser/color/reply
//	    initialization. Disconnect/timeout/close never acts as ready.
//	{"op":"input","id":ID,"data":base64,"user":bool?,"delivery":bool?} → {"ok":true}
//	    user defaults to true. With user=false, only an explicit Argo
//	    delivery may activate an observer. Terminal replies (DA/DSR/color)
//	    stay passive. Only user input without delivery advances the keyboard.
//	{"op":"input-agent","id":ID,"run":RUN,"launch":LAUNCH,"data":base64,"user":bool?}
//	    writes only to that managed launch, atomically with shell handoff;
//	    older daemons reject this operation instead of ignoring its guards.
//	    With hello.keyboardGuard, input and input-agent may condition Enter
//	    on the keyboard snapshot from screen or get. A legacy peer ignores fields.
//	{"op":"resize","id":ID,"cols":C,"rows":R}
//	{"op":"repaint","id":ID} → {"ok":true}
//	    sends a non-destructive same-size SIGWINCH to the live foreground
//	    process group (no-op while dead, awaiting viewer, or startup trust
//	    is active) without changing Cols/Rows, vt.sizes, or emitting resize
//	    events. Added within version 1; an older daemon answers unknown op.
//	{"op":"rename","id":ID,"title":T}
//	{"op":"release-agent","id":ID} → {"ok":true,"command":[…],"env":[…]}
//	{"op":"release-agent-safe","id":ID} → same, after atomically discarding unread Agent input
//	    is accepted only from the terminal's own _agent process. The terminal
//	    becomes an ordinary shell (Agent moves to read-only EndedAgent), and the
//	    wrapper execs the returned integrated login shell without changing PTY,
//	    working directory or replay. An older peer rejects the unknown op.
//	{"op":"attach-agent","id":ID,"run":RUN,"launch":LAUNCH,"pid":P,"start":S,"agent":RAW,"autoTitle":T} → {"ok":true,"terminal":Info}
//	    dynamically promotes a live non-external plain terminal to an in-place
//	    managed Agent bound to child process (P, S). Older peers reject the op.
//	{"op":"detach-agent","id":ID,"run":RUN,"launch":LAUNCH} → {"ok":true}
//	    atomically flushes unread input and demotes an in-place Agent back to
//	    its waiting parent shell. Accepted only from the attached owner process.
//	{"op":"kill","id":ID}                  ends the process group (SIGHUP, SIGKILL after 3 s) and forgets the terminal
//	{"op":"kill-verified","id":ID,"pid":P,"start":S,"noClients":bool}
//	    does the same only while the shell's pid/start still matches; noClients
//	    also refuses an orphan that gained a window. Older peers reject the op.
//	{"op":"search","ws":WS,"query":Q,"regex":bool,"caseSensitive":bool,"limit":N}
//	    searches the replay buffers of that workspace's terminals (including
//	    exited ones that are still listed) and answers {"ok":true,"search":
//	    [SearchTerminal],"truncated":bool,"ms":N}. The query is matched against
//	    the visible text (ANSI escape sequences removed); each match keeps the
//	    original stream offset, so a view can locate it. Invalid regular
//	    expressions are an error. Also added within version 1: older peers
//	    ignore the request. A client that closes the connection while the
//	    search runs cancels it: the daemon stops before the next terminal.
//	    Every terminal is scanned; the limit is shared out coverage first
//	    (FairShare), each terminal carries its full "total" and the answer
//	    "terminalsMatched". "id" restricts the search to one terminal and
//	    lifts the per-terminal cap to the limit (older peers ignore it).
//
// Two requests turn the connection into a stream:
//
//	{"op":"attach","id":ID,"flow"?:true,"since"?:N,"focusGroup"?:G} → {"ok":true,"terminal":Info,"displaySupported"?:true},
//	    then a 'J' {"type":"snapshot","modes":{"1049":bool,…},"cols","rows",
//	    "offset":O,"end":E,"sizes":[{offset,cols,rows}],"prefix":P,"resume":bool,
//	    "outputEndSupported":true}, then 'D' frames: when prefix > 0
//	    first one frame of exactly P bytes that restores the modes in effect
//	    at the replay start (not part of the stream offsets), then output from
//	    stream offset O (the replay, at most the last 1 MiB, starting at a safe
//	    boundary: never inside an escape sequence or a UTF-8 character), then
//	    live output, merged into frames of at most 64 KiB sent within 8 ms.
//	    E is the exclusive replay end captured under the terminal lock. The
//	    snapshot dimensions apply at O; sizes lists later resize boundaries.
//	    Views parse bytes and resizes in order, then request their measured size
//	    after E is parsed. The parser grid follows ordered server resize events.
//	    Live resize events also precede output produced at the new dimensions.
//	    "since" resumes a view that already shows output up to offset N: when
//	    N is still buffered the snapshot has resume:true, offset N, no prefix.
//	    'J' events {"type":"title","title":T} (sent when the title without
//	    spinner glyphs changes), {"type":"exit","code":N}. Exit describes the
//	    process, not EOF: the PTY may still have output, including while flow
//	    control has paused its reader. Once the process exits and the reader
//	    reaches normal EOF (Linux PTY hangup is EIO),
//	    {"type":"output-end","end":F} follows all bytes through exclusive
//	    offset F and their resize events, once per attachment. Late snapshot
//	    and resume attachments get replay, exit, then the same final marker.
//	    Only after parsing that marker may a view fit ended history locally.
//	    Reader abort/failure instead emits {"type":"output-error","reason":
//	    "aborted"|"read-failed"}; a client with no safe replay checkpoint at
//	    completion gets reason:"history-unavailable", without a synthetic
//	    snapshot or success marker. That diagnostic needs no prior snapshot.
//	    A final F belongs to its screen: only same-F duplicates are legal.
//	    Matching zero-byte resume retains a completed screen's local grid;
//	    fresh replay rebuilds it. Contradictions latch failure until fresh replay.
//	    The client sends 'D'
//	    frames as input, {"type":"resize","cols","rows"} and, with flow,
//	    {"type":"ack","n":bytes} for 'D' payload bytes it has processed.
//	    Only with displaySupported may it send {"type":"display","display":Display}.
//	    This control frame does not consume an input-origin or output credit.
//	    Windows sharing a focus counter opt in with the same focusGroup.
//	    Include its positive focusSeq on both display and resize. Advance it
//	    on focus gain and on replacing a focused connection. Only that same
//	    connection can reuse the number for further updates in this focus.
//	    Before a 'D' frame the client may send
//	    {"type":"input-origin","user":false} for a terminal-generated reply;
//	    the next frame defaults back to user input.
//	    Flow control: with flow, output stops while more than 480 KiB is
//	    unacknowledged and resumes below 240 KiB; when every attached client is
//	    stopped the PTY is not read (back-pressure on the program) for at most
//	    5 s at a time. A client that falls behind the replay buffer (slow, or
//	    not acknowledging) is not disconnected: it gets {"type":"gap",
//	    "dropped":bytes} and a new snapshot, and the stream continues from the
//	    oldest safe boundary still buffered; its acknowledgement window
//	    restarts at zero.
//	{"op":"subscribe"} → {"ok":true}, then 'J' events with an "id":
//	    created, removed, title, exit.
//
// snapshot, gap, ack, flow and since were added within version 1: an older
// client ignores the new events and its attach behaves as without flow.
// outputEndSupported, output-end and output-error are additive within version 1.
// The bridge forwards actual daemon support; it never supplies the capability
// for an old daemon. A view enables ordered active sizing plus local ended
// reflow only for outputEndSupported:true. Without it, the published local-fit
// behavior remains, including its existing active-stream ordering limitation.
//
// Block.commandTextState is optional within version 1. Missing means unknown;
// complete requires both the shell capture report and ptyd's cleaner to be
// lossless. normalized/truncated record an observed loss. Old clients ignore
// the field; no handshake, state-file or protocol version changes are needed.
//
// Command blocks (blocks.go), also added within version 1: a stream gets
// {"type":"block","block":Block} where the shell integration marks a prompt
// (state "prompt"), the start of a command ("running", with command, cwd,
// started) and its end ("done", with exit and durationMs), each at the
// stream offset of its mark; a snapshot carries "blocks", the blocks still
// in the replay buffer (with stream offsets prompt, start, end). Blocks are
// sent again whole on every change, keyed by seq. An older client ignores
// both; the events may be dropped for a client that is far behind, like
// titles.
//
// Errors: {"ok":false,"error":"..."}.
package ptyd

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Version is the protocol version, also part of the socket name. A change
// is a breaking upgrade: a new loomd starts its own ptyd beside the old one.
const Version = 1

// SocketName is the daemon's socket file in the state directory.
const SocketName = "ptyd-v1.sock"

// MaxFrame bounds a frame's payload.
const MaxFrame = 4 << 20

// Frame types.
const (
	FrameJSON = 'J'
	FrameData = 'D'
)

// TerminalCreator is display-only provenance captured when a task creates a
// terminal. Execution is the exact task execution ID, not its family or lead
// run. It never participates in terminal access or lifecycle decisions.
type TerminalCreator struct {
	Execution string `json:"execution"`
	Name      string `json:"name,omitempty"`
}

// Info describes a terminal.
type Info struct {
	ID       string    `json:"id"`
	WS       string    `json:"ws"`
	Title    string    `json:"title"`
	CWD      string    `json:"cwd"`
	Command  []string  `json:"command"`
	Cols     int       `json:"cols"`
	Rows     int       `json:"rows"`
	Alive    bool      `json:"alive"`
	ExitCode *int      `json:"exitCode"`
	Created  time.Time `json:"created"`
	// Creator is nil for user-created terminals and records written before
	// provenance was captured; the UI says "未记录" rather than guessing.
	Creator *TerminalCreator `json:"creator,omitempty"`
	PID     int              `json:"pid"`
	// Clients is the number of attached terminal windows. Together with the
	// workspace owner it distinguishes a restorable terminal from an orphan.
	Clients int             `json:"clients,omitempty"`
	Agent   json.RawMessage `json:"agent,omitempty"`
	// EndedAgent is the read-only history of an Agent whose CLI exited and
	// whose terminal then became an ordinary shell. It never grants Agent input.
	// statefile:discard-safe ptyd-terminals: 旧版忽略它只会少显示已退出卡片，Agent 已清空，不会向 shell 误投递。
	EndedAgent json.RawMessage `json:"endedAgent,omitempty"`
	CwdNow  string `json:"cwdNow,omitempty"`
	Context string `json:"context,omitempty"`
	// External reports a live local herdr-core terminal started outside Argo
	// (without argo.owned=1, e.g. from Persona iOS or Herdr App) and adopted for
	// live observation/interaction. ptyd shutdown, workspace deletion, and
	// uninstall never auto-kill External terminals; only an explicit close on
	// that terminal ends it.
	External bool   `json:"external,omitempty"`
	HCAddr   string `json:"hcAddr,omitempty"`
	// Pinned reports that Title was set by the user (create/rename) and OSC
	// titles no longer apply. Clients use it instead of guessing from the text.
	Pinned bool `json:"pinned,omitempty"`
	// Generic status signals for agents without native state (docs/api.md
	// v1.21): the last output, user input, title change, notification and BEL,
	// and the first word of the newest command line the shell reported.
	OutputAt    time.Time `json:"outputAt,omitzero"`
	InputAt     time.Time `json:"inputAt,omitzero"`
	TitleAt     time.Time `json:"titleAt,omitzero"`
	NotifyAt    time.Time `json:"notifyAt,omitzero"`
	BellAt      time.Time `json:"bellAt,omitzero"`
	LastCommand string    `json:"lastCommand,omitempty"`
	// Only get needs a keyboard snapshot for plain terminal submits.
	Keyboard KeyboardState `json:"keyboard,omitzero"`
	// StartupTrust is this terminal's startup trust confirmation (FT50-03,
	// BG128-03): TrustPending while a TrustSpec is watched, TrustConfirmed
	// once the daemon itself wrote the Enter on the native screen (at
	// StartupTrustAt). Added within version 1: an older ptyd leaves it empty.
	StartupTrust       string    `json:"startupTrust,omitempty"`
	StartupTrustAt     time.Time `json:"startupTrustAt,omitzero"`
	StartupTrustActive bool      `json:"startupTrustActive,omitempty"`
	// These fields describe only an explicitly protected new Codex launch.
	AwaitingViewer bool      `json:"awaitingViewer,omitempty"`
	ViewerDeadline time.Time `json:"viewerDeadline,omitzero"`
	CLIStartedAt   time.Time `json:"cliStartedAt,omitzero"`
}

// StartupTrust values.
const (
	TrustPending   = "pending"
	TrustConfirmed = "confirmed"
)

// TerminalOfShell is the id of the live terminal whose shell (Info.PID) is
// pid, or "".
func TerminalOfShell(list []Info, pid int) string {
	for _, t := range list {
		if t.Alive && pid > 0 && t.PID == pid {
			return t.ID
		}
	}
	return ""
}

// CreateSpec asks for a new terminal.
type CreateSpec struct {
	// Sent as the strict create-await-viewer operation, never an optional
	// wire field that an older daemon could silently ignore.
	AwaitViewer bool     `json:"-"`
	WS          string   `json:"ws"`
	WSName      string   `json:"wsName,omitempty"`
	CWD         string   `json:"cwd"`
	Command     []string `json:"command,omitempty"` // default: login shell
	Env         []string `json:"env,omitempty"`     // extra KEY=VALUE entries
	Cols        int      `json:"cols"`
	Rows        int      `json:"rows"`
	Display     *Display `json:"display,omitempty"` // initial viewer facts, before argv starts
	Title       string   `json:"title,omitempty"`   // 用户固定标题；设置后不再采用 OSC 自动标题
	// AutoTitle 替代 argv[0] 的文件名作为初始及清除手动名后的自动标题，
	// 不固定标题。旧版 daemon 忽略此字段并沿用 argv[0]。
	AutoTitle string `json:"autoTitle,omitempty"`
	// Creator is display-only. A task-owned ptyd peer replaces it from kernel
	// identity; an unowned loomd preserves server-verified or restored provenance.
	Creator *TerminalCreator `json:"creator,omitempty"`
	Agent   json.RawMessage  `json:"agent,omitempty"`   // opaque metadata kept for loomd
	Context string           `json:"context,omitempty"` // opaque UI context kept for loomd
	// ShellEnv is the ordinary-terminal environment to use if this Agent's
	// wrapper releases its terminal back to a login shell. It is launch-time
	// data only; the manifest stores the resulting shell, not this environment.
	ShellEnv []string `json:"shellEnv,omitempty"`
	// EndedAgent carries an exited Agent's read-only card through shell restore.
	EndedAgent json.RawMessage `json:"endedAgent,omitempty"`
	// Trust asks the daemon to watch this terminal's own output/geometry for
	// the complete native Claude directory-trust screen and (after a staged
	// native focus change) confirm it once. It is only supplied by Loom's
	// just-created Claude launch.
	Trust *TrustSpec `json:"trust,omitempty"`
}

// TrustSpec binds a startup trust confirmation to one owned launch. The
// daemon re-checks Path/Run/Engine and the terminal's command/CWD before any
// write; it is not a client-supplied trust assertion.
type TrustSpec struct {
	Kind   string `json:"kind"`
	Run    string `json:"run"`
	Engine string `json:"engine"`
	Path   string `json:"path"`
}

// Request is a client message.
type Request struct {
	Path    string      `json:"path,omitempty"` // file-grant: output mention
	Op      string      `json:"op"`
	Version int         `json:"version,omitempty"`
	ID      string      `json:"id,omitempty"`
	Spec    *CreateSpec `json:"spec,omitempty"`
	Data    []byte      `json:"data,omitempty"`
	User    *bool       `json:"user,omitempty"` // input: ordinary user/model input; nil means true
	// Delivery distinguishes Argo submissions from raw keys and terminal replies.
	Delivery bool          `json:"delivery,omitempty"`
	Keyboard KeyboardState `json:"keyboard,omitzero"`
	// input-agent / attach-agent / detach-agent: distinct operations so older
	// daemons refuse rather than ignoring these guards.
	Run       string          `json:"run,omitempty"`
	Launch    string          `json:"launch,omitempty"`
	Agent     json.RawMessage `json:"agent,omitempty"`
	AutoTitle string          `json:"autoTitle,omitempty"`
	At        time.Time       `json:"at,omitzero"` // viewer-started: wrapper timestamp after cmd.Start
	Cols   int       `json:"cols,omitempty"`
	Rows   int       `json:"rows,omitempty"`
	Title      string `json:"title,omitempty"`
	Flow       bool   `json:"flow,omitempty"`       // attach: acknowledgement flow control
	Since      *int64 `json:"since,omitempty"`      // attach: resume after this stream offset
	SinceEpoch string `json:"sinceEpoch,omitempty"` // attach: stream incarnation of Since

	FocusGroup string `json:"focusGroup,omitempty"` // attach: windows sharing a focus counter

	// kill-verified: the resource snapshot's exact shell incarnation. An
	// older ptyd rejects the unknown op instead of ignoring this guard.
	PID       int    `json:"pid,omitempty"`
	Start     string `json:"start,omitempty"`
	NoClients bool   `json:"noClients,omitempty"`

	// search (also within version 1; optional, so older peers ignore it)
	WS            string   `json:"ws,omitempty"`
	Query         string   `json:"query,omitempty"`
	Regex         bool     `json:"regex,omitempty"`
	CaseSensitive bool     `json:"caseSensitive,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	IncludeIDs    []string `json:"includeIDs,omitempty"` // search: extra terminal IDs (e.g. workspace-matched External)
	Folders       []string `json:"folders,omitempty"`    // sync-ws-name: workspace root folders
}

// Response answers a request.
type Response struct {
	DisplaySupported bool `json:"displaySupported,omitempty"` // attach capability
	KeyboardGuard    bool `json:"keyboardGuard,omitempty"`    // hello capability

	AwaitViewer    bool `json:"awaitViewer,omitempty"`    // hello capability
	DocEvents      bool `json:"docEvents,omitempty"`      // hello capability: supports daemon-wide event stream
	DetachShutdown bool `json:"detachShutdown,omitempty"` // hello capability: supports lossless detach-shutdown + readopt
	Allowed     bool             `json:"allowed,omitempty"`
	OK          bool             `json:"ok"`
	Error       string           `json:"error,omitempty"`
	Version     int              `json:"version,omitempty"`
	PID         int              `json:"pid,omitempty"`
	Unclaimed   int              `json:"unclaimed,omitempty"` // list: unresolved entries preserved from prior manifest
	Terminal    *Info            `json:"terminal,omitempty"`
	Terminals   []Info           `json:"terminals,omitempty"`
	Search      []SearchTerminal `json:"search,omitempty"`
	Truncated   bool             `json:"truncated,omitempty"`
	// TerminalsMatched answers "search": terminals with a hit (FT168-01).
	TerminalsMatched int     `json:"terminalsMatched,omitempty"`
	Ms               int64   `json:"ms,omitempty"`
	Screen           *Screen `json:"screen,omitempty"`
	// Command and Env answer release-agent: the integrated login shell that
	// the verified _agent wrapper execs in the same PTY and working directory.
	Command []string `json:"command,omitempty"`
	Env     []string `json:"env,omitempty"`
}

// Event is a stream message.
type Geometry struct {
	Offset int64 `json:"offset"`
	Cols   int   `json:"cols"`
	Rows   int   `json:"rows"`
}

type Event struct {
	Viewer  *ViewerReady `json:"viewer,omitempty"` // current snapshot's proof
	At      time.Time    `json:"at,omitzero"`      // viewer-started: actual cmd.Start succeeded
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Run     string          `json:"run,omitempty"`
	Agent   json.RawMessage `json:"agent,omitempty"`
	Title   string          `json:"title,omitempty"`
	Pinned  *bool        `json:"pinned,omitempty"`
	Command []string     `json:"command,omitempty"`
	Source  string       `json:"source,omitempty"`
	Code    *int         `json:"code,omitempty"`
	User    *bool        `json:"user,omitempty"` // attach input-origin: ordinary user/model input
	Cols    int          `json:"cols,omitempty"`
	Rows    int          `json:"rows,omitempty"`
	N       int          `json:"n,omitempty"` // ack

	Display  *Display `json:"display,omitempty"`  // live viewer facts
	FocusSeq uint64   `json:"focusSeq,omitempty"` // inbound display and resize

	// snapshot and gap
	StreamEpoch string          `json:"streamEpoch,omitempty"`
	Modes       map[string]bool `json:"modes,omitempty"`
	Offset  int64           `json:"offset,omitempty"`
	End     *int64          `json:"end,omitempty"`   // snapshot replay end, or output-end's final exclusive byte offset
	Sizes   []Geometry      `json:"sizes,omitempty"` // snapshot: resize boundaries after Offset
	Prefix  int             `json:"prefix,omitempty"`
	Resume  bool            `json:"resume,omitempty"`
	Dropped int64           `json:"dropped,omitempty"`
	Blocks  []Block         `json:"blocks,omitempty"` // snapshot: the command blocks still buffered

	OutputEndSupported bool   `json:"outputEndSupported,omitempty"` // snapshot capability, not completion
	DisplaySupported   bool   `json:"-"` // filled from the negotiated attach response
	Reason             string `json:"reason,omitempty"`             // output-error: aborted, read-failed, history-unavailable

	Block *Block `json:"block,omitempty"` // block
	// command_failed (daemon subscription): exact block and its buffered tail.
	Terminal *Info  `json:"terminal,omitempty"`
	Output   string `json:"output,omitempty"`
}

const (
	frameHeaderSize       = 5
	frameInlinePayloadMax = 256
)

type frameWriteScratch struct {
	inline [frameHeaderSize + frameInlinePayloadMax]byte
	bufs   [2][]byte
	v      net.Buffers
}

var frameWritePool = sync.Pool{
	New: func() any { return new(frameWriteScratch) },
}

// writePrependFrame encodes the frame header into buf[:frameHeaderSize] with
// payload already in buf[frameHeaderSize:frameHeaderSize+payloadLen] and writes
// the complete frame in one w.Write call.
func writePrependFrame(w io.Writer, kind byte, buf []byte, payloadLen int) error {
	if payloadLen < 0 || payloadLen > MaxFrame {
		return errors.New("frame too large")
	}
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:frameHeaderSize], uint32(payloadLen))
	total := frameHeaderSize + payloadLen
	n, err := w.Write(buf[:total])
	if err == nil && n != total {
		err = io.ErrShortWrite
	}
	return err
}

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > MaxFrame {
		return errors.New("frame too large")
	}
	sc := frameWritePool.Get().(*frameWriteScratch)
	if len(payload) <= frameInlinePayloadMax {
		copy(sc.inline[frameHeaderSize:], payload)
		err := writePrependFrame(w, kind, sc.inline[:], len(payload))
		frameWritePool.Put(sc)
		return err
	}
	sc.inline[0] = kind
	binary.BigEndian.PutUint32(sc.inline[1:frameHeaderSize], uint32(len(payload)))
	sc.bufs[0] = sc.inline[:frameHeaderSize]
	sc.bufs[1] = payload
	sc.v = sc.bufs[:]
	n, err := sc.v.WriteTo(w)
	sc.bufs[0] = nil
	sc.bufs[1] = nil
	sc.v = nil
	frameWritePool.Put(sc)
	if err == nil && n != int64(frameHeaderSize+len(payload)) {
		err = io.ErrShortWrite
	}
	return err
}

// WriteJSON writes v as a control frame.
func WriteJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, FrameJSON, b)
}

// ReadFrameInto reads one frame, reusing buf's backing array when its capacity
// is large enough for the payload.
func ReadFrameInto(r io.Reader, buf []byte) (byte, []byte, error) {
	var header []byte
	if cap(buf) >= frameHeaderSize {
		header = buf[:frameHeaderSize]
	} else {
		var hdr [frameHeaderSize]byte
		header = hdr[:]
	}
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	kind := header[0]
	n := binary.BigEndian.Uint32(header[1:])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("frame of %d bytes exceeds the limit", n)
	}
	if kind != FrameJSON && kind != FrameData {
		return 0, nil, fmt.Errorf("unknown frame type %q", kind)
	}
	if n == 0 {
		if buf != nil {
			return kind, buf[:0], nil
		}
		return kind, []byte{}, nil
	}
	var payload []byte
	if int(n) <= cap(buf) {
		payload = buf[:n]
	} else {
		payload = make([]byte, n)
	}
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return kind, payload, nil
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	return ReadFrameInto(r, nil)
}

// readJSON reads a control frame into v.
func readJSON(r io.Reader, v any) error {
	kind, payload, err := ReadFrame(r)
	if err != nil {
		return err
	}
	if kind != FrameJSON {
		return errors.New("expected a control frame")
	}
	return json.Unmarshal(payload, v)
}
