package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/agent/store"
)

// taskWaitingLease is an ephemeral per-waiter runtime sidecar
// (`tasks/<id>/waiting/<token>.json`, unregistered with statefile like
// `runner.lock` and `.admitted`) written while a kernel-verified running parent
// task is blocked inside `argo task wait` on other executions. Using one file
// per waiter eliminates overwrite and TOCTOU delete races across concurrent
// overlapping waits, and binding to the parent's `(Attempts, PID, ProcessStart)`
// ensures stale leases from a prior attempt or PID never bleed into retries.
type taskWaitingLease struct {
	ParentAttempts int       `json:"parent_attempts"`
	ParentPID      int       `json:"parent_pid,omitempty"`
	ParentStart    string    `json:"parent_start,omitempty"`
	WaiterPID      int       `json:"waiter_pid"`
	WaiterStart    string    `json:"waiter_start"`
	Token          string    `json:"token"`
	Targets        []string  `json:"targets,omitempty"`
	Created        time.Time `json:"created"`
}

type waitingLeaseHandle struct {
	callerID string
	path     string
}

func resolveWaitingCallerTask(ids []string) (*TaskMeta, []string) {
	if len(ids) == 0 {
		return nil, nil
	}
	// Pass claimed == "" so LOOM_TASK_ID alone can never spoof a waiting parent;
	// only kernel-verified cgroup scope or (PID, ProcessStart) ancestry counts.
	peer := ResolveTaskPeer(os.Getpid(), "", true)
	if !peer.HasCaller || peer.CallerErr != nil || peer.CallerID == "" {
		return nil, nil
	}
	caller, err := ReadTaskReadOnly(peer.CallerID)
	if err != nil || caller.Ended() || (caller.Status != TaskRunning && caller.Status != TaskStarting) {
		return nil, nil
	}
	targets := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && id != caller.ID {
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	return &caller, targets
}

func acquireWaitingLease(caller *TaskMeta, targets []string) *waitingLeaseHandle {
	if caller == nil || caller.ID == "" || len(targets) == 0 {
		return nil
	}
	pid := os.Getpid()
	start := ProcessStart(pid)
	if pid <= 0 || start == "" {
		return nil
	}
	waitDir, err := TaskFile(caller.ID, "waiting")
	if err != nil {
		return nil
	}
	if _, err := os.Stat(filepath.Dir(waitDir)); err != nil {
		return nil
	}
	if err := os.MkdirAll(waitDir, 0o700); err != nil {
		return nil
	}
	token := store.NewID()
	lease := taskWaitingLease{
		ParentAttempts: caller.Attempts,
		ParentPID:      caller.PID,
		ParentStart:    caller.ProcessStart,
		WaiterPID:      pid,
		WaiterStart:    start,
		Token:          token,
		Targets:        targets,
		Created:        time.Now().UTC(),
	}
	data, err := json.Marshal(lease)
	if err != nil {
		return nil
	}
	finalPath := filepath.Join(waitDir, token+".json")
	tmpPath := finalPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return nil
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil
	}
	return &waitingLeaseHandle{callerID: caller.ID, path: finalPath}
}

func (h *waitingLeaseHandle) release() {
	if h == nil || h.path == "" {
		return
	}
	_ = os.Remove(h.path)
	_ = os.Remove(filepath.Dir(h.path))
}

func clearWaitingLeases(id string) {
	if id == "" {
		return
	}
	if waitDir, err := TaskFile(id, "waiting"); err == nil {
		_ = os.RemoveAll(waitDir)
	}
}

func isValidWaitingLease(t TaskMeta, lease taskWaitingLease) bool {
	if lease.ParentAttempts != t.Attempts {
		return false
	}
	if lease.ParentPID > 0 && t.PID > 0 && (lease.ParentPID != t.PID || (lease.ParentStart != "" && t.ProcessStart != "" && lease.ParentStart != t.ProcessStart)) {
		return false
	}
	if lease.WaiterPID <= 0 || lease.WaiterStart == "" {
		return false
	}
	hasTarget := false
	for _, target := range lease.Targets {
		if target != "" && target != t.ID {
			hasTarget = true
			break
		}
	}
	if !hasTarget {
		return false
	}
	if !taskProcessAlive(lease.WaiterPID) {
		return false
	}
	return ProcessStart(lease.WaiterPID) == lease.WaiterStart
}

func taskWaitingLeaseAlive(t TaskMeta) bool {
	if t.ID == "" || t.Ended() || (t.Status != TaskRunning && t.Status != TaskStarting) {
		return false
	}
	waitDir, err := TaskFile(t.ID, "waiting")
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(waitDir)
	if err != nil || len(entries) == 0 {
		return false
	}
	alive := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		fullPath := filepath.Join(waitDir, name)
		data, rerr := os.ReadFile(fullPath)
		if rerr != nil {
			continue
		}
		var lease taskWaitingLease
		if json.Unmarshal(data, &lease) != nil || !isValidWaitingLease(t, lease) {
			_ = os.Remove(fullPath)
			continue
		}
		alive = true
	}
	if !alive {
		_ = os.Remove(waitDir)
	}
	return alive
}
