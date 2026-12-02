package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"loom/internal/agent/model"
)

type taskText struct {
	Text, NativeID string
	Part           int
}

// taskStreamSource is shared by live receipts and the final command scan.
// Once native identity changes, even later records without an identity (or
// naming the original session again) remain outside this execution's evidence.
type taskStreamSource struct {
	invalid bool
}

func (s *taskStreamSource) accepts(expected, actual string) bool {
	if expected != "" && actual != "" && expected != actual {
		s.invalid = true
	}
	return !s.invalid
}

// Complete assistant text only. Tool results, user messages and reasoning can
// contain arbitrary JSON/examples and never publish coordination messages.
func taskAssistantTexts(o object, engine string) []taskText {
	var texts []taskText
	if str(o["parent_tool_use_id"]) != "" {
		return nil
	}
	if bad, _ := o["isApiErrorMessage"].(bool); bad {
		return nil
	}
	if engine == "claude" && str(o["type"]) == "assistant" {
		m := obj(o["message"])
		if role := str(m["role"]); role != "" && role != "assistant" {
			return nil
		}
		id := firstNonEmpty(str(o["uuid"]), str(m["id"]))
		if s, ok := m["content"].(string); ok {
			return []taskText{{Text: s, NativeID: id}}
		}
		for _, v := range arr(m["content"]) {
			p := obj(v)
			if str(p["type"]) == "text" {
				texts = append(texts, taskText{Text: str(p["text"]), NativeID: id, Part: len(texts)})
			}
		}
	} else if engine == "codex" && str(o["type"]) == "item.completed" {
		item := obj(o["item"])
		if str(item["type"]) == "agent_message" {
			texts = append(texts, taskText{Text: str(item["text"]), NativeID: str(item["id"])})
		}
	}
	return texts
}

// taskStreamWriter keeps raw stdout verbatim while processing complete lines.
// os/exec owns its copy goroutine; cmd.Wait waits for that copy to finish before
// publishing terminal metadata. No separate poller or second scheduler exists.
type taskStreamWriter struct {
	file        *os.File
	task        TaskMeta
	sessionID   string
	sessionInit bool
	pending     []byte
	offset      int64
	discarding  bool
	lineBytes   int64
	source      taskStreamSource
}

type taskStreamLineWire struct {
	Type              string        `json:"type"`
	Subtype           string        `json:"subtype"`
	SessionID         string        `json:"session_id"`
	ParentToolUseID   string        `json:"parent_tool_use_id"`
	IsAPIErrorMessage bool          `json:"isApiErrorMessage"`
	IsError           bool          `json:"is_error"`
	Result            string        `json:"result"`
	UUID              string        `json:"uuid"`
	ThreadID          string        `json:"thread_id"`
	Message           streamRawJSON `json:"message"`
	Item              streamRawJSON `json:"item"`
	Error             streamRawJSON `json:"error"`
}

type parsedTaskItem struct {
	frame    *TaskFrame
	err      error
	part     int
	nativeID string
}

func decodeTaskStreamLine(line []byte, engine string) (texts []taskText, native streamResult, ok bool) {
	var ev taskStreamLineWire
	if err := json.Unmarshal(line, &ev); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			var o object
			if json.Unmarshal(line, &o) != nil {
				return nil, streamResult{}, false
			}
			texts = taskAssistantTexts(o, engine)
			native.apply(o, engine)
			return texts, native, true
		}
		return nil, streamResult{}, false
	}
	if ev.ParentToolUseID != "" {
		return nil, streamResult{}, true
	}
	switch engine {
	case "claude":
		if ev.SessionID != "" {
			native.Session = ev.SessionID
		}
		switch ev.Type {
		case "result":
			native.Found = true
			native.Result = ev.Result
			native.IsError = ev.IsError
			if native.IsError {
				native.Errors = append(native.Errors, firstNonEmpty(native.Result, ev.Subtype))
			}
		case "assistant":
			if ev.IsAPIErrorMessage {
				break
			}
			mb := bytes.TrimSpace(ev.Message)
			if len(mb) == 0 || mb[0] != '{' {
				break
			}
			var msg struct {
				Role    string        `json:"role"`
				ID      string        `json:"id"`
				Content streamRawJSON `json:"content"`
			}
			if err := json.Unmarshal(mb, &msg); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) {
					var o object
					if json.Unmarshal(line, &o) == nil {
						return taskAssistantTexts(o, engine), native, true
					}
				}
				break
			}
			if msg.Role != "" && msg.Role != "assistant" {
				break
			}
			id := firstNonEmpty(ev.UUID, msg.ID)
			cb := bytes.TrimSpace(msg.Content)
			if len(cb) == 0 {
				break
			}
			switch cb[0] {
			case '"':
				var s string
				if json.Unmarshal(cb, &s) == nil {
					texts = []taskText{{Text: s, NativeID: id}}
				}
			case '[':
				var parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(cb, &parts); err == nil {
					for _, p := range parts {
						if p.Type == "text" {
							texts = append(texts, taskText{Text: p.Text, NativeID: id, Part: len(texts)})
						}
					}
				} else {
					var te *json.UnmarshalTypeError
					if errors.As(err, &te) {
						var o object
						if json.Unmarshal(line, &o) == nil {
							return taskAssistantTexts(o, engine), native, true
						}
					}
				}
			}
		}
	case "codex":
		switch ev.Type {
		case "thread.started":
			native.Session = ev.ThreadID
		case "turn.completed":
			native.Found, native.IsError = true, false
		case "turn.failed":
			native.Found, native.IsError = true, true
			var msg string
			if eb := bytes.TrimSpace(ev.Error); len(eb) > 0 && eb[0] == '{' {
				var eo struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(eb, &eo) == nil {
					msg = eo.Message
				}
			}
			native.Errors = append(native.Errors, msg)
		case "error":
			native.IsError = true
			var msg string
			if mb := bytes.TrimSpace(ev.Message); len(mb) > 0 && mb[0] == '"' {
				_ = json.Unmarshal(mb, &msg)
			}
			native.Errors = append(native.Errors, msg)
		case "item.completed":
			ib := bytes.TrimSpace(ev.Item)
			if len(ib) == 0 || ib[0] != '{' {
				break
			}
			var item struct {
				Type    string        `json:"type"`
				ID      string        `json:"id"`
				Message string        `json:"message"`
				Text    streamRawJSON `json:"text"`
			}
			if err := json.Unmarshal(ib, &item); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) {
					var o object
					if json.Unmarshal(line, &o) == nil {
						native.apply(o, engine)
						return taskAssistantTexts(o, engine), native, true
					}
				}
				break
			}
			switch item.Type {
			case "error":
				native.Errors = append(native.Errors, item.Message)
			case "agent_message":
				if !ev.IsAPIErrorMessage {
					var txt string
					if tb := bytes.TrimSpace(item.Text); len(tb) > 0 && tb[0] == '"' {
						_ = json.Unmarshal(tb, &txt)
					}
					texts = []taskText{{Text: txt, NativeID: item.ID}}
				}
			}
		}
	}
	return texts, native, true
}

func (w *taskStreamWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if err != nil {
		return n, err
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			i = len(p) - 1
		} else { /* include the newline below */
		}
		part := p[:i+1]
		p = p[i+1:]
		w.lineBytes += int64(len(part))
		if !w.discarding {
			if len(w.pending)+len(part) > 32<<20 {
				w.pending = nil
				w.discarding = true
				if err := w.protocolError("native stdout record exceeds 32 MiB"); err != nil {
					return n, err
				}
			} else {
				w.pending = append(w.pending, part...)
			}
		}
		if part[len(part)-1] == '\n' {
			if !w.discarding {
				if err := w.record(w.pending); err != nil {
					return n, err
				}
			}
			w.offset += w.lineBytes
			w.lineBytes = 0
			if cap(w.pending) <= 256<<10 {
				w.pending = w.pending[:0]
			} else {
				w.pending = nil
			}
			w.discarding = false
		}
	}
	return n, nil
}

func (w *taskStreamWriter) finish() error {
	if len(bytes.TrimSpace(w.pending)) > 0 {
		return w.record(w.pending)
	}
	return nil
}

func (w *taskStreamWriter) protocolError(reason string) error {
	_, err := updateTask(w.task.ID, func(t *TaskMeta) bool {
		if t.Attempts != w.task.Attempts || t.Ended() {
			return false
		}
		if t.Coordination == nil {
			t.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
		}
		if t.Coordination.Error == "" {
			t.Coordination.Error = reason
		}
		return true
	})
	return err
}

func (w *taskStreamWriter) record(line []byte) error {
	if !w.sessionInit {
		w.sessionID = w.task.SessionID
		w.sessionInit = true
	}
	if w.source.invalid {
		return nil
	}
	texts, native, ok := decodeTaskStreamLine(line, w.task.Engine)
	if !ok {
		return nil // raw wrapper output remains in events.jsonl
	}
	sessionMismatch := w.sessionID != "" && native.Session != "" && native.Session != w.sessionID
	newSession := w.sessionID == "" && native.Session != ""
	hasErrors := false
	if native.IsError {
		for _, reason := range native.Errors {
			if strings.TrimSpace(reason) != "" {
				hasErrors = true
				break
			}
		}
	}
	var parsed []parsedTaskItem
	for _, text := range texts {
		frame, err := parseTaskFrame(text.Text)
		if err != nil || frame != nil {
			parsed = append(parsed, parsedTaskItem{frame: frame, err: err, part: text.Part, nativeID: text.NativeID})
		}
	}
	if !sessionMismatch && !newSession && !native.Found && !hasErrors && len(parsed) == 0 {
		return nil
	}
	observedSession := w.sessionID
	_, err := updateTask(w.task.ID, func(t *TaskMeta) bool {
		if t.Attempts != w.task.Attempts || t.Ended() || t.StopRequested || w.source.invalid {
			return false
		}
		changed := false
		ensureCoord := func() *TaskCoordination {
			if t.Coordination == nil {
				t.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
				changed = true
			}
			return t.Coordination
		}
		if !w.source.accepts(t.SessionID, native.Session) {
			c := ensureCoord()
			if c.Error == "" {
				c.Error = "native session identity changed during execution"
				changed = true
			}
			return changed
		}
		if native.Session != "" && t.SessionID != native.Session {
			t.SessionID = native.Session
			changed = true
		}
		observedSession = t.SessionID
		if native.Found {
			c := ensureCoord()
			want := !native.IsError
			if c.NativeComplete != want {
				c.NativeComplete = want
				changed = true
			}
		}
		if hasErrors {
			ensureCoord()
			for i, reason := range native.Errors {
				if strings.TrimSpace(reason) != "" {
					appendTaskMessage(t, TaskFrame{Version: 1, Kind: "error", Summary: model.Clip(model.Clean(reason), 2000)}, TaskSource{Retry: t.Attempts, Offset: w.offset, Part: -i - 1})
					changed = true
				}
			}
		}
		for _, item := range parsed {
			c := ensureCoord()
			if item.err != nil {
				if c.Error == "" {
					c.Error = item.err.Error()
					changed = true
				}
				continue
			}
			if item.frame != nil {
				appendTaskMessage(t, *item.frame, TaskSource{Retry: t.Attempts, Offset: w.offset, Part: item.part, NativeID: item.nativeID})
				changed = true
			}
		}
		return changed
	})
	if err == nil && observedSession != "" {
		w.sessionID = observedSession
	}
	return err
}

func prepareTaskRound(t TaskMeta) error {
	_, err := updateTask(t.ID, func(cur *TaskMeta) bool {
		if cur.Ended() || cur.StopRequested {
			return false
		}
		cur.Report, cur.ReportError = nil, ""
		if cur.Coordination == nil {
			cur.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
		}
		cur.Coordination.Progress = nil
		cur.Coordination.NativeComplete = false
		return true
	})
	return err
}

// Archive before publishing a new retry generation. Readers observing the new
// generation can never read old stdout as that new generation's first record.
func archiveTaskRound(t TaskMeta) error {
	for _, name := range []string{"events.jsonl", "stderr.log", "output.md"} {
		from, err := TaskFile(t.ID, name)
		if err != nil {
			return err
		}
		to, err := TaskFile(t.ID, fmt.Sprintf("retry-%d-%s", t.Attempts, name))
		if err != nil {
			return err
		}
		if err := os.Rename(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("archive retry %d %s: %w", t.Attempts, name, err)
		}
	}
	return nil
}

func taskRecordID(retry int, offset int64) string { return fmt.Sprintf("exec:%d:%d", retry, offset) }
