package model

import "time"

// RequestUsage is the allowlisted accounting from one Claude Code OTLP log
// event. Failed requests are attempts (including retries), not failed runs.
// The complete stream lives in the run's private otel.jsonl.
type RequestUsage struct {
	At                  time.Time `json:"at"`
	Failed              bool      `json:"failed,omitempty"`
	Session             string    `json:"session,omitempty"`
	RequestID           string    `json:"requestId,omitempty"`
	Model               string    `json:"model,omitempty"`
	DurationMS          float64   `json:"durationMs"`
	InputTokens         int64     `json:"inputTokens,omitempty"`
	OutputTokens        int64     `json:"outputTokens,omitempty"`
	CacheReadTokens     int64     `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens int64     `json:"cacheCreationTokens,omitempty"`
	StatusCode          int64     `json:"statusCode,omitempty"`
	Error               string    `json:"error,omitempty"`
	Attempt             int64     `json:"attempt,omitempty"`
}

// ModelTokens groups live counters by the model that incurred them. Input
// excludes cache reads and writes. An empty model means unattributed tokens.
type ModelTokens struct {
	Model                                string
	Input, Output, CacheRead, CacheWrite int64
}

// UsageByModel keeps one entry per model in first-use order. Attempts
// with no tokens need no price.
type UsageByModel []ModelTokens

func (u *UsageByModel) Add(d ModelTokens) {
	if d.Input == 0 && d.Output == 0 && d.CacheRead == 0 && d.CacheWrite == 0 {
		return
	}
	for i := range *u {
		t := &(*u)[i]
		if t.Model == d.Model {
			t.Input += d.Input
			t.Output += d.Output
			t.CacheRead += d.CacheRead
			t.CacheWrite += d.CacheWrite
			return
		}
	}
	*u = append(*u, d)
}

// TelemetryUsage supplements native context accounting; it never replaces it.
// CacheHitRate is cache reads / (uncached input + cache reads + cache writes).
type TelemetryUsage struct {
	Requests            int64         `json:"requests"`
	Errors              int64         `json:"errors"`
	DurationMS          float64       `json:"durationMs"`
	InputTokens         int64         `json:"inputTokens"`
	OutputTokens        int64         `json:"outputTokens"`
	CacheReadTokens     int64         `json:"cacheReadTokens"`
	CacheCreationTokens int64         `json:"cacheCreationTokens"`
	CacheHitRate        float64       `json:"cacheHitRate"`
	Latest              RequestUsage  `json:"latest"`
	LastError           *RequestUsage `json:"lastError,omitempty"`
}

func (u *TelemetryUsage) Observe(r RequestUsage) {
	u.Requests++
	u.DurationMS += r.DurationMS
	u.InputTokens += r.InputTokens
	u.OutputTokens += r.OutputTokens
	u.CacheReadTokens += r.CacheReadTokens
	u.CacheCreationTokens += r.CacheCreationTokens
	if input := float64(u.InputTokens) + float64(u.CacheReadTokens) + float64(u.CacheCreationTokens); input > 0 {
		u.CacheHitRate = float64(u.CacheReadTokens) / input
	}
	if u.Latest.At.IsZero() || !r.At.Before(u.Latest.At) {
		u.Latest = r
	}
	if r.Failed {
		u.Errors++
		if u.LastError == nil || !r.At.Before(u.LastError.At) {
			u.LastError = &r
		}
	}
}
