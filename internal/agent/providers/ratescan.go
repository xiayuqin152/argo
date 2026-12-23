package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// RateKind says what a RateEvent marks on a transcript's timeline.
type RateKind int

const (
	// RateDispatch is a point after which the CLI waits for the model: a
	// user prompt or tool result (Claude), a turn start, user message or
	// tool output (Codex).
	RateDispatch RateKind = iota
	// RateUsage is one model call's output accounting.
	RateUsage
	// RateTurnEnd closes a turn: nothing is waiting for the model any more.
	// TTFT carries Codex's time_to_first_token_ms for the turn when known.
	RateTurnEnd
)

// UsageQuality orders the information available for one call. Reported
// components supersede a total-only input estimate, even when they are smaller.
type UsageQuality uint8

const (
	UsageUnknown UsageQuality = iota
	UsageTotalOnly
	UsageComponents
)

// RateEvent is one record the live output-rate meter needs. Like NativeUsage
// it carries no prompt, tool output or file content: only times, identities,
// model names and the output counter.
type RateEvent struct {
	Kind  RateKind
	At    time.Time
	Model string
	CWD   string
	// CallModel is reported on this call itself. A later transcript-wide
	// model selection must not be applied to a replay of an earlier call.
	CallModel string
	// Key identifies one model call: Claude's message.id (then requestId,
	// then uuid, the same order as the usage statistics), Codex's
	// response_id. Codex token_count records have no identity; their Key is
	// empty and Total carries the thread's cumulative total instead.
	Key string
	// Total is the thread's cumulative total_tokens after this call (Codex
	// token_usage_record thread_token_usage, token_count total_token_usage).
	// The two record kinds describe the same call with the same total, so
	// the meter uses it to count one call once whichever arrives first.
	Total int64
	Turn  string // Codex turn_id
	// A Codex snapshot can outlive the meter's retention window.
	RepeatedTotal  bool // this thread total was already accounted for
	ReportedOutput bool // positive output on the response itself
	ReplacePending bool // a measured count contradicted an early response
	responseHash   uint64
	UsageCounters
	TTFT time.Duration
}

// MatchesResponse disambiguates a correction to an earlier call when
// a later response has the same amount. The native ID stays in the meter.
func (e RateEvent) MatchesResponse(id string) bool {
	return e.responseHash == 0 || e.responseHash == usageHash('r', id)
}

// RateScanner reads one native transcript incrementally for the live
// output-rate meter. It shares the JSONL reader with UsageScanner and the
// live parsers, decodes only the few fields it needs, and never writes or
// repairs a native file.
type RateScanner struct {
	meterAttribution
	engine     string
	file       jsonlFile
	read       int64
	codexTotal codexLedger
}

// NewRateScanner starts at offset, which must be the start of a record.
func NewRateScanner(engine, path string, offset int64) *RateScanner {
	s := &RateScanner{
		engine:           engine,
		file:             newMeterFile(engine, path, offset),
		meterAttribution: newMeterAttribution(engine, path, offset, "", ""),
	}
	s.codexTotal = codexLedger{CodexCall: &CodexCall{}, unpriced: true}
	if engine == "codex" && offset > 0 {
		s.codexTotal.BaseTotal = -1
	}
	s.file.reader = func(_ context.Context, f *os.File) io.Reader {
		return rateReader{f, &s.read}
	}
	return s
}

type rateReader struct {
	*os.File
	n *int64
}

func (r rateReader) Read(p []byte) (int, error) {
	n, err := r.File.Read(p)
	*r.n += int64(n)
	return n, err
}

// BytesRead includes buffered and unterminated bytes from the last read.
func (s *RateScanner) BytesRead() int64 { return s.read }

// CaughtUp also covers an unchanged, unterminated last record. A cancelled
// scan must resume even when no more bytes have arrived.
func (s *RateScanner) CaughtUp(info os.FileInfo) bool {
	return s.Stamp() == StampTranscript(info)
}

// Offset is the byte position after the last complete record read.
func (s *RateScanner) Offset() int64 { return s.file.offset }

// Stamp identifies the descriptor read through EOF. An interrupted read or
// one that consumed records appended after opening has no complete snapshot.
func (s *RateScanner) Stamp() TranscriptStamp {
	if !s.file.eof || s.file.offset > s.file.identity.Size() {
		return TranscriptStamp{}
	}
	return StampTranscript(s.file.identity)
}

// Read returns the events appended since the previous read. Malformed lines
// are skipped and reported through the error while the later records are
// still returned; ErrNativeUsageReset means the file was truncated or
// replaced and the caller must start it again.
func (s *RateScanner) Read() ([]RateEvent, error) {
	return s.ReadContext(context.Background())
}

// ReadContext uses the same cancellable, image-aware reader as UsageScanner.
// Even on cancellation the returned events cover all records through Offset.
func (s *RateScanner) ReadContext(ctx context.Context) ([]RateEvent, error) {
	s.read = 0
	s.file.ctx = ctx
	defer func() { s.file.ctx = nil }()
	var out []RateEvent
	err := s.file.readRecords(func(line []byte) bool { return rateRelevant(s.engine, line) }, func(line []byte) error {
		switch s.engine {
		case "claude":
			return s.claude(line, &out)
		case "codex":
			return s.codex(line, &out)
		}
		return nil
	})
	s.codexTotal.compact()
	return out, err
}

// rateRelevant is the cheap prefilter. Claude's top-level type and usage of an
// assistant record (and subtype of a large system record) can follow a >256 KiB
// payload, so a truncated prefix (missing trailing '\n' on bufio.ErrBufferFull)
// rejects only known-irrelevant leading types/subtypes, and
// jsonlFile.readRecords re-checks rateRelevant on the complete assembled line
// before json.Unmarshal.
func rateRelevant(engine string, line []byte) bool {
	switch engine {
	case "claude":
		partial := len(line) == 0 || line[len(line)-1] != '\n'
		topType, subtype, _ := claudeLeadingMeta(line)
		switch string(topType) {
		case "user":
			return true
		case "assistant":
			return partial || bytes.Contains(line, []byte(`"usage"`))
		case "system":
			if len(subtype) != 0 {
				return string(subtype) == "turn_duration" || string(subtype) == "stop_hook_summary"
			}
		case "":
			// Type can follow the message. Match values independently of
			// whitespace, then let the typed decoder check the actual keys.
			if bytes.Contains(line, []byte(`"user"`)) || bytes.Contains(line, []byte(`"usage"`)) && bytes.Contains(line, []byte(`"assistant"`)) {
				return true
			}
		default:
			return false
		}
		return partial || bytes.Contains(line, []byte(`"turn_duration"`)) || bytes.Contains(line, []byte(`"stop_hook_summary"`))
	case "codex":
		return codexMeterRecord(line, true)
	}
	return false
}

type claudeRateLine struct {
	Type              string `json:"type"`
	Subtype           string `json:"subtype"`
	Timestamp         string `json:"timestamp"`
	CWD               string `json:"cwd"`
	UUID              string `json:"uuid"`
	RequestID         string `json:"requestId"`
	IsAPIErrorMessage bool   `json:"isApiErrorMessage"`
	Message           struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input      json.Number `json:"input_tokens"`
			Output     json.Number `json:"output_tokens"`
			CacheRead  json.Number `json:"cache_read_input_tokens"`
			CacheWrite json.Number `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

func (s *RateScanner) claude(line []byte, out *[]RateEvent) error {
	var r claudeRateLine
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	at := when(r.Timestamp)
	if at.IsZero() {
		// A record without a time cannot be placed; never substitute the
		// read time, which would pile its tokens onto the poll.
		return nil
	}
	if r.CWD != "" {
		s.cwd = r.CWD
	}
	switch r.Type {
	case "user":
		*out = append(*out, RateEvent{Kind: RateDispatch, At: at, Model: s.model, CWD: s.cwd})
	case "system":
		if r.Subtype == "turn_duration" || r.Subtype == "stop_hook_summary" {
			*out = append(*out, RateEvent{Kind: RateTurnEnd, At: at, Model: s.model, CWD: s.cwd})
		}
	case "assistant":
		if r.Message.Usage == nil || r.IsAPIErrorMessage || r.Message.Model == "<synthetic>" {
			return nil
		}
		if r.Message.Model != "" {
			s.model = r.Message.Model
		}
		*out = append(*out, RateEvent{
			Kind: RateUsage, At: at, Model: r.Message.Model, CWD: s.cwd, CallModel: r.Message.Model,
			Key: firstString(r.Message.ID, r.RequestID, r.UUID),
			UsageCounters: UsageCounters{
				Quality: UsageComponents, Input: numberCount(r.Message.Usage.Input),
				Output:     numberCount(r.Message.Usage.Output),
				CacheRead:  numberCount(r.Message.Usage.CacheRead),
				CacheWrite: numberCount(r.Message.Usage.CacheWrite),
			},
		})
	}
	return nil
}

type codexRateLine struct {
	Timestamp string           `json:"timestamp"`
	Type      string           `json:"type"`
	Ordinal   float64          `json:"ordinal"`
	Payload   codexRatePayload `json:"payload"`
}

type codexRatePayload struct {
	codexModelContext
	codexResponseUsage
	TurnID string          `json:"turn_id"`
	TTFT   json.Number     `json:"time_to_first_token_ms"`
	Info   *codexCountInfo `json:"info"`
}

// HasCodexModelContext identifies where a recent-tail read can start.
// Ignore incidental model fields in tool payloads and effort-only pickers.
func HasCodexModelContext(line []byte) bool {
	if !bytes.Contains(line, []byte(`"model`)) {
		return false
	}
	var r struct {
		Type    string            `json:"type"`
		Payload codexModelContext `json:"payload"`
	}
	return json.Unmarshal(line, &r) == nil && r.Payload.declaredModel(r.Type) != ""
}

func (s *RateScanner) codexUsage(out *[]RateEvent, e RateEvent, r codexReport) error {
	r.callModel = e.CallModel
	pending := s.codexTotal.Pending
	result, err := s.codexTotal.record(&s.file, r, e.At, s.model, e.CWD, func(call *CodexCall, before CodexCall, in UsageCounters, current bool) {
		if call.Total == 0 {
			return // an ordinal alone does not establish a completion time
		}
		event := e
		if current {
			event.UsageCounters = in
			event.ReplacePending = pending != nil && pending.Total == call.Total && pending.ResponseHash != call.ResponseHash
		} else {
			event = RateEvent{Kind: RateUsage, At: call.At, Model: call.Model, CWD: call.CWD, UsageCounters: call.UsageCounters, responseHash: call.ResponseHash}
			event.zeroRead, event.zeroWrite = call.ReadSource != cacheUnknown, call.WriteSource != cacheUnknown
			if call.Total == r.sum.Gross || r.hash != 0 && r.hash == call.ResponseHash {
				event.Key = e.Key
			}
		}
		event.Total, event.RepeatedTotal = call.Total, before.Total > 0 && before.Quality != UsageUnknown
		*out = append(*out, event)
	})
	if result == timingOnly && (r.sum.Gross == 0 || r.sum.Gross >= s.codexTotal.Total) {
		if r.last.hasInput {
			r.last = r.last.normalized()
		}
		e.Total, e.UsageCounters = r.sum.Gross, r.last.counters()
		e.RepeatedTotal = e.Total > 0 && e.Total == s.codexTotal.Total && s.codexTotal.Quality != UsageUnknown
		*out = append(*out, e)
	}
	return err
}

func (s *RateScanner) codex(line []byte, out *[]RateEvent) error {
	var r codexRateLine
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	p := &r.Payload
	if !s.acceptCodex(s.file.recordStart, r.Type, r.Ordinal, &p.codexModelContext) {
		return nil
	}
	at := when(r.Timestamp)
	if at.IsZero() {
		return nil
	}
	ev := func(kind RateKind) RateEvent {
		return RateEvent{Kind: kind, At: at, Model: s.model, CWD: s.cwd, Turn: p.TurnID}
	}
	switch r.Type {
	case "token_usage_record":
		if p.Usage == nil {
			return nil
		}
		e := ev(RateUsage)
		e.Key = s.responseKey(p.ResponseID)
		// A cache correction can also carry output inferred from the thread total.
		e.ReportedOutput = numberCount(p.Usage.Output) > 0
		return s.codexUsage(out, e, responseReport(e.Key, p.Usage.tokens(), p.Thread.tokens()))
	case "event_msg":
		switch p.Type {
		case "task_started", "user_message":
			*out = append(*out, ev(RateDispatch))
		case "task_complete", "turn_aborted":
			e := ev(RateTurnEnd)
			if ms := numberCount(p.TTFT); ms > 0 {
				e.TTFT = time.Duration(ms) * time.Millisecond
			}
			*out = append(*out, e)
		case "token_count":
			if p.Info == nil || p.Info.Last == nil {
				return nil
			}
			e := ev(RateUsage)
			e.CallModel = p.Info.name()
			e.Model = firstString(e.Model, e.CallModel)
			r := countReport(r.Ordinal, p.Info.Last.tokens(), p.Info.Total.tokens())
			if r.sum.Gross != 0 || r.ordinal > 0 {
				return s.codexUsage(out, e, r)
			}
		}
	case "response_item":
		if strings.HasSuffix(p.Type, "_call_output") {
			*out = append(*out, ev(RateDispatch))
		}
	}
	return nil
}

// numberCount is tokenCount for a json.Number field.
func numberCount(n json.Number) int64 {
	if n == "" {
		return 0
	}
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil {
		return 0
	}
	return tokenCount(f)
}
