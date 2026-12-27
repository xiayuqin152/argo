package ptyd

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type sessionStartSpec struct {
	ID            string
	WS            string
	WSName        string
	Context       string
	CWD           string
	Title         string
	OrigArgv0     string
	Command       []string
	Env           []string
	Cols          int
	Rows          int
	Display       *Display
	Agent         json.RawMessage
	LoginShell    bool
	HoldStartGate bool
}

type ptySession interface {
	BindTerminal(t *terminal)
	ReleaseStartGate()
	HCAddr() string
	SetWSName(name string)
	Read(p []byte) (int, error)
	WriteInput(t *terminal, data []byte, user bool, handoff uint64, check func() error) error
	WriteStartup(t *terminal, stage int, data []byte, path, run string, outputEnd int64, cols, rows int) error
	Resize(cols, rows int) error
	PID() int
	ForegroundPGRP() int
	FlushInput() error
	SetOutputPaused(paused bool)
	Wait() int
	Hangup(pid int, exited <-chan struct{}, fgDone <-chan struct{}) <-chan struct{}
	OnRename(title string)
	OnAttachAgent(run, launch string) error
	OnReleaseAgent()
	Close() error
}

type ptyBackend interface {
	BindServer(s *Server)
	Start(spec sessionStartSpec) (ptySession, error)
	ClaimOrReadopt(s *Server, socket string, paths RestorePaths) (offered int, err error)
	SyncExternal(s *Server, targetID string)
	SyncWorkspaceName(s *Server, ws, wsName string, folders []string)
	Close()
	CloseDetach()
}

// pipeSession wraps an *os.File (os.Pipe or creack/pty master) for white-box
// state-machine unit tests that exercise readLoop, flow control, and writeInput
// edge cases directly without a daemon.
type pipeSession struct {
	ptmx *os.File
	cmd  *exec.Cmd
}

func newPipeSession(ptmx *os.File, cmd *exec.Cmd) *pipeSession {
	return &pipeSession{ptmx: ptmx, cmd: cmd}
}

func (p *pipeSession) BindTerminal(*terminal) {}

func (p *pipeSession) ReleaseStartGate() {}

func (p *pipeSession) HCAddr() string { return "" }

func (p *pipeSession) SetWSName(string) {}

func (p *pipeSession) Read(buf []byte) (int, error) {
	if p.ptmx == nil {
		return 0, os.ErrClosed
	}
	return p.ptmx.Read(buf)
}

// isClosedFileErr recognizes both os.ErrClosed (returned by *os.File wrappers)
// and internal/poll.ErrFileClosing ("use of closed file", returned directly by
// (*os.File).SyscallConn().Write without *os.File.wrapErr).
func isClosedFileErr(err error) bool {
	return err != nil && (errors.Is(err, os.ErrClosed) || err.Error() == "use of closed file")
}

func (p *pipeSession) WriteInput(t *terminal, data []byte, user bool, handoff uint64, check func() error) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if p.ptmx == nil {
		return errTerminalExited
	}
	raw, err := p.ptmx.SyscallConn()
	if err != nil {
		if isClosedFileErr(err) {
			return errTerminalExited
		}
		return err
	}
	var writeErr error
	var at time.Time
	wrote := false
	err = raw.Write(func(fd uintptr) bool {
		t.inputMu.Lock()
		defer t.inputMu.Unlock()
		t.mu.Lock()
		defer t.mu.Unlock()
		if handoff != t.inputHandoff {
			writeErr = errTerminalIdentityChanged
			return true
		}
		if !t.meta.Alive {
			writeErr = errTerminalExited
			return true
		}
		if check != nil {
			if writeErr = check(); writeErr != nil {
				return true
			}
		}
		if user {
			t.userInput.Store(true)
		}
		if at.IsZero() {
			at = time.Now()
		}
		var n int
		for {
			n, writeErr = unix.Write(int(fd), data)
			if writeErr != unix.EINTR {
				break
			}
		}
		if n > 0 {
			wrote = true
			data = data[n:]
		}
		if writeErr == unix.EAGAIN || writeErr == unix.EWOULDBLOCK {
			writeErr = nil
			return false
		}
		if writeErr != nil {
			return true
		}
		if len(data) != 0 {
			return false
		}
		if user {
			t.inputAt = at
		}
		return true
	})
	if err != nil {
		if !wrote && isClosedFileErr(err) {
			return errTerminalExited
		}
		return err
	}
	return writeErr
}

func (p *pipeSession) WriteStartup(t *terminal, stage int, data []byte, path, run string, outputEnd int64, cols, rows int) error {
	if !t.writeMu.TryLock() {
		return errInputAlreadyStart
	}
	defer t.writeMu.Unlock()
	if p.ptmx == nil {
		return os.ErrClosed
	}
	raw, err := p.ptmx.SyscallConn()
	if err != nil {
		return err
	}
	var inputErr error
	err = raw.Control(func(fd uintptr) {
		t.inputMu.Lock()
		defer t.inputMu.Unlock()
		t.mu.Lock()
		defer t.mu.Unlock()
		inputErr = func() error {
			if err := t.validateStartupLocked(stage, path, run, outputEnd, cols, rows); err != nil {
				return err
			}
			at := time.Now()
			n, err := unix.Write(int(fd), data)
			if err != nil {
				return err
			}
			if n != len(data) {
				return io.ErrShortWrite
			}
			t.recordStartupStageLocked(stage, at)
			return nil
		}()
	})
	if err == nil {
		err = inputErr
	}
	if err == nil {
		log.Printf("ptyd: native trust stage %d terminal=%s bytes=%d", stage, t.meta.ID, len(data))
	}
	return err
}

func (p *pipeSession) Resize(cols, rows int) error {
	if p.ptmx == nil {
		return os.ErrClosed
	}
	return pty.Setsize(p.ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (p *pipeSession) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

func (p *pipeSession) ForegroundPGRP() int {
	if p.ptmx == nil {
		return 0
	}
	raw, err := p.ptmx.SyscallConn()
	if err != nil {
		return 0
	}
	pgrp := 0
	var ioctlErr syscall.Errno
	if err := raw.Control(func(fd uintptr) {
		var pg int32
		_, _, ioctlErr = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&pg)))
		pgrp = int(pg)
	}); err != nil || ioctlErr != 0 || pgrp <= 0 {
		return 0
	}
	return pgrp
}

func (p *pipeSession) FlushInput() error {
	if p.ptmx == nil {
		return os.ErrClosed
	}
	return flushAgentInput(p.ptmx)
}

func (p *pipeSession) SetOutputPaused(bool) {}

func (p *pipeSession) Wait() int {
	if p.cmd == nil {
		return 0
	}
	err := p.cmd.Wait()
	code := 0
	if err != nil {
		code = 1
		if p.cmd.ProcessState != nil {
			if ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
				switch {
				case ws.Signaled():
					code = 128 + int(ws.Signal())
				case ws.Exited():
					code = ws.ExitStatus()
				}
			}
		}
	}
	return code
}

func (p *pipeSession) Hangup(pid int, exited <-chan struct{}, fgDone <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
	go func() {
		defer close(done)
		select {
		case <-exited:
		case <-time.After(killGrace):
			if pid > 0 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		if fgDone != nil {
			<-fgDone
		}
	}()
	return done
}

func (p *pipeSession) OnRename(string) {}

func (p *pipeSession) OnAttachAgent(string, string) error { return nil }

func (p *pipeSession) OnReleaseAgent() {}

func (p *pipeSession) Close() error {
	if p.ptmx != nil {
		return p.ptmx.Close()
	}
	return nil
}

func (t *terminal) validateStartupLocked(stage int, path, run string, outputEnd int64, cols, rows int) error {
	if !t.meta.Alive {
		return errTerminalExited
	}
	if t.userInput.Load() {
		return errInputAlreadyStart
	}
	switch stage {
	case 1:
		if t.startupStage != 0 {
			return errStartupStage
		}
	case 2:
		if t.startupStage != 1 {
			return errStartupStage
		}
	default:
		return errStartupStage
	}
	command := t.meta.Command
	if filepath.Clean(t.meta.CWD) != filepath.Clean(path) || len(command) < 3 || command[1] != "_agent" || command[2] != run {
		return errSnapshotStale
	}
	if t.replay.End() != outputEnd || t.meta.Cols != cols || t.meta.Rows != rows {
		return errSnapshotStale
	}
	return nil
}

func (t *terminal) recordStartupStageLocked(stage int, at time.Time) {
	t.startupStage = stage
	if stage == 2 {
		t.meta.StartupTrust, t.meta.StartupTrustAt = TrustConfirmed, at
	}
}
