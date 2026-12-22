package providers

// 「插话」 into a working Claude Code (FT75-01). Measured on 2.1.289
// (composer report r6, composer-evidence/round6/steer_probe.py): a paste and
// Enter while a turn runs does not interrupt it; the CLI queues the text
// ("Press up to edit queued messages") and, when the running tool returns,
// hands it to the model in the same request as the tool result. The
// transcript then holds a queue-operation enqueue/remove (reason
// "absorbed_mid_turn") and a `queued_command` attachment with commandMode
// "prompt", origin kind "human" and the text as prompt. A message the CLI
// takes only after the turn becomes an ordinary user message.
//
// Codex 0.163 (composer report r8, round8/codex_steer_probe.py) does the
// same for a paste and Enter in its TUI: the text joins the running turn and
// the rollout holds it as a response_item user message right after the
// tool's output; `codex queue` instead waits for task_complete and starts a
// new turn with it.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"loom/internal/agent/model"
)

// RunTranscript is the native record m's session writes now ("" when it is
// not known yet): Claude's transcript, Codex's bound rollout.
func RunTranscript(m model.Manifest) string {
	return RunTranscriptFor(m, BindExplicit(m))
}

// RunTranscriptFor resolves the record from the same binding as the session
// ID and home, including Claude's worktree path fallback.
func RunTranscriptFor(m model.Manifest, b Binding) string {
	switch m.Profile.Engine {
	case "claude":
		return claudeTranscript(m, b)
	case "codex":
		return b.Transcript
	}
	return ""
}

// SawPrompt is ClaudeSawPrompt or CodexSawPrompt for engine.
func SawPrompt(engine, path string, offset int64, text string) (bool, int64, error) {
	switch engine {
	case "claude":
		return ClaudeSawPrompt(path, offset, text)
	case "codex":
		return CodexSawPrompt(path, offset, text)
	}
	return false, offset, nil
}

// SawAnyPrompt reads path from offset and reports whether any message the
// user typed reached the model (BG200-02: a pasted message the user edited
// before pressing Enter). Measured shapes (composer report r11, real
// transcripts): Claude's prompt line, or its mid-turn queued command;
// isMeta, compact summaries, other origins (task-notification, peer),
// known harness-injected wrappers and "[Request interrupted by user]" are not typed.
// Codex 0.163 writes what the user typed as an item_completed UserMessage
// event (its response_item user messages also carry injected context).
func SawAnyPrompt(engine, path string, offset int64) (bool, int64, error) {
	switch engine {
	case "claude":
		return scanPrompt(path, offset, "", claudePromptRelevant, claudeTyped)
	case "codex":
		return scanPrompt(path, offset, "", codexAnyPromptRelevant, codexTyped)
	}
	return false, offset, nil
}

// SawPromptOrAny reads path from offset in a single pass and reports whether
// text reached the model verbatim (seen=true, edited=false) or whether any
// user-typed prompt reached the model (seen=true, edited=true).
func SawPromptOrAny(engine, path string, offset int64, text string) (seen, edited bool, next int64, err error) {
	want := strings.TrimSpace(text)
	var sawAny bool
	switch engine {
	case "claude":
		next, err = scanPromptLines(path, offset, claudePromptRelevant, func(line []byte, _ int64) bool {
			exact, anyUser := claudeMatchPrompt(line, want)
			if exact {
				seen = true
				return true
			}
			if anyUser {
				sawAny = true
			}
			return false
		})
	case "codex":
		next, err = scanPromptLines(path, offset, codexPromptOrAnyRelevant, func(line []byte, _ int64) bool {
			if codexExactMarkers(line) && codexSawPrompt(line, want) {
				seen = true
				return true
			}
			if !sawAny && codexAnyMarkers(line) && codexTyped(line, "") {
				sawAny = true
			}
			return false
		})
	default:
		return false, false, offset, nil
	}
	if err != nil {
		return false, false, next, err
	}
	if !seen && sawAny {
		seen, edited = true, true
	}
	return seen, edited, next, nil
}

type claudePromptRecord struct {
	UUID                      string `json:"uuid"`
	Type                      string `json:"type"`
	IsMeta                    bool   `json:"isMeta"`
	IsCompactSummary          bool   `json:"isCompactSummary"`
	IsSidechain               bool   `json:"isSidechain"`
	IsVisibleInTranscriptOnly bool   `json:"isVisibleInTranscriptOnly"`
	QueueTranscriptOnly       bool   `json:"queueTranscriptOnly"`
	PromptSource              string `json:"promptSource"`
	TurnOrigin                string `json:"turnOrigin"`
	Origin                    struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Attachment struct {
		SourceUUID  string `json:"source_uuid"`
		DeliveryID  string `json:"delivery_id"`
		Type        string `json:"type"`
		IsMeta      bool   `json:"isMeta"`
		Prompt      any    `json:"prompt"`
		CommandMode string `json:"commandMode"`
		Origin      struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	} `json:"attachment"`
	Message struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"message"`
}

func claudeHumanSource(kind, source, turn string) bool {
	if kind != "" && kind != "human" || source == "system" {
		return false
	}
	switch turn {
	case "scheduled", "peer", "task_notification":
		return false
	}
	return true
}

func claudeMatchPrompt(line []byte, want string) (exact, anyUser bool) {
	text, image, _ := claudeQueuePrompt(line)
	return want != "" && (text == want || image && stripLeadingImageChipsPrompt(text) == want), text != "" || image
}

// ScanClaudePrompts visits human prompts and queued commands in file order.
// Text excludes the image chips Claude adds when it records a caption.
func ScanClaudePrompts(path string, offset int64, visit func(pos int64, id, text string, image bool) bool) (int64, error) {
	return scanPromptLines(path, offset, claudePromptRelevant, func(line []byte, pos int64) bool {
		text, image, id := claudeQueuePrompt(line)
		if image {
			text = stripLeadingImageChipsPrompt(text)
		}
		return (text != "" || image) && visit(pos, id, text, image)
	})
}

func claudeQueuePrompt(line []byte) (string, bool, string) {
	var o claudePromptRecord
	if json.Unmarshal(line, &o) != nil || o.IsMeta || o.IsCompactSummary || o.IsSidechain || o.IsVisibleInTranscriptOnly || o.QueueTranscriptOnly {
		return "", false, ""
	}
	prompt := func(c any, id string) (string, bool, string) {
		raw, hasImage, isHarness := promptContent(c)
		if isHarness {
			return "", false, ""
		}
		return strings.TrimSpace(UnwrapPastedContent(raw)), hasImage, id
	}
	switch {
	case o.Type == "attachment" && o.Attachment.Type == "queued_command":
		a := o.Attachment
		if !a.IsMeta && a.CommandMode == "prompt" && a.Origin.Kind == "human" {
			return prompt(a.Prompt, firstNonEmpty(a.SourceUUID, o.UUID, a.DeliveryID))
		}
	case o.Type == "user" && o.Message.Role == "user":
		if claudeHumanSource(o.Origin.Kind, o.PromptSource, o.TurnOrigin) {
			return prompt(o.Message.Content, o.UUID)
		}
	}
	return "", false, ""
}

func claudeTyped(line []byte, _ string) bool {
	_, anyUser := claudeMatchPrompt(line, "")
	return anyUser
}

func stripLeadingImageChipsPrompt(s string) string {
	for {
		trimmed := strings.TrimSpace(s)
		loc := leadingImageChipRe.FindStringIndex(trimmed)
		if loc == nil {
			return trimmed
		}
		s = trimmed[loc[1]:]
	}
}

type codexPromptWire struct {
	Metadata codexMetadata `json:"metadata"`
	Type     string        `json:"type"`
	Payload  struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		ID      string          `json:"id"`
		TurnID  string          `json:"turn_id"`
		Error   json.RawMessage `json:"error"`
		Content []TextBlock     `json:"content"`
		Item    struct {
			Type    string      `json:"type"`
			ID      string      `json:"id"`
			Content []TextBlock `json:"content"`
		} `json:"item"`
	} `json:"payload"`
}

func codexPromptText(content []TextBlock, typed bool) (text string, image bool) {
	// Delivery accepts only the native input shapes for each source.
	blockType := func(i int) string {
		t := content[i].Type
		switch t {
		case "input_text", "image", "local_image", "input_image":
			return t
		case "text":
			if typed {
				return t
			}
		}
		return ""
	}
	m := codexUserBlocks(len(content), blockType, func(i int) string { return content[i].Text })
	return strings.TrimSpace(m.Text), m.hasImage
}

func codexTyped(line []byte, _ string) bool {
	var o codexPromptWire
	if json.Unmarshal(line, &o) != nil || o.Metadata.CompactionOutput || o.Type != "event_msg" || o.Payload.Type != "item_completed" || o.Payload.Item.Type != "UserMessage" {
		return false
	}
	text, image := codexPromptText(o.Payload.Item.Content, true)
	return text != "" || image
}

// ClaudeSawPrompt reads path from offset and reports whether text reached the
// model: as a mid-turn queued command the user sent, or as a user message.
// next is the offset after the last whole line read, for the next look; a
// missing transcript is not seen yet.
func ClaudeSawPrompt(path string, offset int64, text string) (seen bool, next int64, err error) {
	return scanPrompt(path, offset, text, claudePromptRelevant, sawPrompt)
}

// CodexSawPrompt reports whether text reached the model of a Codex rollout:
// a user message item with that text.
func CodexSawPrompt(path string, offset int64, text string) (seen bool, next int64, err error) {
	return scanPrompt(path, offset, text, codexExactPromptRelevant, codexSawPrompt)
}

func codexSawPrompt(line []byte, want string) bool {
	if want == "" {
		return false
	}
	var o codexPromptWire
	if json.Unmarshal(line, &o) != nil || o.Metadata.CompactionOutput || o.Type != "response_item" || o.Payload.Type != "message" || o.Payload.Role != "user" {
		return false
	}
	text, _ := codexPromptText(o.Payload.Content, false)
	return text == want
}

// CodexQueueEvent is prompt or turn evidence from the native transcript.
// Offset is the byte position of this record, independent of its wall clock.
type CodexQueueEvent struct {
	Kind   string
	Offset int64
	Turn   string
	Item   string
	Text   string
	Image  bool
}

// ItemKey distinguishes the two representations of an input even when
// Codex gives both the same ID. Unidentified records rely on byte order.
func (e CodexQueueEvent) ItemKey() string {
	if e.Item == "" {
		return ""
	}
	return e.Kind + "\x00" + e.Turn + "\x00" + e.Item
}

// Reject tool outputs by their leading types before searching their bodies.
// An incomplete prefix or reordered fields can leave a type unknown.
func codexQueueRelevant(line []byte) bool {
	top, payload, item := codexLeadingTypes(line)
	complete := len(line) > 0 && line[len(line)-1] == '\n'
	switch string(top) {
	case "":
		return true
	case "response_item":
		// An image-only user message may have no input_text block.
		return (len(payload) == 0 || string(payload) == "message") &&
			(!complete || bytes.Contains(line, steerMarkerUser))
	case "event_msg":
		switch string(payload) {
		case "", "task_started", "task_complete", "turn_aborted":
			return true
		case "item_completed":
			return string(item) == "UserMessage" ||
				len(item) == 0 && (!complete || bytes.Contains(line, steerMarkerUserMessage))
		}
	}
	return false
}

// ScanCodexQueueEvents reads complete delivery-related records in file order.
func ScanCodexQueueEvents(path string, offset int64, visit func(CodexQueueEvent) bool) (int64, error) {
	return CodexQueueItems{}.Scan(path, offset, visit)
}

// CodexQueueItems retains item identities across consecutive reads of one
// rollout. A response and a UserMessage can share an ID.
type CodexQueueItems map[string]bool

func (seen CodexQueueItems) Scan(path string, offset int64, visit func(CodexQueueEvent) bool) (int64, error) {
	return scanPromptLines(path, offset, codexQueueRelevant, func(line []byte, pos int64) bool {
		var o codexPromptWire
		if json.Unmarshal(line, &o) != nil || o.Metadata.CompactionOutput {
			return false
		}
		p := o.Payload
		e := CodexQueueEvent{Offset: pos, Turn: p.TurnID}
		switch {
		case o.Type == "response_item" && p.Type == "message" && p.Role == "user":
			e.Kind, e.Item = "response", p.ID
			e.Text, e.Image = codexPromptText(p.Content, false)
		case o.Type == "event_msg" && p.Type == "item_completed" && p.Item.Type == "UserMessage":
			e.Kind, e.Item = "prompt", p.Item.ID
			e.Text, e.Image = codexPromptText(p.Item.Content, true)
		case o.Type == "event_msg" && p.Type == "task_started":
			e.Kind = "start"
		case o.Type == "event_msg" && (p.Type == "task_complete" || p.Type == "turn_aborted"):
			e.Kind = "abort"
			if reason := bytes.TrimSpace(p.Error); p.Type == "task_complete" && (len(reason) == 0 || bytes.Equal(reason, []byte("null"))) {
				e.Kind = "complete"
			}
		default:
			return false
		}
		if (e.Kind == "prompt" || e.Kind == "response") && e.Text == "" && !e.Image {
			return false
		}
		if key := e.ItemKey(); key != "" {
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		return visit(e)
	})
}

var (
	steerMarkerUser          = []byte(`"user"`)
	steerMarkerQueuedCommand = []byte(`"queued_command"`)
	steerMarkerResponseItem  = []byte(`"response_item"`)
	steerMarkerMessage       = []byte(`"message"`)
	steerMarkerInputText     = []byte(`"input_text"`)
	steerMarkerEventMsg      = []byte(`"event_msg"`)
	steerMarkerItemCompleted = []byte(`"item_completed"`)
	steerMarkerUserMessage   = []byte(`"UserMessage"`)
)

func claudePromptRelevant(line []byte) bool {
	topType, _, msgRole := claudeLeadingMeta(line)
	if len(topType) > 0 && string(topType) != "user" && string(topType) != "attachment" {
		return false
	}
	if len(msgRole) > 0 && string(msgRole) != "user" {
		return false
	}
	if len(line) == 0 || line[len(line)-1] != '\n' {
		return true
	}
	return bytes.Contains(line, steerMarkerUser) || bytes.Contains(line, steerMarkerQueuedCommand)
}

func codexExactMarkers(line []byte) bool {
	return bytes.Contains(line, steerMarkerResponseItem) &&
		bytes.Contains(line, steerMarkerMessage) &&
		bytes.Contains(line, steerMarkerUser) &&
		bytes.Contains(line, steerMarkerInputText)
}

func codexAnyMarkers(line []byte) bool {
	return bytes.Contains(line, steerMarkerEventMsg) &&
		bytes.Contains(line, steerMarkerItemCompleted) &&
		bytes.Contains(line, steerMarkerUserMessage)
}

func codexPromptRelevant(line []byte, exact, anyPrompt bool) bool {
	if len(line) == 0 || line[len(line)-1] != '\n' {
		head := line
		if len(head) > 2048 {
			head = head[:2048]
		}
		t := append(leadingTypes(head, codexDescend), "")
		if t[0] == "" {
			return true
		}
		if exact && t[0] == "response_item" && (t[1] == "" || t[1] == "message") {
			return true
		}
		if anyPrompt && t[0] == "event_msg" && (t[1] == "" || t[1] == "item_completed") {
			return true
		}
		return false
	}
	return (exact && codexExactMarkers(line)) || (anyPrompt && codexAnyMarkers(line))
}

func codexExactPromptRelevant(line []byte) bool { return codexPromptRelevant(line, true, false) }
func codexAnyPromptRelevant(line []byte) bool   { return codexPromptRelevant(line, false, true) }
func codexPromptOrAnyRelevant(line []byte) bool { return codexPromptRelevant(line, true, true) }

// scanPrompt reads path from offset and reports a whole line match says
// text reached the model; next is the offset after the last whole line.
func scanPrompt(path string, offset int64, text string, keep func([]byte) bool, match func([]byte, string) bool) (seen bool, next int64, err error) {
	want := strings.TrimSpace(text)
	next, err = scanPromptLines(path, offset, keep, func(line []byte, _ int64) bool {
		if match(line, want) {
			seen = true
			return true
		}
		return false
	})
	return seen, next, err
}

// scanPromptLines reads complete lines from path starting at offset (resetting
// to 0 if the file shrank below offset), bounding each buffered line to
// maxRecord (8 MiB) and prefiltering via keep before visit.
func scanPromptLines(path string, offset int64, keep func([]byte) bool, visit func([]byte, int64) bool) (next int64, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return offset, nil
	}
	if err != nil {
		return offset, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return offset, err
	}
	if info.Size() < offset {
		offset = 0
	}
	if info.Size() == offset {
		return offset, nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return offset, err
	}
	r := acquireJSONLReader(f, info.Size()-offset)
	defer releaseJSONLReader(r)
	var long bytes.Buffer
	next = offset
	for {
		line, readErr := r.ReadSlice('\n')
		if readErr == io.EOF {
			return next, nil // a partial last line is read again next time
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			return next, readErr
		}
		size := int64(len(line))
		skip := keep != nil && !keep(line)
		oversized := false
		if readErr == bufio.ErrBufferFull {
			long.Reset()
			if !skip {
				if len(line) > maxRecord {
					oversized = true
				} else {
					long.Write(line)
				}
			}
			for readErr == bufio.ErrBufferFull {
				line, readErr = r.ReadSlice('\n')
				size += int64(len(line))
				if skip || oversized {
					continue
				}
				if long.Len()+len(line) > maxRecord {
					oversized = true
					long = bytes.Buffer{}
					continue
				}
				long.Write(line)
			}
			if readErr == io.EOF {
				return next, nil
			}
			if readErr != nil {
				return next, readErr
			}
			line = long.Bytes()
			if !skip && !oversized && keep != nil && !keep(line) {
				skip = true
			}
		}
		next += size
		if !skip && !oversized && visit(line, next-size) {
			return next, nil
		}
		if long.Cap() > jsonlBufLarge {
			long = bytes.Buffer{}
		}
	}
}

func sawPrompt(line []byte, want string) bool {
	exact, _ := claudeMatchPrompt(line, want)
	return exact
}

// promptContent returns a message content's non-harness trimmed text, whether
// it includes any native image blocks, and whether all text content was
// harness-injected.
func promptContent(c any) (raw string, hasImage, isHarness bool) {
	switch v := c.(type) {
	case string:
		raw = strings.TrimSpace(v)
		return raw, false, isHarnessInjectedUserText(raw)
	case []any:
		var parts []string
		sawHarness := false
		for _, b := range v {
			m, ok := b.(map[string]any)
			if !ok {
				continue
			}
			switch m["type"] {
			case "text":
				s, ok := m["text"].(string)
				if !ok || strings.TrimSpace(s) == "" {
					continue
				}
				if isHarnessInjectedUserText(s) {
					sawHarness = true
					continue
				}
				parts = append(parts, s)
			case "image":
				hasImage = true
			}
		}
		if len(parts) == 0 {
			return "", hasImage, sawHarness
		}
		return strings.TrimSpace(strings.Join(parts, "\n")), hasImage, false
	}
	return "", false, false
}
