package providers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"loom/internal/procid"
)

func newTaskCleanup(worker TaskMeta, cmd *exec.Cmd) (*taskCleanup, error) {
	c := &taskCleanup{}
	if cmd.Process == nil || cmd.Process.Pid != worker.PID {
		return c, fmt.Errorf("%w: invalid un-waited launch", errTaskGroupUnverified)
	}
	binary, err := os.Executable()
	if err != nil {
		return c, err
	}
	anchor := exec.Command(binary, taskGroupAnchorArg)
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: worker.PID}
	if err := anchor.Start(); err != nil {
		return c, fmt.Errorf("start task group anchor: %w", err)
	}
	// Only this private child may be killed on startup timeout. WNOWAIT
	// confirms exit without releasing its group allocation.
	timer := time.AfterFunc(taskCleanupWaitLimit, func() { _ = anchor.Process.Kill() })
	defer timer.Stop()
	var info unix.Siginfo
	for {
		err = unix.Waitid(unix.P_PID, anchor.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	// WNOWAIT has established that this owned child has exited. Getpgid now
	// reads immutable membership; no concurrent reaper exists until Close.
	pgid, groupErr := syscall.Getpgid(anchor.Process.Pid)
	if err != nil || groupErr != nil || pgid != worker.PID {
		_ = anchor.Process.Kill()
		waitErr := anchor.Wait()
		return c, errors.Join(fmt.Errorf("%w: cannot hold exited group anchor pgid=%d: %v", errTaskGroupUnverified, pgid, err), groupErr, waitErr)
	}
	c.group = &heldTaskGroup{reap: anchor.Wait, worker: worker, anchor: anchor.Process.Pid}
	return c, nil
}

// Empty is only an early-finish observation after the worker's Wait. It never
// grants signal authority. After releasing the pin the caller must confirm
// kernel group absence; a concurrent join is then reported as incomplete.
func (g *heldTaskGroup) Empty() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false, errTaskGroupUnverified
	}
	listing, ok := procid.PIDs()
	if !ok {
		return false, nil // keep the pin and the existing grace deadline
	}
	for _, pid := range listing.PIDs {
		if pid == g.anchor {
			continue
		}
		pgid, err := syscall.Getpgid(pid)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil || pgid == g.worker.PID {
			return false, nil
		}
	}
	return true, nil
}
