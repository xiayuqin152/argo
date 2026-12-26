package server

// A wake keeps its original CLI identity and a local delivery destination.
// Socket/pane metadata is captured by the daemon, never accepted from JSON.
import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

type deliveryDestination struct {
	Kind          string `json:"kind,omitempty"` // empty: Argo PTY; tmux: local pane
	WS            string `json:"ws,omitempty"`
	Host          string `json:"host,omitempty"`
	Socket        string `json:"socket,omitempty"`
	Pane          string `json:"pane,omitempty"`
	Native        string `json:"native,omitempty"`        // server-observed native record identity
	SessionSource string `json:"sessionSource,omitempty"` // indexed source for revalidation
}

// A hosted terminal ID is shared by copies of a native session. Older
// receipts predate SessionSource and identify the record by device/inode.
func (d deliveryDestination) sameSource(other deliveryDestination) bool {
	if d.Kind == "" || other.Kind == "" {
		return d.Kind == other.Kind // local PTYs are already keyed by terminal
	}
	if d.SessionSource != "" && other.SessionSource != "" {
		return d.SessionSource == other.SessionSource
	}
	return d.Native != "" && d.Native == other.Native
}

// Receipts belong to the scheduling workspace. Pending limits and retry
// budgets still follow the native source across workspaces.
func (d deliveryDestination) sameReceiptScope(other deliveryDestination) bool {
	return d.WS == other.WS && d.sameSource(other)
}

type inputDeliveryTarget interface {
	writeInput(terminalInput) error
}

type argoDeliveryTarget struct {
	s  *Server
	id string
}

func (t argoDeliveryTarget) writeInput(body terminalInput) error {
	return t.s.writeTerminalInput(t.id, body)
}

func (s *Server) deliveryTarget(it terminalWake) inputDeliveryTarget {
	if it.Destination.Kind != "" {
		return hostedDeliveryTarget{s: s, destination: it.Destination, origin: it.Origin}
	}
	return argoDeliveryTarget{s, it.Terminal}
}

type hostedDeliveryTarget struct {
	s           *Server
	destination deliveryDestination
	origin      terminalAgentIdentity
}

// Re-resolve the selected record and verify the process, file and pane
// together for both screen reads and writes. A legacy empty source still
// requires a unique indexed record and the original native file identity.
func (t hostedDeliveryTarget) rebind() (sessions.Session, error) {
	want := t.destination
	row, d, err := t.s.hostedRecord(want.WS, t.origin.Engine, t.origin.Session, sessions.Selection{Source: want.SessionSource})
	if err != nil {
		return row, err
	}
	if d.Native == "" || d.Native != want.Native {
		return row, errWakeOrigin
	}
	_, d, err = t.s.resolveHostedSession(row, d, &hostedExpectation{Origin: t.origin, Native: want.Native})
	if err != nil {
		return row, err
	}
	if d.Socket != want.Socket || d.Pane != want.Pane {
		return row, errWakeOrigin
	}
	return row, nil
}

// Every command names the captured local socket. No default socket, shell,
// remote host, tmux config, or caller-provided tmux command is involved.
func tmuxCommand(ctx context.Context, socket string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "tmux", append([]string{"-S", socket}, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("无法连接 tmux 或读取窗格：%w", err)
	}
	return b, nil
}

func tmuxDestination(env map[string]string) (deliveryDestination, error) {
	d := deliveryDestination{Kind: "tmux", Pane: env["TMUX_PANE"]}
	d.Socket, _, _ = strings.Cut(env["TMUX"], ",")
	if !filepath.IsAbs(d.Socket) || len(d.Pane) < 2 || d.Pane[0] != '%' {
		return d, errHeld{"tmux 的连接信息或窗格编号不完整，无法发送"}
	}
	if _, err := strconv.ParseUint(d.Pane[1:], 10, 32); err != nil {
		return d, errHeld{"tmux 窗格编号无法识别，无法发送"}
	}
	fi, err := os.Lstat(d.Socket)
	if err != nil {
		return d, errHeld{"tmux 的本地连接不可用，无法发送"}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Getuid()) || fi.Mode()&os.ModeSocket == 0 {
		return d, errHeld{"tmux 连接不属于当前用户，无法发送"}
	}
	return d, nil
}

// verify also proves foreground ownership: an old CLI backgrounded in the
// same pane must not receive text intended for the new foreground program.
func (t hostedDeliveryTarget) verify() (ptyd.Screen, error) {
	if t.destination.Kind != "tmux" {
		return ptyd.Screen{}, errHeld{"screen 暂时无法可靠读取当前输入框，请在原终端里发送"}
	}
	if _, err := t.rebind(); err != nil {
		return ptyd.Screen{}, errWakeOrigin
	}
	return t.tmuxScreen()
}

func (t hostedDeliveryTarget) tmuxScreen() (ptyd.Screen, error) {
	origin, d := t.origin, t.destination
	const format = "#{pane_id}\t#{pane_pid}\t#{pane_dead}\t#{pane_in_mode}\t#{cursor_x}\t#{cursor_y}\t#{pane_width}\t#{pane_height}\t#{pane_synchronized}"
	// tmux executes this command list in one server turn, keeping the
	// captured text and cursor coherent across CLI redraws.
	b, err := tmuxCommand(t.s.ctx, d.Socket, "capture-pane", "-p", "-t", d.Pane, ";", "display-message", "-p", "-t", d.Pane, format)
	if err != nil {
		return ptyd.Screen{}, err
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	fields := strings.Split(lines[len(lines)-1], "\t")
	if len(fields) != 9 || fields[0] != d.Pane || fields[2] != "0" || fields[3] != "0" {
		return ptyd.Screen{}, errHeld{"tmux 窗格已关闭或正在查看历史，没有发送"}
	}
	if fields[8] != "0" {
		return ptyd.Screen{}, errHeld{"tmux 窗格同步输入已开启或状态未知，没有发送"}
	}
	nums := make([]int, 5)
	for i, v := range []string{fields[1], fields[4], fields[5], fields[6], fields[7]} {
		nums[i], err = strconv.Atoi(v)
		if err != nil || nums[i] < 0 {
			return ptyd.Screen{}, errHeld{"读不到 tmux 光标位置，没有发送"}
		}
	}
	if err := verifyTmuxForeground(origin, nums[0]); err != nil {
		return ptyd.Screen{}, err
	}
	return ptyd.Screen{Lines: lines[:len(lines)-1], CursorX: nums[1], CursorY: nums[2], Cols: nums[3], Rows: nums[4]}, nil
}

func verifyTmuxForeground(origin terminalAgentIdentity, panePID int) error {
	p, ok := procid.StatMeta(origin.PID)
	if !ok || p.Start != origin.Start || p.UID != uint32(os.Getuid()) || p.PGID <= 0 || p.TPGID != p.PGID {
		return errHeld{"原会话已不在 tmux 前台，没有发送"}
	}
	matched := false
	for cur, depth := p, 0; depth < 64; depth++ {
		if cur.UID != uint32(os.Getuid()) {
			break
		}
		if cur.PID == panePID {
			// A nested PTY inherits TMUX_PANE and has its own foreground job.
			matched = p.TTY != 0 && cur.TTY == p.TTY && cur.TPGID == p.PGID
			break
		}
		parent, ok := procid.StatMeta(cur.PPID)
		if !ok || parent.PID == cur.PID {
			break
		}
		cur = parent
	}
	if !matched || procid.Start(origin.PID) != origin.Start {
		return errHeld{"tmux 窗格已不属于原会话，没有发送"}
	}
	return nil
}

// Re-resolve immediately before every paste command and Enter. A fresh row
// must still be this same process, native source, socket and pane.
func (t hostedDeliveryTarget) ready(body terminalInput) error {
	row, err := t.rebind()
	if err != nil {
		return errWakeOrigin
	}
	return t.s.hostedReady(row, t.origin, body)
}

func (t hostedDeliveryTarget) writeInput(body terminalInput) (err error) {
	defer func() {
		var refused refusal
		if errors.As(err, &refused) {
			refused.msg = strings.ReplaceAll(refused.msg, "常用命令", "消息")
			err = refused
		}
	}()
	// Include socket+pane in the mutex key: two session cards for the same
	// pane cannot interleave a paste and its Enter.
	defer t.s.lockHostedSubmit("tmux:" + t.destination.Socket + ":" + t.destination.Pane)()
	screen, err := t.verify()
	if err != nil {
		return err
	}
	if providers.DialogShown(t.origin.Engine, screen.Lines) {
		return dialogRefusal(errAgentWaiting)
	}
	if !providers.ComposerIdle(t.origin.Engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return guardRefusal(errAgentWaiting, automaticInputUnavailable)
	}
	// Stay below the OS argument bound, including for long Chinese messages.
	// Literal mode preserves UTF-8, newlines and the bracketed-paste markers.
	data := *body.Data
	for len(data) > 0 {
		if len(data) != len(*body.Data) {
			screen, err := t.verify()
			if err != nil {
				return guardRefusal(errAgentWaitingEnter, err.Error())
			}
			if providers.DialogShown(t.origin.Engine, screen.Lines) {
				return dialogRefusal(errAgentWaitingEnter)
			}
		}
		if err := t.ready(body); err != nil {
			if len(data) != len(*body.Data) {
				return guardRefusal(errAgentWaitingEnter, err.Error())
			}
			return err
		}
		n := min(16*1024, len(data))
		for n < len(data) && !utf8.RuneStart(data[n]) {
			n--
		}
		if _, err := tmuxCommand(t.s.ctx, t.destination.Socket, "send-keys", "-t", t.destination.Pane, "-l", "--", data[:n]); err != nil {
			return guardRefusal(errAgentWaitingEnter, "tmux 未确认完整输入，请检查原终端；不会重复发送")
		}
		data = data[n:]
	}
	if !body.Submit {
		return nil
	}
	if !t.s.sleep(t.s.timing.enterDelay(t.origin.Engine)) {
		return guardRefusal(errAgentWaitingEnter, "Argo 正在退出")
	}
	screen, err = t.verify()
	if err != nil {
		return guardRefusal(errAgentWaitingEnter, err.Error())
	}
	if providers.DialogShown(t.origin.Engine, screen.Lines) {
		return dialogRefusal(errAgentWaitingEnter)
	}
	if err := t.ready(body); err != nil {
		return guardRefusal(errAgentWaitingEnter, err.Error())
	}
	if providers.ComposerRunning(t.origin.Engine, screen.Lines, screen.CursorY) ||
		(!providers.ComposerAtPrompt(t.origin.Engine, screen.Lines, screen.CursorY) && !providers.ComposerDraft(t.origin.Engine, screen.Lines, screen.CursorX, screen.CursorY)) {
		return guardRefusal(errAgentWaitingEnter, "输入框已变化，内容已粘贴，请在原终端检查后发送")
	}
	if _, err := tmuxCommand(t.s.ctx, t.destination.Socket, "send-keys", "-t", t.destination.Pane, "Enter"); err != nil {
		return guardRefusal(errAgentWaitingEnter, "tmux 未确认回车，请检查原终端；不会重复发送")
	}
	return nil
}

var _ inputDeliveryTarget = argoDeliveryTarget{}
var _ inputDeliveryTarget = hostedDeliveryTarget{}

// A lost acknowledgement or failure between paste and Enter can leave
// text in the composer. Keep a receipt instead of pasting it again.
func wakeMayHaveWritten(err error) bool {
	var refused refusal
	var pasted postPasteErr
	return uncertainInput(err) || errors.As(err, &pasted) || errors.As(err, &refused) && refused.stage == errAgentWaitingEnter
}
