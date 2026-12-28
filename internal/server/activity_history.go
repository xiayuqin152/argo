package server

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/redact"
	"loom/internal/sessions"
)

// History supplement bounds. The cached ReadChatUserTurns reader covers the
// latest 200 turns (from at most 256 MiB) per transcript incrementally; older
// records are read in bounded pages, so one request never walks whole large
// transcripts without limit and always reports when it stops early.
const (
	activityHistoryMaxRuns       = 64
	activityHistoryWindowBudget  = 1 << 30 // aggregate upper bound on cold reader windows
	activityHistoryPageTurns     = 64
	activityHistoryPageBudget    = 1 << 20
	activityHistorySourceBudget  = 4 << 20
	activityHistoryRequestBudget = 16 << 20
)

const (
	activityHistoryReasonRuns       = "部分托管运行记录无法读取"
	activityHistoryReasonBinding    = "部分会话绑定无法读取"
	activityHistoryReasonSource     = "部分历史会话来源无法识别"
	activityHistoryReasonMissing    = "部分历史会话记录缺失"
	activityHistoryReasonUnreadable = "部分历史会话记录无法读取"
	activityHistoryReasonDamaged    = "部分历史记录损坏，结果可能不完整"
	activityHistoryReasonBudget     = "历史读取超出预算，结果可能不完整"
	activityHistoryReasonTooMany    = "历史运行较多，结果可能不完整"
	activityHistoryReasonChanging   = "部分历史会话正在变化，结果可能不完整"
	activityHistoryReasonNoTime     = "部分历史消息缺少时间"
)

// activityHistoryView is the optional history status in GET /api/activity
// responses. Reason is a short generic explanation and never carries paths,
// credentials or raw file errors.
type activityHistoryView struct {
	Partial bool   `json:"partial"`
	Reason  string `json:"reason,omitempty"`
}

type activityHistoryCollector struct {
	reasons []string
	seen    map[string]bool
}

func (c *activityHistoryCollector) mark(reason string) {
	if reason == "" || c.seen[reason] {
		return
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[reason] = true
	c.reasons = append(c.reasons, reason)
}

func (c *activityHistoryCollector) status() activityHistoryView {
	if len(c.reasons) == 0 {
		return activityHistoryView{}
	}
	return activityHistoryView{Partial: true, Reason: strings.Join(c.reasons, "；")}
}

type activityHistorySource struct {
	manifest   model.Manifest
	engine     string
	sessionID  string
	transcript string
	source     string
	active     bool
	created    time.Time
	modTime    time.Time
	windowSize int64
	runs       []string
	inputs     []model.AutoInput
}

func preferActivityHistorySource(a, b activityHistorySource) bool {
	if a.active != b.active {
		return a.active
	}
	if !a.created.Equal(b.created) {
		return a.created.After(b.created)
	}
	return a.manifest.ID < b.manifest.ID
}

func activityHistoryAgent(m model.Manifest) string {
	if title := strings.TrimSpace(m.Title); title != "" {
		return clipActivityText(redact.Text(title))
	}
	return clipActivityText(redact.Text(m.Profile.Name))
}

func parseActivityHistoryTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func activityHistoryEvent(src activityHistorySource, turn sessions.ChatUserTurn, at time.Time, agent string) activityEvent {
	id := turn.NativeID
	if id == "" {
		id = "h/" + stableKey(src.source, strconv.FormatInt(turn.Offset, 10))
	}
	offset := turn.Offset
	return activityEvent{
		ID:          src.manifest.ID + "/m/" + id,
		At:          at,
		Type:        activityMessage,
		WS:          src.manifest.WorkspaceID,
		Run:         src.manifest.ID,
		Agent:       agent,
		Text:        clipActivityText(redact.Text(turn.Text)),
		Target:      activityTarget{Kind: "history", WS: src.manifest.WorkspaceID, Engine: src.engine, Session: src.sessionID, Source: src.source, Offset: &offset},
		msgNativeID: turn.NativeID,
	}
}

// collectActivityHistory supplements the timeline with real user prompts from
// Argo-managed native sessions on this daemon. It reads only manifests visible
// to the current local user, follows each run's observed binding (so /resume
// and /clear are honoured), keeps distinct physical sources separate and
// deduplicates resume chains by their opaque source token. Callers filter and
// merge the result with the live timeline.
func collectActivityHistory(ctx context.Context, filter activityFilter, active map[string]bool, limit int) ([]activityEvent, activityHistoryView) {
	col := &activityHistoryCollector{}
	if ctx.Err() != nil {
		return nil, col.status()
	}
	if limit <= 0 {
		limit = activityDefaultLimit
	}
	matchLimit := limit + 1 // one extra proves there is an older page

	runs, broken, err := store.ListReadOnly()
	if err != nil {
		col.mark(activityHistoryReasonRuns)
		return nil, col.status()
	}
	for _, b := range broken {
		if filter.Run == "" || b.Run == filter.Run {
			col.mark(activityHistoryReasonRuns)
			break
		}
	}

	bySource := map[string]activityHistorySource{}
	for _, m := range runs {
		if ctx.Err() != nil {
			return nil, col.status()
		}
		if filter.Run != "" && m.ID != filter.Run {
			continue
		}
		if filter.WS != "" && m.WorkspaceID != filter.WS {
			continue
		}
		if m.Demo {
			continue
		}
		engine := m.Profile.Engine
		if engine != "claude" && engine != "codex" {
			continue
		}
		// Follow the observed binding like the write path does: a missing
		// binding falls back to the legacy manifest record, while a damaged
		// or explicitly empty binding is not evidence of the launch session
		// and is skipped instead of reading a stale conversation.
		b, berr := providers.ReadBinding(m.ID)
		switch {
		case errors.Is(berr, os.ErrNotExist):
			b = providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
		case berr != nil:
			col.mark(activityHistoryReasonBinding)
			continue
		}
		if engine == "codex" && b.SessionID == "" && b.Transcript != "" {
			b = providers.CodexRootBinding(providers.CodexHome(m), "", b)
		}
		if b.SessionID == "" || b.Transcript == "" {
			continue
		}
		source := sessionSourceOf(engine, b)
		transcript := providers.SessionDir(b.Transcript)
		if source == "" || transcript == "" {
			col.mark(activityHistoryReasonSource)
			continue
		}
		cand := activityHistorySource{
			manifest: m, engine: engine, sessionID: b.SessionID,
			transcript: transcript, source: source, active: active[m.ID], created: m.Created,
		}
		prev, ok := bySource[source]
		ids := append(prev.runs, m.ID)
		if ok && preferActivityHistorySource(prev, cand) {
			cand = prev
		}
		cand.runs = ids
		bySource[source] = cand
	}

	candidates := make([]activityHistorySource, 0, len(bySource))
	for _, s := range bySource {
		if ctx.Err() != nil {
			return nil, col.status()
		}
		info, err := os.Stat(s.transcript)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				col.mark(activityHistoryReasonMissing)
			} else {
				col.mark(activityHistoryReasonUnreadable)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			col.mark(activityHistoryReasonUnreadable)
			continue
		}
		// A transcript untouched before the window start cannot hold a prompt
		// inside the window; this keeps old sessions out of every request.
		// Skip the shortcut for a future window so synthetic clocks still work.
		if !filter.From.IsZero() && !filter.From.After(time.Now()) && info.ModTime().Before(filter.From) {
			continue
		}
		s.modTime = info.ModTime()
		s.windowSize = min(info.Size(), int64(sessions.ChatUserTurnsScanBudget))
		candidates = append(candidates, s)
	}
	slices.SortFunc(candidates, func(a, b activityHistorySource) int {
		if a.active != b.active {
			if a.active {
				return -1
			}
			return 1
		}
		if c := a.modTime.Compare(b.modTime); c != 0 {
			return -c
		}
		if c := a.created.Compare(b.created); c != 0 {
			return -c
		}
		return strings.Compare(a.manifest.ID, b.manifest.ID)
	})

	if len(candidates) > activityHistoryMaxRuns {
		col.mark(activityHistoryReasonTooMany)
		candidates = candidates[:activityHistoryMaxRuns]
	}
	windowLeft := int64(activityHistoryWindowBudget)
	budgetLeft := int64(activityHistoryRequestBudget)
	var events []activityEvent
	for _, src := range candidates {
		if ctx.Err() != nil {
			return events, col.status()
		}
		if src.windowSize > windowLeft {
			col.mark(activityHistoryReasonBudget)
			continue
		}
		windowLeft -= src.windowSize
		for _, run := range src.runs {
			inputs, err := store.ReadAutoInputs(run)
			if err != nil {
				col.mark(activityHistoryReasonDamaged)
				continue
			}
			src.inputs = append(src.inputs, inputs...)
		}
		perSource := min(int64(activityHistorySourceBudget), budgetLeft)
		got, used, reasons := collectActivityHistorySource(ctx, src, filter, matchLimit, perSource)
		budgetLeft -= used
		if budgetLeft < 0 {
			budgetLeft = 0
		}
		for _, reason := range reasons {
			col.mark(reason)
		}
		events = append(events, got...)
	}
	return events, col.status()
}

// collectActivityHistorySource reads one managed session: the cached latest
// turns first, then bounded older pages only when the window needs them.
func collectActivityHistorySource(ctx context.Context, src activityHistorySource, filter activityFilter, matchLimit int, pageBudget int64) ([]activityEvent, int64, []string) {
	agent := activityHistoryAgent(src.manifest)
	query := strings.ToLower(strings.TrimSpace(filter.Query))
	col := activityHistoryCollector{}
	report := func(err error) {
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, os.ErrNotExist):
			col.mark(activityHistoryReasonMissing)
		case errors.Is(err, sessions.ErrSourceChanged), errors.Is(err, sessions.ErrBadCursor):
			col.mark(activityHistoryReasonChanging)
		default:
			col.mark(activityHistoryReasonUnreadable)
		}
	}
	turns, size, err := sessions.ReadChatUserTurns(ctx, src.engine, src.transcript)
	if err != nil {
		report(err)
		return nil, 0, col.reasons
	}

	var events []activityEvent
	var autoCandidates []model.Entry
	seen := map[string]int{} // native id -> event index, -1 when filtered out
	// Read enough to replace any automatic writes removed after the scan.
	// At a page boundary all messages sharing the cutoff time must be seen:
	// cursors order ties by stable ID, which can differ from append order.
	want := matchLimit + len(src.inputs)
	oldest := filter.From
	if !oldest.IsZero() && len(src.inputs) != 0 {
		oldest = oldest.Add(-model.AutoInputWindow - time.Second)
	}
	visit := func(batch []sessions.ChatUserTurn) bool {
		for i := len(batch) - 1; i >= 0; i-- {
			t := batch[i]
			at, ok := parseActivityHistoryTime(t.At)
			if !ok {
				col.mark(activityHistoryReasonNoTime)
				continue
			}
			if (!oldest.IsZero() && at.Before(oldest)) || (want > 0 && len(events) >= want && at.Before(events[want-1].At)) {
				return true
			}
			key := t.NativeID
			if key == "" {
				key = "offset:" + strconv.FormatInt(t.Offset, 10)
			}
			if idx, dup := seen[key]; dup {
				if idx >= 0 && t.Offset < *events[idx].Target.Offset {
					offset := t.Offset
					events[idx].Target.Offset = &offset
				}
				continue
			}
			if len(src.inputs) != 0 {
				autoCandidates = append(autoCandidates, model.Entry{NativeID: key, Time: at, Text: t.Text})
			}
			ev := activityHistoryEvent(src, t, at, agent)
			if !activityEventMatches(ev, filter, query) {
				seen[key] = -1
				continue
			}
			seen[key] = len(events)
			events = append(events, ev)
		}
		return false
	}

	var used int64
	done := visit(turns) || (size <= sessions.ChatUserTurnsScanBudget && len(turns) < sessions.ChatUserTurnsLimit)
	var before int64
	if len(turns) != 0 {
		before = turns[0].Offset
	} else if !done {
		col.mark(activityHistoryReasonBudget)
	}
	for !done && before > 0 && ctx.Err() == nil {
		budget := min(pageBudget-used, int64(activityHistoryPageBudget))
		if budget <= 0 {
			col.mark(activityHistoryReasonBudget)
			break
		}
		page, err := sessions.ReadChatUserTurnsPage(ctx, src.engine, src.transcript, before, activityHistoryPageTurns, budget)
		if err != nil {
			report(err)
			break
		}
		used += page.Scanned
		if page.Damaged {
			col.mark(activityHistoryReasonDamaged)
		}
		done = visit(page.Turns) || page.Complete
		if !done && (page.Before <= 0 || page.Before >= before) {
			col.mark(activityHistoryReasonBudget)
			break
		}
		before = page.Before
	}

	// Apply the rail's one-write/one-turn rule once across all batches, in
	// original order, before dropping filtered records from consideration.
	if len(autoCandidates) != 0 {
		slices.Reverse(autoCandidates)
		for _, t := range model.MarkAutoTurns(autoCandidates, src.inputs) {
			if idx := seen[t.NativeID]; t.Auto != nil && idx >= 0 {
				events[idx].ID = ""
			}
		}
		events = slices.DeleteFunc(events, func(e activityEvent) bool { return e.ID == "" })
	}
	if matchLimit > 0 && len(events) > matchLimit {
		sortActivityEvents(events)
		events = events[len(events)-matchLimit:]
	}
	return events, used, col.reasons
}

// dedupeActivityHistory drops history-supplemented messages already present as
// live card messages. Live events win so an active card keeps its in-place
// session target. Same text with different native ids stays distinct.
func dedupeActivityHistory(events []activityEvent) []activityEvent {
	type nativeKey struct{ run, id string }
	type fallbackKey struct {
		run  string
		at   int64
		text string
	}
	liveNative := map[nativeKey]bool{}
	liveFallback := map[fallbackKey]bool{}
	hasHistory := false
	for _, ev := range events {
		if ev.Target.Kind == "history" {
			hasHistory = true
			continue
		}
		if ev.Type != activityMessage {
			continue
		}
		if ev.msgNativeID != "" {
			liveNative[nativeKey{ev.Run, ev.msgNativeID}] = true
		} else {
			liveFallback[fallbackKey{ev.Run, ev.At.UnixNano(), ev.Text}] = true
		}
	}
	if !hasHistory {
		return events
	}
	out := events[:0]
	for _, ev := range events {
		if ev.Target.Kind == "history" {
			if ev.msgNativeID != "" && liveNative[nativeKey{ev.Run, ev.msgNativeID}] {
				continue
			}
			if liveFallback[fallbackKey{ev.Run, ev.At.UnixNano(), ev.Text}] {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}
