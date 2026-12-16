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

// queueInput is a Codex write's transcript boundary. Keep a digest so hiding
// an accepted handoff can erase its text without losing echo correlation.
type queueInput struct {
	Launch   string  `json:"launch,omitempty"`
	Path     string  `json:"path"` // empty until the first rollout after /clear
	Offset   int64   `json:"offset"`
	Key      string  `json:"key"`
	Previous []int64 `json:"previous,omitempty"` // earlier writes of the same prompt

	observation *codexObservation // in-memory only, protected by q.mu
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

func queueInputOf(m model.Manifest, text string, clear *codexClear) *queueInput {
	if m.Profile.Engine != "codex" {
		return nil
	}
	b := providers.BindExplicit(m)
	in := queueInputAt(m.LaunchID, providers.SessionDir(b.Transcript), text)
	if in != nil && clear.blocks(m, b) {
		// The next rollout starts with this submission, with no earlier handoffs.
		in.Path, in.Offset = "", 0
	}
	return in
}

func queueInputAt(launch, path, text string) *queueInput {
	if strings.TrimSpace(text) == "" || providers.CodexSlashCommand(text) {
		return nil
	}
	if end, ok := transcriptEOF(path); ok {
		return &queueInput{Launch: launch, Path: path, Offset: end, Key: queuePromptKey(text)}
	}
	return nil
}

func (q *runQueue) submissionInput(id string, in *queueInput) *queueInput {
	if in == nil {
		return nil
	}
	add := func(previous *queueInput, home string) {
		if previous != nil && previous.Key == in.Key && previous.Launch == in.Launch &&
			previous.Offset <= in.Offset && codexHomeMatches(home, in.Path) && sameQueueTranscript(previous.Path, in.Path) {
			in.Previous = append(in.Previous, previous.Offset)
		}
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
	return in
}

// A native handoff can generate a response and a UserMessage, or just one
// of them. An unmatched half can only pair with a record in the same turn.
type codexEchoes struct {
	offsets    []int64
	kind, turn string
	unpaired   int
}

// The persisted write boundaries stay fixed. While polling, resume at the
// last complete line with the turn and the outstanding echoes at that line.
type codexObservation struct {
	stamp               fileStamp
	next                int64
	items               providers.CodexQueueItems
	earlier             map[string]codexEchoes
	active, matched     string
	ended, legacyPrompt bool
}

func (o *codexObservation) takeEarlier(key string, record providers.CodexQueueEvent) bool {
	e, ok := o.earlier[key]
	if !ok || record.Image {
		return false
	}
	if record.Turn != "" && e.turn != "" && record.Turn != e.turn {
		e.unpaired = 0
	}
	if e.unpaired > 0 && e.kind != record.Kind {
		e.unpaired--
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

func (o *codexObservation) continues(stamp fileStamp) bool {
	return o != nil && stamp.dev == o.stamp.dev && stamp.ino == o.stamp.ino &&
		(stamp == o.stamp || stamp.size > o.stamp.size && stamp.size >= o.next)
}

func (o *codexObservation) scan(path string, stamp fileStamp, visit func(providers.CodexQueueEvent) bool) error {
	if o.stamp == stamp {
		return nil
	}
	next, err := o.items.Scan(path, o.next, func(e providers.CodexQueueEvent) bool {
		legacyPrompt := o.legacyPrompt
		o.legacyPrompt = false
		switch e.Kind {
		case "start":
			o.active = e.Turn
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
	if !stamp.ok || stamp.size <= in.Offset {
		in.observation = nil
		return false
	}
	o := in.observation
	if !o.continues(stamp) {
		o = &codexObservation{next: in.Offset, items: providers.CodexQueueItems{}}
		if len(in.Previous) > 0 {
			o.next = in.Previous[0]
			o.earlier = map[string]codexEchoes{in.Key: {offsets: in.Previous}}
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

// nativeInputs snapshots earlier accepted or uncertain handoffs for this
// composer, including hidden receipts whose text has already been erased.
// The caller holds q.mu; the transcript walk uses only the copied boundaries.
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
		} else if in != nil && (in.Launch == "" || in.Launch == t.manifest.LaunchID) {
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

type codexPaste struct {
	codexObservation
	inputs       []queueInput
	seen, edited bool
}

func scanCodexPasted(mark *pastedMark, text string, inputs []queueInput) (seen, edited bool, next int64, err error) {
	stamp := statStamp(mark.Path)
	if mark.codex != nil && !mark.codex.continues(stamp) {
		mark.codex = nil
	}
	if !stamp.ok || stamp.size <= mark.Offset {
		return false, false, mark.Offset, nil
	}
	p := mark.codex
	if p == nil || !slices.EqualFunc(p.inputs, inputs, func(a, b queueInput) bool {
		return a.Path == b.Path && a.Offset == b.Offset && a.Key == b.Key
	}) {
		p = &codexPaste{inputs: inputs}
		p.next, p.items = mark.Offset, providers.CodexQueueItems{}
		p.earlier = map[string]codexEchoes{}
		for _, in := range inputs {
			if !sameQueueTranscript(in.Path, mark.Path) {
				continue
			}
			p.next = min(p.next, in.Offset)
			e := p.earlier[in.Key]
			e.offsets = append(e.offsets, in.Offset)
			p.earlier[in.Key] = e
		}
		for _, e := range p.earlier {
			slices.Sort(e.offsets)
		}
	} else if p.seen && !p.edited {
		return true, false, p.next, nil
	} else if p.stamp != stamp {
		// pastedSent releases q.mu during this scan. Keep the old snapshot
		// immutable until the head and its cursor have been rechecked.
		snapshot := *p
		snapshot.items, snapshot.earlier = maps.Clone(p.items), maps.Clone(p.earlier)
		p = &snapshot
	}
	want := strings.TrimSpace(text)
	err = p.scan(mark.Path, stamp, func(e providers.CodexQueueEvent) bool {
		if len(p.earlier) != 0 && p.takeEarlier(queuePromptKey(e.Text), e) || e.Offset < mark.Offset {
			return false
		}
		if want != "" && e.Text == want {
			p.seen, p.edited = true, false
			return true
		}
		if e.Kind == "prompt" {
			p.seen, p.edited = true, true
		}
		return false
	})
	if err == nil {
		mark.codex = p
	}
	return p.seen, p.edited, max(mark.Offset, p.next), err
}

// A matching record may have arrived before the write returned. The cursor
// belongs to this launch and transcript, and excludes prior native turns.
func submittedCodexHold(doc queueDoc, t target) (holding, known bool) {
	in := doc.SubmittedInput
	if t.manifest.ID == "" || in == nil && doc.CodexClear == nil {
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
	} else if binding.Transcript != "" && !sameQueueTranscript(in.Path, binding.Transcript) {
		return false, true
	}
	return !in.codexSubmitEnded(), true
}

func (q *runQueue) submitted(at time.Time, input *queueInput) {
	q.doc.SubmittedAt, q.doc.SubmittedInput = at, input
	q.doc.Notice = ""
}
