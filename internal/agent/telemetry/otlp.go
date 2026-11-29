package telemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// Only scalar attributes we use are decoded; prompt bodies, resource
// attributes, tool content and other signals never reach the run's state.
type value struct {
	String *string         `json:"stringValue"`
	Int    json.RawMessage `json:"intValue"`
	Double json.RawMessage `json:"doubleValue"`
}

func (v value) text() string {
	if v.String != nil {
		return *v.String
	}
	b := v.Int
	if len(b) == 0 {
		b = v.Double
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) == nil {
			return s
		}
	}
	return string(b)
}

type attribute struct {
	Key   string `json:"key"`
	Value value  `json:"value"`
}

type logRecord struct {
	Time       json.RawMessage `json:"timeUnixNano"`
	EventName  string          `json:"eventName"`
	Body       value           `json:"body"`
	Attributes []attribute     `json:"attributes"`
}

func parseLogs(b []byte, received time.Time) ([]model.RequestUsage, error) {
	var export struct {
		Resources []struct {
			Scopes []struct {
				Records []logRecord `json:"logRecords"`
			} `json:"scopeLogs"`
		} `json:"resourceLogs"`
	}
	if len(bytes.TrimSpace(b)) == 0 || bytes.TrimSpace(b)[0] != '{' {
		return nil, fmt.Errorf("OTLP logs must be a JSON object")
	}
	if err := json.Unmarshal(b, &export); err != nil {
		return nil, fmt.Errorf("invalid OTLP logs JSON")
	}
	var requests []model.RequestUsage
	for _, resource := range export.Resources {
		for _, scope := range resource.Scopes {
			for _, record := range scope.Records {
				request, ok, err := parseRequest(record, received)
				if err != nil {
					return nil, err // reject the whole export before writing any records
				}
				if ok {
					requests = append(requests, request)
				}
			}
		}
	}
	return requests, nil
}

func parseRequest(record logRecord, received time.Time) (model.RequestUsage, bool, error) {
	attrs := make(map[string]string, len(record.Attributes))
	for _, a := range record.Attributes {
		attrs[a.Key] = a.Value.text()
	}
	name := record.EventName
	if name == "" {
		name = record.Body.text()
	}
	if name == "" {
		name = attrs["event.name"]
	}
	name = strings.TrimPrefix(name, "claude_code.")
	if name != "api_request" && name != "api_error" {
		return model.RequestUsage{}, false, nil
	}
	r := model.RequestUsage{At: received, Failed: name == "api_error", Session: model.Clip(attrs["session.id"], 256), RequestID: model.Clip(attrs["request_id"], 256), Model: model.Clip(attrs["model"], 256)}
	// Events normally carry both timestamps. A missing timestamp uses the
	// receiver's observation time, while a malformed supplied time is rejected.
	if stamp := attrs["event.timestamp"]; stamp != "" {
		var err error
		if r.At, err = time.Parse(time.RFC3339Nano, stamp); err != nil {
			return r, false, fmt.Errorf("invalid event.timestamp")
		}
	} else if len(record.Time) > 0 {
		n, err := strconv.ParseInt((value{Int: record.Time}).text(), 10, 64)
		if err != nil || n < 0 {
			return r, false, fmt.Errorf("invalid timeUnixNano")
		}
		if n != 0 {
			r.At = time.Unix(0, n).UTC()
		}
	}
	if text := attrs["duration_ms"]; text != "" {
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
			return r, false, fmt.Errorf("invalid duration_ms")
		}
		r.DurationMS = n
	}
	for _, field := range []struct {
		key string
		dst *int64
	}{
		{"input_tokens", &r.InputTokens}, {"output_tokens", &r.OutputTokens},
		{"cache_read_tokens", &r.CacheReadTokens}, {"cache_creation_tokens", &r.CacheCreationTokens},
		{"status_code", &r.StatusCode}, {"attempt", &r.Attempt},
	} {
		if text := attrs[field.key]; text != "" {
			if n, err := strconv.ParseInt(text, 10, 64); err == nil && n >= 0 {
				*field.dst = n
				continue
			}
			n, err := strconv.ParseFloat(text, 64)
			if err != nil || math.IsNaN(n) || n < 0 || n >= math.MaxInt64 || math.Trunc(n) != n {
				return r, false, fmt.Errorf("invalid %s", field.key)
			}
			*field.dst = int64(n)
		}
	}
	if r.Failed {
		r.Error = model.Clip(attrs["error"], 4096)
	}
	return r, true, nil
}
