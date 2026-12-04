package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
)

// NativeUsage is one model-call token record read from a native transcript.
// It is deliberately narrower than a transcript record: only the accounting
// the usage statistics need, with no prompts, tool output or file paths.
//
// Claude Code writes the accounting on assistant records (message.usage).
// Codex writes it on event_msg token_count records (payload.info.last_token_usage,
// the per-call delta — never the cumulative total_token_usage).
type NativeUsage struct {
	At         time.Time
	Model      string
	CWD        string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	// Key is the native message identity when the CLI provides one (Claude's
	// message.id / requestId / uuid). Aggregation uses it to count one model
	// call once even when a transcript repeats the record. Codex token_count
	// records have no identity, so Key is empty and CodexTotal carries the
	// repeated-snapshot guard instead.
	Key string
	// Delta marks a later line of a Claude message already reported. Some
	// gateways (kiro) write one reply as several lines with the same
	// message.id whose counters grow, the first lines often with output 0.
	// The counters are then the increase of each counter's maximum over
	// what was already reported, and At, Model and CWD are the message's
	// first line, so the increase lands in the same bucket and is not a new
	// request.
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

// ClaudeMessage is the last Claude message a scanner reported: its key, the
// first line's attribution and the counters reported so far. The usage index
// keeps it per transcript so a reply split across an incremental read still
// adds its later lines.
type ClaudeMessage struct {
	Key        string    `json:"k"`
	At         time.Time `json:"at"`
	Model      string    `json:"m,omitempty"`
	CWD        string    `json:"c,omitempty"`
	Input      int64     `json:"i,omitempty"`
	Output     int64     `json:"o,omitempty"`
	CacheRead  int64     `json:"r,omitempty"`
	CacheWrite int64     `json:"w,omitempty"`
}

// CodexTotal is one token_count's cumulative total_token_usage snapshot.
// Codex can emit token_count more than once for the same call, so a snapshot
// equal to the previous one describes no new tokens. The scanner keeps the
// last snapshot per transcript and resumes it across incremental reads.
type CodexTotal struct {
	Input     int64
	CacheRead int64
	Output    int64
	Total     int64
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
	engine string
	file   jsonlFile
	// seen holds the counters reported per Claude message key in this read
	// (plus a resumed one); last is the most recent key.
	seen  map[string]*ClaudeMessage
	last  string
	model string
	cwd   string
	// total and hasTotal are the last Codex cumulative snapshot, including one
	// carried from the previous incremental read.
	total    CodexTotal
	hasTotal bool
	upstream []NativeUpstreamError
}

// NewUsageScanner starts at offset, carrying the model and cwd last seen
// before that offset so Codex token_count records keep their attribution
// across an incremental read.
func NewUsageScanner(engine, path string, offset int64, model, cwd string) *UsageScanner {
	return &UsageScanner{
		engine: engine,
		file:   jsonlFile{path: path, offset: offset},
		seen:   map[string]*ClaudeMessage{},
		model:  model,
		cwd:    cwd,
	}
}

// ResumeCodexTotal carries the last cumulative snapshot seen before offset so
// a duplicate token_count appended after a previous read is still recognised.
func (s *UsageScanner) ResumeCodexTotal(total CodexTotal, ok bool) {
	s.total, s.hasTotal = total, ok
}

// ResumeClaudeMessage carries the last message reported before offset so its
// later lines appended after the previous read still add their increase.
func (s *UsageScanner) ResumeClaudeMessage(m ClaudeMessage) {
	if m.Key == "" {
		return
	}
	s.seen[m.Key] = &m
	s.last = m.Key
}

// ClaudeMessage is the last Claude message this scanner reported (or
// resumed). ok is false when there is none.
func (s *UsageScanner) ClaudeMessage() (ClaudeMessage, bool) {
	if m := s.seen[s.last]; m != nil {
		return *m, true
	}
	return ClaudeMessage{}, false
}

// CodexTotal is the last cumulative snapshot this scanner saw (or resumed).
// ok is false when the transcript carries no total_token_usage at all.
func (s *UsageScanner) CodexTotal() (CodexTotal, bool) { return s.total, s.hasTotal }

// UpstreamErrors returns only errors from the latest Read. Existing token
// consumers can ignore them without changing their accounting behavior.
func (s *UsageScanner) UpstreamErrors() []NativeUpstreamError {
	return slices.Clone(s.upstream)
}

// Offset is the byte position after the last complete record read.
func (s *UsageScanner) Offset() int64 { return s.file.offset }

// Model is the latest model named by the transcript (Codex turn_context).
func (s *UsageScanner) Model() string { return s.model }

// CWD is the latest working directory named by the transcript.
func (s *UsageScanner) CWD() string { return s.cwd }

// Read returns the new accounting records. A malformed line is skipped and
// reported through the returned error, while later complete records are still
// returned and the offset advances; ErrNativeUsageReset is different and means
// the caller must restart this file.
func (s *UsageScanner) Read() ([]NativeUsage, error) {
	s.upstream = nil
	var out []NativeUsage
	err := s.file.readRecords(func(prefix []byte) bool { return usageRelevant(s.engine, prefix) }, func(line []byte) error {
		switch s.engine {
		case "claude":
			return s.claude(line, &out)
		case "codex":
			return s.codex(line, &out)
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrNativeUsageReset) {
		// A corrupt line must not hide the records that were read.
		return out, err
	}
	return out, err
}

var (
	usageMarkerAPIError     = []byte(`"isApiErrorMessage":true`)
	usageMarkerAssistant    = []byte(`"assistant"`)
	usageMarkerUsage        = []byte(`"usage"`)
	usageMarkerTokenCount   = []byte(`"token_count"`)
	usageMarkerTaskComplete = []byte(`"task_complete"`)
	usageMarkerSessionMeta  = []byte(`"session_meta"`)
	usageMarkerTurnContext  = []byte(`"turn_context"`)
)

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
		return bytes.Contains(line, usageMarkerAPIError) ||
			bytes.Contains(line, usageMarkerAssistant) && bytes.Contains(line, usageMarkerUsage)
	case "codex":
		head := line
		if len(head) > 2048 {
			head = head[:2048]
		}
		return bytes.Contains(head, usageMarkerTokenCount) ||
			bytes.Contains(head, usageMarkerTaskComplete) ||
			bytes.Contains(head, usageMarkerSessionMeta) ||
			bytes.Contains(head, usageMarkerTurnContext)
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
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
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
	var contentRaw json.RawMessage
	if r.Message != nil {
		msgIDStr = r.Message.ID
		model = r.Message.Model
		contentRaw = r.Message.Content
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
	if r.Message == nil || r.Message.Usage == nil {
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
	if m := s.seen[key]; key != "" && m != nil {
		// A repeated line of one message: count each counter's maximum once.
		d := NativeUsage{At: m.At, Model: m.Model, CWD: m.CWD, Key: key, Delta: true,
			Input: grow(&m.Input, input), Output: grow(&m.Output, output),
			CacheRead: grow(&m.CacheRead, read), CacheWrite: grow(&m.CacheWrite, write)}
		s.last = key
		if d.Input != 0 || d.Output != 0 || d.CacheRead != 0 || d.CacheWrite != 0 {
			*out = append(*out, d)
		}
		return nil
	}
	rec := NativeUsage{
		At: when(r.Timestamp), Model: firstString(model, s.model),
		CWD: s.cwd, Input: input, Output: output, CacheRead: read, CacheWrite: write, Key: key,
	}
	if key != "" {
		s.seen[key] = &ClaudeMessage{Key: key, At: rec.At, Model: rec.Model, CWD: rec.CWD,
			Input: input, Output: output, CacheRead: read, CacheWrite: write}
		s.last = key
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
	CacheRead  json.Number `json:"cached_input_tokens"`
	Output     json.Number `json:"output_tokens"`
	Total      json.Number `json:"total_tokens"`
}

type codexUsageLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   *struct {
		Type      string          `json:"type"`
		CWD       string          `json:"cwd"`
		Model     string          `json:"model"`
		ModelName string          `json:"model_name"`
		TurnID    string          `json:"turn_id"`
		ID        string          `json:"id"`
		Error     json.RawMessage `json:"error"`
		Info      *struct {
			Model           string             `json:"model"`
			ModelName       string             `json:"model_name"`
			LastTokenUsage  *codexUsageNumbers `json:"last_token_usage"`
			TotalTokenUsage *codexUsageNumbers `json:"total_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

func (s *UsageScanner) codex(line []byte, out *[]NativeUsage) error {
	var r codexUsageLine
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	if r.Payload == nil {
		return nil
	}
	p := r.Payload
	switch r.Type {
	case "session_meta", "turn_context":
		if p.CWD != "" {
			s.cwd = p.CWD
		}
		if model := firstString(p.Model, p.ModelName); model != "" {
			s.model = model
		}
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
		if p.Type != "token_count" {
			return nil
		}
		if p.CWD != "" {
			s.cwd = p.CWD
		}
		if p.Info == nil || p.Info.LastTokenUsage == nil {
			return nil
		}
		u := p.Info.LastTokenUsage
		input := numberCount(u.Input)
		read := numberCount(u.CacheRead)
		output := numberCount(u.Output)
		total := numberCount(u.Total)
		if input == 0 && output == 0 && read == 0 && total == 0 {
			return nil
		}
		// Codex can repeat the same token_count event for one call. Without a
		// message id, an unchanged cumulative total_token_usage is the only
		// identity available: it means no new tokens since the last event.
		if c := p.Info.TotalTokenUsage; c != nil {
			snapshot := CodexTotal{
				Input:     numberCount(c.Input),
				CacheRead: numberCount(c.CacheRead),
				Output:    numberCount(c.Output),
				Total:     numberCount(c.Total),
			}
			if s.hasTotal && snapshot == s.total {
				return nil
			}
			s.total, s.hasTotal = snapshot, true
		}
		// cached_input_tokens is a subset of input_tokens. The statistics
		// keep input as the uncached part so the four counters add up to the
		// billable token total without double counting.
		input, read, _, _ = normalizeCodexInput(input, output, read, 0, total)
		if model := firstString(p.Info.Model, p.Info.ModelName); s.model == "" && model != "" {
			s.model = model
		}
		*out = append(*out, NativeUsage{
			At: when(r.Timestamp), Model: s.model, CWD: s.cwd,
			Input: input, Output: output, CacheRead: read, CacheWrite: 0,
		})
	}
	return nil
}

func normalizeCodexInput(input, output, read, write, total int64) (int64, int64, int64, UsageQuality) {
	quality := UsageComponents
	if input == 0 && output == 0 && read == 0 && write == 0 {
		quality = UsageUnknown
		if total > 0 {
			input, quality = total, UsageTotalOnly
		}
	}
	read = min(read, input)
	write = min(write, input-read)
	return input - read - write, read, write, quality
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
