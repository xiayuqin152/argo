package providers

import (
	"slices"

	"loom/internal/agent/model"
)

// One reference per input, even when a native turn contains several steers.
// Detached descendants (including Stop/relay receipts) cannot fall back to
// the last real question. Transcripts starting mid-answer have no question.
var (
	detached    = &model.PromptRef{Detached: true}
	relayBranch = &model.PromptRef{Detached: true}
	standalone  = &model.PromptRef{}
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
	for i > 0 && entries[i-1].NativeOrder == 0 {
		i--
		// A tool image already has the owner of its own invocation.
		if entries[i].Owner == nil {
			entries[i].Owner = owner
		}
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
	input := p.input
	p.input = false
	// A pending anonymous Codex reply is already visible in the snapshot
	// before its matching named record (or the next boundary) arrives.
	if owner.ID != "" && owner != p.current {
		a.EarlierRevision = file.offset
	}
	if p.index != nil {
		p.index.record(file, owner)
		// The prompt and direct attachments are already on the user rail.
		// A single record can also contain results from several turns.
		for _, e := range entries {
			if h := p.index.history[e.Owner.ID]; h != nil && (!input || e.Call != nil) {
				if len(e.Images) != 0 && e.Role == "user" {
					addClaudeImagesList(h, e.Images, e)
				} else {
					h.RetainTurn([]model.Entry{e}, nil)
				}
			}
		}
		if h := p.index.history[owner.ID]; h != nil {
			h.RetainTurn(nil, steps)
		}
	}
}

// The live window may have dropped the step while a historical projection
// still retains it. Both copies refer to the very same invocation.
func (p *promptOwners) result(a *model.Agent, owner *model.PromptRef, r model.ToolResult, offset int64) {
	a.Result(r)
	if owner == nil || owner.ID == "" {
		return
	}
	if owner != p.current {
		a.EarlierRevision = offset
	}
	if p.index != nil {
		if h := p.index.history[owner.ID]; h != nil {
			h.EndStep(r)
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
			copy(x.spans, x.spans[1:])
			x.spans[n-1] = promptSpan{}
			x.spans = x.spans[:n-1]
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
func (f *claudeFile) recordOwner(a *model.Agent, uuid, parent, logicalParent string) *model.PromptRef {
	p := &f.owners
	resolve := func(id string) *model.PromptRef {
		if id == "" {
			return nil
		}
		if owner, ok := p.links.get(id); ok {
			return owner
		}
		return f.queuedAliases.m[id]
	}
	resolveParent := func(id string) *model.PromptRef {
		if owner := resolve(id); owner != nil {
			return owner
		}
		for _, turn := range slices.Backward(a.UserTurns) {
			if turn.NativeID == id {
				return turn.Owner
			}
		}
		return nil
	}
	if known := resolve(uuid); known != nil {
		return known
	}
	// A new input (even without a UUID) starts its own branch. Its
	// incoming parent links to the conversation before that input.
	if p.input {
		if f.inRelay {
			return relayBranch
		}
		return p.current
	}
	if parent == "" {
		// Claude Code resets parentUuid to null on compact_boundary and puts the
		// predecessor in logicalParentUuid. Resolve it when present in the
		// transcript; fall back to the parentless default on a miss so
		// preservedSegment boundaries referencing unpersisted records do not
		// falsely detach the post-compaction turn.
		if logicalParent != "" {
			if owner := resolveParent(logicalParent); owner != nil {
				return owner
			}
		}
		if f.inRelay {
			return relayBranch
		}
		return p.current
	}
	if owner := resolveParent(parent); owner != nil {
		return owner
	}
	return detached
}

type claudeRecordRef struct {
	SessionID         string `json:"sessionId"`
	UUID              string `json:"uuid"`
	ParentUUID        string `json:"parentUuid"`
	LogicalParentUUID string `json:"logicalParentUuid"`
}

func (r claudeRecordRef) parent() string {
	return firstNonEmpty(r.ParentUUID, r.LogicalParentUUID)
}

func claudeRecordRefOf(o object) claudeRecordRef {
	return claudeRecordRef{
		SessionID:         str(o["sessionId"]),
		UUID:              str(o["uuid"]),
		ParentUUID:        str(o["parentUuid"]),
		LogicalParentUUID: str(o["logicalParentUuid"]),
	}
}

func (f *claudeFile) rememberParent(ref claudeRecordRef) {
	if len(f.calls) != 0 && ref.UUID != "" && ref.parent() != "" {
		f.parents.put(ref.UUID, ref)
	}
}

func (f *claudeFile) finishRecord(a *model.Agent, ref claudeRecordRef) {
	f.rememberParent(ref)
	if f.jsonl.path == "" || a.ParentID != "" {
		return
	}
	owner := f.recordOwner(a, ref.UUID, ref.ParentUUID, ref.LogicalParentUUID)
	if f.resultOwner != nil && !f.owners.input {
		owner = f.resultOwner
	}
	if owner != nil && owner == f.owners.current {
		f.inRelay = false
	}
	// A replayed prompt may carry new results. Preserve its original link.
	if f.resultOwner == nil || !f.seenCommands[ref.UUID] {
		f.owners.link(ref.UUID, owner)
	}
	f.resultOwner = nil
	f.owners.bind(a, &f.jsonl, owner)
}

type claudeCallRef struct {
	owner                                     *model.PromptRef
	id, session, uuid, receipt, receiptParent string
}

func (c claudeCallRef) inSession(session string) bool {
	return session == "" || c.session == "" || c.session == session
}

func (c claudeCallRef) effectID() string {
	if c.uuid == "" || c.id == "" {
		return c.id
	}
	return c.session + "\x00" + c.uuid + "\x00" + c.id
}

func (f *claudeFile) startCall(a *model.Agent, ref claudeRecordRef, id, name string) *claudeInvocation {
	// Replaying the same assistant record never starts another call.
	if ref.UUID != "" && id != "" {
		if prev, ok := f.returned.get(id + "\x00" + ref.UUID); ok && prev.uuid == ref.UUID && prev.inSession(ref.SessionID) {
			f.owners.link(ref.UUID, prev.owner)
			return nil
		}
		for _, c := range f.calls {
			if c.id == id && c.uuid == ref.UUID && c.inSession(ref.SessionID) {
				f.owners.link(ref.UUID, c.owner)
				return nil
			}
		}
	}
	c := &claudeInvocation{tool: &model.ToolCall{ID: id, Name: name}}
	c.id, c.session, c.uuid = id, ref.SessionID, ref.UUID
	if id == "" {
		return c
	}
	if f.jsonl.path != "" && a.ParentID == "" {
		c.owner = f.recordOwner(a, ref.UUID, ref.ParentUUID, ref.LogicalParentUUID)
		if c.owner == nil {
			c.owner = standalone
		}
	}
	// Interrupted calls may never return. Retain only recent inputs.
	if len(f.calls) == recentKeep {
		f.calls = slices.Delete(f.calls, 0, 1)
	}
	f.calls = append(f.calls, c)
	return c
}

// known distinguishes a missing invocation in a partial transcript from an
// ambiguous or foreign one, neither of which can furnish a task receipt.
func (f *claudeFile) openCall(id, uuid, session string) (index int, known bool) {
	index = -1
	for i, c := range f.calls {
		if c.id != id || uuid != "" && c.uuid != uuid {
			continue
		}
		known = true
		if c.inSession(session) {
			if index >= 0 {
				return -1, true
			}
			index = i
		}
	}
	return index, known
}

// Follow the nearest matching invocation, including through progress
// records. A broken explicit chain cannot settle a new call with the same
// ID, even after the old receipt has left the bounded window.
func (f *claudeFile) takeCall(a *model.Agent, ref claudeRecordRef, id string) (*claudeInvocation, *model.PromptRef) {
	refParent := ref.parent()
	parent, session := refParent, ref.SessionID
	match := -1
	for depth := 0; parent != "" && depth <= len(f.parents.m); depth++ {
		if i, known := f.openCall(id, parent, session); known {
			if i < 0 {
				return nil, detached
			}
			match = i
			break
		}
		if prev, ok := f.returned.get(id + "\x00" + parent); ok && prev.uuid == parent {
			if prev.inSession(session) {
				return nil, prev.owner
			}
			return nil, detached
		}
		link, ok := f.parents.get(parent)
		if !ok {
			break
		}
		if session != "" && link.SessionID != "" && session != link.SessionID {
			return nil, detached
		}
		session, parent = firstNonEmpty(session, link.SessionID), link.parent()
	}
	if match < 0 {
		// Direct evidence above takes precedence over a reused receipt UUID.
		if ref.UUID != "" {
			var owner *model.PromptRef
			var replay bool
			for _, prev := range f.returned.m {
				if prev.id == id && prev.receipt == ref.UUID && prev.inSession(session) &&
					(refParent == "" || prev.receiptParent == refParent) {
					if replay && owner != prev.owner {
						return nil, detached
					}
					owner, replay = prev.owner, true
				}
			}
			if replay {
				return nil, owner
			}
		}
		// Only older logs missing one end of the link can use ID alone.
		if i, known := f.openCall(id, "", session); known {
			if i < 0 || refParent != "" && f.calls[i].uuid != "" {
				return nil, detached
			}
			match = i
		}
	}
	var c *claudeInvocation
	if match >= 0 {
		c = f.calls[match]
		f.calls = slices.Delete(f.calls, match, match+1)
	} else {
		// A self-contained task receipt or image may outlive its call row.
		c = &claudeInvocation{claudeCallRef: claudeCallRef{id: id, owner: detached}}
		if refParent != "" {
			c.owner = f.recordOwner(a, "", refParent, "")
		}
	}
	if key := firstNonEmpty(c.uuid, ref.UUID); key != "" && id != "" {
		done := c.claudeCallRef
		done.session = firstNonEmpty(c.session, session)
		done.receipt, done.receiptParent = ref.UUID, refParent
		f.returned.put(id+"\x00"+key, done)
	}
	return c, c.owner
}

func (f *claudeFile) prompt(a *model.Agent, e model.Entry) {
	if f.jsonl.path == "" || a.ParentID != "" {
		return
	}
	p := &f.owners
	f.inRelay = false
	if e.Origin == model.EntryPersonaStop {
		// Each Stop has its own acknowledgement, even across a later Stop.
		p.current, p.input = &model.PromptRef{Detached: true}, true
	} else {
		p.start(a, e)
	}
	p.link(e.NativeID, p.current)
}

// Replayed commands may introduce a new wrapper or delivery ID. Its
// descendants still belong to the original input, even after compaction.
func (f *claudeFile) newCommand(a *model.Agent, keys []string) bool {
	if f.noteCommandKeys(keys...) {
		return true
	}
	for _, id := range keys {
		if owner := f.recordOwner(a, "", id, ""); owner != detached {
			f.linkCommand(keys, owner)
			break
		}
	}
	return false
}

func (f *claudeFile) linkCommand(keys []string, owner *model.PromptRef) {
	if owner != nil {
		for _, id := range keys {
			f.queuedAliases.put(id, owner)
		}
	}
}

// Even a repeated relay can have an unlinked acknowledgement. Keep the
// owner's prompt intact so a linked tool result can resume it.
func (f *claudeFile) relay(o object) {
	f.inRelay, f.owners.input = true, true
	f.linkCommand(claudeCommandKeys(o), relayBranch)
}

// Only a known different branch can disqualify a receipt. A missing
// parent outside the tail window carries no such evidence.
func (f *claudeFile) earlierReply(a *model.Agent, kind, subtype string, ref claudeRecordRef) *model.PromptRef {
	if kind != "assistant" && !(kind == "system" && (subtype == "turn_duration" || subtype == "api_error")) {
		return nil
	}
	owner := f.recordOwner(a, ref.UUID, ref.ParentUUID, ref.LogicalParentUUID)
	if owner == detached || owner == f.owners.current {
		return nil
	}
	return owner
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
	if owner == nil || owner.Detached {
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
