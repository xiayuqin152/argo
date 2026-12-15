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
	searchPayloadAnchor      = []byte(`"payload"`)
	searchContentKeyBytes    = []byte(`"content"`)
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

type searchClaudeWireBlocks struct {
	searchClaudeCommon
	Message struct {
		Content []claudeRawTextBlock `json:"content"`
	} `json:"message"`
}

type searchClaudeWireString struct {
	searchClaudeCommon
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
}

type searchCodexMetadata struct {
	CompactionOutput bool `json:"compaction_output"`
}

type searchCodexWireBlocks struct {
	Type      string              `json:"type"`
	Timestamp string              `json:"timestamp"`
	Metadata  searchCodexMetadata `json:"metadata"`
	Payload   struct {
		Type    string               `json:"type"`
		Role    string               `json:"role"`
		ID      string               `json:"id"`
		Content []claudeRawTextBlock `json:"content"`
		Item    struct {
			Type    string               `json:"type"`
			ID      string               `json:"id"`
			Content []claudeRawTextBlock `json:"content"`
		} `json:"item"`
	} `json:"payload"`
}

type searchCodexWireString struct {
	Type      string              `json:"type"`
	Timestamp string              `json:"timestamp"`
	Metadata  searchCodexMetadata `json:"metadata"`
	Payload   struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		ID      string `json:"id"`
		Content string `json:"content"`
		Item    struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Content string `json:"content"`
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

func searchClaudeUserTextFromBlocks(blocks []claudeRawTextBlock) string {
	var first string
	var parts []string
	for _, b := range blocks {
		if b.Type != "text" {
			continue
		}
		if strings.TrimSpace(b.Text) == "" || isHarnessInjectedUserText(b.Text) {
			continue
		}
		if first == "" {
			first = b.Text
		} else {
			if parts == nil {
				parts = []string{first}
			}
			parts = append(parts, b.Text)
		}
	}
	if parts != nil {
		return strings.Join(parts, "\n")
	}
	return first
}

func searchContentTextFromBlocks(blocks []claudeRawTextBlock) string {
	return searchContentTextFromBlocksFor(blocks, false)
}

func searchContentTextFromBlocksFor(blocks []claudeRawTextBlock, stripImageFraming bool) string {
	var first string
	var parts []string
	var blockType, blockText func(int) string
	if stripImageFraming {
		blockType = func(k int) string { return blocks[k].Type }
		blockText = func(k int) string { return blocks[k].Text }
	}
	for i, b := range blocks {
		switch b.Type {
		case "input_text", "output_text", "text", "Text":
			if b.Text == "" {
				continue
			}
			if stripImageFraming && IsCodexImageFramingBlock(i, len(blocks), blockType, blockText) {
				continue
			}
			if first == "" {
				first = b.Text
			} else {
				if parts == nil {
					parts = []string{first}
				}
				parts = append(parts, b.Text)
			}
		}
	}
	if parts != nil {
		return strings.Join(parts, "\n")
	}
	return first
}

func searchClaudeMessageFromCommon(c *searchClaudeCommon, raw []byte, isString bool, strContent string, blocks []claudeRawTextBlock) (SearchMessage, bool) {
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
		var text string
		if isString {
			if strContent != "" && !isHarnessInjectedUserText(strContent) {
				text = strContent
			}
		} else {
			text = searchClaudeUserTextFromBlocks(blocks)
		}
		return searchMessage("user", text, c.UUID, searchParseTime(c.Timestamp))
	case "assistant":
		if c.IsAPIErrorMessage {
			return SearchMessage{}, false
		}
		var text string
		if isString {
			text = strContent
		} else {
			text = searchContentTextFromBlocks(blocks)
		}
		return searchMessage("assistant", text, c.UUID, searchParseTime(c.Timestamp))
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
				return searchClaudeMessageFromCommon(&w.searchClaudeCommon, raw, true, w.Message.Content, nil)
			}
		} else {
			var w searchClaudeWireBlocks
			err = json.Unmarshal(raw, &w)
			if err == nil {
				return searchClaudeMessageFromCommon(&w.searchClaudeCommon, raw, false, "", w.Message.Content)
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
	tryString := searchContentLooksLikeString(raw, searchPayloadAnchor)
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		if tryString {
			var w searchCodexWireString
			err = json.Unmarshal(raw, &w)
			if err == nil {
				if w.Type == "response_item" && w.Metadata.CompactionOutput {
					return SearchMessage{}, false
				}
				return searchCodexMessageFromFields(w.Type, w.Timestamp, w.Payload.Type, w.Payload.Role, w.Payload.ID, w.Payload.Item.Type, w.Payload.Item.ID, true, w.Payload.Content, w.Payload.Item.Content, nil, nil)
			}
		} else {
			var w searchCodexWireBlocks
			err = json.Unmarshal(raw, &w)
			if err == nil {
				if w.Type == "response_item" && w.Metadata.CompactionOutput {
					return SearchMessage{}, false
				}
				return searchCodexMessageFromFields(w.Type, w.Timestamp, w.Payload.Type, w.Payload.Role, w.Payload.ID, w.Payload.Item.Type, w.Payload.Item.ID, false, "", "", w.Payload.Content, w.Payload.Item.Content)
			}
		}
		var ut *json.UnmarshalTypeError
		if !errors.As(err, &ut) {
			return SearchMessage{}, false
		}
		if attempt == 0 && (ut.Field == "payload.content" || ut.Field == "payload.item.content") {
			tryString = !tryString
			continue
		}
		return searchFallbackFromJSON("codex", raw)
	}
	return searchFallbackFromJSON("codex", raw)
}

func searchCodexMessageFromFields(topType, timestamp, payloadType, role, payloadID, itemType, itemID string, isString bool, payloadStr, itemStr string, payloadBlocks, itemBlocks []claudeRawTextBlock) (SearchMessage, bool) {
	switch topType {
	case "response_item":
		if payloadType != "message" && payloadType != "agent_message" {
			return SearchMessage{}, false
		}
		if role != "user" && role != "assistant" {
			return SearchMessage{}, false
		}
		var text string
		if isString {
			text = payloadStr
		} else {
			text = searchContentTextFromBlocksFor(payloadBlocks, role == "user")
		}
		if role == "user" && isHarnessInjectedUserText(text) {
			return SearchMessage{}, false
		}
		return searchMessage(role, text, payloadID, searchParseTime(timestamp))
	case "event_msg":
		if payloadType != "item_completed" || itemType != "AgentMessage" {
			return SearchMessage{}, false
		}
		var text string
		if isString {
			text = itemStr
		} else {
			text = searchContentTextFromBlocks(itemBlocks)
		}
		return searchMessage("assistant", text, itemID, searchParseTime(timestamp))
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
	var t1 []byte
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
					return ""
				}
				// event_msg
				if string(val) != "item_completed" {
					return ""
				}
				t1 = val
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
		text := searchContentText(obj(o["message"])["content"])
		return searchMessage("assistant", text, str(o["uuid"]), when(o["timestamp"]))
	}
	return SearchMessage{}, false
}

func codexSearchMessage(o object) (SearchMessage, bool) {
	switch str(o["type"]) {
	case "response_item":
		if isCodexCompactionOutput(o) {
			return SearchMessage{}, false
		}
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
			text = searchCodexUserContentText(p["content"])
		} else {
			text = searchContentText(p["content"])
		}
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

func searchCodexUserContentText(v any) string {
	if s := str(v); s != "" {
		return s
	}
	return codexUserContentTextAny(v)
}
