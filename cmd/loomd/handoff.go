package main

import (
	"context"
	"errors"
	"time"

	"loom/internal/drift"
	"loom/internal/ptyd"
	"loom/internal/server"
)

// handoffSnapshot is the same-host live terminal and Agent run state used
// to compare before and after a lossless ptyd handoff. Terminals are keyed
// by their real ptyd terminal ID; Agents by run ID to the terminal holding
// that run.
type handoffSnapshot struct {
	Terminals map[string]struct{}
	Agents    map[string]string // run → terminal ID
}

func snapshotHandoff(list []ptyd.Info) handoffSnapshot {
	snap := handoffSnapshot{
		Terminals: map[string]struct{}{},
		Agents:    map[string]string{},
	}
	for _, t := range list {
		if !t.Alive || t.ID == "" {
			continue
		}
		snap.Terminals[t.ID] = struct{}{}
		if run := server.AgentRunOf(t); run != "" {
			snap.Agents[run] = t.ID
		}
	}
	return snap
}

// compareHandoff counts terminals still alive with the same terminal ID and
// Agent runs still alive on the same terminal.
func compareHandoff(before, after handoffSnapshot) (keptTerminals, keptAgents int) {
	for id := range before.Terminals {
		if _, ok := after.Terminals[id]; ok {
			keptTerminals++
		}
	}
	for run, term := range before.Agents {
		if afterTerm, ok := after.Agents[run]; ok && afterTerm == term {
			keptAgents++
		}
	}
	return keptTerminals, keptAgents
}

// Variables for tests to shorten the post-handoff observation window.
var (
	handoffAfterWait = 5 * time.Second
	handoffAfterPoll = 100 * time.Millisecond
)

func probeHandoffOnce(ctx context.Context, c *ptyd.Client) ([]ptyd.Info, ptyd.Response, int, error) {
	if c == nil {
		return nil, ptyd.Response{}, 0, errors.New("终端守护进程客户端不可用")
	}
	attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.ListNoSpawnWithHelloContext(attempt)
}

// observeHandoffAfter waits for the replacement ptyd on the same host to
// answer with a different PID and no unclaimed manifest entries, then
// returns its live terminal list. A timeout or unreadable daemon is an
// unknown result, never assumed success or loss.
func observeHandoffAfter(ctx context.Context, c *ptyd.Client, oldPID int) ([]ptyd.Info, error) {
	deadline := time.Now().Add(handoffAfterWait)
	var lastErr error
	for {
		list, hello, unclaimed, err := probeHandoffOnce(ctx, c)
		if err == nil {
			switch {
			case hello.PID <= 0:
				lastErr = errors.New("新 ptyd 未报告实例 pid")
			case hello.PID == oldPID:
				lastErr = errors.New("ptyd 仍是旧实例")
			case unclaimed > 0:
				lastErr = errors.New("仍有终端等待接管")
			default:
				return list, nil
			}
		} else {
			lastErr = err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		timer := time.NewTimer(handoffAfterPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (f *features) setHandoff(r drift.HandoffReport) {
	if f != nil && f.drift != nil {
		f.drift.SetHandoff(&r)
	}
}

// failHandoff records a failed handoff only when a hot restart request was
// queued or running, so idle restarts and unrelated failures keep no stale
// "queued" state.
func (f *features) failHandoff(err error) {
	if err != nil {
		f.failHandoffReason(err.Error())
	}
}

func (f *features) failHandoffReason(reason string) {
	if f == nil || f.drift == nil {
		return
	}
	h := f.drift.Handoff()
	if h == nil || (h.Status != drift.HandoffQueued && h.Status != drift.HandoffRunning) {
		return
	}
	f.setHandoff(drift.HandoffReport{Status: drift.HandoffFailed, Reason: reason})
}

// ptydRestartGate refuses a ptyd restart when a supervisor exists but its
// identity or version cannot be confirmed, so an old supervisor cannot
// misreport the handoff. An unsupervised serve has no supervisor watching
// ptyd and passes.
func (a stackArgs) ptydRestartGate() string {
	if a.supervisor <= 0 {
		return ""
	}
	if len(a.supervisorPIDs()) == 0 {
		return "启动 Argo 的看护进程已不在运行或身份/版本无法确认；请先重启看护进程并确认已是当前版本，再重启终端守护进程"
	}
	return ""
}
