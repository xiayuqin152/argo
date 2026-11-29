package providers

import (
	"strings"
	"time"
)

// Stable upstream categories shared by native scanning, aggregation and the
// script API. No gateway, account or wrapper name is part of a category.
const (
	UpstreamNoEligible    = "no_eligible_upstream"
	UpstreamRateLimit     = "rate_limit"
	UpstreamRequestFailed = "upstream_request_failed"
	UpstreamDisconnected  = "disconnected"
	UpstreamQuota         = "quota"
	UpstreamOther         = "other"
)

// ClassifyUpstreamError maps an actual CLI error record to one bounded
// category. It reuses classifyAPIError's user-error exclusions (400, model,
// policy, non-upstream kinds) and its quota rule, so a request the user must
// fix is never counted as a shared upstream failure and a 429 that exhausted
// quota is quota, not rate limit. It never returns or retains the native error
// text. Callers still decide which records are errors; tool output mentioning
// a status code never reaches this function through UsageScanner.
func ClassifyUpstreamError(engine, kind, text string, at time.Time, structuredQuota bool) (string, bool) {
	upstream := engine == "claude" || upstreamError(text)
	f := classifyAPIError(kind, text, at, upstream)
	if structuredQuota {
		f.Upstream, f.Quota = true, true
	}
	return upstreamCategory(f, text)
}

func upstreamCategory(f apiFailure, text string) (string, bool) {
	if !f.Upstream {
		return "", false
	}
	if f.Quota {
		return UpstreamQuota, true
	}
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "no eligible upstream account"):
		return UpstreamNoEligible, true
	case strings.Contains(t, "429"), strings.Contains(t, "too many requests"), strings.Contains(t, "rate limit"):
		return UpstreamRateLimit, true
	case strings.Contains(t, "stream disconnected"), strings.Contains(t, "stream error"),
		strings.Contains(t, "connection lost"), strings.Contains(t, "connection reset"),
		strings.Contains(t, "connection closed"), strings.Contains(t, "websocket closed"),
		strings.Contains(t, "unexpected eof"):
		return UpstreamDisconnected, true
	case strings.Contains(t, "upstream request failed"):
		return UpstreamRequestFailed, true
	default:
		return UpstreamOther, true
	}
}
