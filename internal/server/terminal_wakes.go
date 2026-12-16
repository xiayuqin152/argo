package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"

	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

const (
	agentPendingMax = 3
	// Keep a bounded inspection window, aligned with the seven-day wake
	// horizon and session-trash undo window. Pending messages never expire.
	terminalWakeHistoryTTL = 7 * 24 * time.Hour
	terminalWakeHistoryMax = 1000
)

var errWakeClosed = errors.New("发起方终端已关闭或已不再运行该 Agent")

var terminalWakesState = statefile.Register(statefile.Kind{
	Text: statefile.UserText, Name: "terminal-wakes", Class: "terminal-wakes", Label: "终端定时消息与回传记录",
	Root: statefile.StateRoot, Glob: "terminal-wakes.json", Current: 3,
	Steps: []statefile.Step{{From: 1, Up: upgradeTerminalWakes}, {From: 2, Up: statefile.SameShape}},
})

type terminalWake struct {
	ID         string                `json:"id"`
	Terminal   string                `json:"terminal"`
	Origin     terminalAgentIdentity `json:"origin"`
	Text       string                `json:"text"`
	Source     string                `json:"source"`
	NotBefore  time.Time             `json:"notBefore"`
	CreatedAt  time.Time             `json:"createdAt"`
	Status     string                `json:"status"` // observing | pending | dispatching | delivered | discarded | cancelled
	FinishedAt time.Time             `json:"finishedAt,omitzero"`
	Reason     string                `json:"reason,omitempty"`
	Retry      terminalRetry         `json:"retry,omitzero"`
	Condition  wakeCondition         `json:"condition,omitzero"`
	// Server-observed source for local retries and hosted deliveries.
	Destination deliveryDestination `json:"destination,omitzero"`
}

type wakeTarget struct{ terminal, source string }

func (d deliveryDestination) retrySource() string {
	return cmp.Or(d.SessionSource, d.Native)
}

// Cooldown follows the PTY or hosted file, including older tmux receipts.
func (it terminalWake) target() wakeTarget {
	if it.Destination.Kind == "" {
		return wakeTarget{terminal: it.Terminal}
	}
	return wakeTarget{it.Terminal, it.Destination.Native}
}

type terminalWakesFile struct {
	Version int            `json:"version"`
	Items   []terminalWake `json:"items"`
}

func upgradeTerminalWakes(b []byte) ([]byte, error) {
	var f terminalWakesFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	for i := range f.Items {
		if it := &f.Items[i]; it.Status == "pending" {
			// v1 never captured an origin. Keep the text and audit trail;
			// migration has no accurate delivery/finish time to invent.
			it.Status, it.Reason = "discarded", "旧版记录缺少原 Agent 会话身份，已弃送"
		}
	}
	return json.Marshal(f)
}

type wakeSummary struct {
	Count      int       `json:"count"`
	Next       time.Time `json:"next"`
	Conditions int       `json:"conditions,omitempty"`
}

func (v *wakeSummary) add(at time.Time) {
	v.Count++
	if v.Next.IsZero() || at.Before(v.Next) {
		v.Next = at
	}
}

type terminalWakes struct {
	s                   *Server
	path                string
	advanceMu           sync.Mutex // serializes advanceConditions (lock order: advanceMu -> writeMu -> mu)
	writeMu             sync.Mutex // serializes mutations, disk writes and reloads
	mu                  sync.Mutex
	items               []terminalWake
	byTerminal          map[string][]int
	hasPending          bool
	hasPendingCondition bool
	nextDue             time.Time
	needsPrune          bool
	nextPrune           time.Time
	loadErr             error
	untext              func()
}

func minNonZeroTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if b.Before(a) {
		return b
	}
	return a
}

func computeNextPrune(items []terminalWake, prunedAt time.Time) time.Time {
	var next time.Time
	finishedCount := 0
	for i := range items {
		it := &items[i]
		switch it.Status {
		case "delivered", "discarded", "cancelled":
			finishedCount++
			if !it.FinishedAt.IsZero() {
				next = minNonZeroTime(next, it.FinishedAt.Add(terminalWakeHistoryTTL))
			}
		}
	}
	if finishedCount > terminalWakeHistoryMax {
		for i := range items {
			it := &items[i]
			if it.Status == "delivered" && !it.FinishedAt.IsZero() {
				settle := it.FinishedAt.Add(queueSettle)
				if prunedAt.IsZero() || settle.After(prunedAt) {
					next = minNonZeroTime(next, settle)
				}
			}
		}
	}
	return next
}

func (h *terminalWakes) setItemsLocked(items []terminalWake, needsPrune bool, prunedAt time.Time) {
	h.items = items
	h.needsPrune = needsPrune
	var byTerminal map[string][]int
	var hasPending bool
	var hasPendingCondition bool
	var nextDue time.Time
	if len(items) > 0 {
		byTerminal = make(map[string][]int)
		for i := range items {
			it := &items[i]
			byTerminal[it.Terminal] = append(byTerminal[it.Terminal], i)
			if it.Status == "pending" {
				if !hasPending || it.NotBefore.Before(nextDue) {
					hasPending = true
					nextDue = it.NotBefore
				}
			}
			if it.Source == conditionSource && conditionPending(*it) {
				hasPendingCondition = true
			}
		}
	}
	h.byTerminal = byTerminal
	h.hasPending = hasPending
	h.hasPendingCondition = hasPendingCondition
	h.nextDue = nextDue
	h.nextPrune = computeNextPrune(items, prunedAt)
}

func openTerminalWakes(s *Server) (*terminalWakes, error) {
	path, err := paths.State("terminal-wakes.json")
	if err != nil {
		return nil, err
	}
	h := &terminalWakes{s: s, path: path}
	h.reload()
	var ro *statefile.ReadOnlyError
	if h.loadErr != nil && !errors.As(h.loadErr, &ro) {
		return nil, h.loadErr
	}
	unreload := statefile.OnTextRewritten(h.reload)
	unlock := statefile.LockText(terminalWakesState.Name, h.lockText)
	h.untext = func() { unreload(); unlock() }
	return h, nil
}

func (h *terminalWakes) reload() {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	before, _ := h.snapshot()
	h.reloadLocked()
	h.stopRewrittenConditions(before)
}

func (h *terminalWakes) lockText(path string, fn func() error) error {
	if path != h.path {
		return fn()
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	before, _ := h.snapshot()
	if err := fn(); err != nil {
		return err
	}
	h.reloadLocked()
	h.stopRewrittenConditions(before)
	return nil
}

func (h *terminalWakes) reloadLocked() {
	d, err := terminalWakesState.Load(h.path)
	var items []terminalWake
	if err == nil && d.ReadOnly {
		err = &statefile.ReadOnlyError{Kind: terminalWakesState, Path: h.path, Version: d.From}
	}
	if err == nil && d.Data != nil {
		var f terminalWakesFile
		err = json.Unmarshal(d.Data, &f)
		if err == nil {
			items = f.Items
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loadErr = err
	h.setItemsLocked(items, len(items) > 0, time.Time{})
}

func (it terminalWake) historyAt() time.Time {
	if !it.FinishedAt.IsZero() {
		return it.FinishedAt
	}
	return it.CreatedAt
}

// retainTerminalWakes preserves pending items and the latest receipt still
// needed for each terminal's restart-safe submit cooldown. Those receipts
// may temporarily exceed the history cap; dropping them could submit twice.
// Legacy receipts without a finish time only compete for the cap (ordered
// by creation time), so migration explanations do not expire immediately
// just because their original message was created more than a week ago.
func retainTerminalWakes(items []terminalWake, now time.Time) []terminalWake {
	keep := make([]bool, len(items))
	var finished []int
	lastSent := map[wakeTarget]int{}
	lastRetry := map[wakeTarget]int{}
	unfinished := 0
	cutoff := now.Add(-terminalWakeHistoryTTL)
	for i, it := range items {
		if it.Source == terminalContinueSource {
			// Retry budgets belong to the source, even on a shared PTY or
			// hard-linked copies. A scoped retry supersedes a legacy one.
			d := it.Destination
			if d.SessionSource != "" {
				delete(lastRetry, it.target())
			}
			lastRetry[wakeTarget{it.Terminal, d.retrySource()}] = i
		}
		switch it.Status {
		case "delivered", "discarded", "cancelled":
		default:
			keep[i] = true
			unfinished++
			continue
		}
		if !it.FinishedAt.IsZero() && it.FinishedAt.Before(cutoff) {
			continue
		}
		finished = append(finished, i)
		if it.Status == "delivered" && !it.FinishedAt.IsZero() && now.Sub(it.FinishedAt) < queueSettle {
			if prev, ok := lastSent[it.target()]; !ok || it.FinishedAt.After(items[prev].FinishedAt) {
				lastSent[it.target()] = i
			}
		}
	}
	for _, i := range lastSent {
		keep[i] = true
	}
	slices.SortFunc(finished, func(i, j int) int {
		if c := items[j].historyAt().Compare(items[i].historyAt()); c != 0 {
			return c
		}
		return j - i // retain newer insertions when timestamps tie
	})
	n := len(lastSent)
	// History pressure must not erase the current error's dedupe/cancel or
	// retry budget. Like the short-lived submit receipts, these may exceed
	// the history count cap within the existing seven-day audit window.
	for _, i := range lastRetry {
		it := items[i]
		if !keep[i] && !it.Retry.Settled && (it.FinishedAt.IsZero() || !it.FinishedAt.Before(cutoff)) {
			keep[i] = true
			n++
		}
	}
	for _, i := range finished {
		if n >= terminalWakeHistoryMax {
			break
		}
		if !keep[i] {
			keep[i] = true
			n++
		}
	}
	out := make([]terminalWake, 0, unfinished+n)
	for i, it := range items {
		if keep[i] {
			out = append(out, it)
		}
	}
	return out
}

func (h *terminalWakes) snapshot() ([]terminalWake, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.items), h.loadErr
}

// The caller holds writeMu. Readers see the last committed snapshot while
// serialization/fsync runs, and a failed mutation leaves that snapshot intact.
func (h *terminalWakes) save(items []terminalWake, now time.Time) error {
	return h.saveRetained(retainTerminalWakes(items, now), now)
}

func (h *terminalWakes) saveRetained(items []terminalWake, now time.Time) error {
	h.mu.Lock()
	err := h.loadErr
	h.mu.Unlock()
	if err != nil {
		return err
	}
	if err := terminalWakesState.Write(h.path, terminalWakesFile{Version: terminalWakesState.Current, Items: items}); err != nil {
		return err
	}
	h.mu.Lock()
	h.setItemsLocked(items, false, now)
	h.mu.Unlock()
	return nil
}

func (h *terminalWakes) hasHistory(id string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.byTerminal[id]) != 0
}

func (h *terminalWakes) list(id string) []terminalWake {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.items) == 0 {
		return []terminalWake{}
	}
	idxs := h.byTerminal[id]
	out := make([]terminalWake, 0, len(idxs))
	for _, i := range idxs {
		out = append(out, h.items[i])
	}
	return out
}

func (h *terminalWakes) listAt(id string, d deliveryDestination) []terminalWake {
	return slices.DeleteFunc(h.list(id), func(it terminalWake) bool { return !it.Destination.sameSource(d) })
}

func (h *terminalWakes) summary(id string) *wakeSummary {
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
	v := &wakeSummary{}
	for _, i := range idxs {
		it := h.items[i]
		if conditionPending(it) {
			if it.Source == "wake" {
				v.add(it.NotBefore)
			}
			if it.Source == conditionSource {
				v.Count++
				v.Conditions++
			}
		}
	}
	if v.Count == 0 {
		return nil
	}
	return v
}

func (h *terminalWakes) add(id string, origin terminalAgentIdentity, text, source string, at time.Time) (terminalWake, error) {
	return h.addDestination(id, origin, text, source, at, deliveryDestination{})
}

func (h *terminalWakes) addDestination(id string, origin terminalAgentIdentity, text, source string, at time.Time, destination deliveryDestination) (terminalWake, error) {
	if !origin.Valid() {
		return terminalWake{}, errWakeOrigin
	}
	text, err := checkQueueText(text)
	if err != nil {
		return terminalWake{}, err
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return terminalWake{}, err
	}
	if source == "wake" {
		n := 0
		for _, it := range items {
			if it.Terminal == id && it.Destination.sameSource(destination) && conditionPending(it) && (it.Source == "wake" || it.Source == conditionSource) {
				n++
			}
		}
		if n >= agentPendingMax {
			return terminalWake{}, invalid("Agent 待发消息最多 %d 条", agentPendingMax)
		}
	}
	it := terminalWake{ID: queueID(), Terminal: id, Origin: origin, Destination: destination, Text: text, Source: source, NotBefore: at.UTC(), CreatedAt: time.Now().UTC(), Status: "pending"}
	items = append(items, it)
	if err := h.save(items, it.CreatedAt); err != nil {
		return terminalWake{}, err
	}
	h.changed(id)
	return it, nil
}

func (h *terminalWakes) changed(id string) {
	if h.s.conditions != nil {
		h.s.conditions.kick()
	}
	if len(id) > 9 && id[:9] == "external:" {
		h.s.agents.publish(agentEvent{External: true})
		h.s.external.mu.Lock()
		for ch := range h.s.external.subs {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		h.s.external.mu.Unlock()
		return
	}
	if info, err := h.s.PTY.Get(id); err == nil {
		h.s.agents.publish(agentEvent{WS: info.WS, Terminal: id, Wakes: true})
	}
}

func (h *terminalWakes) cancel(id, wake string) error {
	return h.cancelAt(id, wake, deliveryDestination{})
}

func (h *terminalWakes) cancelAt(id, wake string, destination deliveryDestination) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(items, func(it terminalWake) bool {
		return it.Terminal == id && it.ID == wake && it.Destination.sameSource(destination)
	})
	if i < 0 {
		return errNoItem
	}
	if !conditionPending(items[i]) {
		return errHeld{"这条消息已是 " + items[i].Status + " 状态，不能取消"}
	}
	now := time.Now().UTC()
	items[i].Status, items[i].FinishedAt = "cancelled", now
	if err := h.save(items, now); err != nil {
		return err
	}
	h.changed(id)
	return nil
}

// deliverDue uses the terminal submit lock and both state and screen guards.
// No browser subscription or working-state event is created while it waits.
func (h *terminalWakes) deliverDue(now time.Time) {
	h.deliverDueTo(now, "")
}

// An explicit continue-now request can only dispatch its own terminal. The
// daemon uses an empty id, sharing the same host cooldown and input guards.
func (h *terminalWakes) deliverDueTo(now time.Time, terminal string) {
	h.mu.Lock()
	idle := h.loadErr != nil || len(h.items) == 0 ||
		(!(h.hasPending && !now.Before(h.nextDue)) && !h.needsPrune && (h.nextPrune.IsZero() || now.Before(h.nextPrune)))
	h.mu.Unlock()
	if idle {
		return
	}
	if h.s != nil && h.s.continues != nil {
		h.s.continues.errorClaims.RLock()
		defer h.s.continues.errorClaims.RUnlock()
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return
	}
	// As with the managed queue, allow the CLI to acknowledge a submitted
	// message before another one enters its still-idle-looking input box.
	// Receipts supply the cooldown across a daemon restart as well.
	lastSent := map[wakeTarget]time.Time{}
	var lastAuto time.Time
	var due []int
	for i, it := range items {
		if it.Status == "delivered" && it.FinishedAt.After(lastSent[it.target()]) {
			lastSent[it.target()] = it.FinishedAt
		}
		if it.Source == terminalContinueSource && it.Status == "delivered" {
			lastAuto = maxTime(lastAuto, it.FinishedAt)
		}
		if it.Status == "pending" && !now.Before(it.NotBefore) && (terminal == "" || it.Terminal == terminal) {
			due = append(due, i)
		}
	}
	slices.SortStableFunc(due, func(i, j int) int { return items[i].NotBefore.Compare(items[j].NotBefore) })
	changed := false
	for _, i := range due {
		it := &items[i]
		if it.Source == terminalContinueSource && !lastAuto.IsZero() && now.Sub(lastAuto) < terminalContinueSpacing {
			continue
		}
		before := *it
		var waitAfter time.Time
		if sent := lastSent[it.target()]; !sent.IsZero() && now.Sub(sent) < queueSettle {
			waitAfter = sent
		}
		var err error
		if it.Source == conditionSource {
			if !now.Before(it.Condition.ResolvedAt.Add(terminalWakeHistoryTTL)) {
				err = errors.New("条件结果已等待 7 天，已停止投递")
			} else {
				err = h.s.conditionSource(*it, true)
			}
			if err == nil {
				it.Status = "dispatching"
				if saveErr := h.save(items, now); saveErr != nil {
					log.Printf("condition dispatch: %v", saveErr)
					it.Status = "pending"
					continue
				}
				err = h.writeWakeInput(*it, waitAfter)
			}
		} else {
			if it.Destination.Kind != "" {
				it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), "发送已开始，请检查原终端确认结果"
				if err := h.save(items, now); err != nil {
					*it = before
					continue
				}
			}
			err = h.writeWakeInput(*it, waitAfter)
			if it.Destination.Kind != "" {
				*it = before
			}
		}
		var remote *ptyd.RemoteError
		if errors.As(err, &remote) && (remote.Code() == "terminal_not_found" || remote.Code() == "terminal_exited") {
			err = errWakeClosed
		}
		if err == nil {
			it.Status, it.FinishedAt, it.Reason = "delivered", now.UTC(), ""
			lastSent[it.target()] = it.FinishedAt
			if it.Source == terminalContinueSource {
				lastAuto = it.FinishedAt
			}
		} else if errors.Is(err, errWakeClosed) || errors.Is(err, errWakeOrigin) {
			it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), err.Error()
		} else {
			if it.Source == terminalContinueSource {
				it.Status, it.FinishedAt = "discarded", now.UTC()
			}
			if it.Source == conditionSource {
				var held errHeld
				var refused refusal
				if errors.As(err, &held) || errors.As(err, &refused) && refused.stage == errAgentWaiting {
					it.Status = "pending"
				} else {
					it.Status, it.FinishedAt = "discarded", now.UTC()
				}
			}
			// A refusal before Enter after a successful paste is already in the
			// input box: keep a receipt, never paste it a second time.
			var refused refusal
			if wakeRefusedAfterPaste(err) || it.Destination.Kind != "" && errors.As(err, &refused) {
				it.Status, it.FinishedAt = "discarded", now.UTC()
			}
			it.Reason = err.Error()
		}
		if *it != before || it.Destination.Kind != "" {
			changed = true
			if err := h.save(items, now); err != nil {
				// A terminal side effect cannot be rolled back: retain the
				// receipt in memory so the next tick never pastes it again.
				h.mu.Lock()
				h.setItemsLocked(slices.Clone(items), true, time.Time{})
				h.mu.Unlock()
				log.Printf("terminal wake %s: save delivery receipt: %v", it.ID, err)
			}
			h.changed(it.Terminal)
		}
	}
	// Expire history even when no pending message is due or its hold reason
	// has not changed. Read-only documents returned before any pruning.
	if !changed {
		h.mu.Lock()
		shouldPrune := h.needsPrune || (!h.nextPrune.IsZero() && !now.Before(h.nextPrune))
		h.mu.Unlock()
		if shouldPrune {
			retained := retainTerminalWakes(items, now)
			if len(retained) != len(items) {
				if err := h.saveRetained(retained, now); err != nil {
					log.Printf("terminal wakes: save retained history: %v", err)
				}
			} else {
				h.mu.Lock()
				h.needsPrune = false
				h.nextPrune = computeNextPrune(h.items, now)
				h.mu.Unlock()
			}
		}
	}
}

// deliverOrigin is the one deferred delivery primitive for self-wakes and
// approval feedback. Identities have already come from the authenticated
// socket or the stored approval, never from a caller-supplied destination.
func (s *Server) deliverOrigin(run, terminal string, origin terminalAgentIdentity, text, source string, at time.Time, ref *QueueOrigin) (any, error) {
	if run != "" {
		// Automatic input always enters the queue, whose delivery loop checks
		// the user's draft even when the managed Agent is already Done.
		return s.Deliver(run, text, DeliverOptions{Submit: true, Source: source, NotBefore: at, When: "queue", Target: &origin, Origin: ref})
	}
	return s.wakes.add(terminal, origin, text, source, at)
}

func (s *Server) getTerminalWakes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"items": s.wakes.listAt(r.PathValue("id"), deliveryDestination{})})
}

func (s *Server) postTerminalWake(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text      string            `json:"text"`
		NotBefore time.Time         `json:"notBefore"`
		Condition *conditionRequest `json:"condition,omitempty"`
	}
	if err := decode(r, queueMaxBody, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Condition != nil {
		if !body.NotBefore.IsZero() {
			fail(w, invalid("condition 与 notBefore 互斥"))
			return
		}
		s.postConditionWake(w, r, body.Text, *body.Condition)
		return
	}
	if err := checkNotBefore(body.NotBefore, time.Now()); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	origin, err := s.captureTerminalOrigin(id, cliCallerFrom(r.Context()).Peer)
	if err != nil {
		fail(w, err)
		return
	}
	text, err := checkQueueText(body.Text)
	if err != nil {
		fail(w, err)
		return
	}
	it, err := s.deliverOrigin("", id, origin, "[Argo 定时] "+text, "wake", body.NotBefore, nil)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

func (s *Server) cancelTerminalWake(w http.ResponseWriter, r *http.Request) {
	if err := s.wakes.cancel(r.PathValue("id"), r.PathValue("wake")); err != nil {
		if errors.Is(err, errNoItem) {
			writeError(w, http.StatusNotFound, err)
			return
		}
		queueFail(w, err)
		return
	}
	s.getTerminalWakes(w, r)
}
