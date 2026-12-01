package providers

import (
	"encoding/json"
	"fmt"
	"loom/internal/agent/model"
	"path/filepath"
	"sort"
	"strings"
)

// ChatItem is a bounded, read-only projection of one native content block.
// ID is native (or record-local); the page reader supplies its byte Offset.
// Cwd is present only with a reliable absolute cwd in that native record;
// the live terminal cwd is never substituted. No image bytes are exposed.
type ChatItem struct {
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Type   string `json:"type"`
	Role   string `json:"role,omitempty"`
	Text   string `json:"text"`
	Name   string `json:"name,omitempty"`
	Call   string `json:"call,omitempty"`
	Diff   string `json:"diff,omitempty"`
	At     string `json:"at,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	Output string `json:"output,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
}

func ChatRecordWanted(engine string, prefix []byte) bool {
	// The ordinary history reader deliberately omits tool output. Chat needs
	// results, but retains its size and scan budgets before JSON decoding.
	switch engine {
	case "claude":
		return claudeRecordPrefix(prefix, false)
	case "codex":
		t := append(leadingTypes(prefix, codexDescend), "", "")
		switch t[0] {
		case "":
			return true
		case "response_item":
			switch t[1] {
			case "", "message", "reasoning", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
				return true
			}
		case "event_msg":
			switch t[1] {
			case "":
				return true
			case "item_completed":
				switch t[2] {
				case "", "CommandExecution", "FileChange":
					return true
				}
			}
		}
	}
	return false
}

// ChatRecord keeps the full Markdown up to the explicit display limit. It
// shares native envelope filtering and text cleaning with the live collector.
func ChatRecord(engine string, record map[string]any) []ChatItem {
	return chatRecord(engine, record, nil)
}

// ChatRecordWithSource admits source spans before message cleaning/clipping.
// The index addresses the returned item. Returned spans are updated in place
// to output coordinates; a changed span becomes {-1, -1}.
func ChatRecordWithSource(engine string, record map[string]any, source func(index int, text string) [][2]int) []ChatItem {
	return chatRecord(engine, record, source)
}

func chatRecord(engine string, record map[string]any, source func(int, string) [][2]int) []ChatItem {
	o := obj(record)
	recordCwd := chatCWD(o)
	recordAt := firstNonEmpty(str(o["timestamp"]), str(nested(o, "attachment", "timestamp")))
	var items []ChatItem
	add := func(id, kind, role, text, name, call, diff string) {
		if text == "" && diff == "" && kind != "result" {
			return
		}
		limit := 65536
		if kind == "message" && role == "user" {
			limit = 256 << 10
		}
		var spans [][2]int
		if source != nil && kind == "message" {
			spans = source(len(items), text)
		}
		text, mapped := model.CleanWithSpans(text, spans)
		text, mapped = model.ClipMaskedWithSpans(text, limit, mapped)
		copy(spans, mapped)
		item := ChatItem{ID: id, Type: kind, Role: role, Text: text, Name: name, Call: call, Diff: model.ClipMasked(model.Clean(diff), 65536), At: recordAt}
		if kind == "tool" || kind == "message" {
			item.Cwd = recordCwd
		}
		items = append(items, item)
	}
	user := func(id, text string) {
		if !isHarnessInjectedUserText(text) && !strings.HasPrefix(strings.TrimSpace(text), "# AGENTS.md") {
			add(id, "message", "user", text, "", "", "")
		}
	}
	switch engine {
	case "claude":
		if o["isSidechain"] == true || o["isCompactSummary"] == true {
			return nil
		}
		role := str(o["type"])
		if role == "attachment" {
			id := claudePromptID(o)
			if text, _, ok := claudePersonaQueued(o); ok {
				add(id, "message", "user", text, "", "", "")
				return items
			}
			if !claudeHumanQueued(o) {
				return nil
			}
			prompt := nested(o, "attachment", "prompt")
			if s, ok := prompt.(string); ok {
				user(id, s)
			}
			for i, raw := range arr(prompt) {
				b := obj(raw)
				if str(b["type"]) == "text" {
					user(fmt.Sprintf("%s:%d", id, i), str(b["text"]))
				}
			}
			return items
		}
		if role != "user" && role != "assistant" {
			return nil
		}
		if role == "user" && claudeTaskNotification(o) {
			return nil
		}
		if role == "user" && str(nested(o["origin"], "kind")) == "peer" {
			if text, _, ok := claudePersonaPeerUser(o); ok {
				id := firstNonEmpty(str(o["uuid"]), str(nested(o, "message", "id")))
				add(id, "message", "user", text, "", "", "")
			}
			return items
		}
		if o["isMeta"] == true {
			return nil
		}
		m := obj(o["message"])
		id := firstNonEmpty(str(o["uuid"]), str(m["id"]))
		if s, ok := m["content"].(string); ok {
			if role == "user" {
				user(id, s)
			} else {
				add(id, "message", role, s, "", "", "")
			}
		}
		for i, raw := range arr(m["content"]) {
			b := obj(raw)
			bid := fmt.Sprintf("%s:%d", id, i)
			switch str(b["type"]) {
			case "text":
				if role == "user" {
					user(bid, str(b["text"]))
				} else {
					add(bid, "message", role, str(b["text"]), "", "", "")
				}
			case "thinking":
				add(bid, "thinking", "assistant", str(b["thinking"]), "", "", "")
			case "tool_use":
				name, in := str(b["name"]), obj(b["input"])
				text, _ := json.MarshalIndent(in, "", "  ")
				add(bid, "tool", "assistant", string(text), name, str(b["id"]), chatEditDiff(name, in))
			case "tool_result":
				add(bid, "result", "tool", resultText(b["content"]), "工具结果", str(b["tool_use_id"]), "")
				items[len(items)-1].Failed = b["is_error"] == true
			}
		}
	case "codex":
		p := obj(o["payload"])
		recordCwd = chatCWD(p)
		if str(o["type"]) == "response_item" {
			id := str(p["id"])
			switch str(p["type"]) {
			case "message":
				role := str(p["role"])
				if role != "user" && role != "assistant" {
					return nil
				}
				var texts []string
				for _, c := range arr(p["content"]) {
					b := obj(c)
					if t := str(b["type"]); t == "input_text" || t == "output_text" {
						texts = append(texts, str(b["text"]))
					}
				}
				text := strings.Join(texts, "\n")
				if role == "user" {
					user(id, text)
				} else {
					add(id, "message", role, text, "", "", "")
				}
			case "reasoning":
				var parts []string
				for _, c := range arr(p["summary"]) {
					parts = append(parts, str(obj(c)["text"]))
				}
				add(id, "thinking", "assistant", strings.Join(parts, "\n"), "", "", "")
			case "function_call", "custom_tool_call":
				name, args := str(p["name"]), firstNonEmpty(str(p["arguments"]), str(p["input"]))
				if namespace := str(p["namespace"]); namespace != "" && !strings.Contains(name, ".") {
					name = namespace + "." + name
				}
				diff := ""
				if strings.HasSuffix(name, "apply_patch") {
					diff = args
				}
				add(id, "tool", "assistant", args, name, str(p["call_id"]), diff)
			case "function_call_output", "custom_tool_call_output":
				text := resultText(p["output"])
				var output string
				var failed bool
				var exit *int
				out := obj(p["output"])
				if out != nil {
					var known bool
					output, failed, exit, known = chatObjectOutcome(out)
					if !known {
						raw, _ := json.Marshal(out)
						text = string(raw)
					}
				}
				add(id, "result", "tool", text, "工具结果", str(p["call_id"]), "")
				last := &items[len(items)-1]
				last.Output = model.ClipMasked(model.Clean(output), 65536)
				last.Failed, last.Exit = failed, exit
			}
		} else if str(o["type"]) == "event_msg" && str(p["type"]) == "item_completed" {
			it := obj(p["item"])
			switch str(it["type"]) {
			case "CommandExecution":
				raw, _ := json.Marshal(map[string]any{"cmd": commandText(it["command"])})
				add(str(it["id"]), "tool", "assistant", string(raw), "exec_command", str(it["id"]), "")
				last := &items[len(items)-1]
				last.Output = model.ClipMasked(model.Clean(str(it["aggregated_output"])), 65536)
				last.Failed = str(it["status"]) == "failed"
				if code, ok := it["exit_code"].(float64); ok {
					n := int(code)
					last.Exit, last.Failed = &n, last.Failed || n != 0
				}
			case "FileChange":
				// json.Marshal keeps changes deterministic across repeated page reads.
				raw, _ := json.Marshal(it["changes"])
				add(str(it["id"]), "tool", "assistant", string(raw), "文件改动", str(it["id"]), codexChatDiff(obj(it["changes"])))
			}
		}
	}
	return items
}

// Normalize actual native objects before clipping: cutting their JSON would
// lose status and make the content unreadable. Output is then plain data to
// the client, even when a tool printed JSON that resembles another envelope.
func chatObjectOutcome(out object) (output string, failed bool, exit *int, known bool) {
	if text, ok := out["output"].(string); ok {
		output, known = text, true
	} else if content, ok := out["content"].([]any); ok {
		output, known = resultText(content), true
	}
	if isError, ok := out["isError"].(bool); ok {
		failed = isError
	}
	if err := out["error"]; err != nil && err != false {
		message := str(err)
		if _, ok := err.(string); !ok {
			message = str(obj(err)["message"])
			if message == "" {
				raw, _ := json.Marshal(err)
				message = string(raw)
			}
		}
		if strings.TrimSpace(message) != "" {
			failed, known = true, true
			if output != "" {
				output += "\n"
			}
			output += message
		}
	}
	for _, value := range []any{obj(out["metadata"])["exit_code"], out["exit_code"]} {
		if code, ok := value.(float64); ok && code == float64(int(code)) {
			n := int(code)
			exit, failed = &n, failed || n != 0
			break
		}
	}
	return
}

func chatCWD(record map[string]any) string {
	cwd, _ := record["cwd"].(string)
	if cwd == "" || !filepath.IsAbs(cwd) {
		return ""
	}
	return filepath.Clean(cwd)
}

func chatEditDiff(name string, in object) string {
	path := firstNonEmpty(str(in["file_path"]), str(in["path"]))
	switch name {
	case "Edit":
		return "--- a/" + path + "\n+++ b/" + path + "\n" + chatDiffLines("-", str(in["old_string"])) + chatDiffLines("+", str(in["new_string"]))
	case "Write":
		return "--- /dev/null\n+++ b/" + path + "\n" + chatDiffLines("+", str(in["content"]))
	case "MultiEdit":
		var out strings.Builder
		for _, edit := range arr(in["edits"]) {
			e := obj(edit)
			if e == nil {
				return ""
			} // raw tool input remains visible when its edits are malformed
			e["file_path"] = path
			out.WriteString(chatEditDiff("Edit", e))
		}
		return out.String()
	}
	return ""
}
func chatDiffLines(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+prefix) + "\n"
}
func codexChatDiff(changes object) string {
	var out []string
	// JSON object keys have no order; marshal/unmarshal is not a sort.
	for path, v := range changes {
		out = append(out, "--- a/"+path+"\n+++ b/"+path+"\n"+str(obj(v)["unified_diff"]))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}
