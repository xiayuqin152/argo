// Package tpsmeter computes the live model output rate (U162) from native
// transcripts: every Agent's output tokens per second over a 10 s window,
// plus the history the curve shows.
//
// Only output tokens count (thinking included, input and cache never). Each
// model call's output is spread evenly over its dispatch → completion
// interval, so the integral of the curve equals the real output. A call that
// is still running has no accounting yet; it is estimated from the model's
// recent speed and replaced by the real record once that is written.
//
// The Meter is pure: it holds the calls of the last 65 minutes and answers
// for an explicit time. Service feeds it from the transcript tail.
package tpsmeter

import (
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/providers"
)

const (
	// Window is the bottom bar's rate window.
	Window = 10 * time.Second
	// Retention bounds the history; 5 minutes over the hour the API serves
	// so a call that started before the hour still has its whole interval.
	Retention = 65 * time.Minute
	// speedWindow is how far back a model's speed is measured for estimates.
	speedWindow = 10 * time.Minute
	// maxGap: a dispatch point further back than this before a call's first
	// line is not its start (an idle session resumed); the start is estimated.
	maxGap = 600 * time.Second
	// estimateCap: an unfinished call is estimated only while it is younger
	// than its model's P90 duration (FT162-01); without samples, this.
	estimateCap = 30 * time.Second
	// stallMax: an unfinished call older than this is dropped, neither
	// estimated nor stalled (an interrupted session that never wrote an end).
	stallMax = 10 * time.Minute
	// futureSlack: record times later than now by more than this are clamped
	// to now (a skewed clock must not place tokens in the future).
	futureSlack = 5 * time.Second
)

// Request is one model call.
type Request struct {
	Key    string
	Source string // transcript path
	CLI    string
	Model  string
	CWD    string
	Start  time.Time
	End    time.Time
	Output int64
	// Input, CacheRead and CacheWrite are the call's other native token
	// counters, kept for the usage series (input excludes both cache
	// counters; reasoning output is inside Output). They never feed the
	// output rate.
	Input, CacheRead, CacheWrite int64
	usageQuality                 providers.UsageQuality
	// TTFT is Codex's native time to first token for the turn's first call;
	// 0 when the transcript does not record one (Claude writes none).
	TTFT time.Duration
	// StartEstimated: no dispatch point within maxGap; Start is End minus
	// Output at the model's measured speed (End itself when no speed exists).
	StartEstimated bool
	// TTFTKnown: Start was moved past the first token (Codex reports the
	// turn's time to first token for its first call).
	TTFTKnown bool
}

type pending struct {
	start      time.Time
	model, cwd string
}

type source struct {
	cli      string
	dispatch time.Time // the latest point after which the CLI waits for the model
	open     *pending  // the call being waited for, if any
	// turns maps a Codex turn whose start was seen to its first call's key
	// ("" until that call arrives). Only that call gets the turn's TTFT.
	turns map[string]string
}

// Meter holds the model calls of the last Retention. It is not safe for
// concurrent use; Service serializes access.
type Meter struct {
	requests map[string]*Request
	// aliases maps a Codex call's thread total ("total:<source>:<n>") to its
	// key, so token_usage_record and token_count count one call once.
	aliases map[string]string
	sources map[string]*source
}

// NewMeter returns an empty meter.
func NewMeter() *Meter {
	return &Meter{requests: map[string]*Request{}, aliases: map[string]string{}, sources: map[string]*source{}}
}

// Apply feeds one transcript's new events, in file order. now clamps record
// times written by a clock ahead of this one.
func (m *Meter) Apply(src, cli string, events []providers.RateEvent, now time.Time) {
	st := m.sources[src]
	if st == nil {
		st = &source{cli: cli, turns: map[string]string{}}
		m.sources[src] = st
	}
	for _, ev := range events {
		at := ev.At
		if at.After(now.Add(futureSlack)) {
			at = now
		}
		switch ev.Kind {
		case providers.RateDispatch:
			st.dispatch = at
			st.open = &pending{start: at, model: ev.Model, cwd: ev.CWD}
			if ev.Turn != "" {
				st.turns[ev.Turn] = ""
			}
		case providers.RateTurnEnd:
			st.open = nil
			if ev.Turn == "" {
				continue
			}
			if r := m.requests[st.turns[ev.Turn]]; r != nil && ev.TTFT > 0 && r.Source == src {
				// The native first-token time is a measurement of the call
				// even when its start had to be estimated, so the usage
				// series keeps it either way.
				r.TTFT = ev.TTFT
				if !r.StartEstimated && !r.TTFTKnown {
					if start := r.Start.Add(ev.TTFT); start.Before(r.End) {
						r.Start, r.TTFTKnown = start, true
					}
				}
			}
			delete(st.turns, ev.Turn)
		case providers.RateUsage:
			m.usage(src, st, ev, at, now)
		}
	}
}

func (m *Meter) usage(src string, st *source, ev providers.RateEvent, at, now time.Time) {
	key, alias := ev.Key, ""
	if ev.Total > 0 {
		alias = "total:" + src + ":" + strconv.FormatInt(ev.Total, 10)
	}
	if known, ok := m.aliases[alias]; ok && alias != "" {
		if key == "" {
			// Repeated token_count snapshots add no call. A more detailed
			// snapshot can still refine the existing call's accounting.
			if r := m.requests[known]; r == nil || ev.Quality <= r.usageQuality {
				return
			}
			key = known
		}
		if known != key {
			// token_count arrived before its token_usage_record: the call
			// keeps its record and takes the response id.
			if r := m.requests[known]; r != nil && m.requests[key] == nil {
				delete(m.requests, known)
				r.Key = key
				m.requests[key] = r
			}
		}
	}
	if key == "" {
		key = alias
	}
	if key == "" {
		return
	}
	if alias != "" {
		m.aliases[alias] = key
	}
	r := m.requests[key]
	switch {
	case r != nil && r.Source != src:
		// Another transcript owns this call (a fork or resume copied it):
		// count it there, but this transcript is no longer waiting.
	case r != nil:
		if ev.Quality < r.usageQuality {
			return
		}
		if ev.Quality > r.usageQuality {
			// Replace estimated input with reported components; max would
			// retain the estimate and add the newly known output/cache again.
			r.Input, r.Output = ev.Input, ev.Output
			r.CacheRead, r.CacheWrite = ev.CacheRead, ev.CacheWrite
			r.usageQuality = ev.Quality
		} else {
			// Same-quality lines keep the existing US-01 maximum rule
			// (kiro writes one reply with growing counters).
			r.Output = max(r.Output, ev.Output)
			r.Input = max(r.Input, ev.Input)
			r.CacheRead = max(r.CacheRead, ev.CacheRead)
			r.CacheWrite = max(r.CacheWrite, ev.CacheWrite)
		}
		if at.After(r.End) {
			r.End = at
		}
		if ev.Model != "" {
			r.Model = ev.Model
		}
		if r.StartEstimated {
			r.Start = m.estimateStart(r)
		}
	default:
		r = &Request{Key: key, Source: src, CLI: st.cli, Model: ev.Model, CWD: ev.CWD, End: at,
			Output: ev.Output, Input: ev.Input, CacheRead: ev.CacheRead, CacheWrite: ev.CacheWrite,
			usageQuality: ev.Quality}
		if d := st.dispatch; d.IsZero() || d.After(at) || at.Sub(d) > maxGap {
			r.StartEstimated = true
			r.Start = m.estimateStart(r)
		} else {
			r.Start = d
		}
		m.requests[key] = r
		if first, ok := st.turns[ev.Turn]; ok && ev.Turn != "" && first == "" {
			st.turns[ev.Turn] = key
		}
	}
	if r.Output > 0 {
		st.open = nil
	} else {
		// Lines with no output yet: the call is still being generated.
		st.open = &pending{start: r.Start, model: r.Model, cwd: r.CWD}
	}
	// The next call of this transcript starts no earlier than this line.
	st.dispatch = at
}

func (m *Meter) estimateStart(r *Request) time.Time {
	speed := m.speed(r.Model, r.End)
	if speed <= 0 || r.Output <= 0 {
		return r.End
	}
	return r.End.Add(-time.Duration(float64(r.Output) / speed * float64(time.Second)))
}

// speed is the model's duration-weighted output speed (Σ output ÷ Σ
// duration) over calls completed in the speedWindow before at; all models
// when this one has none, 0 when there is nothing at all. Estimated calls are
// excluded: their duration came from this speed.
func (m *Meter) speed(model string, at time.Time) float64 {
	return m.speeds(at)(model)
}

// speeds measures every model's speed in one pass over the calls.
func (m *Meter) speeds(at time.Time) func(model string) float64 {
	return m.models(at).speed
}

// modelStats are the per-model measurements of the speedWindow before at:
// the duration-weighted speed and the P90 duration that bounds an estimate,
// each falling back to all models (a fresh session's first call has no model
// yet), then to no speed and estimateCap.
type modelStats struct {
	all     sum
	byModel map[string]sum
	p90     map[string]time.Duration
	allP90  time.Duration
}

type sum struct{ out, dur float64 }

func (m *Meter) models(at time.Time) modelStats {
	from := at.Add(-speedWindow)
	st := modelStats{byModel: map[string]sum{}, p90: map[string]time.Duration{}}
	durations := map[string][]time.Duration{}
	var every []time.Duration
	for _, r := range m.requests {
		if r.StartEstimated || r.Output <= 0 || !r.End.After(r.Start) || r.End.Before(from) || r.End.After(at) {
			continue
		}
		d := r.End.Sub(r.Start)
		st.all.out += float64(r.Output)
		st.all.dur += d.Seconds()
		s := st.byModel[r.Model]
		s.out += float64(r.Output)
		s.dur += d.Seconds()
		st.byModel[r.Model] = s
		durations[r.Model] = append(durations[r.Model], d)
		every = append(every, d)
	}
	for model, list := range durations {
		st.p90[model] = p90(list)
	}
	if len(every) > 0 {
		st.allP90 = p90(every)
	}
	return st
}

// p90 is the nearest-rank 90th percentile: the shortest duration that at
// least 90% of the calls fit in.
func p90(list []time.Duration) time.Duration {
	sort.Slice(list, func(i, j int) bool { return list[i] < list[j] })
	return list[int(math.Ceil(0.9*float64(len(list))))-1]
}

func (st modelStats) speed(model string) float64 {
	if s := st.byModel[model]; s.dur > 0 {
		return s.out / s.dur
	}
	if st.all.dur > 0 {
		return st.all.out / st.all.dur
	}
	return 0
}

func (st modelStats) cap(model string) time.Duration {
	if d, ok := st.p90[model]; ok {
		return d
	}
	if st.allP90 > 0 {
		return st.allP90
	}
	return estimateCap
}

// Drop forgets one transcript's calls and state (the file was truncated or
// replaced and is read again).
func (m *Meter) Drop(src string) {
	for key, r := range m.requests {
		if r.Source == src {
			delete(m.requests, key)
		}
	}
	prefix := "total:" + src + ":"
	for alias := range m.aliases {
		if strings.HasPrefix(alias, prefix) {
			delete(m.aliases, alias)
		}
	}
	delete(m.sources, src)
}

// Prune forgets calls that completed before now − Retention.
func (m *Meter) Prune(now time.Time) {
	cutoff := now.Add(-Retention)
	for key, r := range m.requests {
		if r.End.Before(cutoff) {
			delete(m.requests, key)
		}
	}
	for alias, key := range m.aliases {
		if m.requests[key] == nil {
			delete(m.aliases, alias)
		}
	}
}

// SourceStat is one transcript's calls that completed in a window (FT21-01:
// the ＋ menu attributes a transcript to the CLI that wrote it).
type SourceStat struct {
	Source string
	// Model is the model of the latest call, at ModelAt.
	Model   string
	ModelAt time.Time
	// Output and Seconds are summed over calls with a measured duration
	// (estimated starts are left out, as in speeds), so Output ÷ Seconds is
	// the end-to-end speed.
	Output   int64
	Seconds  float64
	Requests int
}

// Sources lists the transcripts with calls completed in [from, now].
func (m *Meter) Sources(from, now time.Time) []SourceStat {
	by := map[string]*SourceStat{}
	for _, r := range m.requests {
		if r.End.Before(from) || r.End.After(now) {
			continue
		}
		st := by[r.Source]
		if st == nil {
			st = &SourceStat{Source: r.Source}
			by[r.Source] = st
		}
		st.Requests++
		if r.Model != "" && !r.End.Before(st.ModelAt) {
			st.Model, st.ModelAt = r.Model, r.End
		}
		if !r.StartEstimated && r.Output > 0 && r.End.After(r.Start) {
			st.Output += r.Output
			st.Seconds += r.End.Sub(r.Start).Seconds()
		}
	}
	out := make([]SourceStat, 0, len(by))
	for _, st := range by {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

// Len is the number of calls held.
func (m *Meter) Len() int { return len(m.requests) }

// Sample is the bottom bar's number (FT162-01).
type Sample struct {
	// Rate is completed output tokens per second over the Window ending now.
	Rate float64 `json:"rate"`
	// Estimated is the rate of calls still running, at their model's speed,
	// reported apart: it is a guess until the calls complete.
	Estimated float64 `json:"estimated"`
	// InFlight counts the estimated calls.
	InFlight int `json:"inFlight"`
	// Stalled counts unfinished calls older than their model's P90
	// duration: not estimated, shown as 「N 个调用超过 X 秒未完成」 with
	// StalledAfter the shortest of their limits, in seconds.
	Stalled      int     `json:"stalled,omitempty"`
	StalledAfter float64 `json:"stalledAfter,omitempty"`
}

// Rate answers for the Window ending at now. With no call overlapping the
// window and none running it is exactly 0.
func (m *Meter) Rate(now time.Time) Sample {
	from := now.Add(-Window)
	var done float64
	for _, r := range m.requests {
		done += share(r.Start, r.End, float64(r.Output), from, now)
	}
	running, stats := m.running(now)
	var est float64
	for _, p := range running {
		est += stats.speed(p.model) * overlap(p.start, now, from, now)
	}
	sec := Window.Seconds()
	out := Sample{Rate: done / sec, Estimated: est / sec, InFlight: len(running)}
	out.Stalled, out.StalledAfter = m.stalled(now, stats)
	return out
}

type runningCall struct {
	pending
	src, cli string
}

// running returns the unfinished calls still young enough to estimate, and
// the model measurements it judged them by.
func (m *Meter) running(now time.Time) ([]runningCall, modelStats) {
	var out []runningCall
	var stats modelStats
	measured := false
	for src, st := range m.sources {
		p := st.open
		if p == nil || p.start.After(now) {
			continue
		}
		if !measured {
			stats, measured = m.models(now), true
		}
		if now.Sub(p.start) <= stats.cap(p.model) {
			out = append(out, runningCall{pending: *p, src: src, cli: st.cli})
		}
	}
	return out, stats
}

// stalled counts the unfinished calls past their estimate limit but within
// stallMax, with the shortest such limit in seconds.
func (m *Meter) stalled(now time.Time, stats modelStats) (int, float64) {
	n, after := 0, 0.0
	for _, st := range m.sources {
		p := st.open
		if p == nil || p.start.After(now) || now.Sub(p.start) > stallMax {
			continue
		}
		limit := stats.cap(p.model)
		if now.Sub(p.start) <= limit {
			continue
		}
		if n == 0 || limit.Seconds() < after {
			after = limit.Seconds()
		}
		n++
	}
	return n, math.Round(after)
}

// overlap is the length in seconds of [a0,a1] ∩ [b0,b1].
func overlap(a0, a1, b0, b1 time.Time) float64 {
	lo, hi := a0, a1
	if b0.After(lo) {
		lo = b0
	}
	if b1.Before(hi) {
		hi = b1
	}
	if !hi.After(lo) {
		return 0
	}
	return hi.Sub(lo).Seconds()
}

// share is the part of output spread evenly over [start,end] that falls in
// (from,to]. A call without duration is a point at end.
func share(start, end time.Time, output float64, from, to time.Time) float64 {
	if output == 0 {
		return 0
	}
	if !end.After(start) {
		if end.After(from) && !end.After(to) {
			return output
		}
		return 0
	}
	return output * overlap(start, end, from, to) / end.Sub(start).Seconds()
}

// Dimension selects how History splits the total into lines.
type Dimension string

const (
	DimNone  Dimension = ""
	DimCLI   Dimension = "cli"
	DimModel Dimension = "model"
	// DimAgent is "CLI · cwd's last element" until the session → run map
	// (US-04/US-08) names the Argo Agent.
	DimAgent Dimension = "agent"
)

// maxLines is how many lines History draws besides the total; the rest are
// summed into otherLine.
const (
	maxLines  = 5
	otherLine = "其他"
)

// AgentLookup names the managed Agent a transcript belongs to: its display
// name and run id; ok is false for sessions Argo did not start.
type AgentLookup func(transcript string) (name, run string, ok bool)

type lineID struct{ key, run string }

func lineOf(dim Dimension, agents AgentLookup, src, cli, model, cwd string) lineID {
	switch dim {
	case DimCLI:
		return lineID{key: cli}
	case DimModel:
		return lineID{key: model}
	case DimAgent:
		if agents != nil {
			if name, run, ok := agents(src); ok {
				return lineID{key: name, run: run}
			}
		}
		// Not an Argo Agent: CLI and the cwd's last two elements, so
		// checkouts named main in different repositories stay apart.
		if cwd == "" {
			return lineID{key: cli}
		}
		return lineID{key: cli + " · " + filepath.Join(filepath.Base(filepath.Dir(cwd)), filepath.Base(cwd))}
	}
	return lineID{}
}

// shortRun is the tail of a run id (store.NewID ends in a hex suffix) that
// tells two Agents of one name apart.
func shortRun(run string) string {
	if i := strings.LastIndexByte(run, '-'); i >= 0 && i+1 < len(run) {
		run = run[i+1:]
	}
	if len(run) > 6 {
		run = run[len(run)-6:]
	}
	return run
}

// Line is one split of the total.
type Line struct {
	Key    string    `json:"key"`
	Values []float64 `json:"values"`
	// Run is the Argo Agent of a per Agent line, for jumping to it.
	Run string `json:"run,omitempty"`
}

// Stats summarise the range.
type Stats struct {
	// Peak is the highest 10 s window rate whose window ends in the range,
	// at PeakAt; Average is the output over the whole range, BusyAverage the
	// output over the seconds in which some call was running.
	Peak        float64    `json:"peak"`
	PeakAt      *time.Time `json:"peakAt,omitempty"`
	Average     float64    `json:"average"`
	BusyAverage float64    `json:"busyAverage"`
	Output      int64      `json:"output"`
	Requests    int        `json:"requests"`
}

// Speed is one CLI and model's end-to-end generation speed: Σ output ÷ Σ
// (completion − dispatch), weighted by duration, so it includes queueing and
// time to first token unless every call's TTFT was known.
type Speed struct {
	CLI          string  `json:"cli"`
	Model        string  `json:"model"`
	Rate         float64 `json:"rate"`
	P50          float64 `json:"p50"`
	Requests     int     `json:"requests"`
	IncludesTTFT bool    `json:"includesTTFT"`
}

// History is GET /api/tps/history's body.
type History struct {
	Now   time.Time `json:"now"`
	Start time.Time `json:"start"`
	// Step is the bucket length in seconds; Total and every Line hold one
	// value per bucket in tokens per second.
	Step float64 `json:"step"`
	// Total and Lines are completed calls only.
	Total []float64 `json:"total"`
	Lines []Line    `json:"lines"`
	// Estimated is the total of calls still running, per bucket, drawn
	// dashed and rewritten when they complete; absent when none run.
	// EstimatedFrom is the earliest bucket it covers.
	Estimated     []float64  `json:"estimated,omitempty"`
	EstimatedFrom *time.Time `json:"estimatedFrom,omitempty"`
	Stats         Stats      `json:"stats"`
	Speeds        []Speed    `json:"speeds"`
	Rate          Sample     `json:"rate"`
	// Usage is the native token accounting per bucket: the calls that
	// completed in a bucket contribute their whole counter there (unlike
	// Total, which spreads output over each call's duration for the rate).
	Usage *TokenUsage `json:"usage,omitempty"`
	// ByModel uses the same completed calls and bucket grid as Usage. Model
	// is the transcript's native identifier; empty means it was not recorded.
	// A pointer distinguishes an unrequested field from a supported empty list.
	ByModel *[]ModelUsage `json:"byModel,omitempty"`
	// Gateway is the optional gateway calibration (S6); absent when off.
	Gateway *GatewaySpeeds `json:"gateway,omitempty"`
	// AgentsError: the Agent records could not be read; per Agent lines
	// fell back to CLI and directory.
	AgentsError string `json:"agentsError,omitempty"`
}

// TokenUsage is the recorded token accounting per bucket: every call that
// completed in a bucket adds its whole counters there. Requests counts those
// calls; TTFT is their average native time to first token in milliseconds
// and TTFTRequests how many calls reported one (Codex records it, Claude
// does not).
type TokenUsage struct {
	Input        []int64   `json:"input"`
	Output       []int64   `json:"output"`
	CacheRead    []int64   `json:"cacheRead"`
	CacheWrite   []int64   `json:"cacheWrite"`
	Requests     []int64   `json:"requests"`
	TTFT         []float64 `json:"ttft"`
	TTFTRequests []int64   `json:"ttftRequests"`
}

// ModelUsage is one native model's accounting on History's bucket grid.
type ModelUsage struct {
	Model string      `json:"model"`
	Usage *TokenUsage `json:"usage"`
}

// History buckets [from, now] by step, from rounded down to a step boundary
// so successive reads align; the last bucket holds now. dim splits the total
// into at most maxLines lines plus otherLine; agents names per Agent lines.
func (m *Meter) History(from, now time.Time, step time.Duration, dim Dimension, agents AgentLookup) History {
	return m.history(from, now, step, dim, agents, false)
}

func (m *Meter) history(from, now time.Time, step time.Duration, dim Dimension, agents AgentLookup, includeModels bool) History {
	start := from.Truncate(step)
	n := int(now.Sub(start)/step) + 1
	end := start.Add(time.Duration(n) * step)
	total := make([]float64, n)
	lines := map[lineID][]float64{}
	for _, r := range m.requests {
		if r.End.Before(start) || r.Start.After(end) {
			continue
		}
		var line []float64
		if dim != DimNone {
			id := lineOf(dim, agents, r.Source, r.CLI, r.Model, r.CWD)
			if line = lines[id]; line == nil {
				line = make([]float64, n)
				lines[id] = line
			}
		}
		spread(total, line, start, step, r.Start, r.End, float64(r.Output))
	}
	h := History{Now: now, Start: start, Step: step.Seconds()}
	sec := step.Seconds()
	running, stats := m.running(now)
	if len(running) > 0 {
		est := make([]float64, n)
		for _, p := range running {
			spread(est, nil, start, step, p.start, now, stats.speed(p.model)*now.Sub(p.start).Seconds())
			if h.EstimatedFrom == nil || p.start.Before(*h.EstimatedFrom) {
				t := p.start
				h.EstimatedFrom = &t
			}
		}
		h.Estimated = perSecond(est, sec)
	}
	h.Total = perSecond(total, sec)
	h.Lines = topLines(lines, sec)
	h.Usage, h.ByModel = m.tokenUsage(start, now, step, n, includeModels)
	h.Stats = m.stats(start, now)
	h.Speeds = m.speedTable(start, now)
	r := m.Rate(now)
	r.Rate, r.Estimated = round1(r.Rate), round1(r.Estimated)
	h.Rate = r
	return h
}

func newTokenUsage(n int) *TokenUsage {
	return &TokenUsage{
		Input: make([]int64, n), Output: make([]int64, n), CacheRead: make([]int64, n),
		CacheWrite: make([]int64, n), Requests: make([]int64, n),
		TTFT: make([]float64, n), TTFTRequests: make([]int64, n),
	}
}

func (u *TokenUsage) add(i int, r *Request) {
	u.Input[i] += r.Input
	u.Output[i] += r.Output
	u.CacheRead[i] += r.CacheRead
	u.CacheWrite[i] += r.CacheWrite
	u.Requests[i]++
	if r.TTFT > 0 {
		u.TTFT[i] += r.TTFT.Seconds() * 1000
		u.TTFTRequests[i]++
	}
}

func (u *TokenUsage) averageTTFT() {
	for i, c := range u.TTFTRequests {
		if c > 0 {
			u.TTFT[i] = math.Round(u.TTFT[i]/float64(c)*10) / 10
		}
	}
}

// tokenUsage assigns each call's whole native counters to its completion bucket.
func (m *Meter) tokenUsage(start, now time.Time, step time.Duration, n int, includeModels bool) (*TokenUsage, *[]ModelUsage) {
	u := newTokenUsage(n)
	var byModel map[string]*TokenUsage
	if includeModels {
		byModel = map[string]*TokenUsage{}
	}
	for _, r := range m.requests {
		if r.End.Before(start) || r.End.After(now) {
			continue
		}
		i := int(r.End.Sub(start) / step)
		if i < 0 {
			i = 0
		}
		if i >= n {
			i = n - 1
		}
		u.add(i, r)
		if includeModels {
			model := byModel[r.Model]
			if model == nil {
				model = newTokenUsage(n)
				byModel[r.Model] = model
			}
			model.add(i, r)
		}
	}
	u.averageTTFT()
	if !includeModels {
		return u, nil
	}
	models := make([]ModelUsage, 0, len(byModel))
	for model, usage := range byModel {
		usage.averageTTFT()
		models = append(models, ModelUsage{Model: model, Usage: usage})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	return u, &models
}

// spread adds output, even over [a,b] (a point at b when b ≤ a), into the
// buckets starting at start; line may be nil.
func spread(total, line []float64, start time.Time, step time.Duration, a, b time.Time, output float64) {
	n := len(total)
	put := func(i int, v float64) {
		total[i] += v
		if line != nil {
			line[i] += v
		}
	}
	if output == 0 {
		return
	}
	if !b.After(a) {
		if i := int(b.Sub(start) / step); !b.Before(start) && i < n {
			put(i, output)
		}
		return
	}
	first, last := int(a.Sub(start)/step), int(b.Sub(start)/step)
	if a.Before(start) {
		first = 0
	}
	if last >= n {
		last = n - 1
	}
	dur := b.Sub(a).Seconds()
	for i := first; i <= last; i++ {
		lo := start.Add(time.Duration(i) * step)
		if v := output * overlap(a, b, lo, lo.Add(step)) / dur; v > 0 {
			put(i, v)
		}
	}
}

func perSecond(values []float64, sec float64) []float64 {
	out := make([]float64, len(values))
	for i, v := range values {
		out[i] = round1(v / sec)
	}
	return out
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func topLines(lines map[lineID][]float64, sec float64) []Line {
	type ranked struct {
		id  lineID
		sum float64
	}
	var list []ranked
	runsOf := map[string]map[string]bool{}
	for id, values := range lines {
		var sum float64
		for _, v := range values {
			sum += v
		}
		list = append(list, ranked{id, sum})
		if runsOf[id.key] == nil {
			runsOf[id.key] = map[string]bool{}
		}
		runsOf[id.key][id.run] = true
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].sum != list[j].sum {
			return list[i].sum > list[j].sum
		}
		if list[i].id.key != list[j].id.key {
			return list[i].id.key < list[j].id.key
		}
		return list[i].id.run < list[j].id.run
	})
	out := []Line{}
	var other []float64
	for i, r := range list {
		if i < maxLines {
			key := r.id.key
			if r.id.run != "" && len(runsOf[key]) > 1 {
				// Two Agents of one name stay two lines (FT162-02).
				key += " (" + shortRun(r.id.run) + ")"
			}
			out = append(out, Line{Key: key, Run: r.id.run, Values: perSecond(lines[r.id], sec)})
			continue
		}
		if other == nil {
			other = make([]float64, len(lines[r.id]))
		}
		for j, v := range lines[r.id] {
			other[j] += v
		}
	}
	if other != nil {
		out = append(out, Line{Key: otherLine, Values: perSecond(other, sec)})
	}
	return out
}

// stats works on 1 s buckets of completed calls over [start, now].
func (m *Meter) stats(start, now time.Time) Stats {
	n := int(now.Sub(start)/time.Second) + 1
	sec := make([]float64, n)
	busy := make([]bool, n)
	var st Stats
	for _, r := range m.requests {
		if r.End.Before(start) || r.Start.After(now) {
			continue
		}
		spread(sec, nil, start, time.Second, r.Start, r.End, float64(r.Output))
		if !r.End.After(now) {
			st.Requests++
		}
		first, last := int(r.Start.Sub(start)/time.Second), int(r.End.Sub(start)/time.Second)
		if r.End.After(r.Start) {
			// The second holding End is busy only if the call ran inside it.
			last = int((r.End.Sub(start) - 1) / time.Second)
		}
		for i := max(first, 0); i <= min(last, n-1); i++ {
			busy[i] = true
		}
	}
	var sum float64
	busySeconds := 0
	window := int(Window / time.Second)
	var run float64
	for i, v := range sec {
		sum += v
		run += v
		if i >= window {
			run -= sec[i-window]
		}
		if busy[i] {
			busySeconds++
		}
		if r := run / Window.Seconds(); r > st.Peak {
			st.Peak = r
			at := start.Add(time.Duration(i+1) * time.Second)
			st.PeakAt = &at
		}
	}
	st.Peak = round1(st.Peak)
	st.Output = int64(math.Round(sum))
	if d := now.Sub(start).Seconds(); d > 0 {
		st.Average = round1(sum / d)
	}
	if busySeconds > 0 {
		st.BusyAverage = round1(sum / float64(busySeconds))
	}
	return st
}

// speedTable groups the calls completed in [from, now] by CLI and model, the
// busiest first.
func (m *Meter) speedTable(from, now time.Time) []Speed {
	type group struct {
		out, dur float64
		rates    []float64
		allTTFT  bool
	}
	groups := map[[2]string]*group{}
	for _, r := range m.requests {
		if r.StartEstimated || r.Output <= 0 || !r.End.After(r.Start) || r.End.Before(from) || r.End.After(now) {
			continue
		}
		k := [2]string{r.CLI, r.Model}
		g := groups[k]
		if g == nil {
			g = &group{allTTFT: true}
			groups[k] = g
		}
		d := r.End.Sub(r.Start).Seconds()
		g.out += float64(r.Output)
		g.dur += d
		g.rates = append(g.rates, float64(r.Output)/d)
		g.allTTFT = g.allTTFT && r.TTFTKnown
	}
	out := make([]Speed, 0, len(groups))
	for k, g := range groups {
		sort.Float64s(g.rates)
		out = append(out, Speed{CLI: k[0], Model: k[1], Rate: round1(g.out / g.dur), P50: round1(median(g.rates)),
			Requests: len(g.rates), IncludesTTFT: !g.allTTFT})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].CLI+out[i].Model < out[j].CLI+out[j].Model
	})
	return out
}

func median(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}
