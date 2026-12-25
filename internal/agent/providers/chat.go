package providers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"loom/internal/agent/model"
	"loom/internal/redact"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ChatImage is validated metadata for an image attached to a ChatItem.
// Raw base64 bytes are never retained in ChatItem; callers fetch embedded
// images lazily via GET /api/terminals/{id}/chat/image.
type ChatImage struct {
	Index  int    `json:"index"`
	Type   string `json:"type"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Size   int    `json:"size,omitempty"`
	Path   string `json:"path,omitempty"`
}

// ChatItem is a bounded, read-only projection of one native content block.
// ID is native (or record-local); the page reader supplies its byte Offset.
// Cwd is present only with a reliable absolute cwd in that native record;
// the live terminal cwd is never substituted. No raw image bytes are exposed.
type ChatItem struct {
	ID              string       `json:"id"`
	Offset          int64        `json:"offset"`
	Type            string       `json:"type"`
	Role            string       `json:"role,omitempty"`
	Phase           string       `json:"phase,omitempty"`
	Text            string       `json:"text"`
	Name            string       `json:"name,omitempty"`
	Call            string       `json:"call,omitempty"`
	ChildID         string       `json:"childID,omitempty"`
	ChildStatus     model.Status `json:"childStatus,omitempty"`
	Diff            string       `json:"diff,omitempty"`
	At              string       `json:"at,omitempty"`
	Cwd             string       `json:"cwd,omitempty"`
	Output          string       `json:"output,omitempty"`
	Failed          bool         `json:"failed,omitempty"`
	Exit            *int         `json:"exit,omitempty"`
	Completed       bool         `json:"completed,omitempty"`
	Images          []ChatImage  `json:"images,omitempty"`
	Truncated       bool         `json:"truncated,omitempty"`
	TruncatedFields []string     `json:"truncatedFields,omitempty"`
	// PersonaStop distinguishes a displayed Stop from a user quoting its label.
	PersonaStop  bool   `json:"-"`
	PeerDelivery string `json:"-"`
}

func (it *ChatItem) IsPersonaRelay() bool {
	return it.Type == "event" && it.Name == PersonaRelay
}

func ChatRecordWanted(engine string, prefix []byte) bool {
	// The ordinary history reader deliberately omits tool output. Chat needs
	// results, but retains its size and scan budgets before JSON decoding.
	switch engine {
	case "claude":
		return claudeChatRecordPrefix(prefix)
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
			case "", "context_compacted":
				return true
			case "item_completed":
				switch t[2] {
				case "", "CommandExecution", "FileChange", "ContextCompaction":
					return true
				}
			}
		}
	}
	return false
}

// IsUserNoticeToolName reports whether name is one of the exact Codex user
// notice tool names promoted to assistant prose in the chat UI.
func IsUserNoticeToolName(name string) bool {
	return name == "send_message_to_user_async" || name == "functions.send_message_to_user_async"
}

// UserNoticeMessage validates name and raw JSON object arguments for a Codex
// user-notice tool call and returns its non-blank string message.
func UserNoticeMessage(name, rawArgs string) (string, bool) {
	if !IsUserNoticeToolName(name) {
		return "", false
	}
	trimmed := strings.TrimSpace(rawArgs)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &args) != nil || args == nil {
		return "", false
	}
	rawMsg, ok := args["message"]
	if !ok {
		return "", false
	}
	rawMsg = bytes.TrimSpace(rawMsg)
	if len(rawMsg) == 0 || rawMsg[0] != '"' {
		return "", false
	}
	var msg string
	if json.Unmarshal(rawMsg, &msg) != nil || strings.TrimSpace(msg) == "" {
		return "", false
	}
	return msg, true
}

// isCodexCompactionOutput reports whether a Codex record carries
// metadata.compaction_output == true (internal compaction reasoning or handoff
// summary, never a visible conversation message).
func isCodexCompactionOutput(o object) bool {
	return obj(o["metadata"])["compaction_output"] == true
}

func jsonEncodedRunes(r rune, size int) int {
	if r == utf8.RuneError && size == 1 {
		return 6
	}
	switch r {
	case '"', '\\', '\n', '\r', '\t':
		return 2
	case '<', '>', '&', 0x2028, 0x2029:
		return 6
	}
	if r < 0x20 {
		return 6
	}
	return 1
}

// clipUserNoticeJSON preserves valid {"message":"..."} JSON strictly within
// limit runes when a user-notice tool call's raw JSON exceeds limit, masking
// credentials across the whole message before slicing.
func clipUserNoticeJSON(name, raw string, limit int) (string, bool) {
	msg, ok := UserNoticeMessage(name, raw)
	if !ok {
		return "", false
	}
	cleaned := model.Clean(msg)
	if strings.TrimSpace(cleaned) == "" {
		return "", false
	}
	const (
		emptyWrapperRunes    = 14 // len(`{"message":""}`)
		ellipsisWrapperRunes = 15 // utf8.RuneCountInString(`{"message":"…"}`)
	)
	if limit < ellipsisWrapperRunes {
		return "", false
	}
	masked := redact.Text(cleaned)
	used := emptyWrapperRunes
	cutBytes := 0
	cutOverflow := false
	truncated := false
	for i := 0; i < len(masked); {
		r, size := utf8.DecodeRuneInString(masked[i:])
		cost := jsonEncodedRunes(r, size)
		if !cutOverflow {
			if used+1+cost <= limit {
				cutBytes = i + size
			} else {
				cutOverflow = true
			}
		}
		used += cost
		i += size
		if used > limit {
			truncated = true
			break
		}
	}
	prefix := masked
	suffix := ""
	if truncated {
		prefix = masked[:cutBytes]
		suffix = "…"
	}
	type userNoticeArgs struct {
		Message string `json:"message"`
	}
	for {
		enc, err := json.Marshal(userNoticeArgs{Message: prefix + suffix})
		if err != nil {
			return "", false
		}
		encoded := string(enc)
		if utf8.RuneCountInString(encoded) <= limit {
			return encoded, true
		}
		if len(prefix) == 0 {
			return "", false
		}
		_, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
		suffix = "…"
	}
}

// ChatRecord keeps the full Markdown up to the explicit display limit. It
// shares native envelope filtering and text cleaning with the live collector.
func ChatRecord(engine string, record map[string]any) []ChatItem {
	return ChatRecordWithSource(engine, record, nil)
}

// ChatRecordWithSource admits source spans before message cleaning/clipping.
// The index addresses the returned item. Returned spans are updated in place
// to output coordinates; a changed span becomes {-1, -1}.
func ChatRecordWithSource(engine string, record map[string]any, source func(index int, text string) [][2]int) []ChatItem {
	return chatRecord(engine, record, source, false)
}

// ChatPageRecord defers clipping tool fields to the bounded reader. Its JSON
// byte cap is stricter than the rune cap and must see the complete field to
// mask it once and report truncation even when masking makes it fit.
func ChatPageRecord(engine string, record map[string]any, source func(index int, text string) [][2]int) []ChatItem {
	return chatRecord(engine, record, source, true)
}

// ChatRecordCWD returns the record's recorded absolute working directory (or
// "" if absent or relative), matching ChatRecord's engine rules.
func ChatRecordCWD(engine string, record map[string]any) string {
	o := obj(record)
	if engine == "codex" {
		if cwd := chatCWD(obj(o["payload"])); cwd != "" {
			return cwd
		}
	}
	return chatCWD(o)
}

// ChatItemID preserves native IDs. A leading colon denotes a block with
// no record ID only for Claude, which appends ":<index>" to each block.
func ChatItemID(engine, id string, offset int64) string {
	if id == "" || engine == "claude" && strings.HasPrefix(id, ":") {
		return fmt.Sprintf("record:%d:%s", offset, id)
	}
	return id
}

// claudeLocalCommandOutputEvent extracts a cleaned non-empty stdout or stderr
// body from a Claude <local-command-stdout> / <local-command-stderr> wrapper.
// Any trailing tags outside the closing tag are excluded (matching localcommand.go).
func claudeLocalCommandOutputEvent(text string) (name, body string, failed, ok bool) {
	trimmed := strings.TrimSpace(text)
	if rest, has := strings.CutPrefix(trimmed, "<local-command-stdout>"); has {
		if inner, _, closed := strings.Cut(rest, "</local-command-stdout>"); closed {
			if clean := strings.TrimSpace(model.Clean(inner)); clean != "" {
				return "command_output", clean, false, true
			}
		}
		return "", "", false, false
	}
	if rest, has := strings.CutPrefix(trimmed, "<local-command-stderr>"); has {
		if inner, _, closed := strings.Cut(rest, "</local-command-stderr>"); closed {
			if clean := strings.TrimSpace(model.Clean(inner)); clean != "" {
				return "command_output", clean, true, true
			}
		}
		return "", "", false, false
	}
	return "", "", false, false
}

// claudeLocalCommandEvent selectively projects Claude local slash-command
// invocations (<command-name> + optional <command-args>) and their stdout/stderr
// wrappers as system event payloads while keeping all other harness wrappers
// dropped.
func claudeLocalCommandEvent(text string) (name, body string, failed, ok bool) {
	if name, body, failed, ok = claudeLocalCommandOutputEvent(text); ok {
		return name, body, failed, true
	}
	tag := leadingTagName(harnessTextHead(text))
	if tag != "command-name" && tag != "command-message" {
		return "", "", false, false
	}
	trimmed := strings.TrimSpace(text)
	_, afterName, has := strings.Cut(trimmed, "<command-name>")
	if !has {
		return "", "", false, false
	}
	rawCmd, _, closed := strings.Cut(afterName, "</command-name>")
	if !closed {
		return "", "", false, false
	}
	cmd := strings.TrimSpace(model.Clean(rawCmd))
	if cmd == "" {
		return "", "", false, false
	}
	if _, afterArgs, hasArgs := strings.Cut(trimmed, "<command-args>"); hasArgs {
		if rawArgs, _, closedArgs := strings.Cut(afterArgs, "</command-args>"); closedArgs {
			if args := strings.TrimSpace(model.Clean(rawArgs)); args != "" {
				cmd += " " + args
			}
		}
	}
	return "command", cmd, false, true
}

// ExtractChatImage locates and decodes the exact index-th validated embedded
// raster image for itemID within one native record at byte offset, skipping
// non-matching items and avoiding decoding unrelated images.
func ExtractChatImage(engine string, record map[string]any, offset int64, itemID string, index int) (mime string, data []byte, ok bool) {
	if itemID == "" || index < 0 {
		return "", nil, false
	}
	o := obj(record)
	switch engine {
	case "claude":
		if o["isSidechain"] == true || o["isCompactSummary"] == true {
			return "", nil, false
		}
		role := str(o["type"])
		if role == "attachment" {
			if !claudeHumanQueued(o) {
				return "", nil, false
			}
			if index != 0 {
				return "", nil, false
			}
			id := claudePromptID(o)
			for i, raw := range arr(nested(o, "attachment", "prompt")) {
				if ChatItemID(engine, fmt.Sprintf("%s:%d", id, i), offset) != itemID {
					continue
				}
				if b64, ok := claudeBlockBase64(obj(raw)); ok {
					return decodeRasterBase64(b64)
				}
				return "", nil, false
			}
			return "", nil, false
		}
		if role != "user" && role != "assistant" {
			return "", nil, false
		}
		if role == "user" && (claudeTaskNotification(o) || str(nested(o["origin"], "kind")) == "peer") {
			return "", nil, false
		}
		if o["isMeta"] == true {
			return "", nil, false
		}
		m := obj(o["message"])
		id := firstNonEmpty(str(o["uuid"]), str(m["id"]))
		for i, raw := range arr(m["content"]) {
			if ChatItemID(engine, fmt.Sprintf("%s:%d", id, i), offset) != itemID {
				continue
			}
			b := obj(raw)
			switch str(b["type"]) {
			case "image":
				if role != "user" || index != 0 {
					return "", nil, false
				}
				if b64, ok := claudeBlockBase64(b); ok {
					return decodeRasterBase64(b64)
				}
				return "", nil, false
			case "tool_result":
				return extractClaudeToolResultImage(b["content"], index)
			}
			return "", nil, false
		}
		return "", nil, false

	case "codex":
		if str(o["type"]) != "response_item" || isCodexCompactionOutput(o) {
			return "", nil, false
		}
		p := obj(o["payload"])
		if ChatItemID(engine, str(p["id"]), offset) != itemID {
			return "", nil, false
		}
		switch str(p["type"]) {
		case "message":
			role := str(p["role"])
			if role != "user" && role != "assistant" {
				return "", nil, false
			}
			content := arr(p["content"])
			if role == "user" && !CodexUserContent(content).hasImage {
				return "", nil, false
			}
			return extractCodexChatImage(content, index, false)
		case "function_call_output", "custom_tool_call_output":
			var blocks []any
			if out := obj(p["output"]); out != nil {
				blocks, _ = out["content"].([]any)
			} else if list, ok := p["output"].([]any); ok {
				blocks = list
			}
			return extractCodexChatImage(blocks, index, true)
		}
	}
	return "", nil, false
}

func claudeBlockBase64(b object) (string, bool) {
	if str(b["type"]) != "image" {
		return "", false
	}
	source := obj(b["source"])
	if str(source["type"]) != "base64" {
		return "", false
	}
	data := str(source["data"])
	return data, data != ""
}

func claudeBase64ChatImage(b object, idx int) (ChatImage, bool) {
	data, ok := claudeBlockBase64(b)
	if !ok {
		return ChatImage{}, false
	}
	kind, w, h, size, ok := inspectRasterBase64(data)
	if !ok {
		return ChatImage{}, false
	}
	return ChatImage{Index: idx, Type: kind, Width: w, Height: h, Size: size}, true
}

func claudeToolResultChatImages(content any) []ChatImage {
	var out []ChatImage
	for _, raw := range arr(content) {
		if img, ok := claudeBase64ChatImage(obj(raw), len(out)); ok {
			out = append(out, img)
		}
	}
	return out
}

func extractClaudeToolResultImage(content any, index int) (string, []byte, bool) {
	validIdx := 0
	for _, raw := range arr(content) {
		b64, ok := claudeBlockBase64(obj(raw))
		if !ok {
			continue
		}
		if validIdx == index {
			if mime, data, ok := decodeRasterBase64(b64); ok {
				return mime, data, true
			}
			continue
		}
		if _, _, _, _, ok := inspectRasterBase64(b64); ok {
			validIdx++
		}
	}
	return "", nil, false
}

func codexImageURLString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if m := obj(v); m != nil {
		return str(m["url"])
	}
	return ""
}

func codexLocalImagePath(v any) string {
	p := strings.TrimSpace(str(v))
	if p == "" || len(p) > 4096 || !utf8.ValidString(p) || strings.ContainsRune(p, utf8.RuneError) || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return ""
	}
	return p
}

func codexBlockBase64(b object, allowGenericImage bool) (string, bool) {
	switch str(b["type"]) {
	case "input_image":
		return parseDataImageURI(codexImageURLString(b["image_url"]))
	case "image":
		if !allowGenericImage {
			return "", false
		}
		if src := obj(b["source"]); str(src["type"]) == "base64" {
			data := str(src["data"])
			return data, data != ""
		}
		if d := str(b["data"]); d != "" {
			return d, true
		}
		return parseDataImageURI(codexImageURLString(b["image_url"]))
	}
	return "", false
}

func codexBlockChatImage(b object, idx int, allowGenericImage bool) (ChatImage, bool) {
	if str(b["type"]) == "local_image" {
		if p := codexLocalImagePath(b["path"]); p != "" {
			return ChatImage{Index: idx, Path: p}, true
		}
		return ChatImage{}, false
	}
	data, ok := codexBlockBase64(b, allowGenericImage)
	if !ok {
		return ChatImage{}, false
	}
	kind, w, h, size, ok := inspectRasterBase64(data)
	if !ok {
		return ChatImage{}, false
	}
	return ChatImage{Index: idx, Type: kind, Width: w, Height: h, Size: size}, true
}

func codexOutputChatImages(blocks []any) []ChatImage {
	var out []ChatImage
	for _, raw := range blocks {
		if img, ok := codexBlockChatImage(obj(raw), len(out), true); ok {
			out = append(out, img)
		}
	}
	return out
}

func extractCodexChatImage(blocks []any, index int, allowGenericImage bool) (string, []byte, bool) {
	validIdx := 0
	for _, raw := range blocks {
		b := obj(raw)
		if str(b["type"]) == "local_image" {
			if codexLocalImagePath(b["path"]) != "" {
				if validIdx == index {
					return "", nil, false
				}
				validIdx++
			}
			continue
		}
		b64, ok := codexBlockBase64(b, allowGenericImage)
		if !ok {
			continue
		}
		if validIdx == index {
			if mime, data, ok := decodeRasterBase64(b64); ok {
				return mime, data, true
			}
			continue
		}
		if _, _, _, _, ok := inspectRasterBase64(b64); ok {
			validIdx++
		}
	}
	return "", nil, false
}

var codexImageOpenTagRe = regexp.MustCompile(`^<image(?:\s[^>]*)?>$`)

// IsCodexImageBlockType reports whether a Codex content block type is a native
// image block wrapped by synthetic <image ...> / </image> input_text markers.
func IsCodexImageBlockType(blockType string) bool {
	return blockType == "input_image" || blockType == "local_image"
}

// IsCodexImageOpenTag reports whether text is Codex's synthetic <image ...>
// framing block immediately preceding an input_image/local_image block.
func IsCodexImageOpenTag(text string) bool {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "<image") || !strings.HasSuffix(t, ">") {
		return false
	}
	return codexImageOpenTagRe.MatchString(t)
}

// IsCodexImageCloseTag reports whether text is Codex's synthetic </image>
// framing block immediately following an input_image/local_image block.
func IsCodexImageCloseTag(text string) bool {
	return strings.TrimSpace(text) == "</image>"
}

// IsCodexImageFramingBlock reports whether index i in a Codex user message
// content slice is a paired synthetic <image ...> or </image> input_text block
// immediately wrapping an input_image/local_image block.
func IsCodexImageFramingBlock(i, n int, blockType func(int) string, blockText func(int) string) bool {
	if blockType(i) != "input_text" {
		return false
	}
	if i+1 < n && IsCodexImageOpenTag(blockText(i)) && IsCodexImageBlockType(blockType(i+1)) {
		return true
	}
	if i >= 2 && IsCodexImageCloseTag(blockText(i)) && IsCodexImageBlockType(blockType(i-1)) && blockType(i-2) == "input_text" && IsCodexImageOpenTag(blockText(i-2)) {
		return true
	}
	return false
}

const chatFieldRunes = 65536

func (item *ChatItem) recordCut(field string) {
	item.Truncated = true
	item.TruncatedFields = append(item.TruncatedFields, field)
}

func (item *ChatItem) toolField(field, s string, paged bool) string {
	s = model.Clean(s)
	if paged {
		return s
	}
	clipped := model.ClipMasked(s, chatFieldRunes)
	if clipped != s {
		item.recordCut(field)
	}
	return clipped
}

func chatRecord(engine string, record map[string]any, source func(int, string) [][2]int, paged bool) []ChatItem {
	o := obj(record)
	recordCwd := chatCWD(o)
	recordAt := firstNonEmpty(str(o["timestamp"]), str(nested(o, "attachment", "timestamp")))
	var items []ChatItem
	add := func(id, kind, role, text, name, call, diff string, imgs []ChatImage) {
		if text == "" && diff == "" && len(imgs) == 0 && kind != "result" {
			return
		}
		limit := chatFieldRunes
		if kind == "message" && role == "user" {
			limit = 256 << 10
		}
		sameDiff := diff != "" && diff == text
		item := ChatItem{ID: id, Type: kind, Role: role, Name: name, Call: call, At: recordAt, Images: imgs}
		if !paged && kind == "tool" && IsUserNoticeToolName(name) {
			cleaned := model.Clean(text)
			if len(cleaned) <= limit || utf8.RuneCountInString(cleaned) <= limit {
				text = cleaned
			} else {
				item.recordCut("text")
				if clipped, ok := clipUserNoticeJSON(name, text, limit); ok {
					text = clipped
				} else {
					text = model.ClipMasked(cleaned, limit)
				}
			}
		} else if kind == "tool" || kind == "result" {
			text = item.toolField("text", text, paged)
		} else {
			var spans [][2]int
			if source != nil && kind == "message" {
				spans = source(len(items), text)
			}
			var mapped [][2]int
			text, mapped = model.CleanWithSpans(text, spans)
			text, mapped = model.ClipMaskedWithSpans(text, limit, mapped)
			copy(spans, mapped)
		}
		item.Text = text
		if sameDiff {
			item.Diff = text
			if item.Truncated {
				item.recordCut("diff")
			}
		} else if diff != "" {
			item.Diff = item.toolField("diff", diff, paged)
		}
		if kind == "tool" || kind == "message" {
			item.Cwd = recordCwd
		}
		items = append(items, item)
	}
	user := func(id, text string, imgs []ChatImage) {
		if isHarnessInjectedUserText(text) {
			return
		}
		if text != "" {
			text = UnwrapPastedContent(text)
		}
		if text == "" && len(imgs) == 0 {
			return
		}
		add(id, "message", "user", text, "", "", "", imgs)
	}
	claudeUser := func(id, text string, imgs []ChatImage) {
		if !isHarnessInjectedUserText(text) {
			if text != "" {
				text = UnwrapPastedContent(text)
			}
			if text == "" && len(imgs) == 0 {
				return
			}
			add(id, "message", "user", text, "", "", "", imgs)
			return
		}
		if name, body, failed, ok := claudeLocalCommandEvent(text); ok {
			before := len(items)
			add(id, "event", "system", body, name, "", "", nil)
			if failed && len(items) > before {
				items[len(items)-1].Failed = true
			}
		}
	}
	switch engine {
	case "claude":
		if o["isSidechain"] == true || o["isCompactSummary"] == true {
			return nil
		}
		role := str(o["type"])
		if (role == "user" && ClaudePeerOrigin(o)) || ClaudeAttachmentPeerOrigin(o) {
			d := claudePersonaDelivery(o)
			id := d.displayID(o)
			if d.relay {
				add(id, "event", "system", d.text, PersonaRelay, "", "", nil)
			} else if d.text != "" {
				add(id, "message", "user", d.text, "", "", "", nil)
				items[0].PersonaStop = d.stop
				items[0].PeerDelivery = peerDeliveryID(d.msgID)
			}
			return items
		}
		if role == "attachment" {
			id := claudePromptID(o)
			if !claudeHumanQueued(o) {
				return nil
			}
			prompt := nested(o, "attachment", "prompt")
			if s, ok := prompt.(string); ok {
				user(id, s, nil)
			}
			for i, raw := range arr(prompt) {
				b := obj(raw)
				bid := fmt.Sprintf("%s:%d", id, i)
				switch str(b["type"]) {
				case "text":
					user(bid, str(b["text"]), nil)
				case "image":
					if img, ok := claudeBase64ChatImage(b, 0); ok {
						add(bid, "message", "user", "", "", "", "", []ChatImage{img})
					}
				}
			}
			return items
		}
		if role == "system" {
			if o["isMeta"] == true {
				return nil
			}
			id := str(o["uuid"])
			switch str(o["subtype"]) {
			case "compact_boundary":
				cm := obj(o["compactMetadata"])
				label := "已压缩上下文"
				switch str(cm["trigger"]) {
				case "manual":
					label = "已手动压缩上下文"
				case "auto":
					label = "已自动压缩上下文"
				}
				if pre, ok := cm["preTokens"].(float64); ok && int(pre) > 0 {
					label += " · 压缩前 " + formatCompactPreTokens(int(pre))
				}
				add(id, "event", "system", label, "compact", "", "", nil)
			case "local_command":
				if name, body, failed, ok := claudeLocalCommandOutputEvent(str(o["content"])); ok {
					before := len(items)
					add(id, "event", "system", body, name, "", "", nil)
					if failed && len(items) > before {
						items[len(items)-1].Failed = true
					}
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
		if o["isMeta"] == true {
			return nil
		}
		m := obj(o["message"])
		id := firstNonEmpty(str(o["uuid"]), str(m["id"]))
		if s, ok := m["content"].(string); ok {
			if role == "user" {
				claudeUser(id, s, nil)
			} else {
				add(id, "message", role, s, "", "", "", nil)
			}
		}
		blocks := arr(m["content"])
		for i, raw := range blocks {
			b := obj(raw)
			bid := fmt.Sprintf("%s:%d", id, i)
			switch str(b["type"]) {
			case "text":
				if role == "user" {
					claudeUser(bid, str(b["text"]), nil)
				} else {
					add(bid, "message", role, str(b["text"]), "", "", "", nil)
				}
			case "image":
				if role == "user" {
					if img, ok := claudeBase64ChatImage(b, 0); ok {
						add(bid, "message", "user", "", "", "", "", []ChatImage{img})
					}
				}
			case "thinking":
				add(bid, "thinking", "assistant", str(b["thinking"]), "", "", "", nil)
			case "tool_use":
				name, in := str(b["name"]), obj(b["input"])
				text, _ := json.MarshalIndent(in, "", "  ")
				add(bid, "tool", "assistant", string(text), name, str(b["id"]), chatEditDiff(name, in), nil)
			case "tool_result":
				imgs := claudeToolResultChatImages(b["content"])
				add(bid, "result", "tool", resultText(b["content"]), "工具结果", str(b["tool_use_id"]), "", imgs)
				last := &items[len(items)-1]
				last.claudeReceipt(o, b, len(blocks), paged)
			}
		}
	case "codex":
		p := obj(o["payload"])
		recordCwd = chatCWD(p)
		if str(o["type"]) == "response_item" {
			if isCodexCompactionOutput(o) {
				return nil
			}
			id := str(p["id"])
			switch str(p["type"]) {
			case "message":
				role := str(p["role"])
				if role != "user" && role != "assistant" {
					return nil
				}
				var text string
				if role == "user" {
					m := CodexUserContent(p["content"])
					if m.Text == "" && !m.hasImage {
						return nil
					}
					text = m.Text
				} else {
					text = MessageText(p["content"])
				}
				var imgs []ChatImage
				for _, c := range arr(p["content"]) {
					b := obj(c)
					switch str(b["type"]) {
					case "input_image", "local_image":
						if img, ok := codexBlockChatImage(b, len(imgs), false); ok {
							imgs = append(imgs, img)
						}
					}
				}
				if role == "assistant" && len(imgs) == 0 && !visibleCodexText(text) {
					return nil
				}
				add(id, "message", role, text, "", "", "", imgs)
				if phase := str(p["phase"]); role == "assistant" && len(items) != 0 && (phase == "commentary" || phase == "final_answer") {
					items[0].Phase = phase
				}
			case "reasoning":
				var parts []string
				for _, c := range arr(p["summary"]) {
					if text := str(obj(c)["text"]); strings.TrimSpace(text) != "" {
						parts = append(parts, text)
					}
				}
				add(id, "thinking", "assistant", strings.Join(parts, "\n\n"), "", "", "", nil)
			case "function_call", "custom_tool_call":
				name, args := str(p["name"]), firstNonEmpty(str(p["arguments"]), str(p["input"]))
				if namespace := str(p["namespace"]); namespace != "" && !strings.Contains(name, ".") {
					name = namespace + "." + name
				}
				diff := ""
				patch := name == "apply_patch" || name == "functions.apply_patch"
				if patch {
					diff = args
					if strings.HasPrefix(strings.TrimSpace(args), "{") {
						in := codexCallResultObject(args)
						diff = firstNonEmpty(str(in["patch"]), str(in["input"]))
					}
				}
				add(id, "tool", "assistant", args, name, str(p["call_id"]), diff, nil)
				// A completed request is not a receipt for the edit.
				if patch && len(items) != 0 && chatToolStatus(p) == model.Failed {
					items[0].Completed, items[0].Failed = true, true
				}
			case "function_call_output", "custom_tool_call_output":
				text := resultText(p["output"])
				var output string
				var failed bool
				var exit *int
				var imgs []ChatImage
				out := obj(p["output"])
				if out != nil {
					var known bool
					output, failed, exit, known = chatObjectOutcome(out)
					if !known {
						raw, _ := json.Marshal(out)
						text = string(raw)
					}
					if content, ok := out["content"].([]any); ok {
						imgs = codexOutputChatImages(content)
					}
				} else if list, ok := p["output"].([]any); ok {
					imgs = codexOutputChatImages(list)
				}
				if !failed {
					switch codexChatResultStatus(p, out, text) {
					case model.Failed:
						failed = true
					case model.Pending:
						return nil // A result would close a running call.
					}
				}
				add(id, "result", "tool", text, "工具结果", str(p["call_id"]), "", imgs)
				last := &items[len(items)-1]
				last.Output = last.toolField("output", output, paged)
				last.Failed, last.Exit = failed, exit
			}
		} else if str(o["type"]) == "event_msg" {
			switch str(p["type"]) {
			case "item_completed":
				it := obj(p["item"])
				switch str(it["type"]) {
				case "CommandExecution":
					raw, _ := json.Marshal(map[string]any{"cmd": commandText(it["command"])})
					add(str(it["id"]), "tool", "assistant", string(raw), "exec_command", str(it["id"]), "", nil)
					last := &items[len(items)-1]
					last.Completed = true
					last.Output = last.toolField("output", str(it["aggregated_output"]), paged)
					last.Failed = str(it["status"]) == "failed"
					if code, ok := it["exit_code"].(float64); ok {
						n := int(code)
						last.Exit, last.Failed = &n, last.Failed || n != 0
					}
				case "FileChange":
					// json.Marshal keeps changes deterministic across repeated page reads.
					raw, _ := json.Marshal(it["changes"])
					add(str(it["id"]), "tool", "assistant", string(raw), "文件改动", str(it["id"]), codexChatDiff(obj(it["changes"])), nil)
					last := &items[len(items)-1]
					status := chatToolStatus(it)
					last.Completed, last.Failed = status.Ended(), status == model.Failed
				case "ContextCompaction":
					add(str(it["id"]), "event", "system", "已压缩上下文", "compact", "", "", nil)
				}
			case "context_compacted":
				add(str(p["id"]), "event", "system", "已压缩上下文", "compact", "", "", nil)
			}
		}
	}
	return items
}

// Older receipts omit status. Explicit failures take precedence over completion.
func chatToolStatus(o object) model.Status {
	if _, bad := codexResultError(o); bad || o["success"] == false || o["is_error"] == true || o["isError"] == true {
		return model.Failed
	}
	switch o["status"] {
	case nil, "", "completed", "success":
		return model.Complete
	case "failed", "error", "declined", "rejected", "denied", "cancelled", "canceled":
		return model.Failed
	case "pending", "running", "in_progress":
		return model.Pending
	}
	return model.Unknown
}

func codexChatResultStatus(p, out object, text string) model.Status {
	status := chatToolStatus(p)
	if status == model.Failed {
		return status
	}
	if out != nil {
		if s := chatToolStatus(out); s == model.Failed || s == model.Pending && p["type"] == "custom_tool_call_output" {
			return s
		}
		return status
	}
	if p["type"] != "custom_tool_call_output" {
		return status
	}
	// Only inspect a native custom tool's first line, never script output.
	line, _, _ := strings.Cut(text, "\n")
	line = strings.TrimSuffix(line, "\r")
	if line == "Script failed" || line == "patch rejected by user" ||
		strings.HasPrefix(line, "apply_patch rejected:") || strings.HasPrefix(line, "apply_patch verification failed:") {
		return model.Failed
	}
	if strings.HasPrefix(line, string(scriptRunning)) {
		return model.Pending
	}
	return status
}

// formatCompactPreTokens formats pre-compaction token counts concisely in
// Argo's Chinese magnitude units (e.g. "68.7 万", "10 万", "1 亿") for counts
// >= 10000, and "<N> tokens" below 10000.
func formatCompactPreTokens(n int) string {
	if n < 10000 {
		return strconv.Itoa(n) + " tokens"
	}
	if n < 100000000 {
		wan := strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e4), ".0")
		if wan != "10000" {
			return wan + " 万"
		}
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e8), ".0") + " 亿"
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

func claudeReceipt(record object) object {
	if result := obj(record["toolUseResult"]); result != nil {
		return result
	}
	return obj(record["tool_use_result"])
}

// A block owns its is_error. A record-level receipt can only describe
// a single result and any explicit tool ID must agree with that block.
func matchClaudeReceipt(role string, blocks int, id string, blockError any, recordError bool, result object) (object, model.Status) {
	if role != "user" || blocks != 1 || strings.TrimSpace(id) == "" {
		result, recordError = nil, false
	}
	for _, key := range []string{"tool_use_id", "toolUseId"} {
		if actual, ok := result[key]; ok && actual != id {
			result = nil
		}
	}
	if blockError == true || recordError {
		return result, model.Failed
	}
	if result == nil || blockError != nil && blockError != false {
		return nil, model.Unknown
	}
	return result, chatToolStatus(result)
}

// Only a matching successful receipt supplies the applied hunks.
func (item *ChatItem) claudeReceipt(record, block object, blocks int, paged bool) {
	if str(record["parent_tool_use_id"]) != "" {
		item.Failed = block["is_error"] == true
		return
	}
	result, status := matchClaudeReceipt(str(record["type"]), blocks, item.Call, block["is_error"], record["is_error"] == true, claudeReceipt(record))
	item.Failed = status == model.Failed
	if result == nil {
		return
	}
	if id := firstNonEmpty(str(result["agentId"]), str(result["agent_id"])); id != "" {
		if len(id) <= 256 {
			item.ChildID = id
			item.ChildStatus = claudeSubagentResultStatus(str(result["status"]), item.Failed)
		}
		return
	}
	if status == model.Complete && result["structuredPatch"] != nil && (result["success"] == nil || result["success"] == true) {
		item.Diff = item.toolField("diff", claudePatchDiff(result), paged)
	}
}

func patchInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		if n == float64(int(n)) {
			return int(n)
		}
	}
	return -1
}

func claudePatchDiff(result object) string {
	hunks := arr(result["structuredPatch"])
	path := strings.TrimPrefix(str(result["filePath"]), "/")
	if len(hunks) == 0 || strings.TrimSpace(path) == "" || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return ""
	}
	from := "a/" + path
	if result["type"] == "create" {
		from = "/dev/null"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ b/%s\n", from, path)
	for _, raw := range hunks {
		h := obj(raw)
		oldStart, oldLines := patchInt(h["oldStart"]), patchInt(h["oldLines"])
		newStart, newLines := patchInt(h["newStart"]), patchInt(h["newLines"])
		if min(oldStart, oldLines, newStart, newLines) < 0 || result["type"] == "create" && oldLines != 0 {
			return ""
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", oldStart, oldLines, newStart, newLines)
		changed := false
		for _, rawLine := range arr(h["lines"]) {
			line, ok := rawLine.(string)
			if !ok || strings.ContainsRune(line, '\n') {
				return ""
			}
			if line == "" {
				line = " " // an empty context line still consumes both counts
			}
			switch line[0] {
			case ' ':
				oldLines--
				newLines--
			case '-':
				oldLines--
				changed = true
			case '+':
				newLines--
				changed = true
			default:
				if line != `\ No newline at end of file` {
					return ""
				}
			}
			out.WriteString(line)
			out.WriteByte('\n')
		}
		if !changed || oldLines != 0 || newLines != 0 {
			return ""
		}
	}
	return out.String()
}

func chatEditDiff(name string, in object) string {
	path := firstNonEmpty(str(in["file_path"]), str(in["path"]))
	var edits []any
	switch name {
	case "Edit":
		edits = []any{in}
	case "Write":
		return "--- /dev/null\n+++ b/" + path + "\n" + chatDiffLines("+", str(in["content"]))
	case "MultiEdit":
		edits = arr(in["edits"])
	default:
		return ""
	}
	header := "--- a/" + path + "\n+++ b/" + path + "\n"
	var out strings.Builder
	for _, edit := range edits {
		e := obj(edit)
		if e == nil {
			return "" // The original tool arguments remain visible.
		}
		out.WriteString(header)
		out.WriteString(chatDiffLines("-", str(e["old_string"])))
		out.WriteString(chatDiffLines("+", str(e["new_string"])))
	}
	return out.String()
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
