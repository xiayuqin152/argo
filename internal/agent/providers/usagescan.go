package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

// NativeUsage is one model-call token record read from a native transcript.
// It is deliberately narrower than a transcript record: only the accounting
// the usage statistics need, with no prompts, tool output or file paths.
//
// Claude Code writes the accounting on assistant records (message.usage).
// Codex can report the same call in token_count and token_usage_record.
type NativeUsage struct {
	At         time.Time
	Model      string
	CWD        string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	// Claude supplies a message key. For Codex only a provider-scoped
	// response ID identifies copies across files. A late ID can turn
	// an already counted anonymous call into a copy.
	Key          string
	ResponseHash uint64
	Previous     *UsageCounters
	// Delta adjusts an already counted call in its original bucket. Claude
	// split messages add increases. Codex detail can also subtract estimated
	// input as it identifies output and cache tokens.
	Delta bool
}

// NativeUpstreamError is one actual upstream failure in a native transcript.
// Detail is deliberately excluded: only a bounded category survives.
type NativeUpstreamError struct {
	At    time.Time
	Model string
	CWD   string
	Kind  string
	Key   string
}

// Usage and failures share one ownership index. Distinguish the two even
// when both occur on the same native message. Only the 64-bit FNV-1a hash
// is retained by the index, including its incremental split-message cursor.
func usageHash(kind byte, key string) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := (offset64 ^ uint64(kind)) * prime64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	return h
}

func (r NativeUsage) KeyHash() uint64 {
	if r.Key != "" {
		return usageHash('m', r.Key)
	}
	return r.ResponseHash
}

func (r NativeUsage) ClaimsKey() bool {
	return (!r.Delta || r.Previous != nil) && (r.ResponseHash != 0 || r.Key != "")
}
func (e NativeUpstreamError) KeyHash() uint64 { return usageHash('e', e.Key) }

// ClaudeMessage is the last Claude message a scanner reported: its key hash, the
// first line's attribution and the counters reported so far. The usage index
// keeps it per transcript so a reply split across an incremental read still
// adds its later lines.
type ClaudeMessage struct {
	Hash       uint64    `json:"k"`
	At         time.Time `json:"at"`
	Model      string    `json:"m,omitempty"`
	CWD        string    `json:"c,omitempty"`
	Input      int64     `json:"i,omitempty"`
	Output     int64     `json:"o,omitempty"`
	CacheRead  int64     `json:"r,omitempty"`
	CacheWrite int64     `json:"w,omitempty"`
}

// CodexTotal keeps the latest call and, only while its split is waiting
// for input, the preceding charge. Both can receive further reports.
type CodexTotal struct {
	CodexCall   `json:"last"`
	Charged     *CodexCall `json:"b,omitempty"`
	Pending     *CodexCall `json:"p,omitempty"`
	LastOrdinal int64      `json:"ord,omitempty"`
}

// CodexCall holds one call's counters and attribution. Only Total is cumulative.
type CodexCall struct {
	queued bool      // in this read's batch, cleared before publication
	Total  int64     `json:"t"`
	At     time.Time `json:"at"`
	Model  string    `json:"m,omitempty"`
	CWD    string    `json:"c,omitempty"`
	UsageCounters
	BaseTotal    int64  `json:"bt,omitempty"` // -1 when the prefix was not measured
	BaseInput    int64  `json:"bi,omitempty"`
	BaseRead     int64  `json:"br,omitempty"`
	BaseWrite    int64  `json:"bw,omitempty"`
	Ordinal      int64  `json:"ord,omitempty"`
	ResponseHash uint64 `json:"k,omitempty"`
	// Preserve the sources of a split, including explicit zeroes.
	// A later correction to an earlier call can change a derived split.
	ReadSource  cacheSource `json:"cr,omitempty"`
	WriteSource cacheSource `json:"cw,omitempty"`
	ThreadRead  int64       `json:"tr,omitempty"`
	ThreadWrite int64       `json:"tw,omitempty"`
	Gap         bool        `json:"gap,omitempty"` // prefix reconstructed from a measured end
}

// ErrNativeUsageReset means the transcript was truncated or replaced since the
// scanner's offset. The caller must discard this file's previous records and
// read it again from the beginning.
var ErrNativeUsageReset = errTruncated

// UsageScanner reads one native transcript incrementally and returns the
// token accounting records appended since the previous read. It reuses the
// same JSONL reader and record shapes as the live Agent parsers; it never
// writes or repairs a native file.
type UsageScanner struct {
	meterAttribution
	engine string
	file   jsonlFile
	// seen holds the counters reported per Claude message key in this read
	// (plus a resumed one); last is the most recent key.
	seen map[uint64]*ClaudeMessage
	last *ClaudeMessage

	snapshot codexLedger
	unpaired []uint64
	upstream []NativeUpstreamError
}

// NewUsageScanner starts at offset, carrying the model and cwd last seen
// before that offset so Codex token_count records keep their attribution
// across an incremental read.
func NewUsageScanner(engine, path string, offset int64, model, cwd string) *UsageScanner {
	s := &UsageScanner{
		engine:           engine,
		file:             newMeterFile(engine, path, offset),
		seen:             map[uint64]*ClaudeMessage{},
		meterAttribution: newMeterAttribution(engine, path, offset, model, cwd),
	}
	s.snapshot.CodexCall = &CodexCall{}
	if engine == "codex" && offset > 0 {
		s.snapshot.BaseTotal = -1 // ResumeCodexTotal supplies the prefix when available.
	}
	return s
}

// ResumeCodexTotal carries the last cumulative snapshot seen before offset so
// a duplicate token_count appended after a previous read is still recognised.
func (s *UsageScanner) ResumeCodexTotal(total CodexTotal, ok bool) {
	if !ok {
		total = CodexTotal{}
	}
	var pending *CodexCall
	if total.Pending != nil {
		p := *total.Pending
		pending = &p
	}
	s.snapshot = codexLedger{CodexCall: &total.CodexCall, Pending: pending, LastOrdinal: total.LastOrdinal, resumed: ok, savedOrdinal: total.LastOrdinal}
	if total.Charged != nil {
		c := *total.Charged
		s.snapshot.past = []*CodexCall{&c}
		s.snapshot.indexResponse(c.ResponseHash, 0)
	}
	s.snapshot.indexResponse(total.ResponseHash, len(s.snapshot.past))
}

// ResumeClaudeMessage carries the last message reported before offset so its
// later lines appended after the previous read still add their increase.
func (s *UsageScanner) ResumeClaudeMessage(m ClaudeMessage) {
	s.seen[m.Hash] = &m
	s.last = &m
}

// ClaudeMessage is the last Claude message this scanner reported (or
// resumed). ok is false when there is none.
func (s *UsageScanner) ClaudeMessage() (ClaudeMessage, bool) {
	if s.last != nil {
		return *s.last, true
	}
	return ClaudeMessage{}, false
}

// ClaudeMessages iterates the counted maxima for keyed messages in this
// scanner. Session queries use them to exclude copies in subagent files.
func (s *UsageScanner) ClaudeMessages(yield func(ClaudeMessage) bool) {
	for _, msg := range s.seen {
		if !yield(*msg) {
			return
		}
	}
}

// A completed call carries its own prefix. Only an unfinished one
// still needs the preceding call in the persisted cursor.
func (s *UsageScanner) CodexTotal() (CodexTotal, bool) {
	c := CodexTotal{CodexCall: *s.snapshot.CodexCall, LastOrdinal: s.snapshot.LastOrdinal}
	if s.snapshot.Pending != nil {
		p := *s.snapshot.Pending
		c.Pending = &p
	}
	if n := len(s.snapshot.past); n > 0 && !c.complete() {
		prev := *s.snapshot.past[n-1]
		c.Charged = &prev
	}
	return c, c.Total > 0 || c.LastOrdinal > 0 || c.Pending != nil
}

// UnpairedCodexIDs are ID-only reports outside the restored cursor.
func (s *UsageScanner) UnpairedCodexIDs() []uint64 { return s.unpaired }

// UpstreamErrors returns only errors from the latest Read. Existing token
// consumers can ignore them without changing their accounting behavior.
func (s *UsageScanner) UpstreamErrors() []NativeUpstreamError {
	return slices.Clone(s.upstream)
}

// Offset is the byte position after the last complete record read.
func (s *UsageScanner) Offset() int64 { return s.file.offset }

// FileInfo is the stat of the open transcript used for this cursor.
func (s *UsageScanner) FileInfo() os.FileInfo { return s.file.identity }

// Checkpoint identifies the consumed bytes on a Codex append.
func (s *UsageScanner) Checkpoint() string { return s.file.checkpoint }

// Model is the latest model named by the transcript (Codex turn_context).
func (s *UsageScanner) Model() string { return s.model }

// CWD is the latest working directory named by the transcript.
func (s *UsageScanner) CWD() string { return s.cwd }

// Read returns the new accounting records. A malformed line is skipped and
// reported through the returned error, while later complete records are still
// returned and the offset advances; ErrNativeUsageReset is different and means
// the caller must restart this file.
func (s *UsageScanner) Read() ([]NativeUsage, error) {
	return s.ReadContext(context.Background())
}

// Complete distinguishes malformed-line warnings at EOF from interrupted
// reads. An unterminated final line stays behind Offset until completed.
func (s *UsageScanner) Complete() bool { return s.file.eof }

// ReadContext stops between records and while assembling large records.
func (s *UsageScanner) ReadContext(ctx context.Context) ([]NativeUsage, error) {
	s.file.ctx = ctx
	defer func() { s.file.ctx = nil }()
	s.upstream = nil
	s.unpaired = nil
	var out []NativeUsage
	var batch codexBatch
	emit := batch.add
	err := s.file.readRecords(func(prefix []byte) bool { return usageRelevant(s.engine, prefix) }, func(line []byte) error {
		switch s.engine {
		case "claude":
			return s.claude(line, &out)
		case "codex":
			return s.codex(line, emit)
		}
		return nil
	})
	if s.engine == "codex" {
		s.snapshot.compact()
		out = batch.usage()
	}
	return out, err
}

// usageRelevant is the cheap prefilter: it avoids JSON-decoding the large
// tool/attachment records that dominate a transcript. Claude's "type" and
// "usage" fields often follow a >256 KiB message object, so a truncated prefix
// (missing trailing '\n' on bufio.ErrBufferFull) rejects only records whose
// leading metadata already rules out "assistant" (such as >8 MiB user image
// lines), and jsonlFile.readRecords re-checks usageRelevant on the complete
// assembled line before json.Unmarshal.
func usageRelevant(engine string, line []byte) bool {
	switch engine {
	case "claude":
		if len(line) == 0 || line[len(line)-1] != '\n' {
			topType, _, msgRole := claudeLeadingMeta(line)
			if len(topType) > 0 && string(topType) != "assistant" {
				return false
			}
			if len(msgRole) > 0 && string(msgRole) != "assistant" {
				return false
			}
			return true
		}
		if typ := leadingStringField(line, "type"); len(typ) > 0 && string(typ) != "assistant" {
			return false
		}
		return bytes.Contains(line, []byte(`"usage"`)) || bytes.Contains(line, []byte(`"isApiErrorMessage"`))
	case "codex":
		return codexMeterRecord(line, false)
	}
	return false
}

// codexMeterRecord skips known-irrelevant records without searching tool
// output for billing markers. If payload or info comes before type, keep
// the record so the typed decoder can see fields past the first chunk.
func codexMeterRecord(line []byte, live bool) bool {
	partial := len(line) == 0 || line[len(line)-1] != '\n'
	switch string(leadingStringField(line, "type")) {
	case "":
		return partial || bytes.Contains(line, []byte(`"type"`))
	case "session_meta", "turn_context", "token_usage_record":
		return true
	case "event_msg":
		_, payload, _ := codexLeadingTypes(line)
		switch string(payload) {
		case "", "token_count", "task_complete", "thread_settings_applied":
			return true
		case "task_started", "user_message", "turn_aborted":
			return live
		}
	case "response_item":
		if !live {
			return false
		}
		// Most response items are messages, often with inline images.
		// Only tool outputs mark a dispatch, even when the content is huge.
		if _, payload, _ := codexLeadingTypes(line); len(payload) > 0 {
			return bytes.HasSuffix(payload, []byte("_call_output"))
		}
		return partial || bytes.Contains(line, []byte(`_call_output"`))
	}
	return false
}

type claudeUsageLine struct {
	Type              string `json:"type"`
	Timestamp         string `json:"timestamp"`
	CWD               string `json:"cwd"`
	UUID              string `json:"uuid"`
	RequestID         string `json:"requestId"`
	IsAPIErrorMessage bool   `json:"isApiErrorMessage"`
	Error             string `json:"error"`
	Message           *struct {
		ID      string        `json:"id"`
		Model   string        `json:"model"`
		Content claudeRawJSON `json:"content"`
		Usage   *struct {
			Input      json.Number `json:"input_tokens"`
			Output     json.Number `json:"output_tokens"`
			CacheRead  json.Number `json:"cache_read_input_tokens"`
			CacheWrite json.Number `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

func (s *UsageScanner) claude(line []byte, out *[]NativeUsage) error {
	var r claudeUsageLine
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	if r.Type != "assistant" {
		return nil
	}
	if r.CWD != "" {
		s.cwd = r.CWD
	}
	var msgIDStr, model string
	var contentRaw claudeRawJSON
	if r.Message != nil {
		msgIDStr = r.Message.ID
		model = r.Message.Model
		contentRaw = r.Message.Content
	}
	synthetic := model == "<synthetic>"
	if synthetic {
		model = ""
	}
	key := firstString(msgIDStr, r.RequestID, r.UUID)
	if model != "" {
		s.model = model
	}
	if r.IsAPIErrorMessage {
		var content any
		if len(contentRaw) > 0 {
			_ = json.Unmarshal(contentRaw, &content)
		}
		s.noteUpstreamError(when(r.Timestamp), firstString(model, s.model), key, r.Error, contentText(content), false)
	}
	if synthetic || r.IsAPIErrorMessage || r.Message == nil || r.Message.Usage == nil {
		return nil
	}
	u := r.Message.Usage
	input := numberCount(u.Input)
	output := numberCount(u.Output)
	read := numberCount(u.CacheRead)
	write := numberCount(u.CacheWrite)
	if input == 0 && output == 0 && read == 0 && write == 0 {
		return nil
	}
	hash := usageHash('m', key)
	if m := s.seen[hash]; key != "" && m != nil {
		// A repeated line of one message: count each counter's maximum once.
		d := NativeUsage{At: m.At, Model: m.Model, CWD: m.CWD, Key: key, Delta: true,
			Input: grow(&m.Input, input), Output: grow(&m.Output, output),
			CacheRead: grow(&m.CacheRead, read), CacheWrite: grow(&m.CacheWrite, write)}
		s.last = m
		if d.Input != 0 || d.Output != 0 || d.CacheRead != 0 || d.CacheWrite != 0 {
			*out = append(*out, d)
		}
		return nil
	}
	// Only split lines of the same message inherit its model. A new
	// message without a model has no price key.
	rec := NativeUsage{
		At: when(r.Timestamp), Model: model,
		CWD: s.cwd, Input: input, Output: output, CacheRead: read, CacheWrite: write, Key: key,
	}
	if key != "" {
		s.last = &ClaudeMessage{Hash: hash, At: rec.At, Model: rec.Model, CWD: rec.CWD,
			Input: input, Output: output, CacheRead: read, CacheWrite: write}
		s.seen[hash] = s.last
	}
	*out = append(*out, rec)
	return nil
}

// grow raises *counted to v when v is larger and returns the increase.
func grow(counted *int64, v int64) int64 {
	if v <= *counted {
		return 0
	}
	d := v - *counted
	*counted = v
	return d
}

func (s *UsageScanner) noteUpstreamError(at time.Time, model, key, kind, text string, structuredQuota bool) {
	category, ok := ClassifyUpstreamError(s.engine, kind, text, at, structuredQuota)
	if !ok {
		return
	}
	s.recordUpstreamError(at, model, key, category)
}

func (s *UsageScanner) recordUpstreamError(at time.Time, model, key, category string) {
	if key != "" {
		key = s.engine + "\x00" + key
	}
	s.upstream = append(s.upstream, NativeUpstreamError{At: at, Model: firstString(model, s.model), CWD: s.cwd, Kind: category, Key: key})
}

type codexUsageNumbers struct {
	Input      json.Number `json:"input_tokens"`
	Output     json.Number `json:"output_tokens"`
	Total      json.Number `json:"total_tokens"`
	CacheRead  json.Number `json:"cached_input_tokens"`
	CacheWrite json.Number `json:"cache_write_input_tokens"`
}

type codexCountInfo struct {
	codexModelFields
	Last  *codexUsageNumbers `json:"last_token_usage"`
	Total *codexUsageNumbers `json:"total_token_usage"`
}

type codexResponseUsage struct {
	ResponseID string             `json:"response_id"`
	Usage      *codexUsageNumbers `json:"usage"`
	Thread     *codexUsageNumbers `json:"thread_token_usage"`
}

func (u *codexUsageNumbers) tokens() codexTokens {
	if u == nil {
		return codexTokens{}
	}
	return codexTokens{
		Input: numberCount(u.Input), Output: numberCount(u.Output), Gross: numberCount(u.Total),
		Read: numberCount(u.CacheRead), Write: numberCount(u.CacheWrite),
		hasInput: u.Input != "", hasOutput: u.Output != "", Cached: u.CacheRead != "", Written: u.CacheWrite != "",
	}.measured()
}

// UsageCounters holds disjoint per-call counts. Quality distinguishes
// reported components from an estimate made from total_tokens alone.
type UsageCounters struct {
	Input      int64        `json:"i,omitempty"`
	Output     int64        `json:"o,omitempty"`
	CacheRead  int64        `json:"r,omitempty"`
	CacheWrite int64        `json:"w,omitempty"`
	Quality    UsageQuality `json:"q"`
	// Only an incoming report needs to distinguish zero from omission.
	zeroRead, zeroWrite bool
	cacheOnlyTotal      int64

	// A cache split without input is carried across scans, not billed.
	PendingRead  int64 `json:"pr,omitempty"`
	PendingWrite int64 `json:"pw,omitempty"`
	Inferred     bool  `json:"inferred,omitempty"`
}

func (t codexTokens) counters() UsageCounters {
	c := UsageCounters{Quality: UsageComponents, Output: t.Output,
		zeroRead: t.Cached && t.Read == 0, zeroWrite: t.Written && t.Write == 0}
	if t.hasInput {
		c.Input, c.CacheRead, c.CacheWrite = t.uncached(), t.Read, t.Write
	} else {
		c.PendingRead, c.PendingWrite = t.Read, t.Write
	}
	if t.Input == 0 && t.Output == 0 {
		switch {
		case !t.hasInput && (t.Cached || t.Written):
			// A supplied split can also correct the previous call to zero.
			c.cacheOnlyTotal = t.Gross
		case t.Gross > 0:
			c.Input, c.Quality = t.Gross, UsageTotalOnly
		default:
			c.Quality = UsageUnknown
		}
	}
	return c
}

func (u UsageCounters) measuredInput() int64 {
	if u.Quality != UsageComponents {
		return 0
	}
	return u.Input + u.CacheRead + u.CacheWrite
}

// MergeCodex combines reports of one call. Cache fields subdivide raw input,
// so maximizing the uncached input would double bill a late split. Measured
// input or output replaces a total-only estimate even when it is smaller.
func (u UsageCounters) MergeCodex(v UsageCounters) UsageCounters {
	if v.Quality == UsageUnknown {
		return u
	}
	// Either measured component can be the first to disprove an
	// estimated prefix. Keep it when the other component arrives later.
	if u.Inferred && !v.Inferred && (v.measuredInput() > 0 || v.Output > 0) {
		u.Input, u.Output, u.Quality = 0, 0, UsageUnknown
	}
	t := codexTokens{Input: max(u.measuredInput(), v.measuredInput()), Output: max(u.Output, v.Output),
		Read: v.CacheRead + v.PendingRead, Write: v.CacheWrite + v.PendingWrite}
	t.Cached, t.Written = t.Read > 0 || v.zeroRead, t.Write > 0 || v.zeroWrite
	t = t.withCache(codexTokens{Read: u.CacheRead + u.PendingRead, Write: u.CacheWrite + u.PendingWrite})
	if t.Input > 0 {
		t = t.normalized()
		return UsageCounters{Quality: UsageComponents, Input: t.uncached(), Output: t.Output, CacheRead: t.Read, CacheWrite: t.Write,
			Inferred: v.Inferred || u.Inferred && v.measuredInput() == 0}
	}
	c := UsageCounters{PendingRead: t.Read, PendingWrite: t.Write}
	switch {
	case t.Output > 0:
		c.Output, c.Quality = t.Output, UsageComponents
	case u.Quality == UsageTotalOnly:
		c.Input, c.Quality = u.Input, UsageTotalOnly
	case v.Quality == UsageTotalOnly:
		c.Input, c.Quality = v.Input, UsageTotalOnly
	case v.cacheOnlyTotal > 0:
		c.Input, c.Quality = v.cacheOnlyTotal, UsageTotalOnly
	}
	return c
}

// A settings update can also change only the effort. Only a non-empty
// model declaration supersedes the context of the preceding turn.
type codexModelContext struct {
	Type string `json:"type"`
	codexModelFields
	CWD            string            `json:"cwd"`
	ModelProvider  string            `json:"model_provider"`
	ThreadSettings codexModelFields  `json:"thread_settings"`
	HistoryStart   codexHistoryStart `json:"subagent_history_start_ordinal"`
}

type meterAttribution struct {
	model, cwd, provider string
	startOrdinal         codexHistoryStart
}

// A restored statistics cursor and a live backfill can both start past
// session_meta. Backfill may start at a copied model selection, leaving
// the child's header as its only local context until the next turn.
func newMeterAttribution(engine, path string, offset int64, model, cwd string) meterAttribution {
	if engine == "claude" && model == "<synthetic>" {
		model = ""
	}
	a := meterAttribution{model: model, cwd: cwd}
	if engine != "codex" || offset == 0 {
		return a
	}
	meta, err := readCodexMetaWire(path)
	if err != nil {
		return a // Headerless transcripts also carry usage.
	}
	a.provider, a.startOrdinal = meta.ModelProvider, meta.historyStart()
	if a.startOrdinal > 0 {
		a.model = firstString(model, meta.name())
		a.cwd = firstString(cwd, meta.CWD)
	}
	return a
}

// Only the rollout's own first header defines its cutoff. Inherited
// settings must not change the model or directory for local calls.
func (a *meterAttribution) acceptCodex(start int64, kind string, ordinal float64, p *codexModelContext) bool {
	if start == 0 && kind == "session_meta" {
		a.provider, a.startOrdinal = p.ModelProvider, p.HistoryStart
	} else if a.startOrdinal.inherited(ordinal) {
		return false
	}
	if name := p.declaredModel(kind); name != "" {
		a.model = name
	}
	if (kind == "session_meta" || kind == "turn_context") && p.CWD != "" {
		a.cwd = p.CWD
	}
	return true
}

// Totals and ordinals are local to one rollout. Only a response ID
// identifies copies across files from the same provider.
func (a *meterAttribution) responseKey(id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	if a.provider == "" {
		return id
	}
	return a.provider + "\x00" + id
}

func (p *codexModelContext) declaredModel(kind string) string {
	switch kind {
	case "turn_context", "session_meta":
		return p.name()
	case "event_msg":
		if p.Type == "thread_settings_applied" {
			return p.ThreadSettings.name()
		}
	}
	return ""
}

type codexUsageLine struct {
	Type      string  `json:"type"`
	Ordinal   float64 `json:"ordinal"`
	Timestamp string  `json:"timestamp"`
	Payload   *struct {
		codexModelContext
		codexResponseUsage
		TurnID string          `json:"turn_id"`
		ID     string          `json:"id"`
		Error  codexRawJSON    `json:"error"`
		Info   *codexCountInfo `json:"info"`
	} `json:"payload"`
}

// Publish one row per call. An adjustment to an unpublished charge only
// updates that call. For an older charge retain its original counters once.
type codexBatch []codexChange

type codexChange struct {
	call    *CodexCall
	before  *UsageCounters
	knownID bool
}

func (b *codexBatch) add(c *CodexCall, prev CodexCall, _ UsageCounters, _ bool) {
	if c.queued || c.Quality == UsageUnknown || c.UsageCounters == prev.UsageCounters && c.ResponseHash == prev.ResponseHash {
		return
	}
	c.queued = true
	var before *UsageCounters
	if prev.Quality != UsageUnknown {
		u := prev.UsageCounters
		before = &u
	}
	*b = append(*b, codexChange{c, before, prev.ResponseHash != 0})
}

func (b codexBatch) usage() []NativeUsage {
	if len(b) == 0 {
		return nil
	}
	out := make([]NativeUsage, 0, len(b))
	for _, change := range b {
		c := change.call
		c.queued = false
		e := NativeUsage{At: c.At, Model: c.Model, CWD: c.CWD, ResponseHash: c.ResponseHash, Input: c.Input, Output: c.Output, CacheRead: c.CacheRead, CacheWrite: c.CacheWrite}
		if p := change.before; p != nil {
			e.Delta = true
			e.Input -= p.Input
			e.Output -= p.Output
			e.CacheRead -= p.CacheRead
			e.CacheWrite -= p.CacheWrite
			if !change.knownID && e.ResponseHash != 0 {
				e.Previous = p
			} else if e.Input == 0 && e.Output == 0 && e.CacheRead == 0 && e.CacheWrite == 0 {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func (s *UsageScanner) codex(line []byte, emit codexEmit) error {
	var r codexUsageLine
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	if r.Payload == nil {
		return nil
	}
	p := r.Payload
	if !s.acceptCodex(s.file.recordStart, r.Type, r.Ordinal, &p.codexModelContext) {
		return nil
	}
	var report codexReport
	cwd := s.cwd
	switch r.Type {
	case "token_usage_record":
		report = responseReport(s.responseKey(p.ResponseID), p.Usage.tokens(), p.Thread.tokens())
	case "event_msg":
		if p.Type == "task_complete" {
			var detail object
			if len(p.Error) > 0 {
				_ = json.Unmarshal(p.Error, &detail)
			}
			message := str(detail["message"])
			key := firstString(p.TurnID, p.ID)
			at := when(r.Timestamp)
			if category, ok := upstreamCategory(classifyCodexError(detail["codex_error_info"], message, at), message); ok {
				s.recordUpstreamError(at, s.model, key, category)
			}
		}
		if p.Type != "token_count" || p.Info == nil || p.Info.Last == nil && !s.snapshot.local {
			return nil
		}
		cwd = firstString(p.CWD, cwd)
		report = countReport(r.Ordinal, p.Info.Last.tokens(), p.Info.Total.tokens())
		report.callModel = p.Info.name()
	default:
		return nil
	}
	result, err := s.snapshot.record(&s.file, report, when(r.Timestamp), s.model, cwd, emit)
	if result == currentCall {
		s.cwd = cwd
	} else if report.hash != 0 && s.snapshot.resumed &&
		(result == timingOnly && report.sum.Gross == 0 || result == ignoredCall) {
		if _, known := s.snapshot.ids[report.hash]; !known && report.hash != s.snapshot.ResponseHash {
			s.unpaired = append(s.unpaired, report.hash)
		}
	}
	return err
}

func firstString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// tokenCount accepts only finite, non-negative JSON numbers. Values are
// bounded before conversion so a malformed record can never overflow an int64.
func tokenCount(v any) int64 {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case float32:
		f = float64(x)
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		return 0
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 9e15 {
		return 0
	}
	return int64(f)
}
