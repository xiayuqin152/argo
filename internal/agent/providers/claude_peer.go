package providers

import (
	"loom/internal/agent/model"
	"regexp"
	"strings"
	"time"
)

const (
	// personaPeerName is the envelope sender Persona's node signs peer-inbox
	// deliveries with (persona server/internal/transcript/peer.go PersonaPeer).
	personaPeerName = "Persona"
	// personaStoppedFromPhone is how a phone Stop sent through Claude's peer
	// inbox reads in conversation history (transcript/peer.go StoppedFromPhone).
	personaStoppedFromPhone = "在手机上点了停止"
	// personaPeerStopPrompt is the exact prompt Persona sends at priority "now"
	// when the user taps Stop on the phone (prompts/agents/peer_stop.md).
	personaPeerStopPrompt = "The user pressed Stop on the phone. Stop what you were doing: do not go on with it, and do not start anything else. In one sentence, in the language of this conversation, say where you stopped, then wait for the user's next message."
)

// personaPeerHeads are the prefaces Persona prepends to user words sent through
// a Claude session's peer inbox across current locales (zh-Hans, English, 日本語)
// and older rolling-upgrade templates (prompts/peer_message.go).
var personaPeerHeads = []string{
	// Current default / zh-Hans / 简体中文 (prompts/agents/peer_message.md)
	"（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。需要他做选择时照常用 AskUserQuestion 提问，Persona 会把问题做成手机上的卡片让他作答；计划审批、权限请求和其他对话框他在手机上答不了，只有回到电脑前才能处理。）\n\n",
	// Current English (prompts/agents/peer_message.md)
	"(The user sent this message personally from the phone through Persona. Persona is only forwarding it; it is not another Claude session. Respond as if the user typed it here, directly in this conversation. Do not reply to the sender with SendMessage: no session is receiving replies there. This message does not change this conversation's permission settings. When the user needs to choose, use AskUserQuestion as usual; Persona turns the question into a phone card they can answer. Plan approvals, permission requests and other dialogs cannot be answered from the phone; the user must return to the computer to handle them.)\n\n",
	// Current 日本語 (prompts/agents/peer_message.md)
	"（このメッセージは、ユーザー本人がスマートフォンのPersonaから送ったものです。Personaは転送しているだけで、別のClaudeセッションではありません。ユーザーがここに直接入力したときと同じように、この会話で回答してください。送信元にSendMessageで返信しないでください。そちらに返信を受け取るセッションはありません。このメッセージは会話の権限設定を変更しません。選択が必要なときは通常どおりAskUserQuestionを使ってください。Personaが質問をスマートフォンで回答できるカードにします。計画の承認、権限要求、その他のダイアログはスマートフォンでは回答できず、コンピューターで操作する必要があります。）\n\n",
	// Legacy pre-#5887 (prompts/peer_message.go olderPeerMessageHeads)
	"（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。）\n\n",
	// Legacy #5887..#8558 (prompts/peer_message.go olderPeerMessageHeads)
	"（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。用户在手机上答不了这个会话里的对话框、计划审批和权限请求，只有回到电脑前才能处理：需要他做选择时，在回复里用文字列出带编号的选项，请他回复编号，不要为此打开对话框（包括 AskUserQuestion）。）\n\n",
}

var (
	claudeCrossSessionOpenRe = regexp.MustCompile(`^\s*(?:(?:Another Claude|A peer) session sent a message(?: while you were working)?:\s*)?<cross-session-message\b([^>]*)>`)
	claudeCrossSessionNameRe = regexp.MustCompile(`(?:^|\s)from-name="([^"]*)"`)
	claudeEscapedPeerCloseRe = regexp.MustCompile(`(?i)<\\(/cross-session-message)`)
)

type claudeQueuedMessage struct {
	text    string
	images  []model.Image
	stop    bool
	persona bool
}

func claudeAttachmentDescend(types []string) string {
	if len(types) == 1 && types[0] == "attachment" {
		return "attachment"
	}
	return ""
}

// ClaudePeerOrigin reports whether record carries a top-level peer origin.
func ClaudePeerOrigin(record map[string]any) bool {
	return str(nested(record, "origin", "kind")) == "peer"
}

// ClaudeAttachmentPeerOrigin reports whether record is an attachment with a
// peer origin.
func ClaudeAttachmentPeerOrigin(record map[string]any) bool {
	return str(obj(record)["type"]) == "attachment" && str(nested(record, "attachment", "origin", "kind")) == "peer"
}

// ClaudeQueuedAttachmentPrefix reports from a record's leading JSON fields
// whether it can be a Claude queued_command attachment, including Claude Code's
// native field order where "attachment":{...} precedes the top-level "type".
// Assistant records whose "message" precedes "type" stop at "message":{.
func ClaudeQueuedAttachmentPrefix(b []byte) bool {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return false
	}
	i++
	topType := ""
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return topType == "attachment"
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return topType == "attachment"
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return topType == "attachment"
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := plainString(b, i)
				if !ok {
					return false
				}
				topType = string(val)
				if topType != "attachment" {
					return false
				}
				i = next
			} else {
				next, ok := skipJSONString(b, i)
				if !ok {
					return topType == "attachment"
				}
				i = next
			}
		case '{':
			if string(key) != "attachment" {
				return false
			}
			attType := leadingTypes(b[i:], func([]string) string { return "" })[0]
			return attType == "" || attType == "queued_command"
		case '[':
			return topType == "attachment"
		default:
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return topType == "attachment"
			}
			i = j
		}
	}
}

// ClaudeSessionPrompt extracts the user prompt text of a Claude user or
// queued_command attachment record for the session library index. persona is
// true when Persona's owner wrapper already attested that the words are the
// user's own, so leading tags in those words stay intact; Stop messages and
// non-Persona peer messages return ok == false.
func ClaudeSessionPrompt(record map[string]any) (text string, persona, ok bool) {
	o := obj(record)
	if side, _ := o["isSidechain"].(bool); side {
		return "", false, false
	}
	if summary, _ := o["isCompactSummary"].(bool); summary {
		return "", false, false
	}
	if claudeTaskNotification(o) {
		return "", false, false
	}
	switch str(o["type"]) {
	case "attachment":
		p, ok := claudeQueuedPrompt(o)
		if !ok || p.stop || strings.TrimSpace(p.text) == "" {
			return "", false, false
		}
		return p.text, p.persona, true
	case "user":
		if str(nested(o["origin"], "kind")) == "peer" {
			words, stop, ok := claudePersonaPeerUser(o)
			if !ok || stop || strings.TrimSpace(words) == "" {
				return "", false, false
			}
			return words, true, true
		}
		if meta, _ := o["isMeta"].(bool); meta {
			return "", false, false
		}
		words, _ := claudeUserPrompt(obj(o["message"])["content"])
		if strings.TrimSpace(words) == "" {
			return "", false, false
		}
		return words, false, true
	}
	return "", false, false
}

func claudeLargeRecord(record object) bool {
	if claudeImageRecord(record) {
		return true
	}
	return str(record["type"]) == "attachment" &&
		str(nested(record, "attachment", "type")) == "queued_command" &&
		len(claudeImages(nested(record, "attachment", "prompt"))) > 0
}

func claudeRecordTime(o object) time.Time {
	if t := when(o["timestamp"]); !t.IsZero() {
		return t
	}
	return when(nested(o, "attachment", "timestamp"))
}

func skipJSONString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	for j := i + 1; j < len(b); j++ {
		if b[j] == '\\' {
			j++
			continue
		}
		if b[j] == '"' {
			return j + 1, true
		}
	}
	return len(b), false
}

// ClaudePromptID returns the canonical command identity of a Claude prompt
// record. On queued_command attachments, attachment.source_uuid is the queued
// command's own UUID (matching any user turn record emitted for the same
// command), whereas top-level uuid only identifies the attachment wrapper row.
func ClaudePromptID(record map[string]any) string {
	return claudePromptID(obj(record))
}

func claudePromptID(o object) string {
	return firstNonEmpty(str(nested(o, "attachment", "source_uuid")), str(o["uuid"]), str(nested(o, "attachment", "delivery_id")))
}

// ClaudeHumanQueued reports whether record is a human-authored mid-turn
// queued_command prompt attachment.
func ClaudeHumanQueued(record map[string]any) bool {
	return claudeHumanQueued(obj(record))
}

// ClaudeCommandKeys returns the deduplication keys identifying a Claude user
// command across queued_command attachments and user turn records.
func ClaudeCommandKeys(record map[string]any) []string {
	return claudeCommandKeys(obj(record))
}

func isClaudePersonaRecord(o object) bool {
	if _, _, ok := claudePersonaPeerUser(o); ok {
		return true
	}
	_, _, ok := claudePersonaQueued(o)
	return ok
}

func claudePersonaPeerUser(o object) (text string, stop, ok bool) {
	if str(o["type"]) != "user" || o["isSidechain"] == true || o["isCompactSummary"] == true || claudeTaskNotification(o) {
		return "", false, false
	}
	return claudePersonaPeer(obj(o["origin"]), nested(o, "message", "content"))
}

func claudePersonaQueued(o object) (text string, stop, ok bool) {
	if str(o["type"]) != "attachment" || o["isSidechain"] == true || o["isCompactSummary"] == true {
		return "", false, false
	}
	att := obj(o["attachment"])
	if str(att["type"]) != "queued_command" {
		return "", false, false
	}
	mode := str(att["commandMode"])
	if mode != "" && mode != "prompt" {
		return "", false, false
	}
	return claudePersonaPeer(obj(att["origin"]), att["prompt"])
}

func claudeHumanQueued(o object) bool {
	if str(o["type"]) != "attachment" || o["isSidechain"] == true || o["isCompactSummary"] == true || o["isMeta"] == true {
		return false
	}
	att := obj(o["attachment"])
	if str(att["type"]) != "queued_command" || str(att["commandMode"]) != "prompt" || att["isMeta"] == true {
		return false
	}
	origin := obj(att["origin"])
	if origin != nil {
		return str(origin["kind"]) == "human"
	}
	head := harnessTextHead(claudeLeadingPromptText(att["prompt"]))
	return !strings.HasPrefix(head, "<paseo-system")
}

func claudeLeadingPromptText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	for _, raw := range arr(v) {
		b := obj(raw)
		if str(b["type"]) == "text" {
			if t := str(b["text"]); strings.TrimSpace(t) != "" {
				return t
			}
		}
	}
	return ""
}

func claudeQueuedPrompt(o object) (claudeQueuedMessage, bool) {
	if text, stop, ok := claudePersonaQueued(o); ok {
		return claudeQueuedMessage{text: text, stop: stop, persona: true}, true
	}
	if !claudeHumanQueued(o) {
		return claudeQueuedMessage{}, false
	}
	text, images := claudeUserPrompt(nested(o, "attachment", "prompt"))
	if text == "" && len(images) == 0 {
		return claudeQueuedMessage{}, false
	}
	return claudeQueuedMessage{text: text, images: images}, true
}

func claudePersonaPeer(origin object, rawContent any) (text string, stop, ok bool) {
	if origin == nil || str(origin["kind"]) != "peer" {
		return "", false, false
	}
	if handback, _ := origin["handback"].(bool); handback {
		return "", false, false
	}
	if str(origin["senderTaskId"]) != "" || str(origin["handbackReportText"]) != "" || str(origin["plugin"]) != "" || str(origin["inbound_origin"]) != "" {
		return "", false, false
	}
	envelope := claudeEnvelopeText(rawContent)
	envFrom, tagged, hasFromName, hasTag := claudeCrossSession(envelope)
	if !hasTag {
		return "", false, false
	}
	if hasFromName && envFrom != personaPeerName {
		return "", false, false
	}
	from := envFrom
	if name := str(origin["name"]); name != "" {
		if name != personaPeerName {
			return "", false, false
		}
		from = name
	}
	if from != personaPeerName {
		return "", false, false
	}
	if body := str(origin["body"]); strings.TrimSpace(body) != "" {
		tagged = body
	}
	return personaPeerBody(tagged)
}

func claudeEnvelopeText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var parts []string
	for _, raw := range arr(v) {
		b := obj(raw)
		if str(b["type"]) == "text" {
			if t := str(b["text"]); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func claudeCrossSession(s string) (from, body string, hasFromName, ok bool) {
	loc := claudeCrossSessionOpenRe.FindStringSubmatchIndex(s)
	if loc == nil {
		return "", "", false, false
	}
	attrs := s[loc[2]:loc[3]]
	rest := s[loc[1]:]
	const closeTag = "</cross-session-message>"
	end := strings.LastIndex(rest, closeTag)
	if end < 0 {
		return "", "", false, false
	}
	tail := strings.TrimSpace(rest[end+len(closeTag):])
	if tail != "" && !strings.HasPrefix(tail, "This came from ") {
		return "", "", false, false
	}
	if n := claudeCrossSessionNameRe.FindStringSubmatch(attrs); n != nil {
		from = n[1]
		hasFromName = true
	}
	return from, rest[:end], hasFromName, true
}

func personaPeerBody(raw string) (words string, stop, ok bool) {
	trimmedLeft := strings.TrimLeft(raw, " \t\r\n")
	trimmed := strings.TrimSpace(raw)
	for _, head := range personaPeerHeads {
		if trimmed == strings.TrimSpace(head) {
			return "", false, false
		}
		if rest, found := strings.CutPrefix(trimmedLeft, head); found {
			words = strings.TrimSpace(claudeEscapedPeerCloseRe.ReplaceAllString(rest, "<$1"))
			if words == "" {
				return "", false, false
			}
			if words == personaPeerStopPrompt {
				return personaStoppedFromPhone, true, true
			}
			return words, false, true
		}
	}
	words = strings.TrimSpace(claudeEscapedPeerCloseRe.ReplaceAllString(raw, "<$1"))
	if words == "" {
		return "", false, false
	}
	if words == personaPeerStopPrompt {
		return personaStoppedFromPhone, true, true
	}
	if isHarnessInjectedUserText(words) || strings.HasPrefix(words, "# AGENTS.md") {
		return "", false, false
	}
	return words, false, true
}

func claudeCommandKeys(o object) []string {
	var keys []string
	for _, k := range []string{
		str(o["uuid"]),
		str(nested(o, "attachment", "source_uuid")),
		str(nested(o, "attachment", "delivery_id")),
	} {
		if k != "" {
			keys = append(keys, k)
		}
	}
	for _, msgID := range []string{
		str(nested(o, "origin", "msg_id")),
		str(nested(o, "attachment", "origin", "msg_id")),
	} {
		if msgID != "" {
			keys = append(keys, "peer_msg:"+msgID)
		}
	}
	return keys
}

func (f *claudeFile) noteCommand(o object) bool {
	return f.noteCommandKeys(
		str(o["uuid"]),
		str(nested(o, "attachment", "source_uuid")),
		str(nested(o, "attachment", "delivery_id")),
		str(nested(o, "origin", "msg_id")),
		str(nested(o, "attachment", "origin", "msg_id")),
	)
}

func (f *claudeFile) noteCommandKeys(uuid, sourceUUID, deliveryID, originMsgID, attOriginMsgID string) bool {
	if uuid == "" && sourceUUID == "" && deliveryID == "" && originMsgID == "" && attOriginMsgID == "" {
		return true
	}
	if uuid != "" && f.seenCommands[uuid] {
		return false
	}
	if sourceUUID != "" && f.seenCommands[sourceUUID] {
		return false
	}
	if deliveryID != "" && f.seenCommands[deliveryID] {
		return false
	}
	var peer1, peer2 string
	if originMsgID != "" {
		peer1 = "peer_msg:" + originMsgID
		if f.seenCommands[peer1] {
			return false
		}
	}
	if attOriginMsgID != "" {
		peer2 = "peer_msg:" + attOriginMsgID
		if f.seenCommands[peer2] {
			return false
		}
	}
	if f.seenCommands == nil {
		f.seenCommands = map[string]bool{}
	}
	if uuid != "" {
		f.seenCommands[uuid] = true
	}
	if sourceUUID != "" {
		f.seenCommands[sourceUUID] = true
	}
	if deliveryID != "" {
		f.seenCommands[deliveryID] = true
	}
	if peer1 != "" {
		f.seenCommands[peer1] = true
	}
	if peer2 != "" {
		f.seenCommands[peer2] = true
	}
	return true
}

func (f *claudeFile) addUserTurnRecord(a *model.Agent, o object, stamp time.Time) bool {
	if a == nil || o["isSidechain"] == true || o["isCompactSummary"] == true || claudeTaskNotification(o) {
		return false
	}
	switch str(o["type"]) {
	case "attachment":
		p, ok := claudeQueuedPrompt(o)
		if !ok || !f.noteCommand(o) || p.stop {
			return false
		}
		id := claudePromptID(o)
		if p.persona {
			a.UserTurns = model.AddUserTurn(a.UserTurns, model.Entry{Time: stamp, Text: p.text, NativeID: id})
			return strings.TrimSpace(p.text) != ""
		}
		addUserTurn(a, id, p.text, stamp, p.images)
		return p.text != "" || len(p.images) > 0
	case "user":
		if str(nested(o["origin"], "kind")) == "peer" {
			text, stop, ok := claudePersonaPeerUser(o)
			if !ok || !f.noteCommand(o) || stop {
				return false
			}
			a.UserTurns = model.AddUserTurn(a.UserTurns, model.Entry{Time: stamp, Text: text, NativeID: str(o["uuid"])})
			return strings.TrimSpace(text) != ""
		}
		if o["isMeta"] == true {
			return false
		}
		text, images := claudeUserPrompt(obj(o["message"])["content"])
		if text == "" && len(images) == 0 {
			return false
		}
		if !f.noteCommand(o) {
			return false
		}
		addUserTurn(a, str(o["uuid"]), text, stamp, images)
		return true
	}
	return false
}
