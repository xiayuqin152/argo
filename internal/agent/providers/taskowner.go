package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

const taskProcessOwnerArg = "_task-process-owner"

var errTaskRunnerLost = errors.New("task runner control pipe closed")

// The runner owns only this control pipe and the owner's Wait. The owner is
// already running before it may create the CLI, and exclusively owns both the
// CLI and the kernel group anchor. No process identity is sent over this pipe.
func startTaskProcessOwner(t TaskMeta, lock *os.File) (*exec.Cmd, *os.File, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil, nil, errors.New("task process owner unsupported; CLI not started")
	}
	binary, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	read, control, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer read.Close()
	owner := exec.Command(binary, taskProcessOwnerArg, t.ID)
	owner.Dir = t.Workdir
	owner.Stdout, owner.Stderr = os.Stdout, os.Stderr
	owner.ExtraFiles = []*os.File{read, lock}
	// A signal to the runner's group must not kill its cleanup owner too.
	owner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := owner.Start(); err != nil {
		control.Close()
		return nil, nil, err
	}
	err = withTaskLock(t.ID, func() error {
		cur, err := ReadTask(t.ID)
		if err != nil {
			return err
		}
		if cur.Ended() || cur.Attempts != t.Attempts || cur.RunnerPID != t.RunnerPID || cur.RunnerStart != t.RunnerStart || taskProcessOwnerAlive(cur) {
			return errors.New("task changed before process owner handoff; CLI not started")
		}
		cur.ProcessOwnerPID = owner.Process.Pid
		cur.ProcessOwnerStart = ProcessStart(cur.ProcessOwnerPID)
		if cur.ProcessOwnerStart == "" {
			return errors.New("task process owner identity unavailable; CLI not started")
		}
		return writeTask(cur)
	})
	if err == nil {
		_, err = control.Write([]byte{'s'})
	}
	if err != nil {
		// The helper has not received a valid handoff; it cannot start a CLI.
		// This is our own unreaped child, never a PID recovered from metadata.
		control.Close()
		killErr := owner.Process.Kill()
		return nil, nil, errors.Join(err, killErr, owner.Wait())
	}
	return owner, control, nil
}

func runOwnedTaskAttempt(t TaskMeta, lock *os.File) (TaskMeta, error) {
	owner, control, err := startTaskProcessOwner(t, lock)
	if err != nil {
		return t, failTaskCleanup(t.ID, err)
	}
	defer control.Close()
	waitErr := owner.Wait()
	cur, err := ReadTask(t.ID)
	if waitErr != nil {
		if err == nil && cur.Ended() && cur.Error != "" {
			return cur, errors.New(cur.Error)
		}
		return cur, failTaskCleanup(t.ID, errors.Join(errors.New("task process owner exited; cleanup incomplete"), waitErr, err))
	}
	if err == nil && !cur.Ended() && (cur.Status != TaskStarting || cur.RetryAt == nil) {
		return cur, failTaskCleanup(t.ID, errors.New("task process owner exited without a result; cleanup incomplete"))
	}
	return cur, err
}

// TaskProcessOwnerCommand is a fixed internal task entry, not a command/PGID
// launcher. A caller needs the inherited pipe and the exact published child
// identity. Neither argv nor task metadata grants authority to signal any
// pre-existing process: only this invocation's own Start/anchor/Wait do.
func TaskProcessOwnerCommand(args []string) (bool, error) {
	if len(args) == 0 || args[0] != taskProcessOwnerArg {
		return false, nil
	}
	if len(args) != 2 {
		return true, errors.New("invalid task process owner invocation")
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return true, errors.New("task process owner unsupported; CLI not started")
	}
	// Share the runner's existing flock open-file description. It remains
	// exclusive after runner death, until this owner has finished its Wait.
	// Neither the lock nor the control pipe is inherited by the workload.
	syscall.CloseOnExec(4)
	lock := os.NewFile(4, "task-runner-lock")
	defer lock.Close()
	path, err := TaskFile(args[1], "runner.lock")
	if err != nil {
		return true, err
	}
	held, heldErr := lock.Stat()
	recorded, recordErr := os.Stat(path)
	if heldErr != nil || recordErr != nil || !os.SameFile(held, recorded) {
		return true, errors.New("task process owner requires its inherited runner lock; CLI not started")
	}
	if err := syscall.Flock(4, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true, fmt.Errorf("task process owner lock: %w", err)
	}
	syscall.CloseOnExec(3)
	var stat syscall.Stat_t
	if err := syscall.Fstat(3, &stat); err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		return true, errors.New("task process owner requires its inherited control pipe")
	}
	// ExtraFiles arrive blocking. Register this pipe with Go's poller so Close
	// also releases the watcher on a normal attempt exit (no blocked read leak).
	if err := syscall.SetNonblock(3, true); err != nil {
		return true, err
	}
	control := os.NewFile(3, "task-runner-control")
	defer control.Close()
	var start [1]byte
	if _, err := io.ReadFull(control, start[:]); err != nil {
		return true, err // runner died before handoff; no CLI has been created
	}
	if start[0] != 's' {
		return true, errors.New("invalid task process owner handoff")
	}
	t, err := ReadTask(args[1])
	if err != nil {
		return true, err
	}
	if t.ProtocolVersion != TaskProtocolVersion || t.ProcessOwnerPID != os.Getpid() || t.ProcessOwnerStart == "" || t.ProcessOwnerStart != ProcessStart(os.Getpid()) {
		return true, errors.New("task process owner identity changed; CLI not started")
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		var unexpected [1]byte
		_, err := control.Read(unexpected[:])
		if errors.Is(err, io.EOF) {
			cancel(errTaskRunnerLost)
		} else {
			cancel(fmt.Errorf("task runner control failed: %v", err))
		}
	}()
	defer func() {
		control.Close()
		<-watchDone
		cancel(nil)
	}()
	_, err = runTaskAttempt(ctx, t)
	return true, err
}

func taskProcessOwnerAlive(t TaskMeta) bool {
	return t.ProcessOwnerPID > 0 && t.ProcessOwnerStart != "" &&
		taskProcessAlive(t.ProcessOwnerPID) && ProcessStart(t.ProcessOwnerPID) == t.ProcessOwnerStart
}

func finishLostTaskRunner(t *TaskMeta, cause error) {
	now := time.Now().UTC()
	t.Status, t.Finished, t.RetryAt, t.AutoPending = TaskCrashed, &now, nil, false
	t.setError(fmt.Sprintf("runner %d lost: %v", t.RunnerPID, cause), "任务执行器已退出", "runner_lost")
}
