package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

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
			if item.Type != "message" || item.Role != "user" && item.Role != "assistant" || role != "" && item.Role != role {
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
	navTextNeedle        = []byte(`"text"`)
	navUnicodeTextNeedle = []byte("\\u0074")
)

func navRecordWanted(engine, role string, head []byte) bool {
	switch engine {
	case "claude":
		if !providers.ChatRecordWanted("claude", head) {
			return false
		}
		topType, msgRole, sidechain, compactSummary := navClaudeLeading(head)
		if sidechain || compactSummary {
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
		topType, payloadType, payloadRole := navCodexLeading(head)
		if len(topType) > 0 && string(topType) != "response_item" {
			return false
		}
		if len(payloadType) > 0 && string(payloadType) != "message" {
			return false
		}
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
	Payload   struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Role    string `json:"role"`
		CWD     string `json:"cwd"`
		Content []struct {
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
	if r.Type != "response_item" || r.Payload.Type != "message" {
		return nil
	}
	role := r.Payload.Role
	if role != "user" && role != "assistant" {
		return nil
	}
	if wantRole != "" && role != wantRole {
		return nil
	}
	var texts []string
	for _, c := range r.Payload.Content {
		if c.Type == "input_text" || c.Type == "output_text" {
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
				_, msgRole = navNestedTypeRole(b[i:])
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

func navCodexLeading(b []byte) (topType, payloadType, payloadRole []byte) {
	i := navSkipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil, nil
	}
	i++
	for {
		i = navSkipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = navSkipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return topType, payloadType, payloadRole
		}
		key, next, ok := navPlainString(b, i)
		if !ok {
			return topType, payloadType, payloadRole
		}
		i = navSkipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return topType, payloadType, payloadRole
		}
		i = navSkipSpace(b, i+1)
		if i >= len(b) {
			return topType, payloadType, payloadRole
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := navPlainString(b, i)
				if !ok {
					return topType, payloadType, payloadRole
				}
				topType = val
				i = next
			} else {
				next, ok := navSkipJSONString(b, i)
				if !ok {
					return topType, payloadType, payloadRole
				}
				i = next
			}
		case '{':
			if string(key) == "payload" {
				payloadType, payloadRole = navNestedTypeRole(b[i:])
			}
			return topType, payloadType, payloadRole
		case '[':
			return topType, payloadType, payloadRole
		default:
			_, next, ok := navSkipPrimitive(b, i)
			if !ok {
				return topType, payloadType, payloadRole
			}
			i = next
		}
	}
}

func navNestedTypeRole(b []byte) (typ, role []byte) {
	i := navSkipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil
	}
	i++
	for {
		i = navSkipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = navSkipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return typ, role
		}
		key, next, ok := navPlainString(b, i)
		if !ok {
			return typ, role
		}
		i = navSkipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return typ, role
		}
		i = navSkipSpace(b, i+1)
		if i >= len(b) {
			return typ, role
		}
		switch b[i] {
		case '"':
			switch string(key) {
			case "type":
				val, next, ok := navPlainString(b, i)
				if !ok {
					return typ, role
				}
				typ = val
				i = next
			case "role":
				val, next, ok := navPlainString(b, i)
				if !ok {
					return typ, role
				}
				role = val
				i = next
			default:
				next, ok := navSkipJSONString(b, i)
				if !ok {
					return typ, role
				}
				i = next
			}
		case '{', '[':
			return typ, role
		default:
			_, next, ok := navSkipPrimitive(b, i)
			if !ok {
				return typ, role
			}
			i = next
		}
	}
}
