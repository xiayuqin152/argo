package providers

import (
	"bytes"
	"encoding/json"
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
	// Input, Output, CacheRead and CacheWrite are the call's native token
	// counters (Claude message.usage, Codex usage / last_token_usage).
	// Reasoning output is already inside Output; Input excludes both cache
	// counters, as the transcripts report them.
	Input, Output, CacheRead, CacheWrite int64
	TTFT                                 time.Duration
	// Quality distinguishes reported components from a total-only input
	// estimate so a later event can replace the estimate.
	Quality UsageQuality
}

// RateScanner reads one native transcript incrementally for the live
// output-rate meter. It shares the JSONL reader with UsageScanner and the
// live parsers, decodes only the few fields it needs, and never writes or
// repairs a native file.
type RateScanner struct {
	engine string
	file   jsonlFile
	model  string
	cwd    string
}

// NewRateScanner starts at offset, which must be the start of a record.
func NewRateScanner(engine, path string, offset int64) *RateScanner {
	return &RateScanner{engine: engine, file: jsonlFile{path: path, offset: offset}}
}

// Offset is the byte position after the last complete record read.
func (s *RateScanner) Offset() int64 { return s.file.offset }

// Read returns the events appended since the previous read. Malformed lines
// are skipped and reported through the error while the later records are
// still returned; ErrNativeUsageReset means the file was truncated or
// replaced and the caller must start it again.
func (s *RateScanner) Read() ([]RateEvent, error) {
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
		if len(line) == 0 || line[len(line)-1] != '\n' {
			topType, subtype, _ := claudeLeadingMeta(line)
			switch string(topType) {
			case "", "user", "assistant":
				return true
			case "system":
				return len(subtype) == 0 || string(subtype) == "turn_duration" || string(subtype) == "stop_hook_summary"
			default:
				return false
			}
		}
		return bytes.Contains(line, []byte(`"type":"user"`)) ||
			bytes.Contains(line, []byte(`"usage"`)) && bytes.Contains(line, []byte(`"assistant"`)) ||
			bytes.Contains(line, []byte(`"subtype":"turn_duration"`)) ||
			bytes.Contains(line, []byte(`"subtype":"stop_hook_summary"`))
	case "codex":
		head := line
		if len(head) > 2048 {
			head = head[:2048]
		}
		for _, marker := range codexRateMarkers {
			if bytes.Contains(head, marker) {
				return true
			}
		}
	}
	return false
}

var codexRateMarkers = [][]byte{
	[]byte(`"token_usage_record"`), []byte(`"token_count"`), []byte(`"turn_context"`),
	[]byte(`"task_started"`), []byte(`"task_complete"`), []byte(`"turn_aborted"`),
	[]byte(`"user_message"`), []byte(`_call_output"`),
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
			Kind: RateUsage, At: at, Model: s.model, CWD: s.cwd,
			Quality:    UsageComponents,
			Key:        firstString(r.Message.ID, r.RequestID, r.UUID),
			Input:      numberCount(r.Message.Usage.Input),
			Output:     numberCount(r.Message.Usage.Output),
			CacheRead:  numberCount(r.Message.Usage.CacheRead),
			CacheWrite: numberCount(r.Message.Usage.CacheWrite),
		})
	}
	return nil
}

type codexRateLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexRatePayload struct {
	Type       string      `json:"type"`
	Model      string      `json:"model"`
	CWD        string      `json:"cwd"`
	TurnID     string      `json:"turn_id"`
	ResponseID string      `json:"response_id"`
	TTFT       json.Number `json:"time_to_first_token_ms"`
	Usage      *struct {
		Input      json.Number `json:"input_tokens"`
		Output     json.Number `json:"output_tokens"`
		CacheRead  json.Number `json:"cached_input_tokens"`
		CacheWrite json.Number `json:"cache_write_input_tokens"`
		Total      json.Number `json:"total_tokens"`
	} `json:"usage"`
	Thread *struct {
		Total json.Number `json:"total_tokens"`
	} `json:"thread_token_usage"`
	Info *struct {
		Last *struct {
			Input      json.Number `json:"input_tokens"`
			Output     json.Number `json:"output_tokens"`
			CacheRead  json.Number `json:"cached_input_tokens"`
			CacheWrite json.Number `json:"cache_write_input_tokens"`
			Total      json.Number `json:"total_tokens"`
		} `json:"last_token_usage"`
		Total *struct {
			Total json.Number `json:"total_tokens"`
		} `json:"total_token_usage"`
	} `json:"info"`
}

func (s *RateScanner) codex(line []byte, out *[]RateEvent) error {
	var r codexRateLine
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	at := when(r.Timestamp)
	if at.IsZero() {
		return nil
	}
	var p codexRatePayload
	if len(r.Payload) > 0 {
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			return err
		}
	}
	ev := func(kind RateKind) RateEvent {
		return RateEvent{Kind: kind, At: at, Model: s.model, CWD: s.cwd, Turn: p.TurnID}
	}
	switch r.Type {
	case "session_meta":
		if p.CWD != "" {
			s.cwd = p.CWD
		}
	case "turn_context":
		if p.CWD != "" {
			s.cwd = p.CWD
		}
		if p.Model != "" {
			s.model = p.Model
		}
	case "token_usage_record":
		if p.Usage == nil {
			return nil
		}
		e := ev(RateUsage)
		e.Key = p.ResponseID
		e.Input, e.Output = numberCount(p.Usage.Input), numberCount(p.Usage.Output)
		e.CacheRead, e.CacheWrite = numberCount(p.Usage.CacheRead), numberCount(p.Usage.CacheWrite)
		e.Input, e.CacheRead, e.CacheWrite, e.Quality = normalizeCodexInput(e.Input, e.Output, e.CacheRead, e.CacheWrite, numberCount(p.Usage.Total))
		if p.Thread != nil {
			e.Total = numberCount(p.Thread.Total)
		}
		*out = append(*out, e)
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
			if p.Info == nil || p.Info.Last == nil || p.Info.Total == nil {
				return nil
			}
			e := ev(RateUsage)
			e.Input, e.Output = numberCount(p.Info.Last.Input), numberCount(p.Info.Last.Output)
			e.CacheRead, e.CacheWrite = numberCount(p.Info.Last.CacheRead), numberCount(p.Info.Last.CacheWrite)
			e.Input, e.CacheRead, e.CacheWrite, e.Quality = normalizeCodexInput(e.Input, e.Output, e.CacheRead, e.CacheWrite, numberCount(p.Info.Last.Total))
			e.Total = numberCount(p.Info.Total.Total)
			if e.Total == 0 {
				return nil
			}
			*out = append(*out, e)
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
