package server

import (
	"crypto/sha256"
	"encoding/hex"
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
	Path     string  `json:"path"`
	Offset   int64   `json:"offset"`
	Key      string  `json:"key"`
	Previous []int64 `json:"previous,omitempty"` // earlier writes of the same prompt
}

func queuePromptKey(text string) string {
	key := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(key[:])
}

func queueInputOf(m model.Manifest, text string) *queueInput {
	if m.Profile.Engine != "codex" || strings.TrimSpace(text) == "" || providers.CodexSlashCommand(text) {
		return nil
	}
	path := providers.RunTranscript(m)
	if end, ok := transcriptEOF(path); ok {
		return &queueInput{Launch: m.LaunchID, Path: path, Offset: end, Key: queuePromptKey(text)}
	}
	return nil
}

func (q *runQueue) submissionInput(m model.Manifest, it queueItem) *queueInput {
	in := queueInputOf(m, it.Text)
	if in == nil {
		return nil
	}
	add := func(previous *queueInput) {
		if previous != nil && previous.Key == in.Key && previous.Launch == in.Launch && previous.Path == in.Path && previous.Offset <= in.Offset {
			in.Previous = append(in.Previous, previous.Offset)
		}
	}
	for _, earlier := range q.doc.Items {
		if earlier.ID != it.ID && earlier.Native != nil {
			add(earlier.Native.input)
		}
	}
	for _, row := range q.hidden {
		add(row.NativeInput)
	}
	slices.Sort(in.Previous)
	return in
}

// Codex can log both representations for one input. Each known earlier
// write consumes at most one record of each kind at or after its cursor.
type codexEchoes struct{ responses, prompts []int64 }

func (e *codexEchoes) take(record providers.CodexQueueEvent) bool {
	if record.Image {
		return false
	}
	offsets := &e.responses
	if record.Kind == "prompt" {
		offsets = &e.prompts
	}
	if len(*offsets) == 0 || (*offsets)[0] > record.Offset {
		return false
	}
	*offsets = (*offsets)[1:]
	return true
}

// codexSubmitEnded pairs the submitted prompt with its own native turn.
// Order and turn identity work for equally stamped or unstamped records.
func (in queueInput) codexSubmitEnded() bool {
	end, ok := transcriptEOF(in.Path)
	if !ok || end <= in.Offset {
		return false
	}
	var active, matched string
	var ended, legacyPrompt bool
	start := in.Offset
	if len(in.Previous) > 0 {
		start = in.Previous[0]
	}
	echoes := codexEchoes{responses: in.Previous, prompts: in.Previous}
	_, err := providers.ScanCodexQueueEvents(in.Path, start, func(e providers.CodexQueueEvent) bool {
		switch e.Kind {
		case "start":
			active, legacyPrompt = e.Turn, false
		case "response", "prompt":
			legacyPrompt = false
			if queuePromptKey(e.Text) != in.Key || echoes.take(e) || e.Offset < in.Offset {
				return false
			}
			turn := e.Turn
			if turn == "" && e.Kind == "response" {
				turn = active
			}
			if matched == "" && turn != "" && (active == "" || active == turn) {
				matched = turn
			}
			// Older transcripts omit turn IDs entirely. Only the matching
			// user record immediately preceding an untagged end can settle it.
			legacyPrompt = matched == "" && active == "" && turn == ""
		case "complete", "abort":
			if e.Turn == matched && (matched != "" || legacyPrompt) {
				ended = true
			}
			legacyPrompt = false
			if e.Turn == active {
				active = ""
			}
		}
		return false
	})
	return err == nil && ended && active == ""
}

// nativeInputs snapshots earlier accepted or uncertain handoffs for this
// composer, including hidden receipts whose text has already been erased.
// The caller holds q.mu; the transcript walk uses only the copied boundaries.
func (q *runQueue) nativeInputs(t target, mark pastedMark) []queueInput {
	if mark.Engine != "codex" {
		return nil
	}
	var inputs []queueInput
	add := func(it queueItem, in *queueInput) {
		if it.Native == nil || it.Target == nil || it.Target.Session != t.session {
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
			add(it, it.Native.input)
		}
	}
	for _, row := range q.hidden {
		add(row.Item, row.NativeInput)
	}
	return inputs
}

func scanCodexPasted(mark pastedMark, text string, inputs []queueInput) (seen, edited bool, next int64, err error) {
	if end, ok := transcriptEOF(mark.Path); !ok || end <= mark.Offset {
		return false, false, mark.Offset, nil
	}
	start := mark.Offset
	// Codex can record both a response_item and a UserMessage for one input.
	// Consume at most one of each per handoff, from that handoff's cursor.
	byKey := map[string]codexEchoes{}
	for _, in := range inputs {
		if in.Path != mark.Path {
			continue
		}
		start = min(start, in.Offset)
		e := byKey[in.Key]
		e.responses = append(e.responses, in.Offset)
		e.prompts = append(e.prompts, in.Offset)
		byKey[in.Key] = e
	}
	for key, e := range byKey {
		slices.Sort(e.responses)
		slices.Sort(e.prompts)
		byKey[key] = e
	}
	want := strings.TrimSpace(text)
	next, err = providers.ScanCodexQueueEvents(mark.Path, start, func(e providers.CodexQueueEvent) bool {
		if e.Kind != "response" && e.Kind != "prompt" {
			return false
		}
		key := queuePromptKey(e.Text)
		if pending, ok := byKey[key]; ok && pending.take(e) {
			byKey[key] = pending
			return false
		}
		if e.Offset < mark.Offset {
			return false
		}
		if want != "" && e.Text == want {
			seen, edited = true, false
			return true
		}
		if e.Kind == "prompt" {
			seen, edited = true, true
		}
		return false
	})
	return seen, edited, max(mark.Offset, next), err
}

// A matching record may have arrived before the write returned. The cursor
// belongs to this launch and transcript, and excludes prior native turns.
func submittedCodexHold(doc queueDoc, t target) (holding, known bool) {
	in := doc.SubmittedInput
	if in == nil || t.manifest.ID == "" {
		return false, false
	}
	if path := providers.RunTranscript(t.manifest); in.Launch != t.manifest.LaunchID || path != "" && in.Path != path {
		return false, true
	}
	return !in.codexSubmitEnded(), true
}

func (q *runQueue) submitted(at time.Time, input *queueInput) {
	q.doc.SubmittedAt, q.doc.SubmittedInput = at, input
	q.doc.Notice = ""
}
