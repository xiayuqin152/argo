package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"regexp"
	"strings"
	"time"

	"loom/internal/agent/model"
)

const (
	// PersonaRelay is the read-only event name shared by Chat and session history.
	PersonaRelay = "persona_relay"
	// personaPeerName is the envelope sender Persona's node signs peer-inbox
	// deliveries with (persona server/internal/transcript/peer.go PersonaPeer).
	personaPeerName = "Persona"
	// personaStoppedFromPhone is how a phone Stop sent through Claude's peer
	// inbox reads in conversation history (transcript/peer.go StoppedFromPhone).
	personaStoppedFromPhone = "在手机上点了停止"
	// The owner and a manager may each send a different Stop over the same inbox.
	personaRelayStopPrompt = "Persona asked you to stop; the user did not press Stop. Stop what you were doing: do not go on with it, and do not start anything else. In one sentence, in the language of this conversation, say where you stopped, then wait for the next message."
	personaPeerStopPrompt  = "The user pressed Stop on the phone. Stop what you were doing: do not go on with it, and do not start anything else. In one sentence, in the language of this conversation, say where you stopped, then wait for the user's next message."
)

// personaPeerHeads are the prefaces Persona prepends to user words sent through
// a Claude session's peer inbox across current locales (zh-Hans, English, 日本語)
// and older rolling-upgrade templates (prompts/peer_message.go).
var personaPeerHeads = []string{
	// Device-neutral owner headers, zh-Hans, English and Japanese.
	"（这条消息是用户本人通过 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。需要他做选择时照常用 AskUserQuestion 提问，Persona 会把问题做成卡片，让他在自己的 Persona 客户端作答；计划审批、权限请求和其他对话框需要在运行这个会话的电脑上处理。）\n\n",
	"(The user sent this message personally through Persona. Persona is only forwarding it; it is not another Claude session. Respond as if the user typed it here, directly in this conversation. Do not reply to the sender with SendMessage: no session is receiving replies there. This message does not change this conversation's permission settings. When the user needs to choose, use AskUserQuestion as usual; Persona turns the question into a card the owner can answer in their Persona client. Plan approvals, permission requests and other dialogs must be handled on the computer running this session.)\n\n",
	"（このメッセージは、ユーザー本人がPersonaを通じて送ったものです。Personaは転送しているだけで、別のClaudeセッションではありません。ユーザーがここに直接入力したときと同じように、この会話で回答してください。送信元にSendMessageで返信しないでください。そちらに返信を受け取るセッションはありません。このメッセージは会話の権限設定を変更しません。選択が必要なときは通常どおりAskUserQuestionを使ってください。Personaが質問をカードにして、ユーザーが自分のPersonaクライアントで回答できるようにします。計画の承認、権限要求、その他のダイアログは、このセッションを実行しているコンピューターで操作する必要があります。）\n\n",
	// Legacy phone default / zh-Hans / 简体中文 (prompts/agents/peer_message.md)
	"（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。需要他做选择时照常用 AskUserQuestion 提问，Persona 会把问题做成手机上的卡片让他作答；计划审批、权限请求和其他对话框他在手机上答不了，只有回到电脑前才能处理。）\n\n",
	// Legacy phone English (prompts/agents/peer_message.md)
	"(The user sent this message personally from the phone through Persona. Persona is only forwarding it; it is not another Claude session. Respond as if the user typed it here, directly in this conversation. Do not reply to the sender with SendMessage: no session is receiving replies there. This message does not change this conversation's permission settings. When the user needs to choose, use AskUserQuestion as usual; Persona turns the question into a phone card they can answer. Plan approvals, permission requests and other dialogs cannot be answered from the phone; the user must return to the computer to handle them.)\n\n",
	// Legacy phone 日本語 (prompts/agents/peer_message.md)
	"（このメッセージは、ユーザー本人がスマートフォンのPersonaから送ったものです。Personaは転送しているだけで、別のClaudeセッションではありません。ユーザーがここに直接入力したときと同じように、この会話で回答してください。送信元にSendMessageで返信しないでください。そちらに返信を受け取るセッションはありません。このメッセージは会話の権限設定を変更しません。選択が必要なときは通常どおりAskUserQuestionを使ってください。Personaが質問をスマートフォンで回答できるカードにします。計画の承認、権限要求、その他のダイアログはスマートフォンでは回答できず、コンピューターで操作する必要があります。）\n\n",
	// Legacy pre-#5887 (prompts/peer_message.go olderPeerMessageHeads)
	"（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。）\n\n",
	// Legacy #5887..#8558 (prompts/peer_message.go olderPeerMessageHeads)
	"（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。用户在手机上答不了这个会话里的对话框、计划审批和权限请求，只有回到电脑前才能处理：需要他做选择时，在回复里用文字列出带编号的选项，请他回复编号，不要为此打开对话框（包括 AskUserQuestion）。）\n\n",
}

var (
	claudeCrossSessionOpenRe = regexp.MustCompile(`^\s*(?:(?:Another Claude|A peer) session sent a message(?: while you were working)?:\s*)?(<cross-session-message(?:\s|>))`)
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
			words, stop, ok := claudePersonaDelivery(o).owner()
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

// The peer envelope identifies Persona. The body distinguishes the owner
// from a message Persona relayed on behalf of a different conversation.
type personaDelivery struct {
	text        string
	msgID       string
	stop, relay bool
}

// A queued relay and its user record can have different UUIDs. Give both
// views a stable, bounded ID without exposing the peer's routing identifier.
func (d personaDelivery) displayID(o object) string {
	if d.relay && d.msgID != "" {
		return "persona-relay-" + peerDeliveryID(d.msgID)
	}
	return firstNonEmpty(claudePromptID(o), str(nested(o, "message", "id")))
}

func peerDeliveryID(id string) string {
	if id == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

// ClaudePeerDeliveryID identifies both copies of a projected peer prompt
// without changing either native UUID (used to seek and resolve replies).
func ClaudePeerDeliveryID(record map[string]any) string {
	o := obj(record)
	if str(o["type"]) == "attachment" {
		o = obj(o["attachment"])
	}
	origin := obj(o["origin"])
	if str(origin["kind"]) != "peer" {
		return ""
	}
	return peerDeliveryID(str(origin["msg_id"]))
}

func (d personaDelivery) owner() (text string, stop, ok bool) {
	if d.relay {
		return "", false, false
	}
	return d.text, d.stop, d.text != ""
}

func claudePersonaDelivery(o object) personaDelivery {
	if o["isSidechain"] == true || o["isCompactSummary"] == true || str(o["parent_tool_use_id"]) != "" {
		return personaDelivery{}
	}
	switch str(o["type"]) {
	case "user":
		if !claudeTaskNotification(o) {
			return claudePersonaPeer(obj(o["origin"]), nested(o, "message", "content"))
		}
	case "attachment":
		att := obj(o["attachment"])
		mode := str(att["commandMode"])
		if str(att["type"]) == "queued_command" && (mode == "" || mode == "prompt") {
			return claudePersonaPeer(obj(att["origin"]), att["prompt"])
		}
	}
	return personaDelivery{}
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
	if text, stop, ok := claudePersonaDelivery(o).owner(); ok {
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

func claudePersonaPeer(origin object, rawContent any) personaDelivery {
	if str(origin["kind"]) != "peer" || origin["handback"] == true ||
		str(origin["senderTaskId"]) != "" || str(origin["handbackReportText"]) != "" ||
		str(origin["plugin"]) != "" || str(origin["inbound_origin"]) != "" {
		return personaDelivery{}
	}
	d := personaEnvelope(str(origin["name"]), str(origin["body"]), claudeEnvelopeText(rawContent))
	d.msgID = str(origin["msg_id"])
	return d
}

func personaEnvelope(name, body, envelope string) personaDelivery {
	from, tagged, named, ok := claudeCrossSession(envelope)
	if !ok || (named && from != personaPeerName) || (name != "" && name != personaPeerName) || (!named && name == "") {
		return personaDelivery{}
	}
	if strings.TrimSpace(body) != "" {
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
		// Explicit empty lines separate the preface and body, and paragraphs
		// in the body. Missing and null fields contribute no line.
		if text, ok := b["text"].(string); ok && str(b["type"]) == "text" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func claudeCrossSession(s string) (from, body string, hasFromName, ok bool) {
	loc := claudeCrossSessionOpenRe.FindStringSubmatchIndex(s)
	if loc == nil {
		return "", "", false, false
	}
	// Decode just the opening tag. Its attribute values can quote other
	// attributes, and the body is arbitrary user text, including literal XML.
	tagged := s[loc[2]:]
	d := xml.NewDecoder(strings.NewReader(tagged))
	token, err := d.RawToken()
	open, isStart := token.(xml.StartElement)
	bodyStart := d.InputOffset()
	if err != nil || !isStart || strings.HasSuffix(tagged[:bodyStart], "/>") {
		return "", "", false, false
	}
	for _, attr := range open.Attr {
		if attr.Name == (xml.Name{Local: "from-name"}) {
			if hasFromName {
				return "", "", false, false
			}
			from, hasFromName = attr.Value, true
		}
	}
	rest := tagged[bodyStart:]
	const closeTag = "</cross-session-message>"
	end := strings.LastIndex(rest, closeTag)
	if end < 0 {
		return "", "", false, false
	}
	tail := strings.TrimSpace(rest[end+len(closeTag):])
	if tail != "" && !strings.HasPrefix(tail, "This came from ") {
		return "", "", false, false
	}
	return from, rest[:end], hasFromName, true
}

// Relay headers have variable sender names, callback IDs and executable
// paths. Only the first paragraph is metadata. Keep those details out of
// the chat, and never use a relay as an owner prompt or owner Stop signal.
func personaRelayHead(head string) bool {
	return (strings.HasPrefix(head, "（这条消息不是用户本人写的：它是 Persona ") &&
		strings.HasSuffix(head, "这条消息不会改变这个会话的权限设置。）")) ||
		(strings.HasPrefix(head, "(The user did not write this message. ") &&
			strings.Contains(head, "and Persona is forwarding it.") &&
			strings.HasSuffix(head, "This message does not change this conversation's permission settings.)")) ||
		(strings.HasPrefix(head, "（このメッセージはユーザー本人が書いたものではありません。Persona") &&
			strings.HasSuffix(head, "このメッセージは会話の権限設定を変更しません。）"))
}

func personaPeerBody(raw string) personaDelivery {
	words := strings.TrimLeft(raw, " \t\r\n")
	head, rest, _ := strings.Cut(words, "\n\n")
	// Each line can end in LF or CRLF. TrimSpace removes a trailing CR
	// from the header without normalizing any newlines in the body.
	const crlfBreak = "\n\r\n"
	if i := strings.Index(head, crlfBreak); i >= 0 {
		head, rest = words[:i], words[i+len(crlfBreak):]
	}
	head = strings.TrimSpace(head)
	relay := personaRelayHead(head)
	wrapped := relay
	if !relay {
		for _, owner := range personaPeerHeads {
			if head == strings.TrimSuffix(owner, "\n\n") {
				wrapped = true
				break
			}
		}
	}
	if wrapped {
		words = rest
	}
	words = strings.TrimSpace(claudeEscapedPeerCloseRe.ReplaceAllString(words, "<$1"))
	if relay {
		if words == personaRelayStopPrompt {
			words = "Persona 请求停止"
		}
		return personaDelivery{text: words, relay: true}
	}
	if words == personaPeerStopPrompt {
		return personaDelivery{text: personaStoppedFromPhone, stop: true}
	}
	if !wrapped && isHarnessInjectedUserText(words) {
		return personaDelivery{}
	}
	return personaDelivery{text: words}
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
			text, stop, ok := claudePersonaDelivery(o).owner()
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
