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
	"loom/internal/redact"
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

type turnAnswer struct {
	offset int64
	text   string
}

type claudeTurnLine struct {
	navClaudeLine
	ParentUUID        string `json:"parentUuid"`
	LogicalParentUUID string `json:"logicalParentUuid"`
	Attachment        struct {
		SourceUUID string `json:"source_uuid"`
		DeliveryID string `json:"delivery_id"`
	} `json:"attachment"`
}

func (r *claudeTurnLine) parentUUID() string {
	return cmp.Or(r.ParentUUID, r.LogicalParentUUID)
}

func (r *claudeTurnLine) commandIDs() [3]string {
	return [3]string{r.UUID, r.Attachment.SourceUUID, r.Attachment.DeliveryID}
}

func (r *claudeTurnLine) decode(line []byte, message bool) bool {
	if message {
		*r = claudeTurnLine{}
		if json.Unmarshal(line, r) == nil {
			return true
		}
	}
	// A nested field before type can hide a system or progress row from
	// the prefix filter. Its message schema is independent of its links.
	var link struct {
		Type              string `json:"type"`
		UUID              string `json:"uuid"`
		ParentUUID        string `json:"parentUuid"`
		LogicalParentUUID string `json:"logicalParentUuid"`
	}
	if json.Unmarshal(line, &link) != nil {
		return false
	}
	*r = claudeTurnLine{ParentUUID: link.ParentUUID, LogicalParentUUID: link.LogicalParentUUID}
	r.Type = link.Type
	r.UUID = link.UUID
	return true
}

// Each pending key is the next parent to look for while walking backwards.
// The empty key holds the most recent answer without a native link.
type claudeTurnAnswers struct {
	pending map[string]turnAnswer
	tools   map[string]turnAnswer // parentless result awaiting its tool_use
	queued  map[int]turnAnswer    // unlinked replies since the last ordinary prompt
	chosen  [maxChatUserTurns]turnAnswer
}

func (a *claudeTurnAnswers) assign(idx int, reply turnAnswer) {
	if reply.offset > a.chosen[idx].offset {
		a.chosen[idx] = reply
	}
}

// Queue markers can claim replies through the wrapper, source or delivery ID.
// A duplicate with an answer must leave any unlinked reply for the previous turn.
func (a *claudeTurnAnswers) claim(idx int, row *claudeTurnLine, queued bool) {
	answered := a.chosen[idx].text != ""
	for _, id := range row.commandIDs() {
		if id != "" {
			a.assign(idx, a.pending[id])
			delete(a.pending, id)
		}
	}
	if answered || queued && a.chosen[idx].text != "" {
		return
	}
	// Only replies without a native link can follow transcript order.
	// Keep one per queue marker until we find the in-flight user prompt
	// or reach the beginning of a queue-only transcript.
	reply := a.pending[""]
	delete(a.pending, "")
	if queued {
		if reply.offset > a.queued[idx].offset {
			a.queued[idx] = reply
		}
		return
	}
	a.assign(idx, reply)
	for _, candidate := range a.queued {
		a.assign(idx, candidate)
	}
	clear(a.queued)
}

var (
	chatParentKey        = []byte(`"parentUuid"`)
	chatLogicalParentKey = []byte(`"logicalParentUuid"`)
)

// A skipped record can bridge a chain only if it has a parentUuid or
// logicalParentUuid field (Claude Code resets parentUuid to null on
// compact_boundary records and keeps the pre-compaction link in
// logicalParentUuid). Inspect the fragments already read by the reverse scan.
// A split or escaped key remains a candidate for the normal JSON decoder.
func mayHaveChatParent(fragment []byte) bool {
	return chatParentKeyIndex(fragment) >= 0
}

// chatParentKeyIndex returns the byte offset of the first quote that
// mayHaveChatParent would match, or -1 when none matches.
func chatParentKeyIndex(fragment []byte) int {
	base := 0
	for {
		i := bytes.IndexByte(fragment[base:], '"')
		if i < 0 {
			return -1
		}
		i += base
		f := fragment[i:]
		n1 := min(len(f), len(chatParentKey))
		if bytes.EqualFold(f[:n1], chatParentKey[:n1]) {
			return i
		}
		n2 := min(len(f), len(chatLogicalParentKey))
		if bytes.EqualFold(f[:n2], chatLogicalParentKey[:n2]) || bytes.IndexByte(f[:n2], '\\') >= 0 {
			return i
		}
		base = i + 1
	}
}

// chatParentKeyThreshold returns the smallest prefix length L for which
// mayHaveChatParent(fragment[:L]) stays true for every longer prefix, due to
// a complete parent key or a backslash trigger. It returns -1 when only
// short partial-key matches are possible.
func chatParentKeyThreshold(fragment []byte) int {
	best := -1
	consider := func(at int) {
		if best < 0 || at < best {
			best = at
		}
	}
	base := 0
	for {
		i := bytes.IndexByte(fragment[base:], '"')
		if i < 0 {
			return best
		}
		i += base
		f := fragment[i:]
		if len(f) >= len(chatParentKey) && bytes.EqualFold(f[:len(chatParentKey)], chatParentKey) {
			consider(i + 1)
		}
		if len(f) >= len(chatLogicalParentKey) && bytes.EqualFold(f[:len(chatLogicalParentKey)], chatLogicalParentKey) {
			consider(i + 1)
		}
		n2 := min(len(f), len(chatLogicalParentKey))
		if n2 > 1 {
			if j := bytes.IndexByte(f[1:n2], '\\'); j >= 0 {
				consider(i + j + 2)
			}
		}
		base = i + 1
	}
}

// Older assistant steps cannot change the latest ordinary answer when
// the whole run belongs to that prompt. A branch or a queue needs the full
// decoder instead. Nothing from these skipped bodies is projected.
func (a *claudeTurnAnswers) claimOrdinary(idx int, prompt string, chunk []byte, starts []uint32) bool {
	if prompt == "" || len(a.pending) != 1 || len(a.queued) != 0 || a.chosen[idx].text != "" {
		return false
	}
	var parent []byte
	var reply turnAnswer
	for id, candidate := range a.pending {
		parent, reply = []byte(id), candidate
	}
	for i := len(starts) - 1; i > 0; i-- {
		line := chunk[starts[i-1]:starts[i]]
		var uuid, prev []byte
		plain := true
		ok := chatFields(line, navSkipSpace(line, 0), func(key []byte, value int) {
			if !plain {
				return
			}
			switch {
			case bytes.EqualFold(key, []byte("uuid")):
				uuid, _, plain = navPlainString(line, value)
			case bytes.EqualFold(key, []byte("parentUuid")):
				prev, _, plain = navPlainString(line, value)
			case bytes.EqualFold(key, []byte("logicalParentUuid")):
				plain = false
			}
		})
		if !ok || !plain {
			return false
		}
		if len(parent) != 0 && bytes.Equal(uuid, parent) {
			if len(prev) == 0 {
				return false
			}
			parent = prev
		} else if !bytes.Equal(prev, parent) {
			return false
		}
	}
	if len(parent) != 0 && string(parent) != prompt {
		return false
	}
	a.assign(idx, reply)
	clear(a.pending)
	return true
}

type claudeToolLink struct {
	Type, ID  string
	ToolUseID string `json:"tool_use_id"`
}

func (r *claudeTurnLine) toolLinks() []claudeToolLink {
	var links []claudeToolLink
	if r.IsSidechain || r.IsCompactSummary || json.Unmarshal(r.Message.Content, &links) != nil {
		return nil
	}
	return links
}

func (a *claudeTurnAnswers) observe(start int64, row *claudeTurnLine, wantAssistant bool) {
	parent := row.parentUUID()
	// A tool result without a parent can follow a different conversation's
	// relay. Carry its answer to the matching call before resuming the chain.
	if row.Type == "assistant" && len(a.tools) != 0 {
		for _, b := range row.toolLinks() {
			if b.Type == "tool_use" {
				if reply := a.tools[b.ID]; reply.offset > a.pending[parent].offset {
					a.pending[parent] = reply
				}
				delete(a.tools, b.ID)
			}
		}
	}
	// Follow tool results, calls and system records to the previous parent.
	if reply, ok := a.pending[row.UUID]; row.UUID != "" && ok {
		delete(a.pending, row.UUID)
		// A broken chain must never become an unlinked fallback.
		if parent != "" {
			if reply.offset > a.pending[parent].offset {
				a.pending[parent] = reply
			}
			return
		}
		if row.Type == "user" {
			for _, b := range row.toolLinks() {
				if b.Type == "tool_result" && b.ToolUseID != "" && reply.offset > a.tools[b.ToolUseID].offset {
					a.tools[b.ToolUseID] = reply
				}
			}
		}
	}
	if !wantAssistant || a.pending[parent].text != "" {
		return
	}
	text := decodeAssistantAnswerClaude(&row.navClaudeLine)
	if excerpt := chatAnswerExcerpt(text, maxChatAnswerRunes); excerpt != "" {
		a.pending[parent] = turnAnswer{offset: start, text: excerpt}
	}
}

// ReadChatUserTurns returns up to the latest 200 deduplicated real user turns
// from the latest 256 MiB of complete records (oldest first), along with the
// complete-record transcript size.
// Multi-block user records at the same offset are merged into one turn entry,
// text is clipped at 12000 runes (never 160-rune navigation truncation),
// image-only user records are retained with a placeholder label, and each turn
// carries a plain-text excerpt of the turn's final assistant text reply when
// present.
func ReadChatUserTurns(ctx context.Context, engine, path string) ([]ChatUserTurn, int64, error) {
	return readChatUserTurnsCached(ctx, engine, path)
}

// readChatUserTurnsDirect is the uncached reverse scan used as the semantic
// reference for the incremental cache.
func readChatUserTurnsDirect(ctx context.Context, engine, path string) ([]ChatUserTurn, int64, error) {
	f, stamp, size, err := openTranscriptContext(ctx, path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if size == 0 {
		return []ChatUserTurn{}, 0, nil
	}

	var rev []ChatUserTurn
	seenIdx := map[messageKey]int{}
	var codex codexTurnAnswers
	var answers claudeTurnAnswers
	switch engine {
	case "codex":
		codex.promptTurns = make(map[string]string)
		codex.waiting = make(map[string]int)
	case "claude":
		answers.pending = make(map[string]turnAnswer)
		answers.tools = make(map[string]turnAnswer)
		answers.queued = make(map[int]turnAnswer)
	}
	end := size
	pos := size
	scanStart := max(0, size-userTurnsScanBudget)
	// Read one byte before the window to recognize a record starting at scanStart.
	readStart := max(0, scanStart-1)
	stopped := false

	chunk := boundedChunkPool.Get().(*[]byte)
	defer boundedChunkPool.Put(chunk)
	buf := *chunk
	var chunkLo int64
	var fullChunk []byte
	var starts []uint32 // positions in the current chunk, followed by its end
	var headBuf [pageHead]byte
	var parentInTail bool

	// Older steps cannot change the final reply of an ordinary prompt.
	// Keep their span in the current chunk until a queue needs their parent
	// links or the buffer is about to be reused.
	var deferredEnd int
	var row, deferredRow claudeTurnLine
	flush := func(from int) error {
		for deferredEnd > from {
			if err := ctx.Err(); err != nil {
				return err
			}
			deferredEnd--
			start := starts[deferredEnd]
			line := fullChunk[start:starts[deferredEnd+1]]
			if len(line) == 1 {
				continue
			}
			assistant := navRecordWanted("claude", "assistant", line[:min(len(line), pageHead)])
			if (!assistant || answers.pending[""].text != "") && !mayHaveChatParent(line) {
				continue
			}
			if deferredRow.decode(line, assistant) {
				answers.observe(chunkLo+int64(start), &deferredRow, assistant)
			}
		}
		deferredEnd = 0
		return nil
	}

	processRecord := func(i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := chunkLo + int64(starts[i])
		recordEnd := end
		end = start
		hasParent := parentInTail
		parentInTail = false
		n := recordEnd - start
		if n <= 1 { // A bare LF has no prompt or parent link.
			return nil
		}
		var head, line []byte
		if recordEnd <= chunkLo+int64(len(fullChunk)) {
			line = fullChunk[starts[i]:starts[i+1]]
			head = line[:min(len(line), pageHead)]
		} else {
			head = headBuf[:min(n, pageHead)]
			if _, err := f.ReadAt(head, start); err != nil {
				return err
			}
		}
		var wantUser, wantAssistant bool
		if engine == "codex" {
			wantUser, wantAssistant = codexNavRoles(head, &codex)
		} else {
			wantUser = navRecordWanted(engine, "user", head)
		}
		if engine == "claude" && len(answers.pending) != 0 && len(answers.tools) == 0 && !wantUser && line != nil {
			deferredEnd = max(deferredEnd, i+1)
			return nil
		}
		if engine == "claude" {
			wantAssistant = navRecordWanted(engine, "assistant", head)
		}
		if !wantUser && (!wantAssistant || answers.pending[""].text != "" && len(answers.tools) == 0) {
			if engine != "claude" || len(answers.pending) == 0 {
				return nil
			}
			if !hasParent && !mayHaveChatParent(fullChunk[starts[i]:]) {
				return nil
			}
		}
		if n > maxRecord {
			if !wantUser || n > maxChatImageRecord {
				return nil
			}
			hasImg, err := fileHasEmbeddedImageMarker(f, start, recordEnd, head)
			if err != nil || !hasImg {
				return err
			}
			wantAssistant = false
		}
		if line == nil {
			line = make([]byte, n)
			copy(line, head)
			if int64(len(head)) < n {
				if _, err := f.ReadAt(line[len(head):], start+int64(len(head))); err != nil {
					return err
				}
			}
		}
		if line[len(line)-1] != '\n' {
			return io.ErrUnexpectedEOF
		}

		var image *chatImageEnvelope
		if engine == "claude" {
			wire := line
			if wantUser {
				image, wire = decodeImageEnvelope(line)
			}
			if !row.decode(wire, wantUser || wantAssistant) {
				return flush(i + 1)
			}
		}
		if wantUser {
			var items []providers.ChatItem
			var nativeID string
			switch engine {
			case "claude":
				// Native IDs may themselves contain the block separator.
				nativeID = cmp.Or(row.Attachment.SourceUUID, row.UUID, row.Attachment.DeliveryID, row.Message.ID)
				items = decodeUserTurnClaude(&row.navClaudeLine, line, image)
				if len(items) == 1 && (items[0].PersonaStop || items[0].IsPersonaRelay()) {
					// A relay or Stop owns its acknowledgement. Resolve
					// intervening links first so unrelated branches retain their replies.
					if err := flush(i + 1); err != nil {
						return err
					}
					delete(answers.pending, "")
					clear(answers.queued)
					for _, id := range row.commandIDs() {
						delete(answers.pending, id)
					}
					return nil
				}
			case "codex":
				items = decodeNavCodex(&codex.wire, "user", line, false)
			}
			if turn, ok := decodeUserTurnRecord(engine, nativeID, start, line, items); ok {
				key := promptKey(turn.NativeID, items[0].PeerDelivery)
				idx, dup := seenIdx[key]
				if !dup {
					if len(rev) >= maxChatUserTurns {
						stopped = true
						return nil
					}
					idx = len(rev)
					seenIdx[key] = idx
					rev = append(rev, turn)
				}
				rev[idx] = turn // earliest occurrence supplies the display offset
				if engine == "codex" {
					codex.prompt(turn.NativeID, codex.wire.Payload.TurnID)
					return nil
				}
				queued := row.Type == "attachment" || row.QueueTranscriptOnly || row.IsVisibleInTranscriptOnly
				if !queued && deferredEnd > i+1 &&
					answers.claimOrdinary(idx, row.UUID, fullChunk, starts[i+1:deferredEnd+1]) {
					deferredEnd = 0
				} else {
					if err := flush(i + 1); err != nil {
						return err
					}
					answers.claim(idx, &row, queued)
				}
				return nil
			}
		}
		if engine == "codex" {
			if wantAssistant {
				codex.collect(start, line)
			}
			return nil
		}
		if err := flush(i + 1); err != nil {
			return err
		}
		answers.observe(start, &row, wantAssistant)
		return nil
	}

	for pos > readStart && !stopped {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		lo := max(pos-int64(len(buf)), readStart)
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
		// Locate each LF once. Reverse traversal and parent-chain resolution
		// can then share the same boundaries without rescanning message text.
		starts = starts[:0]
		if lo == 0 && scanStart == 0 {
			starts = append(starts, 0)
		}
		for off := 0; off < len(search); {
			i := bytes.IndexByte(search[off:], '\n')
			if i < 0 {
				break
			}
			off += i + 1
			starts = append(starts, uint32(off))
		}
		starts = append(starts, uint32(read))
		for i := len(starts) - 2; i >= 0 && !stopped; i-- {
			if err := processRecord(i); err != nil {
				return nil, 0, err
			}
		}
		if stopped {
			break
		}
		if err := flush(0); err != nil {
			return nil, 0, err
		}
		if engine == "claude" && len(answers.pending) > 0 && !parentInTail {
			parentInTail = mayHaveChatParent(fullChunk[:starts[0]])
		}
	}

	if err := checkSnapshot(f, stamp); err != nil {
		return nil, 0, err
	}
	if len(rev) == 0 {
		return []ChatUserTurn{}, size, nil
	}
	if engine == "claude" {
		// Only reaching the file start rules out an earlier in-flight owner.
		if scanStart == 0 && !stopped {
			for idx, reply := range answers.queued {
				if answers.chosen[idx].text == "" {
					answers.assign(idx, reply)
				}
			}
		}
		for i := range rev {
			rev[i].Answer = answers.chosen[i].text
		}
	}
	slices.SortFunc(rev, func(a, b ChatUserTurn) int {
		return cmp.Compare(a.Offset, b.Offset)
	})
	if engine == "codex" {
		codex.assign(rev)
	}
	return rev, size, nil
}

type navClaudeUserBlock struct {
	Type   string         `json:"type"`
	Text   string         `json:"text"`
	Source sessionRawJSON `json:"source"`
}

func decodeUserTurnRecord(engine, nativeID string, start int64, line []byte, rawItems []providers.ChatItem) (ChatUserTurn, bool) {
	items := rawItems[:0]
	for _, it := range rawItems {
		if it.Type != "message" || it.Role != "user" {
			continue
		}
		it.ID = providers.ChatItemID(engine, it.ID, start)
		it.Offset = start
		items = append(items, it)
	}
	if len(items) == 0 {
		return ChatUserTurn{}, false
	}
	if len(line) > maxRecord && !chatRecordHasEmbeddedImage(items) {
		return ChatUserTurn{}, false
	}

	var (
		primary    providers.ChatItem
		hasTextID  bool
		hasImageID bool
		texts      = make([]string, 0, 1)
		imageCount int
		at         string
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
	return ChatUserTurn{
		ID:       primary.ID,
		NativeID: cmp.Or(nativeID, primary.ID),
		Offset:   start,
		Text:     text,
		At:       at,
	}, true
}

func decodeUserTurnClaude(r *navClaudeLine, line []byte, image *chatImageEnvelope) []providers.ChatItem {
	if r.IsSidechain || r.IsCompactSummary {
		return nil
	}
	if r.Type == "attachment" || r.Type == "user" && r.Origin.Kind == "peer" {
		return nativeChatItems("claude", line)
	}
	if r.Type != "user" {
		return nil
	}
	if r.Origin.Kind == "task-notification" && r.PromptSource == "system" && r.TurnOrigin == "task_notification" {
		return nil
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
		return navClaudeUserItems(r, s)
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
			textItems = navClaudeUserItems(r, textSlice)
			for _, it := range textItems {
				if it.Type == "message" && it.Role == "user" && it.Text != "" {
					hasSurvivingText = true
					break
				}
			}
		}
		if hasSurvivingText && len(line) <= maxRecord {
			return textItems
		}
		if !hasImage {
			return nil
		}
		// Keep native indices. A caption on an oversized record needs one
		// validated raster, while image-only prompts need the exact count.
		imgSlice := make([]any, len(blocks))
		for i, b := range blocks {
			if b.Type != "image" || len(b.Source) == 0 {
				continue
			}
			var src map[string]any
			if image != nil && &b.Source[0] == image.sourceStart {
				src = image.source
			} else if json.Unmarshal(b.Source, &src) != nil {
				continue
			}
			imgSlice[i] = map[string]any{"type": "image", "source": src}
			if hasSurvivingText {
				if imgs := navClaudeUserItems(r, imgSlice); chatRecordHasEmbeddedImage(imgs) {
					return append(textItems, imgs...)
				}
				imgSlice[i] = nil
			}
		}
		if hasSurvivingText {
			return nil
		}
		return navClaudeUserItems(r, imgSlice)
	}
	return nil
}

func decodeAssistantAnswerClaude(r *navClaudeLine) string {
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
		var blocks []providers.TextBlock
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

func (r *navCodexLine[T]) notice() (string, bool) {
	p := &r.Payload
	name, args := p.Name, p.Arguments
	if p.Namespace != "" && !strings.Contains(name, ".") {
		name = p.Namespace + "." + name
	}
	if args == "" {
		args = p.Input
	}
	return providers.UserNoticeMessage(name, args)
}

type codexTurnAnswer struct {
	offset           int64
	id, text, turnID string
	notice, pairNext bool
}

type codexTurnAnswers struct {
	reversed    []codexTurnAnswer
	next        providers.CodexAnswer
	bound       int // candidates already attributed to a turn_context or task
	ends        []codexTurnEnd
	promptTurns map[string]string // prompt native ID to turn ID
	waiting     map[string]int    // prompts awaiting context, with the number of newer ends
	wire        navCodexBlocks    // reused for each candidate
}

type codexTurnEnd struct {
	at int // number of newer candidates in the reverse scan
	id string
}

func (c *codexTurnAnswers) prompt(nativeID, turnID string) {
	c.next = providers.CodexAnswer{}
	if len(c.reversed) == 0 {
		return // No later reply needs this prompt's context.
	}
	// Like the display offset, the earliest occurrence owns the binding.
	c.promptTurns[nativeID] = turnID
	if turnID == "" {
		c.waiting[nativeID] = len(c.ends)
	} else {
		delete(c.waiting, nativeID)
	}
}

// In the reverse scan the native context follows its messages. Explicit
// per-message turn IDs take precedence. Resolve intervening completions
// in transcript order, once we know which turn they could have ended.
func (c *codexTurnAnswers) context(id string) {
	active, firstEnd := id, -1
	for i := len(c.reversed); i >= c.bound; i-- {
		for len(c.ends) > 0 && c.ends[len(c.ends)-1].at == i {
			end := c.ends[len(c.ends)-1]
			c.ends = c.ends[:len(c.ends)-1]
			if !providers.CodexCompatibleTurns(id, end.id) {
				continue
			}
			if id != "" {
				firstEnd = len(c.ends)
			}
			id = ""
			if i == len(c.reversed) {
				c.next = providers.CodexAnswer{}
			} else {
				c.reversed[i].pairNext = false
			}
		}
		if i > c.bound && c.reversed[i-1].turnID == "" {
			c.reversed[i-1].turnID = id
		}
	}
	// A prompt preceding the first matching completion saw that end on
	// the way back. Prompts after it have no inherited turn ID.
	for prompt, newerEnds := range c.waiting {
		if newerEnds > firstEnd {
			c.promptTurns[prompt] = active
		}
	}
	clear(c.waiting)
	c.bound = len(c.reversed)
}

// Read the candidates in transcript order, after locating each prompt's
// first occurrence. Replayed prompts never move the boundary, and a replay
// of an older answer cannot replace the current turn's answer.
func (c *codexTurnAnswers) assign(turns []ChatUserTurn) {
	c.context("") // the oldest records may have no context in this window
	type identity struct {
		id     string
		notice bool
	}
	seen := map[identity]bool{}
	byTurn := map[string]int{}
	var answered [maxChatUserTurns]bool
	index := -1
	for i := len(c.reversed) - 1; i >= 0; i-- {
		answer := c.reversed[i]
		// Take pairs in the same order as the collector. A named pair
		// followed by a third, anonymous message leaves that message intact.
		if answer.pairNext && providers.CodexCompatibleTurns(answer.turnID, c.reversed[i-1].turnID) {
			i--
			answer.id = cmp.Or(answer.id, c.reversed[i].id)
			answer.turnID = cmp.Or(answer.turnID, c.reversed[i].turnID)
		}
		if answer.id != "" {
			key := identity{answer.id, answer.notice}
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		for index+1 < len(turns) && turns[index+1].Offset < answer.offset {
			index++
			if id := c.promptTurns[turns[index].NativeID]; id != "" {
				byTurn[id] = index
			}
		}
		if index < 0 {
			continue
		}
		// A late message belongs to the last prompt in its own native
		// turn. Within a turn, each new user input still splits the answers.
		owner, known := byTurn[answer.turnID]
		if !known {
			if !providers.CodexCompatibleTurns(answer.turnID, c.promptTurns[turns[index].NativeID]) {
				continue
			}
			owner = index
		}
		if !answered[owner] || !answer.notice {
			turns[owner].Answer = answer.text
			answered[owner] = !answer.notice
		}
	}
}

func (c *codexTurnAnswers) collect(start int64, line []byte) {
	c.wire = navCodexBlocks{}
	if err := json.Unmarshal(line, &c.wire); err == nil {
		collectCodexAnswer(c, start, &c.wire, providers.BlockText)
	} else if _, ok := err.(*json.UnmarshalTypeError); ok {
		// Older transcripts store content as a string.
		var raw navCodexLine[any]
		if json.Unmarshal(line, &raw) == nil {
			collectCodexAnswer(c, start, &raw, providers.MessageText)
		}
	}
}

func collectCodexAnswer[T any](c *codexTurnAnswers, start int64, r *navCodexLine[T], textOf func(T) string) {
	if r.Metadata.CompactionOutput {
		return
	}
	p := &r.Payload
	id, content := p.ID, p.Content
	var progress bool
	switch r.Type {
	case "turn_context":
		if p.TurnID != "" {
			c.context(p.TurnID)
		}
		return
	case "event_msg":
		switch p.Type {
		case "task_started":
			c.context(p.TurnID)
			c.next = providers.CodexAnswer{}
			return
		case "task_complete", "turn_aborted":
			c.ends = append(c.ends, codexTurnEnd{len(c.reversed), p.TurnID})
			return
		}
		it := &p.Item
		if p.Type != "item_completed" || it.Delivery == "async" {
			return
		}
		if it.Type != "AgentMessage" {
			if providers.CodexAnswerBoundary(it.Type) {
				c.next = providers.CodexAnswer{}
			}
			return
		}
		// Legacy AgentMessage events, like older response items, omit phase.
		progress = it.Phase != "" && it.Phase != "final_answer" && it.Phase != "final"
		id, content = it.ID, it.Content
	case "response_item":
		if p.Type == "function_call" || p.Type == "custom_tool_call" {
			c.next = providers.CodexAnswer{}
			if raw, ok := r.notice(); ok {
				if text := chatAnswerExcerpt(raw, maxChatAnswerRunes); text != "" {
					c.reversed = append(c.reversed, codexTurnAnswer{offset: start, id: p.CallID, text: text, turnID: p.TurnID, notice: true})
				}
			}
			return
		}
		// Older messages have no phase. Keep their existing excerpts.
		if p.Type != "message" || p.Role != "assistant" {
			return
		}
		progress = p.Phase == "commentary"
	default:
		return
	}
	// Compare full text while the adjacent record is available. Only the
	// excerpt and the potential match need to survive the reverse scan.
	msg := providers.CodexAnswer{Source: r.Type, ID: id, TurnID: p.TurnID, Text: textOf(content)}
	pair := !progress && msg.PairsWith(c.next)
	var text string
	if pair {
		text = c.reversed[len(c.reversed)-1].text
	} else if !progress {
		text = chatAnswerExcerpt(msg.Text, maxChatAnswerRunes)
	}
	if text == "" {
		// Visible commentary separates answers. An encrypted or empty
		// representation is ignored by the live collector as well.
		if c.next.Source != "" && strings.TrimSpace(model.Clean(msg.Text)) != "" {
			c.next = providers.CodexAnswer{}
		}
		return
	}
	c.reversed = append(c.reversed, codexTurnAnswer{
		offset: start, id: id, text: text, turnID: p.TurnID, pairNext: pair,
	})
	c.next = msg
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
	out = model.OneLine(out)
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
	f, stamp, size, err := openTranscriptContext(ctx, path)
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
	span := Page{Start: at, End: at, Size: size, Stamp: stamp}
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
			navSearch: queryLower != "",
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
		// Only a matching page needs a look behind its cursor. Keep the
		// physical span even if every matching block is a replay.
		keys := pageKeys{}
		items := page.chatNavigationLower(queryLower, role, keys)
		if len(keys) > 0 {
			if err := keys.resolve(ctx, f, engine, true, size, -1, queryLower); err != nil {
				return Page{}, nil, err
			}
			// Charge the bounded lookbehind before visiting another page.
			remaining -= min(items[0].Offset, maxRecord)
			items = slices.DeleteFunc(items, func(item providers.ChatItem) bool { return keys[item.Offset].id != "" })
		}
		if len(items) > 0 || remaining <= 0 || scanned == 0 || forward && page.End >= page.Size || !forward && page.Start == 0 {
			if err := checkSnapshot(f, stamp); err != nil {
				return Page{}, nil, err
			}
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
	return p.chatNavigationLower(strings.ToLower(strings.TrimSpace(query)), role, nil)
}

func (p Page) chatNavigationLower(query, role string, keys pageKeys) []providers.ChatItem {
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
			} else if !isNavMessage(&item) || role != "" && item.Role != role {
				continue
			}
			at := 0
			if query != "" {
				var ok bool
				at, ok = navFoldIndex(item.Text, query)
				if !ok {
					continue
				}
			}
			if keys != nil && record.key.kind != "" {
				keys[record.Offset] = record.key
			}
			total := utf8.RuneCountInString(item.Text)
			if at <= 40 && (len(item.Text) <= 160 || total <= 160) {
				items = append(items, item)
				continue
			}
			if at > total {
				at = total
			}
			start := max(0, at-40)
			end := min(total, start+160)
			item.Text = navRuneSlice(item.Text, start, end)
			if start > 0 {
				item.Text = "…" + item.Text
			}
			if end < total {
				item.Text += "…"
			}
			items = append(items, item)
		}
	}
	return items
}

// navFoldIndex finds pre-lowercased query in text with exact strings.ToLower
// semantics (including multi-rune mappings like U+0130 -> "i̇") and SIMD
// substring search, bounding temporary allocations on multi-MiB messages via
// rune-aligned windows. It returns the approximate rune index in text.
func navFoldIndex(text, query string) (int, bool) {
	if query == "" {
		return 0, true
	}
	const windowBytes = 256 << 10
	if len(text) <= windowBytes || len(query)*4+64 >= windowBytes/2 {
		lower := strings.ToLower(text)
		byteAt := strings.Index(lower, query)
		if byteAt < 0 {
			return 0, false
		}
		return utf8.RuneCountInString(lower[:byteAt]), true
	}
	overlap := max(len(query)*4+64, 256)
	pos := 0
	runesBefore := 0
	for pos < len(text) {
		end := min(len(text), pos+windowBytes)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end++
		}
		lower := strings.ToLower(text[pos:end])
		if byteAt := strings.Index(lower, query); byteAt >= 0 {
			return runesBefore + utf8.RuneCountInString(lower[:byteAt]), true
		}
		if end == len(text) {
			break
		}
		next := max(pos+1, end-overlap)
		for next < end && !utf8.RuneStart(text[next]) {
			next++
		}
		runesBefore += utf8.RuneCountInString(text[pos:next])
		pos = next
	}
	return 0, false
}

// navRuneSlice returns runes [start, end) without converting a multi-MiB
// message to a full []rune.
func navRuneSlice(s string, start, end int) string {
	if start >= end {
		return ""
	}
	startByte, endByte := 0, len(s)
	count := 0
	haveStart := start == 0
	haveEnd := false
	for i := range s {
		if !haveStart && count == start {
			startByte = i
			haveStart = true
		}
		if count == end {
			endByte = i
			haveEnd = true
			break
		}
		count++
	}
	if !haveStart {
		startByte = len(s)
	}
	if !haveEnd {
		endByte = len(s)
	}
	if startByte > endByte {
		startByte = endByte
	}
	return s[startByte:endByte]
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
		user, assistant := codexNavRoles(head, nil)
		return user && role != "assistant" || assistant && role != "user"
	}
	return false
}

// The prefix only selects records. A late metadata field can mark a tool
// call as compaction output, so only a decoded record may break a pair.
func codexNavRoles(head []byte, turns *codexTurnAnswers) (user, assistant bool) {
	topType, payloadType, role, name, namespace, complete := navCodexLeading(head)
	if turns != nil {
		// In reverse order a context or completion can only affect newer
		// messages still waiting for a turn ID or a second representation.
		pending := turns.next.Source != "" || turns.bound < len(turns.reversed) || len(turns.waiting) != 0
		switch string(topType) {
		case "":
			return true, true
		case "turn_context":
			return false, pending
		case "event_msg":
			kind := string(payloadType)
			if kind == "item_completed" {
				kind = providers.CodexEventKind(head)
			}
			switch kind {
			case "", "AgentMessage":
				return false, true
			case "task_started", "task_complete", "turn_aborted":
				return false, pending
			}
			return false, turns.next.Source != "" && providers.CodexAnswerBoundary(kind)
		}
		if turns.next.Source != "" && providers.CodexAnswerBoundary(string(payloadType)) {
			return false, true
		}
	}
	if len(topType) > 0 && string(topType) != "response_item" {
		return false, false
	}
	switch string(payloadType) {
	case "":
		return true, true
	case "message":
		return len(role) == 0 || string(role) == "user", len(role) == 0 || string(role) == "assistant"
	case "function_call", "custom_tool_call":
		switch string(name) {
		case "functions.send_message_to_user_async":
			return false, true
		case "send_message_to_user_async":
			return false, len(namespace) == 0 || string(namespace) == "functions" || !complete
		case "":
			return false, !complete
		}
	}
	return false, false
}

type navClaudeLine struct {
	Type                      string `json:"type"`
	UUID                      string `json:"uuid"`
	Timestamp                 string `json:"timestamp"`
	CWD                       string `json:"cwd"`
	PromptSource              string `json:"promptSource"`
	TurnOrigin                string `json:"turnOrigin"`
	IsSidechain               bool   `json:"isSidechain"`
	IsCompactSummary          bool   `json:"isCompactSummary"`
	IsMeta                    bool   `json:"isMeta"`
	QueueTranscriptOnly       bool   `json:"queueTranscriptOnly"`
	IsVisibleInTranscriptOnly bool   `json:"isVisibleInTranscriptOnly"`
	Origin                    struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message struct {
		ID      string         `json:"id"`
		Content sessionRawJSON `json:"content"`
	} `json:"message"`
}

type navCodexBlocks = navCodexLine[[]providers.TextBlock]

type navCodexLine[T any] struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Metadata  struct {
		CompactionOutput bool `json:"compaction_output"`
	} `json:"metadata"`
	Payload struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		Phase  string `json:"phase"`
		TurnID string `json:"turn_id"`
		CallID string `json:"call_id"`
		Item   struct {
			Type     string `json:"type"`
			ID       string `json:"id"`
			Phase    string `json:"phase"`
			Delivery string `json:"delivery"`
			Content  T      `json:"content"`
		} `json:"item"`
		Role      string `json:"role"`
		CWD       string `json:"cwd"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Arguments string `json:"arguments"`
		Input     string `json:"input"`
		Content   T      `json:"content"`
	} `json:"payload"`
}

func decodeNavPageRecord(engine, wantRole string, start int64, line []byte, fullText bool) (PageRecord, bool, error) {
	var items []providers.ChatItem
	var key messageKey
	switch engine {
	case "claude":
		var r navClaudeLine
		items = decodeNavClaude(&r, wantRole, line, fullText)
		if len(items) > 0 {
			id := cmp.Or(r.UUID, r.Message.ID)
			if items[0].Role == "user" {
				key = promptKey(id, items[0].PeerDelivery)
			} else {
				key = nativeKey("assistant", id, false)
			}
		}
	case "codex":
		var r navCodexBlocks
		items = decodeNavCodex(&r, wantRole, line, fullText)
		if r.Payload.Type == "message" {
			key = nativeKey(r.Payload.Role, r.Payload.ID, r.Payload.Phase == "commentary")
		} else {
			key = messageKey{kind: "notice", id: r.Payload.CallID}
		}
	default:
		return PageRecord{}, false, nil
	}
	if len(items) == 0 {
		return PageRecord{}, false, nil
	}
	for i := range items {
		items[i].ID = providers.ChatItemID(engine, items[i].ID, start)
		items[i].Offset = start
	}
	return PageRecord{Offset: start, Chat: items, key: key}, true, nil
}

// navText prepares a decoded navigation candidate. Search decoding keeps the
// complete cleaned text (masking only when the display path would have clipped
// it) so a query can match anywhere in a long message; display-mode decoding
// keeps the historical 65536-rune bound.
func navText(text string, limit int, fullText bool) string {
	text = model.Clean(text)
	if fullText {
		if utf8.RuneCountInString(text) > limit {
			return redact.Text(text)
		}
		return text
	}
	return model.ClipMasked(text, limit)
}

func decodeNavClaude(r *navClaudeLine, wantRole string, line []byte, fullText bool) []providers.ChatItem {
	if json.Unmarshal(line, r) != nil {
		return nil
	}
	if r.IsSidechain || r.IsCompactSummary {
		return nil
	}
	if r.Type == "attachment" {
		if wantRole == "assistant" {
			return nil
		}
		record := navRecordObject(line)
		r.UUID = providers.ClaudePromptID(record)
		if fullText {
			return navClaudeAttachmentFullText(record)
		}
		return filterNavMessages(providers.ChatRecord("claude", record))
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
		record := navRecordObject(line)
		items := filterNavMessages(providers.ChatRecord("claude", record))
		if fullText {
			return navClaudePeerFullText(record, items)
		}
		return items
	}
	if r.IsMeta {
		return nil
	}
	raw := bytes.TrimSpace(r.Message.Content)
	if len(raw) == 0 {
		return nil
	}
	id := cmp.Or(r.UUID, r.Message.ID)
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
				Text: navText(s, 65536, fullText),
				At:   r.Timestamp,
				Cwd:  navCleanCWD(r.CWD),
			}}
		}
		if fullText {
			return navClaudeUserStringItems(r, id, s)
		}
		return navClaudeUserItems(r, s)
	case '[':
		if r.Type == "user" && (bytes.Contains(raw, navImageNeedle) || bytes.Contains(raw, navUnicodeImageNeedle)) {
			record := navRecordObject(line)
			items := filterNavMessages(providers.ChatRecord("claude", record))
			if fullText {
				return navClaudeUserRecordFullText(record, items)
			}
			return items
		}
		if !bytes.Contains(raw, navTextNeedle) && !bytes.Contains(raw, navUnicodeTextNeedle) {
			return nil
		}
		var blocks []providers.TextBlock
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
					Text: navText(b.Text, 65536, fullText),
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
		if fullText {
			return navClaudeUserBlockItems(r, id, blocks)
		}
		contentSlice := make([]any, len(blocks))
		for i, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				contentSlice[i] = map[string]any{"type": "text", "text": b.Text}
			}
		}
		return navClaudeUserItems(r, contentSlice)
	}
	return nil
}

func navClaudeUserPlainText(text string) (string, bool) {
	if providers.IsHarnessInjectedUserText(text) {
		return "", false
	}
	if text != "" {
		text = providers.UnwrapPastedContent(text)
	}
	if text == "" {
		return "", false
	}
	return text, true
}

func navClaudeUserStringItems(r *navClaudeLine, id, text string) []providers.ChatItem {
	plain, ok := navClaudeUserPlainText(text)
	if !ok {
		return nil
	}
	return []providers.ChatItem{{
		ID:   id,
		Type: "message",
		Role: "user",
		Text: navText(plain, 256<<10, true),
		At:   r.Timestamp,
		Cwd:  navCleanCWD(r.CWD),
	}}
}

func navClaudeUserBlockItems(r *navClaudeLine, id string, blocks []providers.TextBlock) []providers.ChatItem {
	cwd := navCleanCWD(r.CWD)
	var out []providers.ChatItem
	for i, b := range blocks {
		if b.Type != "text" || b.Text == "" {
			continue
		}
		plain, ok := navClaudeUserPlainText(b.Text)
		if !ok {
			continue
		}
		out = append(out, providers.ChatItem{
			ID:   fmt.Sprintf("%s:%d", id, i),
			Type: "message",
			Role: "user",
			Text: navText(plain, 256<<10, true),
			At:   r.Timestamp,
			Cwd:  cwd,
		})
	}
	return out
}

func navClaudePeerFullText(record map[string]any, items []providers.ChatItem) []providers.ChatItem {
	if len(items) == 0 || record == nil {
		return items
	}
	text, _, ok := providers.ClaudeSessionPrompt(record)
	if !ok || strings.TrimSpace(text) == "" {
		return items
	}
	full := navText(text, 256<<10, true)
	for i := range items {
		if isNavMessage(&items[i]) && items[i].Role == "user" {
			items[i].Text = full
		}
	}
	return items
}

func navClaudeAttachmentFullText(record map[string]any) []providers.ChatItem {
	items := filterNavMessages(providers.ChatRecord("claude", record))
	if len(items) == 0 || record == nil {
		return items
	}
	if str(nested(record, "attachment", "origin", "kind")) == "peer" {
		if text, _, ok := providers.ClaudeSessionPrompt(record); ok && strings.TrimSpace(text) != "" {
			full := navText(text, 256<<10, true)
			for i := range items {
				if isNavMessage(&items[i]) && items[i].Role == "user" {
					items[i].Text = full
				}
			}
			return items
		}
	}
	id := providers.ClaudePromptID(record)
	fullByID := map[string]string{}
	switch prompt := nested(record, "attachment", "prompt").(type) {
	case string:
		if text, ok := navClaudeUserPlainText(prompt); ok {
			fullByID[id] = navText(text, 256<<10, true)
		}
	case []any:
		for i, raw := range prompt {
			b := obj(raw)
			if str(b["type"]) != "text" {
				continue
			}
			if text, ok := navClaudeUserPlainText(str(b["text"])); ok {
				fullByID[fmt.Sprintf("%s:%d", id, i)] = navText(text, 256<<10, true)
			}
		}
	}
	for i := range items {
		if full, ok := fullByID[items[i].ID]; ok && isNavMessage(&items[i]) {
			items[i].Text = full
		}
	}
	return items
}

func navClaudeUserRecordFullText(record map[string]any, items []providers.ChatItem) []providers.ChatItem {
	if len(items) == 0 || record == nil {
		return items
	}
	m := obj(record["message"])
	id := cmp.Or(str(record["uuid"]), str(m["id"]))
	fullByID := map[string]string{}
	switch content := m["content"].(type) {
	case string:
		if text, ok := navClaudeUserPlainText(content); ok {
			fullByID[id] = navText(text, 256<<10, true)
		}
	case []any:
		for i, raw := range content {
			b := obj(raw)
			if str(b["type"]) != "text" {
				continue
			}
			if text, ok := navClaudeUserPlainText(str(b["text"])); ok {
				fullByID[fmt.Sprintf("%s:%d", id, i)] = navText(text, 256<<10, true)
			}
		}
	}
	for i := range items {
		if full, ok := fullByID[items[i].ID]; ok && isNavMessage(&items[i]) {
			items[i].Text = full
		}
	}
	return items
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

func decodeNavCodex(r *navCodexBlocks, wantRole string, line []byte, fullText bool) []providers.ChatItem {
	*r = navCodexBlocks{}
	image, wire := decodeImageEnvelope(line)
	if err := json.Unmarshal(wire, r); err != nil {
		if _, ok := err.(*json.UnmarshalTypeError); ok {
			// Legacy string content may precede turn_id. Use the complete
			// object for both the message and its native context.
			record := navRecordObject(line)
			payload, _ := record["payload"].(map[string]any)
			r.Payload.TurnID, r.Payload.Type = str(payload["turn_id"]), str(payload["type"])
			r.Payload.ID, r.Payload.Role = str(payload["id"]), str(payload["role"])
			r.Payload.Phase, r.Payload.CallID = str(payload["phase"]), str(payload["call_id"])
			items := filterNavMessages(providers.ChatRecord("codex", record))
			if fullText && len(items) == 1 && items[0].Type == "message" {
				role := str(payload["role"])
				var text string
				limit := 65536
				if role == "user" {
					text = providers.CodexUserContent(payload["content"]).Text
					limit = 256 << 10
				} else if role == "assistant" {
					text = providers.MessageText(payload["content"])
				}
				if text != "" {
					items[0].Text = navText(text, limit, true)
				}
			}
			if len(items) > 0 && (wantRole == "" || items[0].Role == wantRole) {
				return items
			}
		}
		return nil
	}
	if r.Type != "response_item" || r.Metadata.CompactionOutput {
		return nil
	}
	if r.Payload.Type == "function_call" || r.Payload.Type == "custom_tool_call" {
		if wantRole == "user" {
			return nil
		}
		msg, ok := r.notice()
		if !ok {
			return nil
		}
		text := navText(msg, 65536, fullText)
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
	blocks := r.Payload.Content
	var text string
	// Use the full projection to validate images and remove paired framing.
	if slices.ContainsFunc(blocks, func(b providers.TextBlock) bool {
		return providers.IsCodexImageBlockType(b.Type)
	}) {
		record := navRecordObject(line)
		if image != nil {
			record = image.record
		}
		items := filterNavMessages(providers.ChatRecord("codex", record))
		if fullText {
			return navCodexMessageFullText(record, role, items)
		}
		return items
	}
	limit := 65536
	if role == "user" {
		text = providers.CodexUserChunks(blocks).Text
		limit = 256 << 10
	} else {
		text = providers.BlockText(blocks)
	}
	if text == "" {
		return nil
	}
	return []providers.ChatItem{{
		ID:   r.Payload.ID,
		Type: "message",
		Role: role,
		Text: navText(text, limit, fullText),
		At:   r.Timestamp,
		Cwd:  navCleanCWD(r.Payload.CWD),
	}}
}

func navCodexMessageFullText(record map[string]any, role string, items []providers.ChatItem) []providers.ChatItem {
	if len(items) == 0 || record == nil {
		return items
	}
	p := obj(record["payload"])
	var text string
	limit := 65536
	switch role {
	case "user":
		text = providers.CodexUserContent(p["content"]).Text
		limit = 256 << 10
	case "assistant":
		text = providers.MessageText(p["content"])
	default:
		return items
	}
	if text == "" {
		return items
	}
	full := navText(text, limit, true)
	for i := range items {
		if isNavMessage(&items[i]) && items[i].Role == role {
			items[i].Text = full
		}
	}
	return items
}

func nativeChatItems(engine string, line []byte) []providers.ChatItem {
	return providers.ChatRecord(engine, navRecordObject(line))
}

func navRecordObject(line []byte) map[string]any {
	o, err := DecodeChatRecord(line)
	if err != nil {
		return nil
	}
	return o
}

func isNavMessage(it *providers.ChatItem) bool {
	return it.Type == "message" && !it.PersonaStop && (it.Role == "user" || it.Role == "assistant")
}

func filterNavMessages(items []providers.ChatItem) []providers.ChatItem {
	if len(items) == 0 {
		return nil
	}
	out := items[:0]
	for _, it := range items {
		if isNavMessage(&it) {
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
	// Jump across long tool strings. A quote ends the string after an
	// even number of consecutive backslashes.
	for i++; i < len(b); {
		n := bytes.IndexByte(b[i:], '"')
		if n < 0 {
			break
		}
		quote := i + n
		start := quote
		for start > i && b[start-1] == '\\' {
			start--
		}
		if (quote-start)%2 == 0 {
			return quote + 1, true
		}
		i = quote + 1
	}
	return len(b), false
}

// Skip a member or array element up to its delimiter. The cache walks
// validated JSON; navigation can also encounter an incomplete object.
func chatValueEnd(line []byte, i int) int {
	depth := 0
	for ; i < len(line); i++ {
		switch line[i] {
		case '"':
			i, _ = navSkipJSONString(line, i)
			i--
		case '{', '[':
			depth++
		case '}', ']', ',':
			if depth == 0 {
				return i
			}
			if line[i] != ',' {
				depth--
			}
		}
	}
	return len(line)
}

// Walk top-level object fields without materializing their values.
func chatFields(line []byte, object int, visit func(key []byte, value int)) bool {
	if object >= len(line) || line[object] != '{' {
		return false
	}
	for i := navSkipSpace(line, object+1); i < len(line); {
		if line[i] == '}' {
			return true
		}
		end, ok := navSkipJSONString(line, i)
		if !ok {
			return false
		}
		colon := navSkipSpace(line, end)
		if colon >= len(line) || line[colon] != ':' {
			return false
		}
		value := navSkipSpace(line, colon+1)
		key := line[i+1 : end-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			var decoded string
			if json.Unmarshal(line[i:end], &decoded) != nil {
				return false
			}
			key = []byte(decoded)
		}
		visit(key, value)
		i = chatValueEnd(line, value)
		if i < len(line) && line[i] == ',' {
			i = navSkipSpace(line, i+1)
		}
	}
	return false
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
