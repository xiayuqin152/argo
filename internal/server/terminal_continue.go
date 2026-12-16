package server

// Hand-started CLIs have no run directory. Their bounded error-retry state
// lives with the deferred input receipt, bound to the original native session.
import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

const terminalContinueSource = "auto-continue"
const terminalContinueSpacing = 5 * time.Second

type terminalRetry struct {
	ErrorAt   time.Time `json:"errorAt,omitzero"`
	AutoRound int       `json:"autoRound,omitempty"`
	AutoLimit int       `json:"autoLimit,omitempty"`
	Kind      string    `json:"kind,omitempty"`
	Settled   bool      `json:"settled,omitempty"`
}

type terminalContinueView struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	WakeAt    time.Time `json:"wakeAt,omitzero"`
	AutoRound int       `json:"autoRound"`
	AutoLimit int       `json:"autoLimit"`
	Reason    string    `json:"reason,omitempty"`
}

func retryView(it terminalWake) *terminalContinueView {
	v := &terminalContinueView{ID: it.ID, Status: it.Status, AutoRound: it.Retry.AutoRound, AutoLimit: it.Retry.AutoLimit, Reason: it.Reason}
	if it.Status == "pending" {
		v.WakeAt = it.NotBefore
	}
	return v
}

func (h *terminalWakes) continueView(id string, origin terminalAgentIdentity) *terminalContinueView {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.items) == 0 {
		return nil
	}
	idxs := h.byTerminal[id]
	if len(idxs) == 0 {
		return nil
	}
	for k := len(idxs) - 1; k >= 0; k-- {
		it := h.items[idxs[k]]
		if it.Source == terminalContinueSource && it.Origin.Matches(origin) {
			if it.Retry.Settled {
				return nil
			}
			return retryView(it)
		}
	}
	return nil
}

// Use the task runner's exponential backoff and cap. Rate limits start one
// step later; broken streams use the gateway delay. No error text is stored.
func terminalRetryKind(a model.Agent) string {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		if a.Entries[i].Role != "error" {
			continue
		}
		t := strings.ToLower(a.Entries[i].Text)
		if strings.Contains(t, "429") || strings.Contains(t, "rate limit") || strings.Contains(t, "too many requests") {
			return "rate-limit"
		}
		if strings.Contains(t, "stream disconnected") || strings.Contains(t, "stream error") || strings.Contains(t, "stream closed") || strings.Contains(t, "disconnect") {
			return "stream"
		}
		break
	}
	return "gateway"
}

func terminalRetryDelay(kind string, round int) time.Duration {
	if kind == "rate-limit" {
		round++
	}
	return providers.AutoContinueDelay(round - 1)
}

// Reserve a host-local slot under writeMu. Persisted pending entries preserve
// the spacing on restart; deliverDue also spaces overdue entries after sleep.
func terminalRetrySlot(items []terminalWake, at time.Time) time.Time {
	for {
		next := at
		for _, it := range items {
			if it.Source == terminalContinueSource && it.Status == "pending" && at.Sub(it.NotBefore) > -terminalContinueSpacing && at.Sub(it.NotBefore) < terminalContinueSpacing {
				next = maxTime(next, it.NotBefore.Add(terminalContinueSpacing))
			}
		}
		if next.Equal(at) {
			return at
		}
		at = next
	}
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Local and hosted terminals use the same native evidence at scheduling
// and delivery. A failed acknowledgement does not lift a user's Stop.
func terminalRetryable(a *model.Agent) bool {
	return a.Status == model.Failed && a.Upstream && !a.Quota && !a.AutoContinueHeld
}

// A phone Stop ends the previous retry sequence even when its acknowledgement
// is itself an upstream error.
func terminalRetrySettled(prev *terminalWake, u *terminalUnmanaged, snap *model.Snapshot) bool {
	if prev.Retry.Settled {
		return false
	}
	a := &snap.Agents[0]
	return a.AutoContinueHeld || a.StatusAt.After(prev.Retry.ErrorAt) &&
		(u.State == string(state.Done) || u.State == string(state.Waiting) || madeProgressSince(*snap, state.State(u.State), prev.CreatedAt))
}

// observeContinue is called by the daemon, independently of page reads. A
// native upstream failure and the terminal's reconciled Error must agree.
func (h *terminalWakes) observeContinue(info ptyd.Info, u *terminalUnmanaged, native *unmanagedNative, now time.Time) error {
	return h.observeContinueAt(info, u, native, now, deliveryDestination{})
}

// needsContinueObserve checks under h.mu (without writeMu or cloning h.items)
// whether observeContinueAt has any pending discard, new retry, or settlement
// work for info.
func (h *terminalWakes) needsContinueObserve(info ptyd.Info, u *terminalUnmanaged, native *unmanagedNative) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.loadErr != nil {
		return false, h.loadErr
	}
	prevIdx := -1
	for _, idx := range h.byTerminal[info.ID] {
		it := h.items[idx]
		if it.Source != terminalContinueSource {
			continue
		}
		if u == nil || !info.Alive || agentOf(info) != nil || !it.Origin.Matches(u.identity) {
			if it.Status == "pending" {
				return true, nil
			}
			continue
		}
		prevIdx = idx
	}
	if u != nil && u.identity.Valid() && native != nil && native.Snap != nil && len(native.Snap.Agents) > 0 {
		a := &native.Snap.Agents[0]
		if u.State == string(state.Error) && terminalRetryable(a) && !a.StatusAt.IsZero() {
			if prevIdx < 0 || !h.items[prevIdx].Retry.ErrorAt.Equal(a.StatusAt) {
				return true, nil
			}
		} else if prevIdx >= 0 && terminalRetrySettled(&h.items[prevIdx], u, native.Snap) {
			return true, nil
		}
	}
	return false, nil
}

func (h *terminalWakes) observeContinueAt(info ptyd.Info, u *terminalUnmanaged, native *unmanagedNative, now time.Time, destination deliveryDestination) error {
	need, err := h.needsContinueObserve(info, u, native)
	if err != nil || !need {
		return err
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return err
	}
	dirty, prev := false, -1
	for i := range items {
		it := &items[i]
		if it.Terminal != info.ID || it.Source != terminalContinueSource {
			continue
		}
		if u == nil || !info.Alive || agentOf(info) != nil || !it.Origin.Matches(u.identity) {
			if it.Status == "pending" {
				it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), errWakeOrigin.Error()
				dirty = true
			}
			continue
		}
		prev = i
	}
	if u != nil && u.identity.Valid() && native != nil && native.Snap != nil && len(native.Snap.Agents) > 0 {
		a := &native.Snap.Agents[0]
		if u.State == string(state.Error) && terminalRetryable(a) && !a.StatusAt.IsZero() {
			if prev < 0 || !items[prev].Retry.ErrorAt.Equal(a.StatusAt) {
				round, limit := 1, autoResumeLimit
				if prev >= 0 && !items[prev].Retry.Settled {
					round, limit = items[prev].Retry.AutoRound+1, items[prev].Retry.AutoLimit
				}
				// New evidence supersedes an older unsubmitted retry.
				if prev >= 0 && items[prev].Status == "pending" {
					items[prev].Status, items[prev].FinishedAt, items[prev].Reason = "discarded", now.UTC(), "已有新的回合状态，已停止旧续跑"
				}
				kind := terminalRetryKind(*a)
				it := terminalWake{ID: queueID(), Terminal: info.ID, Origin: u.identity, Destination: destination, Source: terminalContinueSource,
					Text:      fmt.Sprintf("[Argo 自动续跑] 上一轮因上游错误中断（第 %d/%d 次）。先检查已完成的操作和当前状态，再继续原任务；需要用户决定时请提问。", min(round, limit), limit),
					CreatedAt: now.UTC(), Status: "pending", Retry: terminalRetry{ErrorAt: a.StatusAt.UTC(), AutoRound: min(round, limit), AutoLimit: limit, Kind: kind}}
				if round > limit {
					it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), fmt.Sprintf("已达到 %d 次上限，已停止自动续跑", limit)
				} else {
					it.NotBefore = terminalRetrySlot(items, now.Add(terminalRetryDelay(kind, round))).UTC()
				}
				items, dirty = append(items, it), true
			}
		} else if prev >= 0 && terminalRetrySettled(&items[prev], u, native.Snap) {
			it := &items[prev]
			it.Retry.Settled, dirty = true, true
			if it.Status == "pending" {
				it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), "Agent 已继续或在等你，已停止自动续跑"
			}
		}
	}
	if !dirty {
		return nil
	}
	if err := h.save(items, now); err != nil {
		return err
	}
	h.changed(info.ID)
	return nil
}

// observeLocalTerminalErrors observes local unmanaged terminals for upstream
// errors using pollOnly=true cached bindings and returns the per-terminal
// unmanaged observations so agentHub.poll can reuse them on the same tick.
func (c *continueEngine) observeLocalTerminalErrors(list []ptyd.Info) map[string]*terminalUnmanaged {
	return c.observeLocalTerminalErrorsWith(context.Background(), list, nil)
}

func (c *continueEngine) observeLocalTerminalErrorsWith(ctx context.Context, list []ptyd.Info, fg func(int) []providers.ForegroundProcess) map[string]*terminalUnmanaged {
	st, err := c.settingsSnapshot()
	if err != nil || !st.Errors {
		return nil
	}
	var procScan manualRunTitles
	if fg == nil {
		fg = procScan.foregroundReader()
	}
	now := c.now()
	var polled map[string]*terminalUnmanaged
	for _, info := range list {
		var u *terminalUnmanaged
		var native *unmanagedNative
		if info.Alive && info.PID > 0 && agentOf(info) == nil {
			u, native = c.s.unmanagedPollRead(ctx, info, c.s.terminalObservations.foreground(info, fg))
			if ctx.Err() != nil {
				return nil
			}
			if polled == nil {
				polled = make(map[string]*terminalUnmanaged)
			}
			polled[info.ID] = u
		}
		need, err := c.s.wakes.needsContinueObserve(info, u, native)
		if err != nil {
			log.Printf("terminal auto-continue %s: %v", info.ID, err)
			continue
		}
		if !need {
			continue
		}
		c.errorClaims.RLock()
		st, serr := c.settingsSnapshot()
		if serr == nil && st.Errors {
			if err := c.s.wakes.observeContinue(info, u, native, now); err != nil {
				log.Printf("terminal auto-continue %s: %v", info.ID, err)
			}
		}
		c.errorClaims.RUnlock()
	}
	return polled
}

func (c *continueEngine) observeTerminalErrors(list []ptyd.Info) {
	c.observeLocalTerminalErrors(list)
	c.observeHostedErrors(c.now())
}

// Switching off and the final delivery check are ordered by errorClaims.
func (h *terminalWakes) cancelContinues() error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return err
	}
	now, dirty := time.Now().UTC(), false
	for i := range items {
		if it := &items[i]; it.Source == terminalContinueSource && it.Status == "pending" {
			it.Status, it.FinishedAt, it.Reason = "cancelled", now, "已关闭出错后自动续跑"
			dirty = true
		}
	}
	if !dirty {
		return nil
	}
	if err := h.save(items, now); err != nil {
		return err
	}
	for _, it := range items {
		if it.Source == terminalContinueSource && it.FinishedAt.Equal(now) {
			h.changed(it.Terminal)
		}
	}
	return nil
}

// Called under the submit lock, against freshly read native evidence. An
// error retry never waits behind a draft/dialog or follows a newer turn.
func terminalContinueCurrent(u *terminalUnmanaged, native *unmanagedNative, errorAt time.Time) bool {
	return u != nil && u.State == string(state.Error) && u.Ask == nil && native != nil && native.Snap != nil && len(native.Snap.Agents) > 0 &&
		terminalRetryable(&native.Snap.Agents[0]) && native.Snap.Agents[0].StatusAt.Equal(errorAt)
}

func (h *terminalWakes) writeWakeInput(it terminalWake, waitAfter time.Time) error {
	var errorAt time.Time
	if it.Source == terminalContinueSource {
		st, err := h.s.continues.settingsSnapshot()
		if err != nil {
			return err
		}
		if !st.Errors {
			return errHeld{"已关闭出错后自动续跑"}
		}
		errorAt = it.Retry.ErrorAt
		if errorAt.IsZero() {
			return errHeld{"续跑记录缺少上游错误时间，没有自动写入"}
		}
	}
	user := false
	text := pasteStart + it.Text + pasteEnd
	if it.Source == conditionSource {
		text = pasteStart + conditionMessage(it) + pasteEnd
	}
	return h.s.deliveryTarget(it).writeInput(terminalInput{Data: &text, User: &user, Submit: true, Guard: true, automatic: true, origin: it.Origin, waitAfter: waitAfter, errorAt: errorAt})
}

func (s *Server) terminalContinue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	origin, err := s.captureTerminalOrigin(id, cliCallerFrom(r.Context()).Peer)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.wakes.continueView(id, origin))
}

func (s *Server) continueTerminalNow(w http.ResponseWriter, r *http.Request) {
	id, wake := r.PathValue("id"), r.PathValue("wake")
	h := s.wakes
	// A stale card must not bring a retry back or retarget a replacement CLI.
	err := func() error {
		h.writeMu.Lock()
		defer h.writeMu.Unlock()
		items, err := h.snapshot()
		if err != nil {
			return err
		}
		for i := range items {
			it := &items[i]
			if it.Terminal == id && it.ID == wake && it.Source == terminalContinueSource && it.Status == "pending" {
				it.NotBefore = time.Now().UTC()
				return h.save(items, it.NotBefore)
			}
		}
		return errNoItem
	}()
	if err != nil {
		if errors.Is(err, errNoItem) {
			writeError(w, http.StatusConflict, err)
		} else {
			fail(w, err)
		}
		return
	}
	h.deliverDueTo(time.Now(), id)
	s.getTerminalWakes(w, r)
}
