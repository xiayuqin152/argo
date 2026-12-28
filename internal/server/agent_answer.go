package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// answerView is GET /api/agents/{run}/answer (FT2-01/02): the lead's latest
// turn, read on demand for the 「本轮回答」 layer and 「复制回答」. Process is
// the turn before its answer plus late commentary, built by the same process()
// as the team view.
// Text is the answer's native Markdown, read again from the transcript
// because live entries are clipped to 12000 characters.
type answerView struct {
	Prompt  *userTurnView `json:"prompt,omitempty"`
	Process []processItem `json:"process"`
	Text    string        `json:"text"`
	At      time.Time     `json:"at,omitzero"`
	// Final reports whether the answer is complete.
	Final bool `json:"final"`
	// Turn is the shown turn's 1-based position among Turns user turns (the
	// rail's list); 0 when the prompt has no position in that list.
	Turn  int `json:"turn"`
	Turns int `json:"turns"`
}

// maxAnswerBytes is about 30 times the longest answer in the local
// transcripts measured for FT2-02 (Codex 32 KB, Claude 21 KB).
const maxAnswerBytes = 1 << 20

var (
	errAnswerGone  = errors.New("回答原文已不在当前会话记录里，请在终端里查看")
	errAnswerLarge = errors.New("回答超过 1 MiB，请在终端里查看")
	errTurnMissing = errors.New("这一轮已不在会话记录里")
)

// latestTurn splits the lead's entries after its latest real user turn: the
// answer is the last assistant message, with the assistant text right before
// it when no tool step came between. The process also includes commentary
// recorded after the answer.
func latestTurn(a model.Agent) (prompt *userTurnView, before model.Agent, answer []model.Entry, final bool) {
	return splitTurn(a, false)
}

// Filter by the native branch before finding the last contiguous answer.
// Most turns are already contiguous, so only interleaving needs a copy.
func ownedBy(entries []model.Entry, prompt *model.Entry) []model.Entry {
	for len(entries) > 0 && !entries[0].BelongsTo(prompt) {
		entries = entries[1:]
	}
	for i := range entries {
		if !entries[i].BelongsTo(prompt) {
			out := slices.Clone(entries[:i])
			for j := i + 1; j < len(entries); j++ {
				if entries[j].BelongsTo(prompt) {
					out = append(out, entries[j])
				}
			}
			return out
		}
	}
	return entries
}

func splitTurn(a model.Agent, indexed bool) (prompt *userTurnView, before model.Agent, answer []model.Entry, final bool) {
	entries, steps := a.Entries, a.Steps
	turn := a.LatestPrompt()
	if indexed && a.Unindexed != nil && len(a.UserTurns) > 0 {
		turn = &a.UserTurns[len(a.UserTurns)-1]
		a.Status, a.Interrupted = model.Unknown, false
	}
	if turn != nil {
		pv := turnView(*turn)
		prompt = &pv
		for i, e := range slices.Backward(entries) {
			if e.Role == "user" && e.NativeID == turn.NativeID && e.Owner == turn.Owner {
				entries = entries[i+1:]
				break
			}
		}
		if turn.Owner == nil {
			steps = after(steps, turn)
		}
	}
	entries, steps = ownedBy(entries, turn), ownedBy(steps, turn)
	end := len(entries) - 1
	for end >= 0 && (entries[end].Role != "assistant" || entries[end].Commentary) {
		end--
	}
	if end < 0 {
		return prompt, model.Agent{Entries: entries, Steps: steps}, nil, false
	}
	first := end
	turnID := entries[end].AnswerRecord().TurnID
	// Records can share a timestamp, so a step at either end also separates.
	for first > 0 && entries[first-1].Role == "assistant" && !entries[first-1].Commentary && !stepWithin(steps, &entries[first-1], &entries[first]) {
		// A legacy segment without an ID must not bridge two known turns.
		if record := entries[first-1].AnswerRecord(); record.TurnID != "" {
			if !providers.CodexCompatibleTurns(record.TurnID, turnID) {
				break
			}
			turnID = record.TurnID
		}
		first--
	}
	workAfter := len(after(steps, &entries[end])) > 0
	processEntries := entries[:first:first]
	// A tool image can arrive after the last assistant preface on an
	// interrupted turn. Keep the intervening step with the image.
	processEnd := first
	for i := end + 1; i < len(entries); i++ {
		entry := entries[i]
		if len(entry.Images) > 0 {
			processEnd = i
		}
		if entry.Commentary || len(entry.Images) > 0 {
			processEntries = append(processEntries, entry)
		}
		if !entry.Commentary {
			workAfter = true
		}
	}
	final = !workAfter && end == len(entries)-1
	if entries[end].NativeFinalAnswer && a.Status != model.Unknown && a.Status != "" {
		final = !workAfter && (a.Status == model.Done || a.Status == model.Complete)
	}
	final = final && !a.Interrupted && (turn == nil || !turn.Interrupted)
	// process() places a step before the first entry not earlier than it.
	ahead := steps[:len(steps)-len(after(steps, &entries[processEnd]))]
	return prompt, model.Agent{Entries: processEntries, Steps: ahead}, entries[first : end+1], final
}

func entryBefore(a, b *model.Entry) bool {
	if a.NativeOrder != 0 && b.NativeOrder != 0 {
		return a.NativeOrder < b.NativeOrder
	}
	return a.Time.Before(b.Time)
}

func after(steps []model.Entry, at *model.Entry) []model.Entry {
	for i := range steps {
		if entryBefore(at, &steps[i]) {
			return steps[i:]
		}
	}
	return nil
}

func stepWithin(steps []model.Entry, from, to *model.Entry) bool {
	for i := range steps {
		if !entryBefore(&steps[i], from) && !entryBefore(to, &steps[i]) {
			return true
		}
	}
	return false
}

// turnWindow reports whether the live entry and step windows still hold
// turn k whole: its prompt entry is there and no step since it was dropped.
func turnWindow(a model.Agent, k int) bool {
	t := a.UserTurns[k]
	if len(a.Steps) >= model.MaxSteps && !a.Steps[0].Time.Before(t.Time) {
		return false
	}
	for _, e := range a.Entries {
		if e.Role == "user" && e.NativeID == t.NativeID {
			return true
		}
	}
	return false
}

// cutBefore selects the preceding question. Keep later native records so
// splitTurn can include replies linked back across the next prompt.
func cutBefore(a model.Agent, next model.Entry) (model.Agent, bool) {
	i := slices.IndexFunc(a.Entries, func(e model.Entry) bool { return e.Role == "user" && e.NativeID == next.NativeID })
	j := slices.IndexFunc(a.UserTurns, func(e model.Entry) bool { return e.NativeID == next.NativeID })
	if i < 0 || j < 0 {
		return a, false
	}
	if next.Owner == nil {
		a.Entries, a.Steps = a.Entries[:i], stepsBefore(a.Steps, next.Time)
	}
	a.UserTurns, a.Unindexed = a.UserTurns[:j], nil
	// The snapshot's status belongs to the turn at or after the cut.
	a.Status, a.Interrupted = model.Unknown, false
	return a, true
}

func stepsBefore(all []model.Entry, at time.Time) []model.Entry {
	steps := make([]model.Entry, 0, len(all))
	for _, s := range all {
		if s.Time.Before(at) {
			steps = append(steps, s)
		}
	}
	return steps
}

// turnSplit is one turn as latestTurn splits it.
type turnSplit struct {
	owner  *model.PromptRef
	prompt *userTurnView
	before model.Agent
	answer []model.Entry
	final  bool
}

// Index the rail in one pass. A new parser or an update to an older
// question invalidates the cache. Ordinary appends to the latest do not.
type earlierTurns struct {
	mu       sync.Mutex // one build at a time; never held with the run's mu
	revision int64
	turns    map[string]turnSplit
}

func (x *earlierTurns) turn(m model.Manifest, lead model.Agent, k int) (turnSplit, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	turn := lead.UserTurns[k]
	if t, ok := x.turns[turn.NativeID]; ok && t.owner == turn.Owner && x.revision == lead.EarlierRevision {
		return t, true
	}
	x.revision, x.turns = lead.EarlierRevision, map[string]turnSplit{}
	prompts := lead.UserTurns
	if lead.Unindexed == nil {
		prompts = prompts[:len(prompts)-1] // latest is still changing
	}
	history := providers.LoadAnswerTurns(m, lead.Source, prompts)
	for _, p := range prompts {
		a := history[p.NativeID]
		if a == nil || len(a.UserTurns) == 0 {
			continue
		}
		t := turnSplit{owner: p.Owner}
		t.prompt, t.before, t.answer, t.final = splitTurn(*a, true)
		// A split may be a small slice of a turn containing large tool
		// attachments. Retain only the entries actually used by the rail.
		t.before.Entries = slices.Clone(t.before.Entries)
		t.before.Steps = slices.Clone(t.before.Steps)
		t.answer = slices.Clone(t.answer)
		x.turns[p.NativeID] = t
	}
	t, ok := x.turns[turn.NativeID]
	return t, ok
}

func (x *earlierTurns) drop() {
	x.mu.Lock()
	x.turns = nil
	x.mu.Unlock()
}

// turnPick selects the turn: N is its 1-based position among the lead's user
// turns, Prompt its native id (stable while older turns drop out of the
// 100-turn list); neither is the latest.
type turnPick struct {
	N      int
	Prompt string
}

func (h *agentHub) answer(ctx context.Context, run string, pick turnPick) (answerView, error) {
	e, err := h.load(run)
	if err != nil {
		return answerView{}, err
	}
	v := answerView{Process: []processItem{}}
	var lead model.Agent
	has := len(e.snap.Agents) > 0
	var historical bool
	k := -1
	m := e.manifest
	if has {
		lead = e.snap.Agents[0]
		v.Turns = len(lead.UserTurns)
		k = v.Turns - 1
		switch {
		case pick.Prompt != "":
			k = slices.IndexFunc(lead.UserTurns, func(t model.Entry) bool { return t.NativeID == pick.Prompt })
		case pick.N > 0:
			k = pick.N - 1
		}
		if (pick.Prompt != "" || pick.N > 0) && (k < 0 || k >= v.Turns) {
			e.mu.Unlock()
			return answerView{}, errTurnMissing
		}
		v.Turn = k + 1
		if k >= 0 && k == v.Turns-1 && lead.Unindexed != nil && (pick.Prompt != "" || pick.N > 0) {
			historical = !turnWindow(lead, k)
		}
		if k >= 0 && k < v.Turns-1 {
			if cut, ok := cutBefore(lead, lead.UserTurns[k+1]); ok && turnWindow(lead, k) {
				lead = cut
			} else {
				historical = true
			}
		}
	} else if pick.Prompt != "" || pick.N > 0 {
		e.mu.Unlock()
		return answerView{}, errTurnMissing
	}
	var split turnSplit
	if has && !historical {
		split.prompt, split.before, split.answer, split.final = splitTurn(lead, pick.Prompt != "" || pick.N > 0)
		v.Process = process(split.before, "")
	}
	e.mu.Unlock()
	if historical {
		var ok bool
		if split, ok = e.earlier.turn(m, lead, k); !ok {
			return answerView{}, errAnswerGone
		}
		v.Process = process(split.before, "")
	}
	v.Prompt, v.Final = split.prompt, split.final
	if v.Prompt != nil && (k < 0 || v.Prompt.NativeID != lead.UserTurns[k].NativeID) {
		v.Turn = 0
	}
	answer := split.answer
	engine, source := m.Profile.Engine, lead.Source
	if len(answer) == 0 {
		return v, nil
	}
	v.At = answer[0].Time
	// The transcript is read without the run's lock.
	text, ok, err := providers.AnswerText(ctx, engine, source, answer, 0)
	if err != nil {
		return answerView{}, err
	}
	if !ok {
		if historical {
			e.earlier.drop() // the transcript was rewritten: index it again
		}
		return answerView{}, errAnswerGone
	}
	v.Text = text
	if len(v.Text) > maxAnswerBytes {
		return answerView{}, errAnswerLarge
	}
	return v, nil
}

// planView is GET /api/agents/{run}/plan?id= (FT76-01): the plan of the
// ExitPlanMode call id that waits for approval, read again from the native
// transcript; Argo keeps no copy. Approval stays in the terminal (D69).
type planView struct {
	Text string `json:"text"`
}

var (
	errPlanNotWaiting = errors.New("这份计划已不在等待批准（已批准、已拒绝或 Agent 改了计划），请在终端里查看")
	errPlanGone       = errors.New("计划原文已不在当前会话记录里，请在终端里查看")
	errPlanLarge      = errors.New("计划超过 1 MiB，请在终端里查看")
)

func (h *agentHub) plan(ctx context.Context, run, id string) (planView, error) {
	e, err := h.load(run)
	if err != nil {
		return planView{}, err
	}
	source := ""
	for _, a := range e.snap.Agents {
		if a.Ask != nil && a.Ask.Plan != "" && a.Ask.Plan == id {
			source = a.Source
		}
	}
	e.mu.Unlock()
	if source == "" {
		return planView{}, errPlanNotWaiting
	}
	// The transcript is read without the run's lock.
	text, ok, err := providers.PlanText(ctx, source, id)
	switch {
	case err != nil:
		return planView{}, err
	case !ok:
		return planView{}, errPlanGone
	case len(text) > maxAnswerBytes:
		return planView{}, errPlanLarge
	}
	return planView{Text: text}, nil
}

func (s *Server) agentPlan(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	v, err := s.agents.plan(r.Context(), run, r.URL.Query().Get("id"))
	switch {
	case errors.Is(err, errPlanNotWaiting), errors.Is(err, errPlanGone):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, errPlanLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err)
	case err != nil:
		agentFail(w, err)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) agentAnswer(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if strings.HasPrefix(run, "unmanaged:") {
		info, err := s.PTY.Get(strings.TrimPrefix(run, "unmanaged:"))
		if err != nil {
			agentFail(w, err)
			return
		}
		_, native := s.unmanagedRead(info, s.terminalObservations.foreground(info, providers.ForegroundProcesses))
		expected := r.URL.Query().Get("session")
		if !info.Alive || len(info.Agent) > 0 || native == nil || expected == "" || expected != native.Session.ID {
			writeError(w, http.StatusConflict, errors.New("这个终端的原生会话已改变，请重新打开回答"))
			return
		}
		v, err := s.nativeAnswer(r.Context(), native.Session)
		if omitProcessImages(r) {
			v.Process = liteProcess(v.Process)
		}
		writeNativeAnswer(w, v, err)
		return
	}
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	var pick turnPick
	if q := r.URL.Query().Get("turn"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, invalid("turn 需要从 1 开始的回合序号"))
			return
		}
		pick.N = n
	}
	pick.Prompt = r.URL.Query().Get("prompt")
	v, err := s.agents.answer(r.Context(), run, pick)
	if omitProcessImages(r) {
		v.Process = liteProcess(v.Process)
	}
	switch {
	case errors.Is(err, errTurnMissing):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, errAnswerGone):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, errAnswerLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err)
	case err != nil:
		agentFail(w, err)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}
