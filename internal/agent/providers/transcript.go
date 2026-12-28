package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"loom/internal/agent/model"
)

// A task's transcript is its events.jsonl rendered for people: what the
// worker said, which tools it called, and how it ended. `loomd task read`
// and the Agents panel's read-only transcript pane show it.

// maxTranscriptChunk is the byte budget for one TaskTranscript read. A
// complete event may exceed it; splitting JSON would expose raw fragments.
const (
	maxTranscriptChunk             = 1 << 20
	oversizedTranscriptPlaceholder = "✗ 已跳过超过 32 MiB 的单条事件记录\n"
)

// TaskTranscriptSnapshot binds a byte cursor to its retry generation under
// the same lock used to archive a round. A new round starts at byte zero even
// when its stream is already larger than the old cursor.
func TaskTranscriptSnapshot(id string, offset int64, generation int) (t TaskMeta, text string, next int64, err error) {
	return TaskTranscriptSnapshotContext(context.Background(), id, offset, generation)
}

// TaskTranscriptSnapshotContext shares the generation lock with native readers
// and cancels both lock waiting and transcript reads with the request.
func TaskTranscriptSnapshotContext(ctx context.Context, id string, offset int64, generation int) (t TaskMeta, text string, next int64, err error) {
	if err := AuthorizeTaskObservationReadOnly(id); err != nil {
		return TaskMeta{}, "", offset, err
	}
	err = withTaskReadLockContext(ctx, id, func() error {
		var err error
		t, err = ReadTask(id)
		if err != nil {
			return err
		}
		if generation >= 0 && generation != t.Attempts {
			offset = 0
		}
		text, next, err = TaskTranscriptContext(ctx, t, offset)
		return err
	})
	if ctx.Err() != nil {
		return t, "", offset, ctx.Err()
	}
	return
}

// TaskTranscript renders the complete event lines from byte offset on; next
// is where the following read starts.
func TaskTranscript(t TaskMeta, offset int64) (text string, next int64, err error) {
	return TaskTranscriptContext(context.Background(), t, offset)
}

// TaskTranscriptContext checks cancellation before opening the log and between
// buffered reads, including while collecting a single large event.
func TaskTranscriptContext(ctx context.Context, t TaskMeta, offset int64) (text string, next int64, err error) {
	if err := ctx.Err(); err != nil {
		return "", offset, err
	}
	defer func() {
		if ctx.Err() != nil {
			text, next, err = "", offset, ctx.Err()
		}
	}()
	path, err := TaskFile(t.ID, "events.jsonl")
	if err != nil {
		return "", offset, err
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return "", 0, nil
	}
	if err != nil {
		return "", offset, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", offset, err
	}
	if offset < 0 || offset > info.Size() {
		offset = 0 // past the end: read from the start
	}
	return readTaskTranscript(ctx, t, io.NewSectionReader(f, offset, info.Size()-offset), offset)
}

type transcriptContextReader struct {
	ctx context.Context
	io.Reader
}

func (r transcriptContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func readTaskTranscript(ctx context.Context, t TaskMeta, source io.Reader, offset int64) (text string, next int64, err error) {
	reader := bufio.NewReaderSize(transcriptContextReader{ctx: ctx, Reader: source}, 64<<10)
	var out strings.Builder
	var long []byte
	next = offset
	for next-offset < maxTranscriptChunk {
		if err := ctx.Err(); err != nil {
			return "", offset, err
		}
		frag, readErr := reader.ReadSlice('\n')
		if err := ctx.Err(); err != nil {
			return "", offset, err
		}
		var line []byte
		lineBytes := int64(len(frag))
		oversized := false
		if errors.Is(readErr, bufio.ErrBufferFull) {
			long = append(long[:0], frag...)
			for errors.Is(readErr, bufio.ErrBufferFull) {
				if err := ctx.Err(); err != nil {
					return "", offset, err
				}
				frag, readErr = reader.ReadSlice('\n')
				if err := ctx.Err(); err != nil {
					return "", offset, err
				}
				lineBytes += int64(len(frag))
				if oversized {
					continue
				}
				if len(long)+len(frag) > maxTaskStreamRecord {
					oversized = true
					long = nil
					continue
				}
				long = append(long, frag...)
			}
			if !oversized {
				line = long
			}
		} else {
			line = frag
		}
		if readErr == io.EOF {
			if oversized {
				if !t.Ended() {
					break
				}
			} else if !t.Ended() || !json.Valid(line) {
				// Only an ended stream can finish a JSON event without a newline.
				break
			}
		} else if readErr != nil {
			return "", offset, readErr
		}
		next += lineBytes
		if oversized {
			out.WriteString(oversizedTranscriptPlaceholder)
		} else if len(bytes.TrimSpace(line)) > 0 {
			out.WriteString(renderEvent(line, t.Engine))
		}
		if cap(long) > 256<<10 {
			long = nil
		}
		if readErr == io.EOF {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return "", offset, err
	}
	return out.String(), next, nil
}

func clipLines(text string, lines int) string {
	text = strings.TrimRight(model.Clean(text), "\n")
	parts := strings.Split(text, "\n")
	if len(parts) > lines {
		parts = append(parts[:lines], fmt.Sprintf("…（另 %d 行）", len(parts)-lines))
	}
	return strings.Join(parts, "\n")
}

func indent(text, prefix string) string {
	return prefix + strings.ReplaceAll(text, "\n", "\n"+prefix) + "\n"
}

// toolBrief is a one-line view of a tool call's input.
func toolBrief(name string, input object) string {
	for _, key := range []string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt"} {
		if v := str(input[key]); v != "" {
			return name + " " + model.Clip(model.OneLine(v), 160)
		}
	}
	return name
}

func resultText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if t := str(obj(p)["text"]); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func renderEvent(line []byte, engine string) string {
	var o object
	if json.Unmarshal(line, &o) != nil {
		return model.Clean(strings.TrimRight(string(line), "\n")) + "\n"
	}
	switch engine {
	case "claude":
		return renderClaudeEvent(o)
	case "codex":
		return renderCodexEvent(o)
	}
	return ""
}

func renderClaudeEvent(o object) string {
	switch str(o["type"]) {
	case "system":
		if str(o["subtype"]) == "init" {
			return fmt.Sprintf("▶ 会话 %s · 模型 %s\n", model.OneLine(str(o["session_id"])), model.OneLine(firstNonEmpty(str(o["model"]), "?")))
		}
	case "assistant":
		var out strings.Builder
		for _, c := range arr(nested(o["message"], "content")) {
			part := obj(c)
			switch str(part["type"]) {
			case "text":
				if text := strings.TrimSpace(str(part["text"])); text != "" {
					out.WriteString(model.Clean(text) + "\n")
				}
			case "tool_use":
				out.WriteString("→ " + toolBrief(model.OneLine(str(part["name"])), obj(part["input"])) + "\n")
			}
		}
		return out.String()
	case "user":
		var out strings.Builder
		for _, c := range arr(nested(o["message"], "content")) {
			part := obj(c)
			if str(part["type"]) != "tool_result" {
				continue
			}
			mark := "←"
			if bad, _ := part["is_error"].(bool); bad {
				mark = "← ✗"
			}
			if text := strings.TrimSpace(resultText(part["content"])); text != "" {
				out.WriteString(indent(clipLines(text, 6), "  "+mark+" "))
			}
		}
		return out.String()
	case "result":
		took := ""
		if ms, ok := o["duration_ms"].(float64); ok {
			took = fmt.Sprintf("，用时 %.0f 秒", ms/1000)
		}
		if bad, _ := o["is_error"].(bool); bad {
			return fmt.Sprintf("■ 出错结束%s：%s\n", took, model.Clip(model.OneLine(firstNonEmpty(str(o["result"]), str(o["subtype"]))), 400))
		}
		return fmt.Sprintf("■ 结束%s\n", took)
	}
	return ""
}

func renderCodexEvent(o object) string {
	switch str(o["type"]) {
	case "thread.started":
		return fmt.Sprintf("▶ 会话 %s\n", model.OneLine(str(o["thread_id"])))
	case "item.started":
		item := obj(o["item"])
		if str(item["type"]) == "command_execution" {
			return "→ $ " + model.Clip(model.OneLine(commandText(item["command"])), 200) + "\n"
		}
	case "item.completed":
		item := obj(o["item"])
		switch str(item["type"]) {
		case "agent_message":
			return model.Clean(strings.TrimSpace(str(item["text"]))) + "\n"
		case "reasoning":
			if text := strings.TrimSpace(str(item["text"])); text != "" {
				return indent(clipLines(text, 3), "  · ")
			}
		case "command_execution":
			code := ""
			if c, ok := item["exit_code"].(float64); ok && c != 0 {
				code = fmt.Sprintf("✗ 退出码 %.0f ", c)
			}
			if text := strings.TrimSpace(str(item["aggregated_output"])); text != "" || code != "" {
				return indent(clipLines(code+text, 6), "  ← ")
			}
		case "file_change":
			var names []string
			for _, c := range arr(item["changes"]) {
				names = append(names, model.OneLine(str(obj(c)["path"])))
			}
			return "→ 改 " + strings.Join(names, ", ") + "\n"
		case "web_search":
			return "→ 搜索 " + model.OneLine(str(item["query"])) + "\n"
		case "error":
			return "✗ " + model.OneLine(str(item["message"])) + "\n"
		}
	case "turn.completed":
		return "■ 本轮结束\n"
	case "turn.failed":
		return "■ 出错结束：" + model.OneLine(str(nested(o["error"], "message"))) + "\n"
	case "error":
		return "✗ " + model.OneLine(str(o["message"])) + "\n"
	}
	return ""
}
