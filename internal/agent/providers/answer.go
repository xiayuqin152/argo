package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"

	"loom/internal/agent/model"
)

// Live entries are clipped to 12000 characters, and real answers are longer
// (Codex up to 32 KB in local rollouts). Copying an answer (FT2-02) reads its
// records again from the native transcript. Codex records have byte ranges.
// ID-only lookups scan backwards because the latest answer is near the end.

// answerChunk is the backward read size; tests shrink it to split records.
var answerChunk = 256 << 10

// answerMaxRecord bounds one buffered record, the Claude image record cap.
var answerMaxRecord = 32 << 20

// AnswerTexts returns the native text of the assistant records ids (Claude
// record uuids, Codex message or item ids) in the transcript at path. A
// record still being written (no newline yet) is not read; an id that is not
// in the file is absent from the result.
func AnswerTexts(ctx context.Context, engine, path string, ids []string) (map[string]string, error) {
	return readBack(ctx, path, ids, func(o object, id string) (string, bool) { return answerRecordText(engine, o, id) })
}

// PlanText is the plan of Claude's ExitPlanMode call id: the tool_use input
// the CLI records, plan file content included (FT76-01).
func PlanText(ctx context.Context, path, id string) (string, bool, error) {
	out, err := readBack(ctx, path, []string{id}, planRecordText)
	text, ok := out[id]
	return text, ok, err
}

func planRecordText(o object, id string) (string, bool) {
	if str(o["type"]) != "assistant" {
		return "", false
	}
	for _, chunk := range arr(nested(o, "message", "content")) {
		if c := obj(chunk); str(c["type"]) == "tool_use" && str(c["id"]) == id && str(c["name"]) == "ExitPlanMode" {
			plan, ok := obj(c["input"])["plan"].(string)
			return plan, ok
		}
	}
	return "", false
}

// AnswerText reads the selected messages in order. For Codex the record
// position disambiguates replays and allows anonymous messages to be read.
func AnswerText(ctx context.Context, engine, path string, entries []model.Entry, maxBytes int64) (string, bool, error) {
	if len(entries) > 0 && entries[0].AnswerRecord().End != 0 {
		return codexAnswerText(ctx, path, entries, maxBytes)
	}
	var ids []string
	for _, e := range entries {
		if e.NativeID == "" {
			return "", false, nil
		}
		// External tails deduplicate the whole selection. The managed view
		// joins only adjacent blocks from the same Claude record.
		if maxBytes > 0 && slices.Contains(ids, e.NativeID) || len(ids) > 0 && ids[len(ids)-1] == e.NativeID {
			continue
		}
		ids = append(ids, e.NativeID)
	}
	texts, err := readBackLimit(ctx, path, ids, func(o object, id string) (string, bool) { return answerRecordText(engine, o, id) }, maxBytes)
	if err != nil {
		return "", false, err
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		text, ok := texts[id]
		if !ok {
			return "", false, nil
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n"), true, nil
}

func codexAnswerText(ctx context.Context, path string, entries []model.Entry, maxBytes int64) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	if maxBytes > 0 {
		info, err := f.Stat()
		if err != nil {
			return "", false, err
		}
		start := entries[0].AnswerRecord().Start
		if info.Size()-start > maxBytes {
			end, err := recordsEndLimit(f, info.Size(), maxBytes)
			if err != nil || end == 0 || end-start > maxBytes {
				return "", false, err
			}
		}
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		text, ok, err := readCodexAnswerRecord(f, e)
		if err != nil || !ok {
			return "", false, err
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n"), true, nil
}

func readCodexAnswerRecord(f *os.File, e model.Entry) (string, bool, error) {
	r := e.AnswerRecord()
	// Verify both boundaries. A rewrite can join or split records
	// without changing the size or the JSON inside this byte range.
	start := max(r.Start-1, 0)
	line := make([]byte, r.End-start)
	if _, err := f.ReadAt(line, start); err != nil {
		if err == io.EOF {
			return "", false, nil
		}
		return "", false, err
	}
	if r.Start > 0 {
		if line[0] != '\n' {
			return "", false, nil
		}
		line = line[1:]
	}
	var o object
	if bytes.IndexByte(line, '\n') != len(line)-1 || json.Unmarshal(line, &o) != nil {
		return "", false, nil
	}
	p := obj(o["payload"])
	if !CodexCompatibleTurns(str(p["turn_id"]), r.TurnID) {
		return "", false, nil
	}
	if str(o["type"]) == "event_msg" {
		p = obj(p["item"])
	}
	msg, ok := codexMessage(o)
	if !ok || str(p["phase"]) == "commentary" || msg.Role != "assistant" || msg.ID != e.NativeID {
		return "", false, nil
	}
	if !matchesAnswerText(e.Text, r.TextHash, msg.Text) {
		return "", false, nil // rewritten after the snapshot
	}
	return msg.Text, true, nil
}

// readBack reads the transcript at path newest first until match has found
// every id; match returns the text of id's record.
func readBack(ctx context.Context, path string, ids []string, match func(object, string) (string, bool)) (map[string]string, error) {
	return readBackLimit(ctx, path, ids, match, 0)
}

// AnswerTextsTail is the bounded counterpart for external sessions. Missing
// records stay absent: the UI can open the transcript instead of scanning an
// arbitrarily large file for a stale answer identity.
func AnswerTextsTail(ctx context.Context, engine, path string, ids []string) (map[string]string, error) {
	return readBackLimit(ctx, path, ids, func(o object, id string) (string, bool) { return answerRecordText(engine, o, id) }, NativeTurnBytes)
}

func readBackLimit(ctx context.Context, path string, ids []string, match func(object, string) (string, bool), maxBytes int64) (map[string]string, error) {
	out := map[string]string{}
	pending := map[string]bool{}
	for _, id := range ids {
		if id != "" {
			pending[id] = true
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	pos, err := recordsEndLimit(f, info.Size(), maxBytes)
	if err != nil {
		return nil, err
	}
	minPos := int64(0)
	if maxBytes > 0 {
		minPos = max(pos-maxBytes, 0)
	}
	// carry is the end of a record that starts in an earlier chunk, kept as
	// chunks, newest read last, so a long record is joined once.
	var carry [][]byte
	carried := 0
	skipping := false
	for pos > minPos && len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk, err := readBefore(f, pos)
		if int64(len(chunk)) > pos-minPos {
			chunk = chunk[int64(len(chunk))-(pos-minPos):]
		}
		if err != nil {
			return nil, err
		}
		pos -= int64(len(chunk))
		// carry ends with its record's newline; only chunk can hold the
		// newline where that record starts.
		i := -1
		if pos > 0 {
			if i = bytes.IndexByte(chunk, '\n'); i < 0 {
				if !skipping {
					carry, carried = append(carry, chunk), carried+len(chunk)
				}
				if carried > answerMaxRecord {
					carry, carried, skipping = nil, 0, true
				}
				continue
			}
		}
		data := make([]byte, 0, len(chunk)+carried)
		data = append(data, chunk...)
		for j := len(carry) - 1; j >= 0; j-- {
			data = append(data, carry[j]...)
		}
		lines := data[i+1:]
		prefix := data[:i+1]
		if cap(data) > 64<<10 && cap(data) > 2*len(prefix) {
			copied := make([]byte, len(prefix))
			copy(copied, prefix)
			prefix = copied
		}
		carry, carried = [][]byte{prefix}, i+1
		if skipping {
			// The bytes after the last newline start the oversized record.
			skipping = false
			lines = lines[:bytes.LastIndexByte(lines, '\n')+1]
		}
		for len(lines) > 0 && len(pending) > 0 {
			end := len(lines) - 1 // lines ends with a newline
			start := bytes.LastIndexByte(lines[:end], '\n') + 1
			answerLine(lines[start:end], pending, out, match)
			lines = lines[:start]
		}
	}
	return out, nil
}

// recordsEnd is the end of the last complete record: the bytes after the last
// newline belong to a record the CLI is still writing.
func recordsEnd(f *os.File, size int64) (int64, error) { return recordsEndLimit(f, size, 0) }
func recordsEndLimit(f *os.File, size, maxBytes int64) (int64, error) {
	minPos := int64(0)
	if maxBytes > 0 {
		minPos = max(size-maxBytes, 0)
	}
	for pos := size; pos > minPos; {
		chunk, err := readBefore(f, pos)
		if err != nil {
			return 0, err
		}
		pos -= int64(len(chunk))
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return pos + int64(i) + 1, nil
		}
	}
	return 0, nil
}

// readBefore reads up to answerChunk bytes ending at pos.
func readBefore(f *os.File, pos int64) ([]byte, error) {
	n := min(int64(answerChunk), pos)
	chunk := make([]byte, n)
	if _, err := f.ReadAt(chunk, pos-n); err != nil && err != io.EOF {
		return nil, err
	}
	return chunk, nil
}

func answerLine(line []byte, pending map[string]bool, out map[string]string, match func(object, string) (string, bool)) {
	for id := range pending {
		if !bytes.Contains(line, []byte(id)) {
			continue
		}
		var o object
		if json.Unmarshal(line, &o) != nil {
			return
		}
		if text, ok := match(o, id); ok {
			out[id] = text
			delete(pending, id)
		}
	}
}

// answerRecordText is the text of id's assistant record, matching what the
// live parsers turn into Entries (claude.go applyRecord, codex.go apply).
func answerRecordText(engine string, o object, id string) (string, bool) {
	switch engine {
	case "claude":
		if str(o["uuid"]) != id || str(o["type"]) != "assistant" {
			return "", false
		}
		content := nested(o, "message", "content")
		if s := str(content); s != "" {
			return s, true
		}
		var parts []string
		for _, chunk := range arr(content) {
			if c := obj(chunk); str(c["type"]) == "text" {
				parts = append(parts, str(c["text"]))
			}
		}
		return strings.Join(parts, "\n\n"), len(parts) > 0
	case "codex":
		if msg, ok := codexMessage(o); ok && msg.Role == "assistant" && msg.ID == id {
			return msg.Text, true
		}
	}
	return "", false
}
