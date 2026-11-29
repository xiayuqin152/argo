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
	file       *os.File
	task       TaskMeta
	pending    []byte
	offset     int64
	discarding bool
	lineBytes  int64
	source     taskStreamSource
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
			w.pending = nil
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
	var o object
	if json.Unmarshal(line, &o) != nil {
		return nil
	} // raw wrapper output remains in events.jsonl
	texts := taskAssistantTexts(o, w.task.Engine)
	var native streamResult
	native.apply(o, w.task.Engine)
	if len(texts) == 0 && native.Session == "" && !native.Found && len(native.Errors) == 0 {
		return nil
	}
	_, err := updateTask(w.task.ID, func(t *TaskMeta) bool {
		if t.Attempts != w.task.Attempts || t.Ended() || t.StopRequested || w.source.invalid {
			return false
		}
		if t.Coordination == nil {
			t.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
		}
		c := t.Coordination
		if !w.source.accepts(t.SessionID, native.Session) {
			if c.Error == "" {
				c.Error = "native session identity changed during execution"
			}
			return true
		}
		if native.Session != "" {
			t.SessionID = native.Session
		}
		if native.Found {
			c.NativeComplete = !native.IsError
		}
		for i, reason := range native.Errors {
			if !native.IsError {
				continue
			}
			if strings.TrimSpace(reason) != "" {
				appendTaskMessage(t, TaskFrame{Version: 1, Kind: "error", Summary: model.Clip(model.Clean(reason), 2000)}, TaskSource{Retry: t.Attempts, Offset: w.offset, Part: -i - 1})
			}
		}
		for _, text := range texts {
			frame, err := parseTaskFrame(text.Text)
			if err != nil {
				if c.Error == "" {
					c.Error = err.Error()
				}
				continue
			}
			if frame != nil {
				appendTaskMessage(t, *frame, TaskSource{Retry: t.Attempts, Offset: w.offset, Part: text.Part, NativeID: text.NativeID})
			}
		}
		return true
	})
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
