// Package usage is the v1.22 Agent 用量卡片: Claude Code's statusLine input
// (context window, prompt cache) captured per run through a session-scoped
// `--settings` file. Nothing here writes the user's own Claude configuration.
//
// api.md v1.25 #1 (OR-15): the status line itself is implemented in this
// binary. It forks no jq/node/shell helper and finishes in well under 10 ms;
// when the user configured a statusLine of their own, that command is run as
// they wrote it (the only fork), and its output is printed instead.
package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// StatusFile is the run's latest statusLine snapshot.
const StatusFile = "statusline.json"

// maxInput bounds the statusLine JSON read from stdin.
const maxInput = 1 << 20

// Status is the allowlisted part of one statusLine input that Loom keeps:
// numbers, flags and closed-set names only, never paths or prompts.
type Status struct {
	Received  time.Time `json:"received"`
	SessionID string    `json:"session_id,omitempty"`
	Model     string    `json:"model,omitempty"`
	Context   int       `json:"context"`
	Window    int       `json:"window"`
	Cache     *Cache    `json:"cache,omitempty"`
	Limits    []Limit   `json:"limits,omitempty"`
}

// MatchesSession reports whether st belongs to current. Empty session IDs
// stay compatible with legacy snapshots and unbound runs.
func (st Status) MatchesSession(current string) bool {
	return st.SessionID == "" || current == "" || st.SessionID == current
}

// Cache is statusLine prompt_cache.
type Cache struct {
	Warm      bool      `json:"warm"`
	Observed  bool      `json:"observed"`
	HitRatio  float64   `json:"hit_ratio"` // -1 unknown
	Requests  int       `json:"requests"`
	Misses    int       `json:"misses"`
	MissCause string    `json:"miss_cause,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// Limit is one statusLine rate_limits window.
type Limit struct {
	Kind     string    `json:"kind"`
	Percent  float64   `json:"percent"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
}

type object = map[string]any

func obj(v any) object {
	o, _ := v.(object)
	return o
}

func str(v any, max int) string {
	s, _ := v.(string)
	return model.Clip(model.OneLine(s), max)
}

// num reads a finite, non-negative JSON number. Integers are accepted too,
// so callers may build inputs without going through JSON.
func num(v any) (float64, bool) {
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
	case json.Number:
		n, err := x.Float64()
		if err != nil {
			return 0, false
		}
		f = n
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, false
	}
	return f, true
}

func count(v any) int {
	f, _ := num(v)
	return int(min(f, math.MaxInt32))
}

// firstNum reads the first present key as a finite, non-negative number.
func firstNum(o object, keys ...string) (float64, bool) {
	for _, key := range keys {
		if f, ok := num(o[key]); ok {
			return f, true
		}
	}
	return 0, false
}

// timestamp reads a reset time as Unix seconds (or milliseconds) or RFC3339.
func timestamp(v any) time.Time {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 {
			return time.Time{}
		}
		if x > 1e11 { // milliseconds
			x /= 1000
		}
		return time.Unix(int64(x), 0).UTC()
	case string:
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// Parse reads the fields Loom shows from a statusLine input. Fields that are
// absent stay zero; a malformed or unknown field is ignored rather than
// failing the line, because Claude Code versions differ in what they send.
func Parse(b []byte, now time.Time) (Status, error) {
	var raw object
	if err := json.Unmarshal(b, &raw); err != nil {
		return Status{}, fmt.Errorf("statusLine 输入不是合法的 JSON：%w", err)
	}
	st := Status{Received: now.UTC(), SessionID: str(raw["session_id"], 80), Model: str(obj(raw["model"])["id"], 120)}
	if st.Model == "" {
		st.Model = str(obj(raw["model"])["display_name"], 120)
	}
	cw := obj(raw["context_window"])
	if cw == nil {
		cw = obj(raw["context"])
	}
	st.Window = count(cw["context_window_size"])
	if st.Window == 0 {
		st.Window = count(cw["window_size"])
	}
	if cur := obj(cw["current_usage"]); cur != nil {
		// Input side only, as Claude Code's own used_percentage counts it:
		// the call's output_tokens are left out.
		for _, k := range []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
			st.Context += count(cur[k])
		}
	}
	if st.Context == 0 {
		st.Context = count(cw["total_input_tokens"])
	}
	if st.Context == 0 && st.Window > 0 {
		if p, ok := firstNum(cw, "used_percentage", "percent_used"); ok {
			st.Context = int(min(p, 100) * float64(st.Window) / 100)
		}
	}
	pc := obj(raw["prompt_cache"])
	if pc == nil {
		pc = obj(raw["promptCache"])
	}
	if pc != nil {
		c := &Cache{HitRatio: -1, Requests: count(pc["requests"]), Misses: count(pc["misses"]), ExpiresAt: timestamp(pc["expires_at"])}
		c.Warm, _ = pc["warm"].(bool)
		c.Observed, _ = pc["caching_observed"].(bool)
		if !c.Observed {
			c.Observed, _ = pc["observed"].(bool)
		}
		for _, key := range []string{"hit_ratio", "cache_hit_ratio", "hit_rate"} {
			if r, ok := firstNum(pc, key); ok {
				if r > 1 && r <= 100 {
					r /= 100
				}
				c.HitRatio = min(r, 1)
				break
			}
		}
		cause := pc["last_miss_cause"]
		if causes, _ := obj(cause)["causes"].([]any); len(causes) > 0 {
			c.MissCause = str(causes[0], 60)
		} else {
			c.MissCause = str(cause, 60)
		}
		st.Cache = c
	}
	rl := obj(raw["rate_limits"])
	if rl == nil {
		rl = obj(raw["rateLimits"])
	}
	for _, k := range [][2]string{{"five_hour", "five_hour"}, {"seven_day", "seven_day"}, {"spend_limit", "spend"}, {"spend", "spend"}} {
		w := obj(rl[k[0]])
		p, ok := firstNum(w, "used_percentage", "percent_used", "utilization", "used_percent")
		if !ok {
			continue
		}
		l := Limit{Kind: k[1], Percent: min(p, 1000), ResetsAt: timestamp(w["resets_at"])}
		if l.ResetsAt.IsZero() {
			l.ResetsAt = timestamp(w["resetsAt"])
		}
		st.Limits = append(st.Limits, l)
	}
	return st, nil
}

// errForeign is a statusLine of another session than the run's own.
var errForeign = errors.New("statusLine belongs to another session")

// recordForRun stores st for id when it belongs to the run's launch and
// session, and only when it differs from what is stored, so an unchanged
// status line does not touch the run's revision. The snapshot is replaced
// atomically but not synced: the next status line overwrites it, and this
// process has to finish in well under 10 ms.
func recordForRun(id, launchID string, st Status) error {
	if id == "" {
		return errors.New("LOOM_RUN_ID is missing")
	}
	m, err := store.Manifest(id)
	if err != nil {
		return err
	}
	if m.LaunchID != "" && launchID != m.LaunchID {
		return errForeign // a late status line of an earlier launch
	}
	if !st.MatchesSession(store.CurrentSession(m)) {
		return errForeign
	}
	var old Status
	if store.Read(id, StatusFile, &old) == nil {
		old.Received = st.Received
		a, _ := json.Marshal(old)
		b, _ := json.Marshal(st)
		if bytes.Equal(a, b) {
			return nil
		}
	}
	return store.WriteCache(id, StatusFile, st)
}

// Receive is `argo statusline`: Claude Code runs it as the session's
// statusLine command. It records the input for the run and prints one line:
// the user's own statusLine output when they configured one, else Argo's.
// A status line must never break the CLI, so it always succeeds.
func Receive(in io.Reader, out io.Writer) error {
	return ReceiveForRun(os.Getenv("LOOM_RUN_ID"), os.Getenv("LOOM_LAUNCH_ID"), in, out)
}

// ReceiveForRun is Receive for an already caller-verified run ID. When
// verifiedRun is empty or the payload does not match the run's active launch
// and session, neither statusline.json nor the chained statusLine command runs,
// while the fallback status line is still printed and nil is returned.
func ReceiveForRun(verifiedRun, launchID string, in io.Reader, out io.Writer) error {
	b, _ := io.ReadAll(io.LimitReader(in, maxInput+1))
	if len(b) > maxInput {
		b = nil
	}
	st, err := Parse(b, time.Now())
	chainAllowed := false
	if err == nil && verifiedRun != "" {
		if recErr := recordForRun(verifiedRun, launchID, st); recErr == nil {
			chainAllowed = true
		}
	}
	if chainAllowed {
		if text, ok := runChain(verifiedRun, b); ok {
			_, _ = io.WriteString(out, text)
			return nil
		}
	}
	_, _ = fmt.Fprintln(out, Line(st))
	return nil
}

// Line is Loom's own one-line status: context, cache hits, 5-hour limit.
func Line(st Status) string {
	parts := []string{"Argo"}
	switch {
	case st.Window > 0 && st.Context > 0:
		parts = append(parts, fmt.Sprintf("上下文 %d%%", min(100, st.Context*100/st.Window)))
	case st.Context > 0:
		parts = append(parts, "上下文 "+Tokens(st.Context))
	}
	if st.Cache != nil && st.Cache.HitRatio >= 0 {
		parts = append(parts, fmt.Sprintf("缓存命中 %d%%", int(math.Round(st.Cache.HitRatio*100))))
	}
	for _, l := range st.Limits {
		if l.Kind == "five_hour" {
			parts = append(parts, fmt.Sprintf("5h %d%%", int(math.Round(l.Percent))))
		}
	}
	return strings.Join(parts, " · ")
}

// Tokens is a compact token count: 950, 12k, 1.2M.
func Tokens(n int) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1000:
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprint(n)
}

// Apply merges the run's latest statusLine into the lead's usage: the
// window always (Claude records omit it), the context when the status line
// is at least as new as the record, cache health and the limits whose window
// has not reset yet.
func Apply(m model.Manifest, u *model.Usage, now time.Time) {
	var st Status
	if store.Read(m.ID, StatusFile, &st) != nil {
		return
	}
	if !st.MatchesSession(store.CurrentSession(m)) {
		return
	}
	ApplyStatus(st, u, now)
}

// ApplyStatus merges an already-decoded statusLine snapshot into u.
func ApplyStatus(st Status, u *model.Usage, now time.Time) {
	if st.Window > 0 {
		u.Window = st.Window
	}
	if st.Model != "" {
		u.Model = st.Model
	}
	if st.Context > 0 && !st.Received.Before(u.At) {
		u.Context, u.At, u.Source = st.Context, st.Received, "statusline"
	}
	if c := st.Cache; c != nil {
		u.Cache = &model.PromptCache{Warm: c.Warm && (c.ExpiresAt.IsZero() || c.ExpiresAt.After(now)), Observed: c.Observed, HitRatio: c.HitRatio, Requests: c.Requests, Misses: c.Misses, MissCause: c.MissCause, ExpiresAt: c.ExpiresAt}
	}
	var limits []model.Limit
	for _, l := range st.Limits {
		if !l.ResetsAt.IsZero() && !l.ResetsAt.After(now) {
			continue // the window reset since: its percentage no longer holds
		}
		limits = append(limits, model.Limit{Kind: l.Kind, Percent: l.Percent, ResetsAt: l.ResetsAt})
	}
	if len(limits) > 0 {
		u.Limits = limits
	}
}

// CodexLimits reads a Codex token_count event's rate_limits: primary and
// secondary windows, named by their length (300 minutes is five_hour).
func CodexLimits(v any, now time.Time) []model.Limit {
	rl := obj(v)
	var out []model.Limit
	for _, key := range []string{"primary", "secondary"} {
		w := obj(rl[key])
		p, ok := firstNum(w, "used_percent", "used_percentage", "percent_used", "utilization")
		if !ok {
			continue
		}
		l := model.Limit{Kind: key, Percent: min(p, 1000), Minutes: count(w["window_minutes"]), ResetsAt: timestamp(w["resets_at"])}
		if l.ResetsAt.IsZero() {
			l.ResetsAt = timestamp(w["resetsAt"])
		}
		if l.ResetsAt.IsZero() {
			if secs, ok := num(w["resets_in_seconds"]); ok {
				l.ResetsAt = now.Add(time.Duration(secs) * time.Second).UTC()
			}
		}
		switch l.Minutes {
		case 300:
			l.Kind = "five_hour"
		case 10080:
			l.Kind = "seven_day"
		}
		out = append(out, l)
	}
	return out
}
