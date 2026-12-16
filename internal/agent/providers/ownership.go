package providers

import (
	"slices"

	"loom/internal/agent/model"
)

// One reference per input, even when a native turn contains several steers.
// Detached descendants (including Stop/relay receipts) cannot fall back to
// the last real question. Transcripts starting mid-answer have no question.
var (
	detached   = &model.PromptRef{Detached: true}
	standalone = &model.PromptRef{}
)

type promptOwners struct {
	current *model.PromptRef
	input   bool // the record being decoded starts a new branch
	order   uint64
	links   recentMap[*model.PromptRef]
	// Only the managed lead needs search offsets or a historical projection.
	index *promptIndex
}

func (p *promptOwners) start(a *model.Agent, input model.Entry) {
	p.input = true
	if input.NativeID != "" && !input.UnindexedPrompt {
		if n := len(a.UserTurns); n > 0 && a.UserTurns[n-1].NativeID == input.NativeID {
			p.current = a.UserTurns[n-1].Owner
			a.Unindexed = nil
		}
		return
	}
	input.Owner, input.UnindexedPrompt = &model.PromptRef{}, true
	if input.Text == "" {
		input.Text = "[图片]"
	}
	if clipped := model.AddEntry(nil, input); len(clipped) > 0 {
		p.current, a.Unindexed = input.Owner, &clipped[0]
	}
}

func (p *promptOwners) link(id string, owner *model.PromptRef) {
	if id != "" && owner != nil {
		p.links.put(id, owner)
	}
}

// Stamp just the entries and actions produced by this record. Both native
// decoders append to the same bounded windows, including multi-block rows.
func (p *promptOwners) bindTail(entries []model.Entry, owner *model.PromptRef) []model.Entry {
	i := len(entries)
	for i > 0 && entries[i-1].Owner == nil {
		i--
		entries[i].Owner = owner
		entries[i].NativeOrder = p.order
	}
	return entries[i:]
}

func (p *promptOwners) bind(a *model.Agent, file *jsonlFile, owner *model.PromptRef) {
	if owner == nil {
		owner = standalone
	}
	p.order++
	entries, steps := p.bindTail(a.Entries, owner), p.bindTail(a.Steps, owner)
	if p.input {
		// History takes the prompt from the rail. Do not keep a second
		// copy of every original image attachment in the answer index.
		p.input = false
		entries = nil
	}
	// A pending anonymous Codex reply is already visible in the snapshot
	// before its matching named record (or the next boundary) arrives.
	if owner.ID != "" && owner != p.current {
		a.EarlierRevision = file.offset
	}
	if p.index != nil {
		p.index.record(file, owner)
		if h := p.index.history[owner.ID]; h != nil {
			h.RetainTurn(entries, steps)
			// Tool results update previously emitted steps in place. The
			// live steps of this prompt form a suffix of the retained ones.
			for i, j := len(a.Steps)-1, len(h.Steps)-1; i >= 0 && j >= 0; i-- {
				if s := &a.Steps[i]; s.Owner == owner {
					h.Steps[j].Ended, h.Steps[j].Failed = s.Ended, s.Failed
					j--
				}
			}
		}
	}
}

// Compress consecutive records of the same owner. Offset is only a lookup
// key into the parser's decisions, never a guess based on the nearest user.
type promptSpan struct {
	start int64
	owner *model.PromptRef
}

type promptIndex struct {
	spans   []promptSpan
	end     int64
	history map[string]*model.Agent
}

func (x *promptIndex) record(file *jsonlFile, owner *model.PromptRef) {
	if n := len(x.spans); n == 0 || x.spans[n-1].owner != owner {
		if n == recentKeep {
			x.spans = x.spans[1:]
		}
		x.spans = append(x.spans, promptSpan{file.recordStart, owner})
	}
	x.end = file.offset
}

// PromptAt returns a search target only while the exact account of this
// record and its real question are both still in the run's windows.
func (l *Loader) PromptAt(offset int64) string {
	st := &l.state
	st.Lock()
	defer st.Unlock()
	var idx *promptIndex
	var a *model.Agent
	if st.claude != nil {
		idx, a = st.claude.main.owners.index, &st.claude.root
	} else if c := st.codex; c != nil && c.files[c.rootID] != nil {
		idx, a = c.files[c.rootID].owners.index, c.agents[c.rootID]
	}
	if idx == nil || offset >= idx.end {
		return ""
	}
	for _, span := range slices.Backward(idx.spans) {
		if span.start <= offset {
			if span.owner.ID != "" && slices.ContainsFunc(a.UserTurns, func(e model.Entry) bool { return e.Owner == span.owner }) {
				return span.owner.ID
			}
			break
		}
	}
	return ""
}

// A queued command and its later user row can use different record UUIDs.
// Keep direct prompt lookups independent of the bounded intermediate links.
func (f *claudeFile) recordOwner(a *model.Agent, uuid, parent string) *model.PromptRef {
	p := &f.owners
	resolve := func(id string) *model.PromptRef {
		if owner, ok := p.links.get(id); ok {
			return owner
		}
		return f.queuedAliases.m[id]
	}
	if known := resolve(uuid); known != nil {
		return known
	}
	// A new input (even without a UUID) starts its own branch. Its
	// incoming parent links to the conversation before that input.
	if parent == "" || p.input {
		return p.current
	}
	if owner := resolve(parent); owner != nil {
		return owner
	}
	for _, turn := range slices.Backward(a.UserTurns) {
		if turn.NativeID == parent {
			return turn.Owner
		}
	}
	return detached
}

func (f *claudeFile) finishRecord(a *model.Agent, uuid, parent string) {
	owner := f.recordOwner(a, uuid, parent)
	f.owners.link(uuid, owner)
	f.owners.bind(a, &f.jsonl, owner)
}

func (f *claudeFile) prompt(a *model.Agent, e model.Entry) {
	if f.jsonl.path == "" || a.ParentID != "" {
		return
	}
	p := &f.owners
	p.start(a, e)
	p.link(e.NativeID, p.current)
}

func (f *claudeFile) control(uuid, source string) {
	f.owners.input = true
	f.owners.current = detached
	f.owners.link(uuid, detached)
	f.owners.link(source, detached)
}

// A steer replaces the owner of subsequent messages within the same task.
// A late item can still reach the most recent input of a different task.
func (f *codexFile) owner(turn string) *model.PromptRef {
	if f.owners.current == nil {
		f.owners.current = standalone
	}
	if turn != "" {
		if owner, ok := f.owners.links.get(turn); ok {
			return owner
		}
		if !CodexCompatibleTurns(turn, f.answerTurn) || !CodexCompatibleTurns(turn, f.promptTurn) {
			return detached
		}
	}
	return f.owners.current
}

// Older rollouts can supply their first turn ID in turn_context or even
// the task end, after the user message. Remember it for any late items.
func (f *codexFile) identifyTurn(turn string) *model.PromptRef {
	owner := f.owner(turn)
	if turn != "" && f.promptTurn == "" && owner == f.owners.current && owner != standalone {
		f.promptTurn = turn
		f.owners.link(turn, owner)
	}
	return owner
}

func (p *promptOwners) interrupt(a *model.Agent, owner *model.PromptRef, offset int64) {
	if owner == nil || owner == detached {
		return
	}
	if a.Unindexed != nil && a.Unindexed.Owner == owner {
		a.Unindexed.Interrupted = true
		return
	}
	for i, e := range slices.Backward(a.UserTurns) {
		if e.Owner == owner {
			a.UserTurns[i].Interrupted = true
			if owner != p.current {
				a.EarlierRevision = offset
			}
			return
		}
	}
}
