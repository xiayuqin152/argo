package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	searchRoleUserBytes      = []byte(`"role":"user"`)
	searchRoleAssistantBytes = []byte(`"role":"assistant"`)
	searchTrueBytes          = []byte("true")
	searchMessageAnchor      = []byte(`"message"`)
	searchContentKeyBytes    = []byte(`"content"`)
)

// SearchMessage is one user-or-assistant text record of a native transcript,
// as the history full-text search (docs/api.md v1.38) may show it. Only real
// conversation text is exposed, including prose sent by the user-notice tool.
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

// SearchMessageFromJSON decodes one native JSONL record into a SearchMessage
// using single-pass typed wire structs instead of map[string]any. Rare shapes
// (attachments, persona peer origins, unexpected field types) fall back to
// SearchMessageOf so behavior stays identical.
func SearchMessageFromJSON(engine string, raw []byte) (SearchMessage, bool) {
	switch engine {
	case "claude":
		return searchClaudeMessageFromJSON(raw)
	case "codex":
		return searchCodexMessageFromJSON(raw)
	}
	return SearchMessage{}, false
}

type searchClaudeOrigin struct {
	Kind string `json:"kind"`
}

type searchClaudeCommon struct {
	Type              string             `json:"type"`
	UUID              string             `json:"uuid"`
	Timestamp         string             `json:"timestamp"`
	IsSidechain       bool               `json:"isSidechain"`
	IsCompactSummary  bool               `json:"isCompactSummary"`
	IsMeta            bool               `json:"isMeta"`
	IsAPIErrorMessage bool               `json:"isApiErrorMessage"`
	PromptSource      string             `json:"promptSource"`
	TurnOrigin        string             `json:"turnOrigin"`
	Origin            searchClaudeOrigin `json:"origin"`
}

// TextBlock is the text projection of a native content block.
type TextBlock = claudeRawTextBlock

type searchClaudeWireBlocks struct {
	searchClaudeCommon
	Message struct {
		Content []TextBlock `json:"content"`
	} `json:"message"`
}

type searchClaudeWireString struct {
	searchClaudeCommon
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
}

type searchCodexWire struct {
	Type      string        `json:"type"`
	Timestamp string        `json:"timestamp"`
	Metadata  codexMetadata `json:"metadata"`
	Payload   struct {
		Type      string      `json:"type"`
		Role      string      `json:"role"`
		ID        string      `json:"id"`
		Name      string      `json:"name"`
		Namespace string      `json:"namespace"`
		CallID    string      `json:"call_id"`
		Arguments string      `json:"arguments"`
		Input     string      `json:"input"`
		Content   []TextBlock `json:"content"`
		Item      struct {
			Type     string      `json:"type"`
			ID       string      `json:"id"`
			Delivery string      `json:"delivery"`
			Content  []TextBlock `json:"content"`
		} `json:"item"`
	} `json:"payload"`
}

func searchContentLooksLikeString(raw, anchor []byte) bool {
	b := raw
	if len(anchor) > 0 {
		if idx := bytes.Index(b, anchor); idx >= 0 {
			b = b[idx+len(anchor):]
		}
	}
	for {
		idx := bytes.Index(b, searchContentKeyBytes)
		if idx < 0 {
			return false
		}
		i := skipSpace(b, idx+len(searchContentKeyBytes))
		if i < len(b) && b[i] == ':' {
			i = skipSpace(b, i+1)
			return i < len(b) && b[i] == '"'
		}
		b = b[idx+len(searchContentKeyBytes):]
	}
}

func searchFallbackFromJSON(engine string, raw []byte) (SearchMessage, bool) {
	var record map[string]any
	if json.Unmarshal(raw, &record) != nil {
		return SearchMessage{}, false
	}
	return SearchMessageOf(engine, record)
}

func searchParseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// ClaudeUserText extracts the user-authored text from either native
// content shape. Filter injected blocks before joining the rest.
func ClaudeUserText(text string, blocks []TextBlock) string {
	if text != "" {
		if isHarnessInjectedUserText(text) {
			return ""
		}
		return text
	}
	parts := make([]string, 0, 2)
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" && !isHarnessInjectedUserText(b.Text) {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// BlockText joins visible text blocks in wire order.
func BlockText(blocks []TextBlock) string {
	parts := make([]string, 0, 2)
	for _, b := range blocks {
		switch b.Type {
		case "input_text", "output_text", "text", "Text":
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func searchClaudeMessageFromCommon(c *searchClaudeCommon, raw []byte, strContent string, blocks []TextBlock) (SearchMessage, bool) {
	if c.IsSidechain {
		return SearchMessage{}, false
	}
	switch c.Type {
	case "attachment":
		return searchFallbackFromJSON("claude", raw)
	case "user":
		if c.IsCompactSummary {
			return SearchMessage{}, false
		}
		if c.Origin.Kind == "task-notification" && c.PromptSource == "system" && c.TurnOrigin == "task_notification" {
			return SearchMessage{}, false
		}
		if c.Origin.Kind == "peer" {
			return searchFallbackFromJSON("claude", raw)
		}
		if c.IsMeta {
			return SearchMessage{}, false
		}
		text := ClaudeUserText(strContent, blocks)
		return searchMessage("user", text, c.UUID, searchParseTime(c.Timestamp))
	case "assistant":
		if c.IsAPIErrorMessage {
			return SearchMessage{}, false
		}
		if blocks != nil {
			strContent = BlockText(blocks)
		}
		return searchMessage("assistant", strContent, c.UUID, searchParseTime(c.Timestamp))
	}
	return SearchMessage{}, false
}

func searchClaudeMessageFromJSON(raw []byte) (SearchMessage, bool) {
	tryString := searchContentLooksLikeString(raw, searchMessageAnchor)
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		if tryString {
			var w searchClaudeWireString
			err = json.Unmarshal(raw, &w)
			if err == nil {
				return searchClaudeMessageFromCommon(&w.searchClaudeCommon, raw, w.Message.Content, nil)
			}
		} else {
			var w searchClaudeWireBlocks
			err = json.Unmarshal(raw, &w)
			if err == nil {
				return searchClaudeMessageFromCommon(&w.searchClaudeCommon, raw, "", w.Message.Content)
			}
		}
		var ut *json.UnmarshalTypeError
		if !errors.As(err, &ut) {
			return SearchMessage{}, false
		}
		if attempt == 0 && ut.Field == "message.content" {
			tryString = !tryString
			continue
		}
		return searchFallbackFromJSON("claude", raw)
	}
	return searchFallbackFromJSON("claude", raw)
}

func searchCodexMessageFromJSON(raw []byte) (SearchMessage, bool) {
	var w searchCodexWire
	if err := json.Unmarshal(raw, &w); err != nil {
		// The object decoder also handles older string-valued content.
		var ut *json.UnmarshalTypeError
		if errors.As(err, &ut) {
			return searchFallbackFromJSON("codex", raw)
		}
		return SearchMessage{}, false
	}
	if w.Metadata.CompactionOutput {
		return SearchMessage{}, false
	}
	p := w.Payload
	switch w.Type {
	case "response_item":
		if isCodexSearchToolCall(p.Type) {
			return codexSearchNotice(p.Name, p.Namespace, p.Arguments, p.Input, p.CallID, w.Timestamp)
		}
		if p.Type != "message" && p.Type != "agent_message" {
			return SearchMessage{}, false
		}
		switch p.Role {
		case "user":
			return searchMessage(p.Role, CodexUserChunks(p.Content).Text, p.ID, searchParseTime(w.Timestamp))
		case "assistant":
			return searchMessage(p.Role, BlockText(p.Content), p.ID, searchParseTime(w.Timestamp))
		}
	case "event_msg":
		if p.Type == "item_completed" && p.Item.Type == "AgentMessage" && p.Item.Delivery != "async" {
			return searchMessage("assistant", BlockText(p.Item.Content), p.Item.ID, searchParseTime(w.Timestamp))
		}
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
		return searchClaudeRecordRole(prefix)
	case "codex":
		return searchCodexRecordRole(prefix)
	}
	return "?"
}

func searchClaudeRecordRole(b []byte) string {
	const (
		topUnknown = iota
		topUser
		topAssistant
		topAttachment
	)
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return "?"
	}
	i++
	topType := topUnknown
	compactSummary := false
	apiError := false
	finalize := func() string {
		switch topType {
		case topUser:
			if compactSummary {
				return ""
			}
			return "user"
		case topAssistant:
			if apiError {
				return ""
			}
			return "assistant"
		case topAttachment:
			if compactSummary {
				return ""
			}
			return "?"
		default:
			return "?"
		}
	}
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return finalize()
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return finalize()
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return finalize()
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return finalize()
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := plainString(b, i)
				if !ok {
					return finalize()
				}
				switch string(val) {
				case "user":
					if compactSummary {
						return ""
					}
					topType = topUser
				case "assistant":
					if apiError {
						return ""
					}
					topType = topAssistant
				case "attachment":
					if compactSummary {
						return ""
					}
					topType = topAttachment
				default:
					return ""
				}
				i = next
			} else {
				next, ok := skipJSONString(b, i)
				if !ok {
					return finalize()
				}
				i = next
			}
		case '{':
			if topType == topAttachment && string(key) == "attachment" {
				if compactSummary {
					return ""
				}
				attType := sessionPageLeadingType(b[i:])
				if len(attType) == 0 {
					return "?"
				}
				if string(attType) == "queued_command" {
					return "user"
				}
				return ""
			}
			return finalize()
		case '[':
			return finalize()
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return finalize()
			}
			if bytes.Equal(b[i:j], searchTrueBytes) {
				switch string(key) {
				case "isSidechain":
					return ""
				case "isCompactSummary":
					compactSummary = true
					if topType == topUser || topType == topAttachment {
						return ""
					}
				case "isApiErrorMessage":
					apiError = true
					if topType == topAssistant {
						return ""
					}
				}
			}
			i = j
		}
	}
}

func searchCodexRecordRole(b []byte) string {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return "?"
	}
	i++
	var t0 []byte
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return "?"
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return "?"
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return "?"
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return "?"
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := plainString(b, i)
				if !ok {
					return "?"
				}
				if string(val) != "response_item" && string(val) != "event_msg" {
					return ""
				}
				t0 = val
				i = next
			} else {
				next, ok := skipJSONString(b, i)
				if !ok {
					return "?"
				}
				i = next
			}
		case '{':
			if len(t0) != 0 && string(key) == "payload" {
				i++
				goto payload
			}
			return "?"
		case '[':
			return "?"
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return "?"
			}
			i = j
		}
	}

payload:
	var t1, name, namespace []byte
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			if isCodexSearchToolCall(string(t1)) {
				if isCodexSearchNotice(string(name), string(namespace)) {
					return "assistant"
				}
				return ""
			}
			return "?"
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return "?"
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return "?"
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return "?"
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := plainString(b, i)
				if !ok {
					return "?"
				}
				if string(t0) == "response_item" {
					if string(val) == "message" || string(val) == "agent_message" {
						// payload.role precedes content in the CLI's own records.
						switch {
						case bytes.Contains(b, searchRoleUserBytes):
							return "user"
						case bytes.Contains(b, searchRoleAssistantBytes):
							return "assistant"
						}
						return "?"
					}
					if !isCodexSearchToolCall(string(val)) {
						return ""
					}
				} else if string(val) != "item_completed" {
					return ""
				}
				t1 = val
				i = next
			} else if string(t0) == "response_item" && (string(key) == "name" || string(key) == "namespace") {
				val, next, ok := plainString(b, i)
				if !ok {
					return "?"
				}
				if string(key) == "name" {
					name = val
				} else {
					namespace = val
				}
				i = next
			} else {
				next, ok := skipJSONString(b, i)
				if !ok {
					return "?"
				}
				i = next
			}
		case '{':
			if string(t0) == "event_msg" && string(t1) == "item_completed" && string(key) == "item" {
				itemType := sessionPageLeadingType(b[i:])
				if len(itemType) == 0 {
					return "?"
				}
				if string(itemType) == "AgentMessage" {
					return "assistant"
				}
				return ""
			}
			return "?"
		case '[':
			return "?"
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return "?"
			}
			i = j
		}
		if len(name) > 0 && isCodexSearchToolCall(string(t1)) {
			if !isCodexSearchNotice(string(name), string(namespace)) {
				return ""
			}
			if len(namespace) > 0 || string(name) == "functions.send_message_to_user_async" {
				return "assistant"
			}
		}
	}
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
			text, stop, ok := claudePersonaDelivery(o).owner()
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
		text := MessageText(obj(o["message"])["content"])
		return searchMessage("assistant", text, str(o["uuid"]), when(o["timestamp"]))
	}
	return SearchMessage{}, false
}

func codexSearchMessage(o object) (SearchMessage, bool) {
	p := obj(o["payload"])
	if str(o["type"]) == "response_item" && isCodexSearchToolCall(str(p["type"])) && !isCodexCompactionOutput(o) {
		return codexSearchNotice(str(p["name"]), str(p["namespace"]), str(p["arguments"]), str(p["input"]), str(p["call_id"]), str(o["timestamp"]))
	}
	return codexMessage(o)
}

// Only native messages can identify an answer. A searchable tool notice
// may have the same call ID as an unrelated message.
func codexMessage(o object) (SearchMessage, bool) {
	if isCodexCompactionOutput(o) {
		return SearchMessage{}, false
	}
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
		var text string
		if role == "user" {
			text = CodexUserContent(p["content"]).Text
		} else {
			text = MessageText(p["content"])
		}
		return searchMessage(role, text, str(p["id"]), when(o["timestamp"]))
	case "event_msg":
		p := obj(o["payload"])
		if str(p["type"]) != "item_completed" {
			return SearchMessage{}, false
		}
		item := obj(p["item"])
		if str(item["type"]) != "AgentMessage" || str(item["delivery"]) == "async" {
			return SearchMessage{}, false
		}
		return searchMessage("assistant", MessageText(item["content"]), str(item["id"]), when(o["timestamp"]))
	}
	return SearchMessage{}, false
}

func isCodexSearchToolCall(kind string) bool {
	return kind == "function_call" || kind == "custom_tool_call"
}

func isCodexSearchNotice(name, namespace string) bool {
	return IsUserNoticeToolName(name) && (name == "functions.send_message_to_user_async" || namespace == "" || namespace == "functions")
}

func codexSearchNotice(name, namespace, args, input, callID, timestamp string) (SearchMessage, bool) {
	if !isCodexSearchNotice(name, namespace) {
		return SearchMessage{}, false
	}
	text, ok := UserNoticeMessage(name, firstNonEmpty(args, input))
	if !ok {
		return SearchMessage{}, false
	}
	return searchMessage("assistant", text, callID, searchParseTime(timestamp))
}

func searchMessage(role, text, id string, at time.Time) (SearchMessage, bool) {
	if strings.TrimSpace(text) == "" {
		return SearchMessage{}, false
	}
	return SearchMessage{Role: role, Text: text, At: at, ID: id}, true
}

// MessageText reads decoded message blocks or the plain string used by older records.
func MessageText(v any) string {
	if s := str(v); s != "" {
		return s
	}
	return contentText(v)
}
