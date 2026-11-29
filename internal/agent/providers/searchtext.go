package providers

import (
	"bytes"
	"strings"
	"time"
)

// SearchMessage is one user-or-assistant text record of a native transcript,
// as the history full-text search (docs/api.md v1.38) may show it. Only real
// conversation text is exposed: tool arguments, tool results, reasoning and
// harness-injected user turns never become a SearchMessage.
type SearchMessage struct {
	Role string
	Text string
	At   time.Time
	// ID is the record's native identity. Codex writes the same assistant
	// message as a response_item and an event_msg AgentMessage; the id lets
	// the caller keep one snippet. It may be empty in synthetic fixtures.
	ID string
}

// SearchMessageOf extracts the searchable text of one decoded native record.
// It reuses the same content extraction as the Agent rail (claudeUserPrompt,
// contentText and isHarnessInjectedUserText) instead of a second parser.
func SearchMessageOf(engine string, record map[string]any) (SearchMessage, bool) {
	o := obj(record)
	switch engine {
	case "claude":
		return claudeSearchMessage(o)
	case "codex":
		return codexSearchMessage(o)
	}
	return SearchMessage{}, false
}

// SearchRecordRole tells from a record's leading fields the role a
// SearchMessage of it would have: "user" or "assistant", "" when the record
// can never be one (SearchMessageOf rejects it whatever its content), and
// "?" when the leading fields do not say, so the caller decodes it.
func SearchRecordRole(engine string, prefix []byte) string {
	switch engine {
	case "claude":
		t := append(leadingTypes(prefix, claudeAttachmentDescend), "")
		switch t[0] {
		case "":
			return "?"
		case "user", "assistant":
			return t[0]
		case "attachment":
			switch t[1] {
			case "":
				return "?"
			case "queued_command":
				return "user"
			}
		}
		return ""
	case "codex":
		t := append(leadingTypes(prefix, codexDescend), "", "")
		switch t[0] {
		case "":
			return "?"
		case "response_item":
			switch t[1] {
			case "":
				return "?"
			case "message", "agent_message":
				// payload.role precedes content in the CLI's own records.
				switch {
				case bytes.Contains(prefix, []byte(`"role":"user"`)):
					return "user"
				case bytes.Contains(prefix, []byte(`"role":"assistant"`)):
					return "assistant"
				}
				return "?"
			}
			return ""
		case "event_msg":
			switch {
			case t[1] == "":
				return "?"
			case t[1] != "item_completed":
				return ""
			case t[2] == "":
				return "?"
			case t[2] == "AgentMessage":
				return "assistant"
			}
			return ""
		}
		return ""
	}
	return "?"
}

func claudeSearchMessage(o object) (SearchMessage, bool) {
	if side, _ := o["isSidechain"].(bool); side {
		return SearchMessage{}, false
	}
	switch str(o["type"]) {
	case "attachment":
		p, ok := claudeQueuedPrompt(o)
		if !ok || p.stop {
			return SearchMessage{}, false
		}
		return searchMessage("user", p.text, claudePromptID(o), claudeRecordTime(o))
	case "user":
		if summary, _ := o["isCompactSummary"].(bool); summary {
			return SearchMessage{}, false
		}
		if claudeTaskNotification(o) {
			return SearchMessage{}, false
		}
		if str(nested(o["origin"], "kind")) == "peer" {
			text, stop, ok := claudePersonaPeerUser(o)
			if !ok || stop {
				return SearchMessage{}, false
			}
			return searchMessage("user", text, str(o["uuid"]), when(o["timestamp"]))
		}
		if meta, _ := o["isMeta"].(bool); meta {
			return SearchMessage{}, false
		}
		text, _ := claudeUserPrompt(obj(o["message"])["content"])
		return searchMessage("user", text, str(o["uuid"]), when(o["timestamp"]))
	case "assistant":
		if errorRecord, _ := o["isApiErrorMessage"].(bool); errorRecord {
			return SearchMessage{}, false
		}
		text := searchContentText(obj(o["message"])["content"])
		return searchMessage("assistant", text, str(o["uuid"]), when(o["timestamp"]))
	}
	return SearchMessage{}, false
}

func codexSearchMessage(o object) (SearchMessage, bool) {
	switch str(o["type"]) {
	case "response_item":
		p := obj(o["payload"])
		kind := str(p["type"])
		if kind != "message" && kind != "agent_message" {
			return SearchMessage{}, false
		}
		role := str(p["role"])
		if role != "user" && role != "assistant" {
			return SearchMessage{}, false
		}
		text := searchContentText(p["content"])
		if role == "user" && isHarnessInjectedUserText(text) {
			return SearchMessage{}, false
		}
		return searchMessage(role, text, str(p["id"]), when(o["timestamp"]))
	case "event_msg":
		p := obj(o["payload"])
		if str(p["type"]) != "item_completed" {
			return SearchMessage{}, false
		}
		item := obj(p["item"])
		if str(item["type"]) != "AgentMessage" {
			return SearchMessage{}, false
		}
		return searchMessage("assistant", searchContentText(item["content"]), str(item["id"]), when(o["timestamp"]))
	}
	return SearchMessage{}, false
}

func searchMessage(role, text, id string, at time.Time) (SearchMessage, bool) {
	if strings.TrimSpace(text) == "" {
		return SearchMessage{}, false
	}
	return SearchMessage{Role: role, Text: text, At: at, ID: id}, true
}

// searchContentText is contentText plus the plain-string form a few older
// records use for message content.
func searchContentText(v any) string {
	if s := str(v); s != "" {
		return s
	}
	return contentText(v)
}
