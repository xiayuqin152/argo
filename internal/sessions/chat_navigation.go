package sessions

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

const (
	maxChatUserTurns     = 200
	maxChatUserTurnRunes = 12000 // matches model.maxEntryText
	maxChatAnswerRunes   = 220
	userTurnsScanBudget  = 256 << 20
)

// ChatUserTurn is one deduplicated real user prompt from a native transcript,
// in chronological (oldest-first) order, merging multi-block user records into
// a single turn entry whose ID matches ChatWindow/projectChat.
type ChatUserTurn struct {
	ID       string `json:"id"`
	NativeID string `json:"nativeId"`
	Offset   int64  `json:"offset"`
	Text     string `json:"text"`
	Answer   string `json:"answer,omitempty"`
	At       string `json:"at,omitempty"`
	By       string `json:"by,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Error    string `json:"error,omitempty"`
}

// ReadChatUserTurns returns up to the latest 200 deduplicated real user turns
// from path (oldest first), along with the complete-record transcript size.
// Multi-block user records at the same offset are merged into one turn entry,
// text is clipped at 12000 runes (never 160-rune navigation truncation),
// image-only user records are retained with a placeholder label, and each turn
// carries a plain-text excerpt of the turn's final assistant text reply when
// present.
func ReadChatUserTurns(ctx context.Context, engine, path string) ([]ChatUserTurn, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	f, size, err := openTranscript(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if size == 0 {
		return []ChatUserTurn{}, 0, nil
	}

	var rev []ChatUserTurn
	seenIdx := map[string]int{}
	pendingAnswer := ""
	end := size
	pos := size
	stopped := false

	buf := make([]byte, min(pos, pageChunk))
	var chunkLo int64
	var fullChunk []byte

	processRecord := func(start int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := end - start
		if n <= 0 {
			end = start
			return nil
		}
		var line []byte
		var wantUser, wantAssistant bool
		if start >= chunkLo && end <= chunkLo+int64(len(fullChunk)) {
			slice := fullChunk[start-chunkLo : end-chunkLo]
			if slice[len(slice)-1] != '\n' {
				return io.ErrUnexpectedEOF
			}
			head := slice[:min(len(slice), pageHead)]
			wantUser = navRecordWanted(engine, "user", head)
			wantAssistant = pendingAnswer == "" && navRecordWanted(engine, "assistant", head)
			if !wantUser && !wantAssistant {
				end = start
				return nil
			}
			if n > maxRecord {
				if !wantUser || n > maxChatImageRecord || !hasEmbeddedImageMarker(slice) {
					end = start
					return nil
				}
				wantAssistant = false
			}
			line = slice
		} else {
			var headBuf [pageHead]byte
			head := headBuf[:min(n, pageHead)]
			read, err := f.ReadAt(head, start)
			if err != nil {
				return err
			}
			head = head[:read]
			wantUser = navRecordWanted(engine, "user", head)
			wantAssistant = pendingAnswer == "" && navRecordWanted(engine, "assistant", head)
			if !wantUser && !wantAssistant {
				end = start
				return nil
			}
			if n > maxRecord {
				if !wantUser || n > maxChatImageRecord {
					end = start
					return nil
				}
				hasImg, err := fileHasEmbeddedImageMarker(f, start, end, head)
				if err != nil {
					return err
				}
				if !hasImg {
					end = start
					return nil
				}
				wantAssistant = false
			}
			line = make([]byte, n)
			copy(line, head)
			if int64(len(head)) < n {
				if _, err := f.ReadAt(line[len(head):], start+int64(len(head))); err != nil {
					return err
				}
			}
			if line[len(line)-1] != '\n' {
				return io.ErrUnexpectedEOF
			}
		}

		end = start
		if wantUser {
			var items []providers.ChatItem
			switch engine {
			case "claude":
				items = decodeUserTurnClaude(line)
				if len(items) == 1 && items[0].PersonaStop {
					// Keep the Stop acknowledgement separate from the preceding answer.
					pendingAnswer = ""
					return nil
				}
			case "codex":
				items = decodeUserTurnCodex(line)
			}
			if turn, ok := decodeUserTurnRecord(items, start, line); ok {
				base := ""
				if !strings.HasPrefix(turn.ID, "record:") {
					base = turn.NativeID
				}
				if base != "" {
					if idx, dup := seenIdx[base]; dup {
						// Earlier record wins on duplicate native ID (matches Page.dedupChatUserPrompts).
						// Preserve the later duplicate's captured final answer; only consume
						// pendingAnswer when the later duplicate had no reply after it.
						if rev[idx].Answer != "" {
							turn.Answer = rev[idx].Answer
						} else if pendingAnswer != "" {
							turn.Answer = pendingAnswer
							pendingAnswer = ""
						}
						rev[idx] = turn
						return nil
					}
				}
				if len(rev) >= maxChatUserTurns {
					stopped = true
					return nil
				}
				turn.Answer = pendingAnswer
				pendingAnswer = ""
				if base != "" {
					seenIdx[base] = len(rev)
				}
				rev = append(rev, turn)
				return nil
			}
		}
		if wantAssistant {
			if ans, ok := decodeAssistantAnswerRecord(engine, line); ok {
				pendingAnswer = ans
			}
		}
		return nil
	}

	for end > 0 && !stopped && size-end < userTurnsScanBudget {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		n := int64(len(buf))
		if remaining := userTurnsScanBudget - (size - pos) + 1; remaining > 0 {
			if pos == size {
				remaining++
			}
			n = min(n, remaining)
		}
		lo := max(pos-n, 0)
		fullChunk = buf[:pos-lo]
		read, err := f.ReadAt(fullChunk, lo)
		if err != nil {
			return nil, 0, err
		}
		fullChunk = fullChunk[:read]
		chunkLo = lo
		search := fullChunk
		if pos == size && len(search) > 0 {
			search = search[:len(search)-1]
		}
		pos = lo
		for !stopped && size-end < userTurnsScanBudget {
			i := bytes.LastIndexByte(search, '\n')
			if i < 0 {
				break
			}
			if err := processRecord(lo + int64(i) + 1); err != nil {
				return nil, 0, err
			}
			search = search[:i]
		}
		if lo == 0 && !stopped && size-end < userTurnsScanBudget {
			if err := processRecord(0); err != nil {
				return nil, 0, err
			}
		}
	}

	if len(rev) == 0 {
		return []ChatUserTurn{}, size, nil
	}
	slices.SortFunc(rev, func(a, b ChatUserTurn) int {
		return cmp.Compare(a.Offset, b.Offset)
	})
	return rev, size, nil
}

type navClaudeUserBlock struct {
	Type   string          `json:"type"`
	Text   string          `json:"text"`
	Source json.RawMessage `json:"source"`
}

type navCodexUserLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Metadata  struct {
		CompactionOutput bool `json:"compaction_output"`
	} `json:"metadata"`
	Payload struct {
		Type    string            `json:"type"`
		ID      string            `json:"id"`
		Role    string            `json:"role"`
		CWD     string            `json:"cwd"`
		Content []json.RawMessage `json:"content"`
	} `json:"payload"`
}

func decodeUserTurnRecord(rawItems []providers.ChatItem, start int64, line []byte) (ChatUserTurn, bool) {
	var items []providers.ChatItem
	for _, it := range rawItems {
		if it.Type != "message" || it.Role != "user" {
			continue
		}
		if it.ID == "" || strings.HasPrefix(it.ID, ":") {
			it.ID = fmt.Sprintf("record:%d:%s", start, it.ID)
		}
		it.Offset = start
		items = append(items, it)
	}
	if len(items) == 0 {
		return ChatUserTurn{}, false
	}
	if int64(len(line)) > maxRecord && !chatRecordHasImage(items) {
		return ChatUserTurn{}, false
	}

	var (
		primary     providers.ChatItem
		hasTextID   bool
		hasImageID  bool
		texts       []string
		imageCount  int
		at          string
	)
	for _, it := range items {
		if at == "" && it.At != "" {
			at = it.At
		}
		if it.Text != "" {
			texts = append(texts, it.Text)
			if !hasTextID {
				primary = it
				hasTextID = true
			}
		}
		if len(it.Images) > 0 {
			imageCount += len(it.Images)
			if !hasTextID && !hasImageID {
				primary = it
				hasImageID = true
			}
		}
	}
	var text string
	switch {
	case len(texts) > 0:
		text = model.ClipMasked(strings.Join(texts, "\n"), maxChatUserTurnRunes)
	case imageCount == 1:
		text = "[图片]"
	case imageCount > 1:
		text = fmt.Sprintf("[%d 张图片]", imageCount)
	default:
		return ChatUserTurn{}, false
	}
	nativeID := chatUserPromptBaseID(primary)
	if nativeID == "" {
		nativeID = primary.ID
	}
	return ChatUserTurn{
		ID:       primary.ID,
		NativeID: nativeID,
		Offset:   start,
		Text:     text,
		At:       at,
	}, true
}

func decodeUserTurnClaude(line []byte) []providers.ChatItem {
	var r navClaudeLine
	if json.Unmarshal(line, &r) != nil {
		return nil
	}
	if r.IsSidechain || r.IsCompactSummary {
		return nil
	}
	if r.Type == "attachment" {
		return navMessageItems("claude", line)
	}
	if r.Type != "user" {
		return nil
	}
	if r.Origin.Kind == "task-notification" && r.PromptSource == "system" && r.TurnOrigin == "task_notification" {
		return nil
	}
	if r.Origin.Kind == "peer" {
		return navMessageItems("claude", line)
	}
	if r.IsMeta {
		return nil
	}
	raw := bytes.TrimSpace(r.Message.Content)
	if len(raw) == 0 {
		return nil
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil || s == "" {
			return nil
		}
		return navClaudeUserItems(&r, s)
	case '[':
		if !bytes.Contains(raw, navTextNeedle) && !bytes.Contains(raw, navUnicodeTextNeedle) &&
			!bytes.Contains(raw, navImageNeedle) && !bytes.Contains(raw, navUnicodeImageNeedle) {
			return nil
		}
		var blocks []navClaudeUserBlock
		if json.Unmarshal(raw, &blocks) != nil || len(blocks) == 0 {
			return nil
		}
		// Pass 1: evaluate text blocks at their original block indices i so
		// normal <=maxRecord turns with surviving user text skip image decoding.
		hasText := false
		hasImage := false
		textSlice := make([]any, len(blocks))
		for i, b := range blocks {
			switch b.Type {
			case "text":
				if b.Text != "" {
					textSlice[i] = map[string]any{"type": "text", "text": b.Text}
					hasText = true
				}
			case "image":
				if len(b.Source) > 0 {
					hasImage = true
				}
			}
		}
		if !hasText && !hasImage {
			return nil
		}
		var textItems []providers.ChatItem
		hasSurvivingText := false
		if hasText {
			textItems = navClaudeUserItems(&r, textSlice)
			for _, it := range textItems {
				if it.Type == "message" && it.Role == "user" && it.Text != "" {
					hasSurvivingText = true
					break
				}
			}
		}
		if hasSurvivingText {
			if int64(len(line)) <= maxRecord {
				return textItems
			}
			// Records > maxRecord are only admitted when they contain at least one
			// valid raster image; inspect images lazily until the first valid one.
			if !hasImage {
				return nil
			}
			for i, b := range blocks {
				if b.Type != "image" || len(b.Source) == 0 {
					continue
				}
				var src map[string]any
				if json.Unmarshal(b.Source, &src) != nil {
					continue
				}
				imgSlice := make([]any, len(blocks))
				imgSlice[i] = map[string]any{"type": "image", "source": src}
				if imgItems := navClaudeUserItems(&r, imgSlice); chatRecordHasImage(imgItems) {
					return append(textItems, imgItems...)
				}
			}
			return nil
		}
		if !hasImage {
			return nil
		}
		// Pass 2: no surviving text; inspect all image blocks at original indices
		// so image-only turns compute exact image counts and primary block IDs.
		imgSlice := make([]any, len(blocks))
		for i, b := range blocks {
			if b.Type == "image" && len(b.Source) > 0 {
				var src map[string]any
				if json.Unmarshal(b.Source, &src) == nil {
					imgSlice[i] = map[string]any{"type": "image", "source": src}
				}
			}
		}
		return navClaudeUserItems(&r, imgSlice)
	}
	return nil
}

func decodeUserTurnCodex(line []byte) []providers.ChatItem {
	var r navCodexUserLine
	if json.Unmarshal(line, &r) != nil {
		return nil
	}
	if r.Type != "response_item" || r.Metadata.CompactionOutput || r.Payload.Type != "message" || r.Payload.Role != "user" {
		return nil
	}
	if len(r.Payload.Content) == 0 {
		return nil
	}
	content := make([]any, 0, len(r.Payload.Content))
	for _, raw := range r.Payload.Content {
		var blk map[string]any
		if json.Unmarshal(raw, &blk) != nil {
			continue
		}
		switch t, _ := blk["type"].(string); t {
		case "input_text", "output_text", "input_image", "local_image":
			content = append(content, blk)
		}
	}
	if len(content) == 0 {
		return nil
	}
	tiny := map[string]any{
		"type":      "response_item",
		"timestamp": r.Timestamp,
		"payload": map[string]any{
			"type":    "message",
			"id":      r.Payload.ID,
			"role":    "user",
			"cwd":     r.Payload.CWD,
			"content": content,
		},
	}
	return filterNavMessages(providers.ChatRecord("codex", tiny))
}

func decodeAssistantAnswerRecord(engine string, line []byte) (string, bool) {
	var raw string
	switch engine {
	case "claude":
		raw = decodeAssistantAnswerClaude(line)
	case "codex":
		raw = decodeAssistantAnswerCodex(line)
	default:
		return "", false
	}
	if raw == "" {
		return "", false
	}
	excerpt := chatAnswerExcerpt(raw, maxChatAnswerRunes)
	if excerpt == "" {
		return "", false
	}
	return excerpt, true
}

func decodeAssistantAnswerClaude(line []byte) string {
	var r navClaudeLine
	if json.Unmarshal(line, &r) != nil {
		return ""
	}
	if r.IsSidechain || r.IsCompactSummary || r.IsMeta || r.Type != "assistant" {
		return ""
	}
	raw := bytes.TrimSpace(r.Message.Content)
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return ""
		}
		return s
	case '[':
		if !bytes.Contains(raw, navTextNeedle) && !bytes.Contains(raw, navUnicodeTextNeedle) {
			return ""
		}
		var blocks []navClaudeBlock
		if json.Unmarshal(raw, &blocks) != nil || len(blocks) == 0 {
			return ""
		}
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		switch len(parts) {
		case 0:
			return ""
		case 1:
			return parts[0]
		default:
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func navCodexToolName(name, namespace string) string {
	if namespace != "" && !strings.Contains(name, ".") {
		return namespace + "." + name
	}
	return name
}

func decodeAssistantAnswerCodex(line []byte) string {
	var r navCodexLine
	if json.Unmarshal(line, &r) != nil {
		return ""
	}
	if r.Type != "response_item" || r.Metadata.CompactionOutput {
		return ""
	}
	switch r.Payload.Type {
	case "message":
		if r.Payload.Role != "assistant" {
			return ""
		}
		var texts []string
		for _, c := range r.Payload.Content {
			if (c.Type == "input_text" || c.Type == "output_text") && strings.TrimSpace(c.Text) != "" {
				texts = append(texts, c.Text)
			}
		}
		switch len(texts) {
		case 0:
			return ""
		case 1:
			return texts[0]
		default:
			return strings.Join(texts, "\n")
		}
	case "function_call", "custom_tool_call":
		name := navCodexToolName(r.Payload.Name, r.Payload.Namespace)
		args := r.Payload.Arguments
		if args == "" {
			args = r.Payload.Input
		}
		if msg, ok := providers.UserNoticeMessage(name, args); ok {
			return msg
		}
	}
	return ""
}

var (
	mdHTMLCommentRe      = regexp.MustCompile(`(?s)<!--.*?-->`)
	mdImageLinkRe        = regexp.MustCompile(`!\[((?:\\.|[^\[\]\\\r\n])*)\]\([ \t]*(?:<[^>\r\n]*>|(?:[^\s()\r\n]|\([^\s()\r\n]*\))*)(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?[ \t]*\)`)
	mdInlineLinkRe       = regexp.MustCompile(`\[((?:\\.|[^\[\]\\\r\n])*)\]\([ \t]*(?:<[^>\r\n]*>|(?:[^\s()\r\n]|\([^\s()\r\n]*\))*)(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?[ \t]*\)`)
	mdInlineMarkReplacer = strings.NewReplacer("*", "", "`", "")
)

// chatAnswerExcerpt produces a bounded, single-spaced plain-text excerpt of an
// assistant reply with common Markdown syntax stripped.
func chatAnswerExcerpt(raw string, maxRunes int) string {
	if maxRunes <= 0 || raw == "" {
		return ""
	}
	s := model.Clean(raw)
	if strings.TrimSpace(s) == "" {
		return ""
	}
	if strings.Contains(s, "<!--") {
		s = mdHTMLCommentRe.ReplaceAllString(s, " ")
	}
	if strings.ContainsRune(s, '\r') {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	if strings.ContainsRune(s, '[') {
		if strings.Contains(s, "![") {
			s = mdImageLinkRe.ReplaceAllString(s, "$1")
		}
		s = mdInlineLinkRe.ReplaceAllString(s, "$1")
	}

	lineBudget := max(maxRunes*32, 16384)
	var b strings.Builder
	rest := s
	for len(rest) > 0 {
		var line string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = ""
		}
		line = strings.TrimSpace(line)
		for line != "" {
			prev := line
			for strings.HasPrefix(line, ">") {
				line = strings.TrimLeft(line[1:], " \t")
			}
			if line == "" || isMarkdownFenceLine(line) || isMarkdownHorizRule(line) || isMarkdownTableSep(line) {
				line = ""
				break
			}
			line = stripMarkdownBullet(line)
			line = stripMarkdownHeading(line)
			line = strings.TrimSpace(line)
			if line == prev {
				break
			}
		}
		if line == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		if len(line) > lineBudget*4 {
			cut := lineBudget * 4
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = line[:cut]
		}
		b.WriteString(line)
		if b.Len() >= lineBudget {
			break
		}
	}
	out := b.String()
	if out == "" {
		return ""
	}
	if strings.ContainsAny(out, "*`") {
		out = mdInlineMarkReplacer.Replace(out)
	}
	out = strings.Join(strings.Fields(out), " ")
	if out == "" {
		return ""
	}
	clipped := model.ClipMasked(out, maxRunes)
	if strings.HasSuffix(clipped, " …") {
		clipped = strings.TrimRight(strings.TrimSuffix(clipped, "…"), " ") + "…"
	}
	return clipped
}

func isMarkdownFenceLine(line string) bool {
	if strings.HasPrefix(line, "```") {
		rest := strings.TrimLeft(line, "`")
		return !strings.ContainsRune(rest, '`')
	}
	if strings.HasPrefix(line, "~~~") {
		rest := strings.TrimLeft(line, "~")
		return !strings.ContainsRune(rest, '~')
	}
	return false
}

func isMarkdownHorizRule(line string) bool {
	var ch byte
	count := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == ' ' || c == '\t' {
			continue
		}
		if c != '-' && c != '*' && c != '_' {
			return false
		}
		if ch == 0 {
			ch = c
		} else if ch != c {
			return false
		}
		count++
	}
	return count >= 3
}

func isMarkdownTableSep(line string) bool {
	if !strings.ContainsRune(line, '|') || !strings.ContainsRune(line, '-') {
		return false
	}
	dashes := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '|', ':', ' ', '\t':
		case '-':
			dashes++
		default:
			return false
		}
	}
	return dashes >= 3
}

func stripMarkdownHeading(line string) string {
	n := 0
	for n < len(line) && n < 6 && line[n] == '#' {
		n++
	}
	if n == 0 {
		return line
	}
	if n == len(line) {
		return ""
	}
	if line[n] == ' ' || line[n] == '\t' {
		return strings.TrimLeft(line[n+1:], " \t")
	}
	return line
}

func stripMarkdownBullet(line string) string {
	if len(line) >= 2 && (line[0] == '-' || line[0] == '*' || line[0] == '+') && (line[1] == ' ' || line[1] == '\t') {
		rest := strings.TrimLeft(line[2:], " \t")
		if len(rest) >= 4 && rest[0] == '[' && (rest[1] == ' ' || rest[1] == 'x' || rest[1] == 'X') && rest[2] == ']' && (rest[3] == ' ' || rest[3] == '\t') {
			return strings.TrimLeft(rest[4:], " \t")
		}
		return rest
	}
	return line
}

// ReadChatNavigation scans through ordinary chat pages until it finds messages
// or exhausts the same byte budget. It retains only the matching page's items.
func ReadChatNavigation(ctx context.Context, engine, path string, at int64, forward bool, query, role string) (Page, []providers.ChatItem, error) {
	return readChatNavigation(ctx, engine, path, at, forward, query, role, pageScanBytes)
}

func readChatNavigation(ctx context.Context, engine, path string, at int64, forward bool, query, role string, budget int64) (Page, []providers.ChatItem, error) {
	if err := ctx.Err(); err != nil {
		return Page{}, nil, err
	}
	f, size, err := openTranscript(path)
	if err != nil {
		return Page{}, nil, err
	}
	defer f.Close()
	if !forward && at == 0 {
		at = size
	}
	if err := checkCursor(f, at, size); err != nil {
		return Page{}, nil, err
	}
	queryLower := strings.ToLower(strings.TrimSpace(query))
	span := Page{Start: at, End: at, Size: size}
	remaining := budget
	var backBuf []byte
	var fwdReader *bufio.Reader
	if forward {
		if at < size {
			if _, err := f.Seek(at, io.SeekStart); err != nil {
				return Page{}, nil, err
			}
			fwdReader = bufio.NewReaderSize(f, int(min(size-at, pageChunk)))
		}
	} else if at > 0 {
		backBuf = make([]byte, min(at, pageChunk))
	}
	for {
		page := Page{
			Start:     at,
			End:       at,
			Size:      size,
			chat:      true,
			nav:       true,
			navRole:   role,
			scanLimit: remaining,
		}
		if forward {
			err = readForwardReader(ctx, f, engine, &page, PageMessages, fwdReader)
		} else {
			err = readBackwardBuf(ctx, f, engine, &page, PageMessages, backBuf)
		}
		if err != nil {
			return Page{}, nil, err
		}
		page.dedupChatUserPrompts()
		span.Size = page.Size
		span.Skipped += page.Skipped
		span.SkippedEnd = max(span.SkippedEnd, page.SkippedEnd)
		scanned := page.End - page.Start
		remaining -= scanned
		if forward {
			span.End = page.End
		} else {
			span.Start = page.Start
		}
		items := page.chatNavigationLower(queryLower, role)
		if len(items) > 0 || remaining <= 0 || scanned == 0 || forward && page.End >= page.Size || !forward && page.Start == 0 {
			return span, items, nil
		}
		if forward {
			at = page.End
		} else {
			at = page.Start
		}
	}
}

// Navigation is a projection of one bounded, complete-record chat page. Empty
// results still carry its cursors so callers can continue across tool-only pages.
func (p Page) ChatNavigation(query, role string) []providers.ChatItem {
	return p.chatNavigationLower(strings.ToLower(strings.TrimSpace(query)), role)
}

func (p Page) chatNavigationLower(query, role string) []providers.ChatItem {
	items := []providers.ChatItem{}
	for _, record := range p.Records {
		for _, item := range record.Chat {
			if item.Type == "tool" {
				if role != "" && role != "assistant" {
					continue
				}
				if item.Role != "" && item.Role != "assistant" {
					continue
				}
				msg, ok := providers.UserNoticeMessage(item.Name, item.Text)
				if !ok {
					continue
				}
				text := model.ClipMasked(model.Clean(msg), 65536)
				if strings.TrimSpace(text) == "" {
					continue
				}
				item.Type = "message"
				item.Role = "assistant"
				item.Text = text
				item.Name = ""
				item.Call = ""
				item.Diff = ""
				item.Output = ""
			} else if item.Type != "message" || item.Role != "user" && item.Role != "assistant" || role != "" && item.Role != role {
				continue
			}
			at := 0
			if query != "" {
				lower := strings.ToLower(item.Text)
				byteAt := strings.Index(lower, query)
				if byteAt < 0 {
					continue
				}
				at = utf8.RuneCountInString(lower[:byteAt])
			}
			if at <= 40 && (len(item.Text) <= 160 || utf8.RuneCountInString(item.Text) <= 160) {
				items = append(items, item)
				continue
			}
			text := []rune(item.Text)
			if at > len(text) {
				at = len(text)
			}
			start := max(0, at-40)
			end := min(len(text), start+160)
			item.Text = string(text[start:end])
			if start > 0 {
				item.Text = "…" + item.Text
			}
			if end < len(text) {
				item.Text += "…"
			}
			items = append(items, item)
		}
	}
	return items
}

var (
	navTextNeedle         = []byte(`"text"`)
	navUnicodeTextNeedle  = []byte("\\u0074")
	navImageNeedle        = []byte(`"image"`)
	navUnicodeImageNeedle = []byte("\\u0069")
)

func navRecordWanted(engine, role string, head []byte) bool {
	switch engine {
	case "claude":
		if !providers.ChatRecordWanted("claude", head) {
			return false
		}
		topType, msgRole, sidechain, compactSummary := navClaudeLeading(head)
		if sidechain || compactSummary || string(topType) == "system" {
			return false
		}
		switch role {
		case "user":
			if string(topType) == "assistant" || string(msgRole) == "assistant" {
				return false
			}
		case "assistant":
			if string(topType) == "user" || string(topType) == "attachment" || string(msgRole) == "user" {
				return false
			}
		}
		return true
	case "codex":
		topType, payloadType, payloadRole, payloadName, payloadNS, complete := navCodexLeading(head)
		if len(topType) > 0 && string(topType) != "response_item" {
			return false
		}
		switch string(payloadType) {
		case "":
			return true
		case "message":
			if len(payloadRole) > 0 {
				pr := string(payloadRole)
				if pr != "user" && pr != "assistant" {
					return false
				}
				if role != "" && pr != role {
					return false
				}
			}
			return true
		case "function_call", "custom_tool_call":
			if role == "user" {
				return false
			}
			if len(payloadName) > 0 {
				pn := string(payloadName)
				if pn == "functions.send_message_to_user_async" {
					return true
				}
				if pn == "send_message_to_user_async" {
					pns := string(payloadNS)
					return pns == "" || pns == "functions" || !complete
				}
				return false
			}
			return !complete
		default:
			return false
		}
	}
	return false
}

type navClaudeBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type navClaudeLine struct {
	Type             string          `json:"type"`
	UUID             string          `json:"uuid"`
	Timestamp        string          `json:"timestamp"`
	CWD              string          `json:"cwd"`
	PromptSource     string          `json:"promptSource"`
	TurnOrigin       string          `json:"turnOrigin"`
	IsSidechain      bool            `json:"isSidechain"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	IsMeta           bool            `json:"isMeta"`
	Origin           struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type navCodexLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Metadata  struct {
		CompactionOutput bool `json:"compaction_output"`
	} `json:"metadata"`
	Payload struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Role      string `json:"role"`
		CWD       string `json:"cwd"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Arguments string `json:"arguments"`
		Input     string `json:"input"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"payload"`
}

func decodeNavPageRecord(engine, wantRole string, start int64, line []byte) (PageRecord, bool, error) {
	var items []providers.ChatItem
	switch engine {
	case "claude":
		items = decodeNavClaude(wantRole, line)
	case "codex":
		items = decodeNavCodex(wantRole, line)
	default:
		return PageRecord{}, false, nil
	}
	if len(items) == 0 {
		return PageRecord{}, false, nil
	}
	for i := range items {
		if items[i].ID == "" || strings.HasPrefix(items[i].ID, ":") {
			items[i].ID = fmt.Sprintf("record:%d:%s", start, items[i].ID)
		}
		items[i].Offset = start
	}
	return PageRecord{Offset: start, Chat: items}, true, nil
}

func decodeNavClaude(wantRole string, line []byte) []providers.ChatItem {
	var r navClaudeLine
	if json.Unmarshal(line, &r) != nil {
		return nil
	}
	if r.IsSidechain || r.IsCompactSummary {
		return nil
	}
	if r.Type == "attachment" {
		if wantRole == "assistant" {
			return nil
		}
		return navMessageItems("claude", line)
	}
	if r.Type != "user" && r.Type != "assistant" {
		return nil
	}
	if wantRole != "" && r.Type != wantRole {
		return nil
	}
	if r.Type == "user" && r.Origin.Kind == "task-notification" && r.PromptSource == "system" && r.TurnOrigin == "task_notification" {
		return nil
	}
	if r.Type == "user" && r.Origin.Kind == "peer" {
		return navMessageItems("claude", line)
	}
	if r.IsMeta {
		return nil
	}
	raw := bytes.TrimSpace(r.Message.Content)
	if len(raw) == 0 {
		return nil
	}
	id := r.UUID
	if id == "" {
		id = r.Message.ID
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil || s == "" {
			return nil
		}
		if r.Type == "assistant" {
			return []providers.ChatItem{{
				ID:   id,
				Type: "message",
				Role: "assistant",
				Text: model.ClipMasked(model.Clean(s), 65536),
				At:   r.Timestamp,
				Cwd:  navCleanCWD(r.CWD),
			}}
		}
		return navClaudeUserItems(&r, s)
	case '[':
		if !bytes.Contains(raw, navTextNeedle) && !bytes.Contains(raw, navUnicodeTextNeedle) {
			return nil
		}
		var blocks []navClaudeBlock
		if json.Unmarshal(raw, &blocks) != nil || len(blocks) == 0 {
			return nil
		}
		if r.Type == "assistant" {
			cwd := navCleanCWD(r.CWD)
			var out []providers.ChatItem
			for i, b := range blocks {
				if b.Type != "text" || b.Text == "" {
					continue
				}
				out = append(out, providers.ChatItem{
					ID:   fmt.Sprintf("%s:%d", id, i),
					Type: "message",
					Role: "assistant",
					Text: model.ClipMasked(model.Clean(b.Text), 65536),
					At:   r.Timestamp,
					Cwd:  cwd,
				})
			}
			return out
		}
		hasText := false
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				hasText = true
				break
			}
		}
		if !hasText {
			return nil
		}
		contentSlice := make([]any, len(blocks))
		for i, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				contentSlice[i] = map[string]any{"type": "text", "text": b.Text}
			}
		}
		return navClaudeUserItems(&r, contentSlice)
	}
	return nil
}

func navClaudeUserItems(r *navClaudeLine, content any) []providers.ChatItem {
	tiny := map[string]any{
		"type":      "user",
		"uuid":      r.UUID,
		"timestamp": r.Timestamp,
		"cwd":       r.CWD,
		"message": map[string]any{
			"id":      r.Message.ID,
			"content": content,
		},
	}
	return filterNavMessages(providers.ChatRecord("claude", tiny))
}

func decodeNavCodex(wantRole string, line []byte) []providers.ChatItem {
	var r navCodexLine
	if json.Unmarshal(line, &r) != nil {
		return nil
	}
	if r.Type != "response_item" || r.Metadata.CompactionOutput {
		return nil
	}
	if r.Payload.Type == "function_call" || r.Payload.Type == "custom_tool_call" {
		if wantRole == "user" {
			return nil
		}
		name := navCodexToolName(r.Payload.Name, r.Payload.Namespace)
		args := r.Payload.Arguments
		if args == "" {
			args = r.Payload.Input
		}
		msg, ok := providers.UserNoticeMessage(name, args)
		if !ok {
			return nil
		}
		text := model.ClipMasked(model.Clean(msg), 65536)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []providers.ChatItem{{
			ID:   r.Payload.ID,
			Type: "message",
			Role: "assistant",
			Text: text,
			At:   r.Timestamp,
			Cwd:  navCleanCWD(r.Payload.CWD),
		}}
	}
	if r.Payload.Type != "message" {
		return nil
	}
	role := r.Payload.Role
	if role != "user" && role != "assistant" {
		return nil
	}
	if wantRole != "" && role != wantRole {
		return nil
	}
	content := r.Payload.Content
	blockType := func(k int) string { return content[k].Type }
	blockText := func(k int) string { return content[k].Text }
	var texts []string
	for i, c := range content {
		if c.Type == "input_text" || c.Type == "output_text" {
			if role == "user" && providers.IsCodexImageFramingBlock(i, len(content), blockType, blockText) {
				continue
			}
			texts = append(texts, c.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" {
		return nil
	}
	if role == "assistant" {
		return []providers.ChatItem{{
			ID:   r.Payload.ID,
			Type: "message",
			Role: "assistant",
			Text: model.ClipMasked(model.Clean(text), 65536),
			At:   r.Timestamp,
			Cwd:  navCleanCWD(r.Payload.CWD),
		}}
	}
	tiny := map[string]any{
		"type":      "response_item",
		"timestamp": r.Timestamp,
		"payload": map[string]any{
			"type": "message",
			"id":   r.Payload.ID,
			"role": "user",
			"cwd":  r.Payload.CWD,
			"content": []any{
				map[string]any{"type": "input_text", "text": text},
			},
		},
	}
	return filterNavMessages(providers.ChatRecord("codex", tiny))
}

func navMessageItems(engine string, line []byte) []providers.ChatItem {
	var o map[string]any
	if json.Unmarshal(line, &o) != nil {
		return nil
	}
	return filterNavMessages(providers.ChatRecord(engine, o))
}

func filterNavMessages(items []providers.ChatItem) []providers.ChatItem {
	if len(items) == 0 {
		return nil
	}
	out := items[:0]
	for _, it := range items {
		if it.Type == "message" && (it.Role == "user" || it.Role == "assistant") {
			out = append(out, it)
		}
	}
	return out
}

func navCleanCWD(cwd string) string {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return ""
	}
	return filepath.Clean(cwd)
}

func navIsSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func navSkipSpace(b []byte, i int) int {
	for i < len(b) && navIsSpace(b[i]) {
		i++
	}
	return i
}

func navPlainString(b []byte, i int) ([]byte, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	j := bytes.IndexAny(b[i+1:], "\"\\")
	if j < 0 || b[i+1+j] != '"' {
		return nil, i, false
	}
	return b[i+1 : i+1+j], i + 2 + j, true
}

func navSkipJSONString(b []byte, i int) (int, bool) {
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

func navSkipPrimitive(b []byte, i int) (val []byte, next int, ok bool) {
	j := i
	for j < len(b) && b[j] != ',' && b[j] != '}' && !navIsSpace(b[j]) {
		j++
	}
	if j == i || j >= len(b) {
		return nil, i, false
	}
	return b[i:j], j, true
}

func navClaudeLeading(b []byte) (topType, msgRole []byte, sidechain, compactSummary bool) {
	i := navSkipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil, false, false
	}
	i++
	for {
		i = navSkipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = navSkipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return topType, msgRole, sidechain, compactSummary
		}
		key, next, ok := navPlainString(b, i)
		if !ok {
			return topType, msgRole, sidechain, compactSummary
		}
		i = navSkipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return topType, msgRole, sidechain, compactSummary
		}
		i = navSkipSpace(b, i+1)
		if i >= len(b) {
			return topType, msgRole, sidechain, compactSummary
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := navPlainString(b, i)
				if !ok {
					return topType, msgRole, sidechain, compactSummary
				}
				topType = val
				i = next
			} else {
				next, ok := navSkipJSONString(b, i)
				if !ok {
					return topType, msgRole, sidechain, compactSummary
				}
				i = next
			}
		case '{':
			if string(key) == "message" && len(msgRole) == 0 {
				_, msgRole, _, _, _ = navNestedTypeRole(b[i:])
			}
			return topType, msgRole, sidechain, compactSummary
		case '[':
			return topType, msgRole, sidechain, compactSummary
		default:
			val, next, ok := navSkipPrimitive(b, i)
			if !ok {
				return topType, msgRole, sidechain, compactSummary
			}
			if string(val) == "true" {
				switch string(key) {
				case "isSidechain":
					sidechain = true
				case "isCompactSummary":
					compactSummary = true
				}
			}
			i = next
		}
	}
}

func navCodexLeading(b []byte) (topType, payloadType, payloadRole, payloadName, payloadNS []byte, complete bool) {
	i := navSkipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil, nil, nil, nil, false
	}
	i++
	for {
		i = navSkipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = navSkipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return topType, payloadType, payloadRole, payloadName, payloadNS, complete
		}
		key, next, ok := navPlainString(b, i)
		if !ok {
			return topType, payloadType, payloadRole, payloadName, payloadNS, complete
		}
		i = navSkipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return topType, payloadType, payloadRole, payloadName, payloadNS, complete
		}
		i = navSkipSpace(b, i+1)
		if i >= len(b) {
			return topType, payloadType, payloadRole, payloadName, payloadNS, complete
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := navPlainString(b, i)
				if !ok {
					return topType, payloadType, payloadRole, payloadName, payloadNS, complete
				}
				topType = val
				i = next
			} else {
				next, ok := navSkipJSONString(b, i)
				if !ok {
					return topType, payloadType, payloadRole, payloadName, payloadNS, complete
				}
				i = next
			}
		case '{':
			if string(key) == "payload" {
				payloadType, payloadRole, payloadName, payloadNS, complete = navNestedTypeRole(b[i:])
			}
			return topType, payloadType, payloadRole, payloadName, payloadNS, complete
		case '[':
			return topType, payloadType, payloadRole, payloadName, payloadNS, complete
		default:
			_, next, ok := navSkipPrimitive(b, i)
			if !ok {
				return topType, payloadType, payloadRole, payloadName, payloadNS, complete
			}
			i = next
		}
	}
}

func navNestedTypeRole(b []byte) (typ, role, name, namespace []byte, complete bool) {
	i := navSkipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil, nil, nil, false
	}
	i++
	for {
		i = navSkipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = navSkipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return typ, role, name, namespace, true
		}
		key, next, ok := navPlainString(b, i)
		if !ok {
			return typ, role, name, namespace, false
		}
		i = navSkipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return typ, role, name, namespace, false
		}
		i = navSkipSpace(b, i+1)
		if i >= len(b) {
			return typ, role, name, namespace, false
		}
		switch b[i] {
		case '"':
			switch string(key) {
			case "type":
				val, next, ok := navPlainString(b, i)
				if !ok {
					return typ, role, name, namespace, false
				}
				typ = val
				i = next
			case "role":
				val, next, ok := navPlainString(b, i)
				if !ok {
					return typ, role, name, namespace, false
				}
				role = val
				i = next
			case "name":
				val, next, ok := navPlainString(b, i)
				if !ok {
					return typ, role, name, namespace, false
				}
				name = val
				i = next
			case "namespace":
				val, next, ok := navPlainString(b, i)
				if !ok {
					return typ, role, name, namespace, false
				}
				namespace = val
				i = next
			default:
				next, ok := navSkipJSONString(b, i)
				if !ok {
					return typ, role, name, namespace, false
				}
				i = next
			}
		case '{', '[':
			return typ, role, name, namespace, false
		default:
			_, next, ok := navSkipPrimitive(b, i)
			if !ok {
				return typ, role, name, namespace, false
			}
			i = next
		}
	}
}
