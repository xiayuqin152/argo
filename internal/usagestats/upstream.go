package usagestats

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"loom/internal/agent/providers"
)

const (
	upstreamBurstWindow   = providers.DefaultUpstreamHold
	upstreamBurstErrors   = providers.DefaultUpstreamErrors
	upstreamBurstSessions = providers.DefaultUpstreamSessions
)

// UpstreamRank is one error aggregation. Requests excludes failed calls; the
// displayed rate is Errors / (Requests + Errors).
type UpstreamRank struct {
	Name      string  `json:"name"`
	Label     string  `json:"label,omitempty"`
	Errors    int     `json:"errors"`
	Requests  int64   `json:"requests"`
	Sessions  int     `json:"sessions"`
	ErrorRate float64 `json:"errorRate,omitempty"`
}

// UpstreamHour is one local hour and its bounded error categories.
type UpstreamHour struct {
	At     time.Time      `json:"at"`
	Errors int            `json:"errors"`
	ByKind map[string]int `json:"byKind"`
}

// UpstreamBurst is one recent multi-session failure pattern. Text contains
// only the bounded category and counts, never a native error message.
type UpstreamBurst struct {
	Kind      string    `json:"kind"`
	Errors    int       `json:"errors"`
	Sessions  int       `json:"sessions"`
	WindowSec int       `json:"windowSec"`
	Latest    time.Time `json:"latest"`
	Text      string    `json:"text"`
}

// UpstreamGateEvent is one in-memory hold/recovery/open transition for the
// activity timeline. It is intentionally not a new persistent statefile kind.
type UpstreamGateEvent struct {
	At   time.Time `json:"at"`
	Mode string    `json:"mode"`
	Kind string    `json:"kind"`
	Text string    `json:"text"`
}

// UpstreamStatus is GET /api/usage/upstream. Rankings cover days; Hourly is the
// latest 24 local hours; Burst is independent of days and expires by time.
type UpstreamStatus struct {
	GeneratedAt time.Time      `json:"generatedAt"`
	Timezone    string         `json:"timezone"`
	Days        int            `json:"days"`
	Scanning    bool           `json:"scanning"`
	Requests    int64          `json:"requests"`
	Errors      int            `json:"errors"`
	ErrorRate   float64        `json:"errorRate"`
	ByCLI       []UpstreamRank `json:"byCli"`
	ByModel     []UpstreamRank `json:"byModel"`
	ByKind      []UpstreamRank `json:"byKind"`
	Hourly      []UpstreamHour `json:"hourly"`
	Burst       *UpstreamBurst `json:"burst,omitempty"`
	Warnings    []string       `json:"warnings,omitempty"`
}

type upstreamAccum struct {
	requests int64
	errors   int
	sessions map[runSource]bool
}

type upstreamBurstAccum struct {
	burst    UpstreamBurst
	sessions map[runSource]bool
	latest   time.Time
}

func (a *upstreamAccum) rank(name string) UpstreamRank {
	return UpstreamRank{Name: name, Errors: a.errors, Requests: a.requests, Sessions: len(a.sessions), ErrorRate: upstreamErrorRate(a.errors, a.requests)}
}

func upstreamErrorRate(errors int, requests int64) float64 {
	if errors == 0 {
		return 0
	}
	return float64(errors) * 100 / (float64(requests) + float64(errors))
}

func upstreamSession(st *fileState, path string) runSource {
	id := SessionOf(st.Engine, path)
	if id == "" {
		id = path
	}
	return runSource{st.Engine, id, st.Home}
}

// UpstreamStatus aggregates cached native errors without calling a model or
// starting a scan. It covers unmanaged transcripts through the same homes and
// cliOf attribution as token accounting.
func (s *Service) UpstreamStatus(days int) UpstreamStatus {
	return s.upstreamStatus(days, upstreamBurstWindow, upstreamBurstErrors, upstreamBurstSessions)
}

func upstreamCacheKey(gen uint64, files map[string]*fileState, tzGen int, tz string, firstDay, todayDay uint32, warnings []string, homeSet map[homeKey]Home, runs map[runSource]Run) string {
	fp := newFingerprint()
	fp.str("upstream-v1")
	fp.u64(gen)
	fp.u64(uint64(len(files)))
	fp.i64(int64(tzGen))
	fp.str(tz)
	fp.u64(uint64(firstDay))
	fp.u64(uint64(todayDay))
	hashStrings(fp, warnings)
	hashHomeSet(fp, homeSet)
	hashRuns(fp, runs)
	return fp.finish()
}

func (s *Service) upstreamStatus(days int, burstWindow time.Duration, burstErrors, burstSessions int) UpstreamStatus {
	if days < 1 {
		days = 1
	}
	if days > historyDays {
		days = historyDays
	}
	loc, tz, tzGen := s.zone()
	now := s.now().In(loc)
	todayDay := dayNumber(now, loc)
	firstDay := todayDay - uint32(days-1)

	s.mu.RLock()
	files, homeSet, scanning := s.files, s.homeSet, s.scanning
	gen := s.dataGen
	s.mu.RUnlock()
	var warnings []string
	runs, err := s.runsBySource(files)
	if err != nil {
		warnings = append(warnings, "读取 Agent 记录失败，上游错误按目录归属："+err.Error())
	}
	key := upstreamCacheKey(gen, files, tzGen, tz, firstDay, todayDay, warnings, homeSet, runs)
	agg, ok := s.upstreamCacheGet(key)
	if !ok {
		agg = computeUpstreamAggregate(files, homeSet, runs, firstDay, todayDay, loc, warnings)
		s.upstreamCachePut(key, agg)
	}
	hourly, burst := upstreamHourlyAndBurst(files, now, burstWindow, burstErrors, burstSessions)
	return UpstreamStatus{
		GeneratedAt: s.now().UTC(), Timezone: tz, Days: days, Scanning: scanning,
		Requests: agg.requests, Errors: agg.errors, ErrorRate: upstreamErrorRate(agg.errors, agg.requests),
		ByCLI: agg.byCLI, ByModel: agg.byModel, ByKind: agg.byKind,
		Hourly: hourly, Burst: burst, Warnings: dedupeStrings(slices.Clone(agg.warnings)),
	}
}

func computeUpstreamAggregate(files map[string]*fileState, homeSet map[homeKey]Home, runs map[runSource]Run, firstDay, todayDay uint32, loc *time.Location, warnings []string) cachedUpstreamAggregate {
	byCLI, byModel, byKind := map[string]*upstreamAccum{}, map[string]*upstreamAccum{}, map[string]*upstreamAccum{}
	var totalRequests int64
	totalErrors := 0
	for path, st := range files {
		if st == nil {
			continue
		}
		session := upstreamSession(st, path)
		run, isRun := runs[session]
		home := homeSet[homeKey{st.Engine, st.Home}]
		for _, b := range st.Buckets {
			if b.Day < firstDay || b.Day > todayDay {
				continue
			}
			totalRequests += b.Requests
			cli, _, _ := cliOf(st, home, run, isRun, b.Model)
			model := b.Model
			if model == "" {
				model = "未知"
			}
			for _, item := range []struct {
				set      map[string]*upstreamAccum
				name     string
				requests int64
			}{{byCLI, cli, b.Requests}, {byModel, model, b.Requests}} {
				a := item.set[item.name]
				if a == nil {
					a = &upstreamAccum{sessions: map[runSource]bool{}}
					item.set[item.name] = a
				}
				a.requests += item.requests
			}
		}
		for _, e := range st.Errors {
			day := dayNumber(e.At, loc)
			if day < firstDay || day > todayDay {
				continue
			}
			totalErrors++
			cli, _, _ := cliOf(st, home, run, isRun, e.Model)
			model := e.Model
			if model == "" {
				model = "未知"
			}
			for _, item := range []struct {
				set  map[string]*upstreamAccum
				name string
			}{{byCLI, cli}, {byModel, model}, {byKind, e.Kind}} {
				a := item.set[item.name]
				if a == nil {
					a = &upstreamAccum{sessions: map[runSource]bool{}}
					item.set[item.name] = a
				}
				a.errors++
				a.sessions[session] = true
			}
		}
	}
	return cachedUpstreamAggregate{
		requests: totalRequests, errors: totalErrors,
		byCLI: upstreamRanks(byCLI, false), byModel: upstreamRanks(byModel, false), byKind: upstreamRanks(byKind, true),
		warnings: slices.Clone(warnings),
	}
}

// upstreamHourlyAndBurst recomputes the time-sensitive hourly histogram and
// burst window on every read; only the expensive day-filtered ranking
// aggregation is cached by snapshot generation.
func upstreamHourlyAndBurst(files map[string]*fileState, now time.Time, burstWindow time.Duration, burstErrors, burstSessions int) ([]UpstreamHour, *UpstreamBurst) {
	curHour := now.Add(-time.Duration(now.Minute())*time.Minute - time.Duration(now.Second())*time.Second - time.Duration(now.Nanosecond()))
	hourStart := curHour.Add(-23 * time.Hour)
	hourly := make([]UpstreamHour, 24)
	for i := range hourly {
		hourly[i] = UpstreamHour{At: hourStart.Add(time.Duration(i) * time.Hour), ByKind: map[string]int{}}
	}
	bursts := map[string]*upstreamBurstAccum{}
	burstCutoff := now.Add(-burstWindow)
	for path, st := range files {
		if st == nil || len(st.Errors) == 0 {
			continue
		}
		session := upstreamSession(st, path)
		for _, e := range st.Errors {
			at := e.At
			if !at.Before(hourStart) && !at.After(now) {
				index := int(at.Sub(hourStart) / time.Hour)
				if index >= 0 && index < len(hourly) {
					hourly[index].Errors++
					hourly[index].ByKind[e.Kind]++
				}
			}
			if !at.Before(burstCutoff) && !at.After(now) {
				b := bursts[e.Kind]
				if b == nil {
					b = &upstreamBurstAccum{burst: UpstreamBurst{Kind: e.Kind, WindowSec: int(burstWindow / time.Second)}, sessions: map[runSource]bool{}}
					bursts[e.Kind] = b
				}
				b.burst.Errors++
				b.sessions[session] = true
				if at.After(b.latest) {
					b.latest = at
				}
			}
		}
	}
	return hourly, selectUpstreamBurst(bursts, burstWindow, burstErrors, burstSessions)
}

// upstreamBurst is the opt-in gate's decision input. It deliberately does not
// call Options.Runs (or any task/run store): Gate can run while the providers
// queue lock is held, and a synchronous scan that reached Runs would invert
// that lock. It reads the same published cache and deduplicated errors as
// UpstreamStatus; only the burst is needed here.
func (s *Service) upstreamBurst(window time.Duration, minErrors, minSessions int) *UpstreamBurst {
	loc, _, _ := s.zone()
	now := s.now().In(loc)
	cutoff := now.Add(-window)
	s.mu.RLock()
	files := s.files
	s.mu.RUnlock()
	bursts := map[string]*upstreamBurstAccum{}
	for path, st := range files {
		if st == nil || len(st.Errors) == 0 {
			continue
		}
		session := upstreamSession(st, path)
		for _, e := range st.Errors {
			at := e.At
			if at.Before(cutoff) || at.After(now) {
				continue
			}
			b := bursts[e.Kind]
			if b == nil {
				b = &upstreamBurstAccum{burst: UpstreamBurst{Kind: e.Kind, WindowSec: int(window / time.Second)}, sessions: map[runSource]bool{}}
				bursts[e.Kind] = b
			}
			b.burst.Errors++
			b.sessions[session] = true
			if at.After(b.latest) {
				b.latest = at
			}
		}
	}
	return selectUpstreamBurst(bursts, window, minErrors, minSessions)
}

func selectUpstreamBurst(bursts map[string]*upstreamBurstAccum, window time.Duration, minErrors, minSessions int) *UpstreamBurst {
	var out *UpstreamBurst
	for _, b := range bursts {
		b.burst.Sessions = len(b.sessions)
		if b.burst.Errors < minErrors || b.burst.Sessions < minSessions {
			continue
		}
		if out != nil && (b.burst.Errors < out.Errors || b.burst.Errors == out.Errors && !b.latest.After(out.Latest)) {
			continue
		}
		burst := b.burst
		burst.WindowSec = int(window / time.Second)
		burst.Latest = b.latest
		burst.Text = fmt.Sprintf("近 %s %d 个会话遇到%s（%d 次）", upstreamWindowText(window), burst.Sessions, upstreamKindLabel(burst.Kind), burst.Errors)
		out = &burst
	}
	return out
}

func upstreamWindowText(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d/time.Second))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
	return fmt.Sprintf("%d 分 %d 秒", int(d/time.Minute), int((d%time.Minute)/time.Second))
}

func upstreamRanks(set map[string]*upstreamAccum, kinds bool) []UpstreamRank {
	out := make([]UpstreamRank, 0, len(set))
	for name, a := range set {
		if a.errors == 0 {
			continue
		}
		r := a.rank(name)
		if kinds {
			r.Label = upstreamKindLabel(name)
			r.ErrorRate = 0
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Errors != out[j].Errors {
			return out[i].Errors > out[j].Errors
		}
		if out[i].ErrorRate != out[j].ErrorRate {
			return out[i].ErrorRate > out[j].ErrorRate
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func upstreamKindLabel(kind string) string {
	switch kind {
	case providers.UpstreamNoEligible:
		return "上游 503（no eligible upstream account）"
	case providers.UpstreamRateLimit:
		return "上游限流（429）"
	case providers.UpstreamRequestFailed:
		return "上游请求失败"
	case providers.UpstreamDisconnected:
		return "上游连接中断"
	case providers.UpstreamQuota:
		return "上游额度限制"
	default:
		return "上游错误"
	}
}

// Attention is the menu-bar snapshot's one merged upstream hint. It refreshes
// the passive index on demand when stale without marking the usage page
// present (so periodic menu-bar polls do not pin the 30 s background scanner
// awake) and never changes the opt-in gate's hold/recovery state.
func (s *Service) Attention() *UpstreamBurst {
	s.ensureFreshOnDemand(s.serviceContext())
	return s.upstreamBurst(upstreamBurstWindow, upstreamBurstErrors, upstreamBurstSessions)
}
