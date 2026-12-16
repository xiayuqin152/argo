package server

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// queueInput is a submitted prompt's transcript boundary. Keep a digest so hiding
// an accepted handoff can erase its text without losing echo correlation.
type queueInput struct {
	Launch   string       `json:"launch,omitempty"`
	Path     string       `json:"path"` // empty until the first rollout after /clear
	File     transcriptID `json:"file,omitzero"`
	Offset   int64        `json:"offset"`
	Key      string       `json:"key"`
	Image    bool         `json:"image,omitempty"`
	Previous []int64      `json:"previous,omitempty"` // earlier writes of the same prompt

	observation *queueObservation // in-memory only, protected by q.mu
}

func queuePromptKey(text string) string {
	key := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(key[:])
}

// Older receipts and pasted drafts can name the same rollout through a
// profile's symlink. New cursors capture the resolved path at submission.
func sameQueueTranscript(a, b string) bool {
	return a == b || providers.SameSessionDir(a, b)
}

// A recorded home still constrains an old rollout alias that was retargeted.
// Missing scope on either side leaves the existing launch/session checks.
func codexHomeMatches(saved, transcript string) bool {
	home := providers.TranscriptHome("codex", transcript)
	return saved == "" || home == "" || saved == home || providers.SameSessionDir(saved, home)
}

func queueInputOf(m model.Manifest, text string, clear *codexClear, images ...string) *queueInput {
	if noHooks(m.Profile.Engine) {
		return nil
	}
	_, b := managedBinding(m)
	in := queueInputAt(m.LaunchID, providers.SessionDir(providers.RunTranscriptFor(m, b)), text, images...)
	if in != nil && clear.blocks(m, b) {
		// The next rollout starts with this submission, with no earlier handoffs.
		in.Path, in.Offset, in.File = "", 0, transcriptID{}
	}
	return in
}

func queueInputAt(launch, path, text string, images ...string) *queueInput {
	if len(images) == 0 && (strings.TrimSpace(text) == "" || providers.CodexSlashCommand(text)) {
		return nil
	}
	if st, ok := transcriptBoundary(path); ok {
		return &queueInput{Launch: launch, Path: path, File: st.transcriptID(), Offset: st.size, Key: queuePromptKey(text), Image: len(images) > 0}
	}
	return nil
}

func (in queueInput) sameRollout(path string, file transcriptID) bool {
	return (in.File == (transcriptID{}) || in.File == file) && sameQueueTranscript(in.Path, path)
}

// The first Enter after /clear may precede the new rollout. Pin it when
// the first subsequent submission or poll observes the new binding.
func (doc *queueDoc) bindInputs(launch, path string, file transcriptID) {
	for i := range doc.inputs {
		if in := &doc.inputs[i]; in.Path == "" && in.Launch == launch {
			in.Path, in.File = path, file
		}
	}
}

// Only the latest submit needs the earlier offsets. Keep the individual
// PTY and native receipts independent of that history.
func (q *runQueue) submissionInput(id string, boundary *queueInput) *queueInput {
	if boundary == nil {
		return nil
	}
	in := *boundary
	in.Previous = nil
	q.doc.bindInputs(in.Launch, in.Path, in.File)
	add := func(previous *queueInput, home string) {
		if previous != nil && previous.Key == in.Key && previous.Launch == in.Launch &&
			previous.Offset <= in.Offset && codexHomeMatches(home, in.Path) && previous.sameRollout(in.Path, in.File) {
			in.Previous = append(in.Previous, previous.Offset)
		}
	}
	for i := range q.doc.inputs {
		add(&q.doc.inputs[i], "")
	}
	for _, earlier := range q.doc.Items {
		if earlier.ID != id && earlier.Native != nil {
			add(earlier.Native.input, earlier.Native.home)
		}
	}
	for _, row := range q.hidden {
		add(row.NativeInput, row.NativeHome)
	}
	slices.Sort(in.Previous)
	return &in
}

// A native handoff can generate a response and a UserMessage, or just one
// of them. An unmatched half can only pair with a record in the same turn.
type promptEchoes struct {
	offsets    []int64
	kind, turn string
	unpaired   int
	image      bool
}

// The persisted write boundaries stay fixed. While polling, resume at the
// last complete line with the turn and the outstanding echoes at that line.
type queueObservation struct {
	stamp               fileStamp
	next                int64
	started             int64
	items               providers.CodexQueueItems // Codex item keys or Claude IDs consumed by earlier writes
	earlier             map[string]promptEchoes
	active, matched     string
	response, item      string // untagged response awaiting its UserMessage
	ended, legacyPrompt bool
}

func (o *queueObservation) takeEarlier(key string, record providers.CodexQueueEvent) bool {
	e, ok := o.earlier[key]
	if !ok || record.Image && !e.image {
		return false
	}
	if record.Turn != "" && e.turn != "" && record.Turn != e.turn {
		e.unpaired = 0
	}
	if e.unpaired > 0 && e.kind != record.Kind {
		e.unpaired--
		if e.unpaired == 0 && len(e.offsets) == 0 {
			delete(o.earlier, key)
			return true
		}
	} else {
		if len(e.offsets) == 0 || e.offsets[0] > record.Offset {
			return false
		}
		e.offsets = e.offsets[1:]
		e.kind, e.turn = record.Kind, record.Turn
		e.unpaired++
	}
	o.earlier[key] = e
	return true
}

func (o *queueObservation) continues(stamp fileStamp) bool {
	return o != nil && stamp.dev == o.stamp.dev && stamp.ino == o.stamp.ino &&
		(stamp == o.stamp || stamp.size > o.stamp.size && stamp.size >= o.next)
}

func (o *queueObservation) scan(path string, stamp fileStamp, visit func(providers.CodexQueueEvent) bool) error {
	if o.stamp == stamp {
		return nil
	}
	next, err := o.items.Scan(path, o.next, func(e providers.CodexQueueEvent) bool {
		legacyPrompt := o.legacyPrompt
		o.legacyPrompt = false
		switch e.Kind {
		case "start":
			o.active, o.started = e.Turn, e.Offset
		case "complete", "abort":
			if e.Turn == o.matched && (o.matched != "" || legacyPrompt) {
				o.ended = true
			}
			if o.active != "" && e.Turn != o.active {
				return false
			}
			o.active = ""
		case "response", "prompt":
			if e.Turn == "" && e.Kind == "response" {
				e.Turn = o.active
			}
			return visit(e)
		}
		o.response, o.item = "", ""
		// A handoff may have no start record. An unrelated end must
		// not separate its response from its UserMessage.
		for key, pending := range o.earlier {
			if e.Kind != "start" && pending.turn != e.Turn {
				continue
			}
			if len(pending.offsets) == 0 {
				delete(o.earlier, key)
			} else if pending.unpaired != 0 {
				pending.unpaired = 0
				o.earlier[key] = pending
			}
		}
		return false
	})
	if err == nil {
		o.next, o.stamp = next, stamp
	}
	return err
}

// codexSubmitEnded pairs the submitted prompt with its own native turn.
// Order and turn identity work for equally stamped or unstamped records.
func (in *queueInput) codexSubmitEnded() bool {
	stamp := statStamp(in.Path)
	if !stamp.ok || stamp.size <= in.Offset || in.File != (transcriptID{}) && stamp.transcriptID() != in.File {
		in.observation = nil
		return false
	}
	o := in.observation
	if !o.continues(stamp) {
		o = &queueObservation{next: in.Offset, items: providers.CodexQueueItems{}}
		if len(in.Previous) > 0 {
			o.next = in.Previous[0]
			// The offsets include captions. A UserMessage carrying the image
			// may precede its text-only response.
			o.earlier = map[string]promptEchoes{in.Key: {offsets: in.Previous, image: true}}
		}
	}
	err := o.scan(in.Path, stamp, func(e providers.CodexQueueEvent) bool {
		if o.matched != "" || queuePromptKey(e.Text) != in.Key || o.takeEarlier(in.Key, e) || e.Offset < in.Offset {
			return false
		}
		if o.active == "" || o.active == e.Turn {
			o.matched = e.Turn
			// A legacy untagged end belongs only to the immediately
			// preceding matching prompt outside a tagged turn.
			o.legacyPrompt = e.Turn == ""
		}
		return false
	})
	if err != nil {
		in.observation = nil
		return false
	}
	in.observation = o
	return o.ended && o.active == ""
}

// Snapshot the earlier writes under q.mu. The transcript scan can then
// run unlocked, including for native receipts that no longer store text.
func (q *runQueue) earlierInputs(t target, mark pastedMark) []queueInput {
	return q.appendInputs(q.nativeInputs(t, mark), t, mark)
}

func (q *runQueue) appendInputs(inputs []queueInput, t target, mark pastedMark) []queueInput {
	q.doc.bindInputs(t.manifest.LaunchID, mark.Path, mark.File)
	for _, in := range q.doc.inputs {
		if in.Launch == t.manifest.LaunchID && in.Offset <= mark.Offset && in.sameRollout(mark.Path, mark.File) {
			inputs = append(inputs, in)
		}
	}
	return inputs
}

func (q *runQueue) nativeInputs(t target, mark pastedMark) []queueInput {
	if mark.Engine != "codex" {
		return nil
	}
	var inputs []queueInput
	add := func(it queueItem, in *queueInput, home string) {
		if it.Native == nil || it.Target == nil || it.Target.Session != t.session || !codexHomeMatches(home, mark.Path) {
			return
		}
		if in == nil && it.Text != "" { // visible handoff saved before cursor capture
			inputs = append(inputs, queueInput{Path: mark.Path, Offset: mark.Offset, Key: queuePromptKey(it.Text)})
		} else if in != nil && (in.Launch == "" || in.Launch == t.manifest.LaunchID) && in.sameRollout(mark.Path, mark.File) {
			inputs = append(inputs, *in)
		}
	}
	for _, it := range q.doc.Items {
		if it.Native != nil {
			add(it, it.Native.input, it.Native.home)
		}
	}
	for _, row := range q.hidden {
		add(row.Item, row.NativeInput, row.NativeHome)
	}
	return inputs
}

// scanPrompts consumes the echoes owed to earlier writes. Only the native
// records that create user turns can release a hold.
func (o *queueObservation) scanPrompts(mark pastedMark, visit func(pos int64, id, text string) bool) error {
	if mark.Engine == "codex" {
		return o.scan(mark.Path, statStamp(mark.Path), func(e providers.CodexQueueEvent) bool {
			return !o.takeEarlier(queuePromptKey(e.Text), e) && e.Kind == "response" && visit(e.Offset, e.Item, e.Text)
		})
	}
	next, err := providers.ScanClaudePrompts(mark.Path, o.next, func(pos int64, id, text string, image bool) bool {
		// A queued_command's source_uuid can also appear as a user uuid.
		// Charge that command to an earlier write only once, in either order.
		if id != "" && o.items[id] {
			return false
		}
		key := queuePromptKey(text)
		e := o.earlier[key]
		if len(e.offsets) > 0 && e.offsets[0] <= pos && (!image || e.image) {
			e.offsets = e.offsets[1:]
			o.earlier[key] = e
			if id != "" {
				o.items[id] = true
			}
			return false
		}
		return visit(pos, id, text)
	})
	o.next = next
	return err
}

// A late echo is itself a native user turn, even when the Enter was
// written before Esc. Check its ID, so typing the same text again works.
func (q *runQueue) resumedByUser(t target) (bool, error) {
	if !q.heldNow() {
		return false, nil
	}
	turns := make(map[string]bool)
	for _, turn := range t.userTurns {
		if turn.By == "" && turn.At.After(q.doc.HeldAt) {
			turns[turn.NativeID] = true
		}
	}
	if len(turns) == 0 {
		return false, nil
	}
	mark := *pastedMarkOf(t)
	inputs := q.earlierInputs(t, mark)
	if len(inputs) == 0 {
		return true, nil
	}
	o := observeEarlier(mark.Offset, inputs)
	var typed bool
	err := o.scanPrompts(mark, func(_ int64, id, _ string) bool {
		typed = turns[id]
		return typed
	})
	return typed, err
}

func (mark *pastedMark) scanPrompt(text string, inputs []queueInput) (seen, edited bool, next int64, err error) {
	if mark.Engine == "codex" {
		return scanCodexPasted(mark, text, inputs)
	}
	if mark.Engine != "claude" || len(inputs) == 0 {
		return providers.SawPromptOrAny(mark.Engine, mark.Path, mark.Offset, text)
	}
	stamp := statStamp(mark.Path)
	p := mark.pasteProgress(stamp, inputs)
	if p == nil {
		return false, false, mark.Offset, nil
	}
	if p.stamp != stamp && !p.confirmed {
		want := strings.TrimSpace(text)
		err = p.scanPrompts(*mark, func(pos int64, _, got string) bool {
			if pos < mark.Offset {
				return false
			}
			p.seen, p.edited = true, want == "" || got != want
			p.confirmed = !p.edited
			return p.confirmed
		})
		if err == nil {
			p.stamp, mark.progress = stamp, p
		}
	}
	return p.seen, p.edited, max(mark.Offset, p.next), err
}

// The in-memory cursor on pastedMark is shared by both transcript formats.
type pasteObservation struct {
	queueObservation
	boundary                int64 // original paste position, separate from the read cursor
	inputs                  []queueInput
	seen, edited, confirmed bool
}

func observeEarlier(offset int64, inputs []queueInput) queueObservation {
	o := queueObservation{next: offset, items: providers.CodexQueueItems{}, earlier: map[string]promptEchoes{}}
	for _, in := range inputs {
		o.next = min(o.next, in.Offset)
		e := o.earlier[in.Key]
		// A response may have only the caption of an image UserMessage.
		e.image = e.image || in.Image
		e.offsets = append(e.offsets, in.Offset)
		o.earlier[in.Key] = e
	}
	for _, e := range o.earlier {
		slices.Sort(e.offsets)
	}
	return o
}

// Compact in batches. An older Enter can still be missing its echo even
// after newer submissions have fallen out of the displayed Sent window.
func (q *runQueue) compactInputs(t target, mark pastedMark) {
	if len(q.doc.inputs) < sentKeep || mark.Path == "" {
		return
	}
	st := statStamp(mark.Path)
	if !st.ok || st.transcriptID() != mark.File || st.size < mark.Offset {
		return
	}
	mark.Offset = st.size
	native := q.nativeInputs(t, mark)
	inputs := q.appendInputs(native, t, mark)
	o := observeEarlier(mark.Offset, inputs)
	if err := o.scanPrompts(mark, func(int64, string, string) bool { return false }); err != nil {
		return
	}
	// Retire the acknowledged prefix of each prompt. Keep the full
	// history while two transports overlap or a pair is still open.
	drop := make(map[string]int)
	for _, in := range inputs {
		drop[in.Key]++
	}
	for key, e := range o.earlier {
		if e.unpaired > 0 {
			delete(drop, key)
		} else {
			drop[key] -= len(e.offsets)
		}
	}
	for _, in := range native {
		if _, pending := o.earlier[in.Key]; pending {
			delete(drop, in.Key)
		}
	}
	kept := make([]queueInput, 0, len(q.doc.inputs))
	for _, in := range q.doc.inputs {
		if in.Launch != t.manifest.LaunchID {
			continue
		}
		if n, ok := drop[in.Key]; ok && in.Offset <= mark.Offset && in.sameRollout(mark.Path, mark.File) {
			if n > 0 {
				drop[in.Key]--
				continue
			}
			// A later write can predate the echo we just consumed.
			in.Offset = o.next
		}
		kept = append(kept, in)
	}
	q.doc.inputs = kept
}

func (mark *pastedMark) pasteProgress(stamp fileStamp, inputs []queueInput) *pasteObservation {
	if mark.progress != nil && !mark.progress.continues(stamp) {
		mark.progress = nil
	}
	if !stamp.ok || stamp.size <= mark.Offset {
		return nil
	}
	p := mark.progress
	if p == nil || !slices.EqualFunc(p.inputs, inputs, func(a, b queueInput) bool {
		return a.Path == b.Path && a.Offset == b.Offset && a.Key == b.Key && a.Image == b.Image
	}) {
		return &pasteObservation{boundary: mark.Offset, inputs: inputs, queueObservation: observeEarlier(mark.Offset, inputs)}
	}
	if p.stamp == stamp || p.confirmed {
		return p
	}
	// pastedSent releases q.mu during this scan. Keep the old snapshot
	// immutable until the head and its cursor have been rechecked.
	snapshot := *p
	snapshot.items, snapshot.earlier = maps.Clone(p.items), maps.Clone(p.earlier)
	return &snapshot
}

func scanCodexPasted(mark *pastedMark, text string, inputs []queueInput) (seen, edited bool, next int64, err error) {
	stamp := statStamp(mark.Path)
	p := mark.pasteProgress(stamp, inputs)
	if p == nil {
		return false, false, mark.Offset, nil
	}
	if p.confirmed {
		return true, false, p.next, nil
	}
	want := strings.TrimSpace(text)
	err = p.scan(mark.Path, stamp, func(e providers.CodexQueueEvent) bool {
		key := queuePromptKey(e.Text)
		if p.takeEarlier(key, e) || e.Offset < mark.Offset {
			return false
		}
		// One half of a keyboard submission can arrive after the paste.
		// Outside a fresh turn require both halves for an exact match.
		fresh := e.Turn != "" && e.Turn == p.active && p.started >= p.boundary
		if p.boundary != 0 && (!fresh || e.Kind == "response" && e.Item != "") {
			if e.Kind == "response" {
				if e.Turn == "" {
					p.response, p.item = key, e.Item
				}
				return false
			}
			paired := p.response == key && (p.item == "" || p.item == e.Item)
			p.response, p.item = "", ""
			if !paired && (e.Turn != "" || e.Item != "" || e.Image || e.Text == want) {
				return false
			}
		}
		if want != "" && e.Text == want {
			p.seen, p.edited = true, false
			p.confirmed = p.boundary == 0 || fresh && e.Kind == "prompt" && !e.Image
			return p.confirmed
		}
		if e.Kind == "prompt" && !p.seen {
			p.seen, p.edited = true, true
		}
		return false
	})
	if err == nil {
		mark.progress = p
	}
	if !p.seen && (p.active != "" || p.response != "") {
		// A reload must be able to recover the unfinished turn or pair.
		return false, false, mark.Offset, err
	}
	return p.seen, p.edited, max(mark.Offset, p.next), err
}

// A matching record may have arrived before the write returned. The cursor
// belongs to this launch and transcript, and excludes prior native turns.
func submittedCodexHold(doc queueDoc, t target) (holding, known bool) {
	in := doc.SubmittedInput
	if t.manifest.Profile.Engine != "codex" || t.manifest.ID == "" || in == nil && doc.CodexClear == nil {
		return false, false
	}
	binding := providers.BindExplicit(t.manifest)
	// Enter went to a fresh composer whose rollout is not bound yet.
	// The retired thread cannot acknowledge it, even with identical text.
	if doc.CodexClear.blocks(t.manifest, binding) {
		return true, true
	}
	if in == nil {
		return false, false
	}
	if in.Launch != t.manifest.LaunchID {
		return false, true
	}
	if in.Path == "" {
		in.Path = providers.SessionDir(binding.Transcript)
		in.File = statStamp(in.Path).transcriptID()
		doc.bindInputs(in.Launch, in.Path, in.File)
	} else if binding.Transcript != "" && !sameQueueTranscript(in.Path, binding.Transcript) {
		return false, true
	}
	return !in.codexSubmitEnded(), true
}

func (q *runQueue) submitted(at time.Time, input *queueInput) {
	q.doc.SubmittedAt, q.doc.SubmittedInput = at, input
	q.doc.Notice = ""
}
