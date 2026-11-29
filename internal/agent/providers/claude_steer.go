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
	switch m.Profile.Engine {
	case "claude":
		return ClaudeRunTranscript(m)
	case "codex":
		return BindExplicit(m).Transcript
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
// injected "<…>" records and "[Request interrupted by user]" are not typed.
// Codex 0.163 writes what the user typed as an item_completed UserMessage
// event (its response_item user messages also carry injected context).
func SawAnyPrompt(engine, path string, offset int64) (bool, int64, error) {
	switch engine {
	case "claude":
		return scanPrompt(path, offset, "", claudeTyped)
	case "codex":
		return scanPrompt(path, offset, "", codexTyped)
	}
	return false, offset, nil
}

func claudeTyped(line []byte, _ string) bool {
	var o struct {
		Type             string `json:"type"`
		IsMeta           bool   `json:"isMeta"`
		IsCompactSummary bool   `json:"isCompactSummary"`
		Origin           struct {
			Kind string `json:"kind"`
		} `json:"origin"`
		Attachment struct {
			Type        string `json:"type"`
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
	if json.Unmarshal(line, &o) != nil {
		return false
	}
	switch {
	case o.Type == "attachment" && o.Attachment.Type == "queued_command":
		a := o.Attachment
		return a.CommandMode == "prompt" && a.Origin.Kind == "human" && typed(promptText(a.Prompt))
	case o.Type == "user" && o.Message.Role == "user":
		return !o.IsMeta && !o.IsCompactSummary && (o.Origin.Kind == "" || o.Origin.Kind == "human") && typed(promptText(o.Message.Content))
	}
	return false
}

func typed(text string) bool {
	return text != "" && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "[Request interrupted")
}

func codexTyped(line []byte, _ string) bool {
	var o struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
			Item struct {
				Type    string `json:"type"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &o) != nil || o.Type != "event_msg" || o.Payload.Type != "item_completed" || o.Payload.Item.Type != "UserMessage" {
		return false
	}
	for _, c := range o.Payload.Item.Content {
		if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
			return true
		}
	}
	return false
}

// ClaudeSawPrompt reads path from offset and reports whether text reached the
// model: as a mid-turn queued command the user sent, or as a user message.
// next is the offset after the last whole line read, for the next look; a
// missing transcript is not seen yet.
func ClaudeSawPrompt(path string, offset int64, text string) (seen bool, next int64, err error) {
	return scanPrompt(path, offset, text, sawPrompt)
}

// CodexSawPrompt reports whether text reached the model of a Codex rollout:
// a user message item with that text.
func CodexSawPrompt(path string, offset int64, text string) (seen bool, next int64, err error) {
	return scanPrompt(path, offset, text, codexSawPrompt)
}

func codexSawPrompt(line []byte, want string) bool {
	var o struct {
		Type    string `json:"type"`
		Payload struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &o) != nil || o.Type != "response_item" || o.Payload.Type != "message" || o.Payload.Role != "user" {
		return false
	}
	var parts []string
	for _, c := range o.Payload.Content {
		if c.Type == "input_text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "")) == want
}

// scanPrompt reads path from offset and reports a whole line match says
// text reached the model; next is the offset after the last whole line.
func scanPrompt(path string, offset int64, text string, match func([]byte, string) bool) (seen bool, next int64, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, offset, nil
	}
	if err != nil {
		return false, offset, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false, offset, err
	}
	want := strings.TrimSpace(text)
	r := bufio.NewReader(f)
	next = offset
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return false, next, nil // a partial last line is read again next time
		}
		if err != nil {
			return false, next, err
		}
		next += int64(len(line))
		if match(line, want) {
			return true, next, nil
		}
	}
}

func sawPrompt(line []byte, want string) bool {
	var o struct {
		Type       string `json:"type"`
		Attachment struct {
			Type        string `json:"type"`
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
	if json.Unmarshal(line, &o) != nil {
		return false
	}
	switch {
	case o.Type == "attachment" && o.Attachment.Type == "queued_command":
		a := o.Attachment
		return a.CommandMode == "prompt" && a.Origin.Kind == "human" && promptText(a.Prompt) == want
	case o.Type == "user" && o.Message.Role == "user":
		return promptText(o.Message.Content) == want
	}
	return false
}

// promptText is a message content (a string or text blocks) as one trimmed
// string.
func promptText(c any) string {
	switch v := c.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, b := range v {
			if m, ok := b.(map[string]any); ok && m["type"] == "text" {
				if s, ok := m["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, ""))
	}
	return ""
}
