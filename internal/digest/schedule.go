package digest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/paths"
)

const (
	defaultTick  = 30 * time.Second
	defaultGrace = 10 * time.Minute
	// maxMissedNotes bounds the durable offline-skip list.
	maxMissedNotes = 31
)

// Builder projects one window. ws is "" for all workspaces.
type Builder func(w Window, ws string, branches map[string]string) (Report, error)

// Sender delivers the rendered digest to the selected v1.39 targets. It must
// apply the notification package's retry, rate limit and status recording.
type Sender interface {
	SendDigest(targets []string, title, markdown, plain string) []DeliveryState
}

// Options configures the scheduled review. The Builder and Sender are wired
// by the daemon; everything else has a production default.
type Options struct {
	ConfigFile string // empty: $XDG_CONFIG_HOME/loom/digest.json
	StateFile  string // empty: $XDG_STATE_HOME/loom/digest-schedule.json
	Now        func() time.Time
	Loc        *time.Location
	// Location, when set, is the user's zone (US-07) and takes over from
	// Loc: it can change while loomd runs; Relocate re-plans the schedule.
	Location func() *time.Location
	// ObserveTZ receives the page's tz=<IANA> from report requests.
	ObserveTZ func(string)
	Build     Builder
	Send      Sender
	// ValidTargets rejects unknown v1.39 target ids and reports which one.
	ValidTargets func(ids []string) error
	// ValidBranch rejects a 合入 branch that does not name a commit in the
	// repository (git common dir).
	ValidBranch  func(repo, branch string) error
	TickInterval time.Duration
	// Grace is how late a runtime tick may still send. On startup anything
	// past its plan is missed immediately, matching "loomd 不在线就跳过".
	Grace time.Duration
	Logf  func(format string, args ...any)
	// TestHook mounts POST /api/digest/_test/tick. Production leaves it off.
	TestHook bool
	// HealthChanged is called after a send result or the switch is saved
	// (FT16-01), without the service's locks held.
	HealthChanged func()
}

// Service owns the saved settings, the durable schedule state and the ticker.
type Service struct {
	opts Options

	tickMu sync.Mutex // serializes ticks with settings/state changes
	mu     sync.Mutex
	cfg    Config
	state  ScheduleState

	ctx     context.Context
	cancel  context.CancelFunc
	once    sync.Once
	started atomic.Bool
	done    chan struct{}
}

// New loads the private settings (absent means defaults) and the durable
// schedule state.
func New(o Options) (*Service, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Loc == nil {
		o.Loc = time.Local
	}
	if o.TickInterval <= 0 {
		o.TickInterval = defaultTick
	}
	if o.Grace <= 0 {
		o.Grace = defaultGrace
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	if o.ConfigFile == "" {
		dir, err := paths.ConfigDir()
		if err != nil {
			return nil, err
		}
		o.ConfigFile = filepath.Join(dir, "digest.json")
	}
	if o.StateFile == "" {
		dir, err := paths.StateDir()
		if err != nil {
			return nil, err
		}
		o.StateFile = filepath.Join(dir, "digest-schedule.json")
	}
	cfg, err := readConfig(o.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("每日回顾配置不可用：%w", err)
	}
	state, err := readState(o.StateFile)
	if err != nil {
		return nil, fmt.Errorf("每日回顾调度状态不可用：%w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{opts: o, cfg: cfg, state: state, ctx: ctx, cancel: cancel, done: make(chan struct{})}, nil
}

// loc is the zone 「今天」 and the send time are read in.
func (s *Service) loc() *time.Location {
	if s.opts.Location != nil {
		if loc := s.opts.Location(); loc != nil {
			return loc
		}
	}
	return s.opts.Loc
}

// Relocate re-plans the next send after the user's zone changed: 19:00 is
// 19:00 in the new zone. It never fires a catch-up round.
func (s *Service) Relocate() {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cfg.Enabled || s.state.NextPlan == nil {
		return
	}
	next := s.nextAfter(s.opts.Now())
	s.state.NextPlan = &next
	if err := s.persistStateLocked(); err != nil {
		s.opts.Logf("digest: 保存调度状态失败：%v", err)
	}
}

// Start runs the internal scheduler. There is deliberately no visible
// scheduled-task entry; the digest owns its own durable plan.
func (s *Service) Start() {
	s.once.Do(func() {
		s.started.Store(true)
		go func() {
			defer close(s.done)
			// A process that comes up after the plan skips it and notes it in
			// the next review; it never sends a late copy.
			s.tick(s.opts.Now(), true)
			t := time.NewTicker(s.opts.TickInterval)
			defer t.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-t.C:
					s.tick(s.opts.Now(), false)
				}
			}
		}()
	})
}

// Close stops the ticker.
func (s *Service) Close() {
	s.cancel()
	if s.started.Load() {
		<-s.done
	}
}

// Tick is the test/public entry for one scheduler evaluation as if the daemon
// had been running (a late tick within Grace still sends).
func (s *Service) Tick(now time.Time) { s.tick(now, false) }

func (s *Service) tick(now time.Time, startup bool) {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	now = now.In(s.loc())
	for {
		s.mu.Lock()
		if !s.cfg.Enabled {
			s.mu.Unlock()
			return
		}
		if s.state.NextPlan == nil {
			next := s.nextAfter(now)
			s.state.NextPlan = &next
			if err := s.persistStateLocked(); err != nil {
				s.opts.Logf("digest: 保存调度状态失败：%v", err)
			}
			s.mu.Unlock()
			return
		}
		dirty := false
		var plan time.Time
		sendDue := false
		for {
			if s.state.NextPlan.After(now) {
				break
			}
			plan = *s.state.NextPlan
			// Already handled for this exact plan: a restart in the same minute
			// must not send twice.
			if s.state.LastSentPlan != nil && plan.Equal(*s.state.LastSentPlan) {
				s.advanceLocked()
				dirty = true
				continue
			}
			if startup || now.Sub(plan) > s.opts.Grace {
				s.state.Missed = appendMissed(s.state.Missed, plan)
				s.state.LastSkipped = "missed"
				s.advanceLocked()
				dirty = true
				continue
			}
			sendDue = true
			break
		}
		if dirty {
			if err := s.persistStateLocked(); err != nil {
				s.opts.Logf("digest: 保存调度状态失败：%v", err)
			}
		}
		if !sendDue {
			s.mu.Unlock()
			return
		}
		cfg := s.cfg
		targets := append([]string{}, cfg.Targets...)
		next := s.nextAfter(plan)
		s.mu.Unlock()

		window := planWindow(plan, s.loc())
		report, buildErr := s.report(window, "")
		skipped := ""
		var results []DeliveryState
		if buildErr != nil {
			s.opts.Logf("digest: 生成每日回顾失败：%v", buildErr)
		} else if report.Empty() && cfg.OnlyWhenContent {
			skipped = "empty"
		} else if len(targets) == 0 {
			buildErr = errors.New("没有选择通知目标")
		} else {
			results = s.opts.Send.SendDigest(targets, report.Title(), report.OutboundMarkdown(), report.PlainSummary())
		}

		s.mu.Lock()
		s.state.LastSentPlan = &plan
		s.state.NextPlan = &next
		s.state.LastSentAt = timePtr(now)
		s.state.LastSkipped = skipped
		switch {
		case buildErr != nil && skipped == "":
			s.state.LastOK = false
			s.state.LastError = buildErr.Error()
		case skipped == "empty":
			s.state.LastOK = true
			s.state.LastError = ""
			s.state.LastResults = nil
		default:
			s.state.LastResults = results
			ok, errText := deliveryOutcome(results)
			s.state.LastOK = ok
			s.state.LastError = errText
			if ok {
				s.state.Missed = nil
			}
		}
		if err := s.persistStateLocked(); err != nil {
			s.opts.Logf("digest: 保存调度状态失败：%v", err)
		}
		s.mu.Unlock()
		s.healthChanged()
	}
}

func appendMissed(list []time.Time, plan time.Time) []time.Time {
	for _, t := range list {
		if t.Equal(plan) {
			return list
		}
	}
	list = append(list, plan)
	if len(list) > maxMissedNotes {
		list = list[len(list)-maxMissedNotes:]
	}
	return list
}

func (s *Service) advanceLocked() {
	if s.state.NextPlan == nil {
		return
	}
	next := s.nextAfter(*s.state.NextPlan)
	s.state.NextPlan = &next
}

func nextAfterFor(cfg Config, loc *time.Location, t time.Time) time.Time {
	hour, minute, _ := parseClock(cfg.Time)
	t = t.In(loc)
	at := time.Date(t.Year(), t.Month(), t.Day(), hour, minute, 0, 0, loc)
	if !at.After(t) {
		at = at.AddDate(0, 0, 1)
	}
	for cfg.Days == DaysWeekdays && (at.Weekday() == time.Saturday || at.Weekday() == time.Sunday) {
		at = at.AddDate(0, 0, 1)
	}
	return at
}

func (s *Service) nextAfter(t time.Time) time.Time {
	return nextAfterFor(s.cfg, s.loc(), t)
}

// planWindow returns the local-day review window ending at a scheduled plan.
// A 00:00 plan starts at the previous local midnight so it reviews the
// completed prior day [yesterday 00:00, today 00:00) instead of a zero-width
// [00:00, 00:00) interval.
func planWindow(plan time.Time, loc *time.Location) Window {
	if loc == nil {
		loc = time.Local
	}
	plan = plan.In(loc)
	from := startOfLocalDay(plan, loc)
	if !plan.After(from) {
		from = from.AddDate(0, 0, -1)
	}
	return Window{From: from, To: plan, Loc: loc}
}

// daysName is Settings.days: "daily" or "weekdays".
func daysName(days string) string {
	if days == DaysWeekdays {
		return DaysWeekdays
	}
	return "daily"
}

func (s *Service) persistStateLocked() error {
	return stateKind.Write(s.opts.StateFile, s.state)
}

func (s *Service) persistLocked(cfg Config, state ScheduleState) error {
	if err := configKind.Writable(s.opts.ConfigFile); err != nil {
		return err
	}
	if err := stateKind.Writable(s.opts.StateFile); err != nil {
		return err
	}
	_, statErr := os.Stat(s.opts.ConfigFile)
	existed := statErr == nil
	if err := configKind.Write(s.opts.ConfigFile, cfg); err != nil {
		return err
	}
	if err := stateKind.Write(s.opts.StateFile, state); err != nil {
		if existed {
			if rbErr := configKind.Write(s.opts.ConfigFile, s.cfg); rbErr != nil {
				s.opts.Logf("digest: 回滚配置失败：%v", rbErr)
			}
		} else if rbErr := os.Remove(s.opts.ConfigFile); rbErr != nil && !errors.Is(rbErr, os.ErrNotExist) {
			s.opts.Logf("digest: 清理未提交配置失败：%v", rbErr)
		}
		return err
	}
	return nil
}

// report builds the window and prepends the durable offline-skip notes.
func (s *Service) report(w Window, ws string) (Report, error) {
	if s.opts.Build == nil {
		return Report{}, errors.New("每日回顾数据源尚未就绪")
	}
	s.mu.Lock()
	branches := make(map[string]string, len(s.cfg.Branches))
	for k, v := range s.cfg.Branches {
		branches[k] = v
	}
	s.mu.Unlock()
	r, err := s.opts.Build(w, ws, branches)
	if err != nil {
		return Report{}, err
	}
	s.mu.Lock()
	missed := append([]time.Time{}, s.state.Missed...)
	s.mu.Unlock()
	notes := make([]string, 0, len(missed))
	for _, m := range missed {
		notes = append(notes, "上次计划 "+m.Format("01-02 15:04")+" 因 Argo 未运行已跳过")
	}
	r.Notes = append(notes, r.Notes...)
	return r, nil
}

// SetBranch saves the 合入 branch of one repository (git common dir); an
// empty branch goes back to the default branch. The saved config changes
// only after the file is written.
func (s *Service) SetBranch(repo, branch string) error {
	repo, branch = strings.TrimSpace(repo), strings.TrimSpace(branch)
	if repo == "" || !filepath.IsAbs(repo) {
		return fmt.Errorf("%w：repo 需要仓库的绝对路径", ErrInvalid)
	}
	repo = filepath.Clean(repo)
	if branch != "" {
		if strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, " \t\n\x00") {
			return fmt.Errorf("%w：分支名不合法 %q", ErrInvalid, branch)
		}
		if s.opts.ValidBranch == nil {
			return errors.New("每日回顾数据源尚未就绪")
		}
		if err := s.opts.ValidBranch(repo, branch); err != nil {
			return fmt.Errorf("%w：%v", ErrInvalid, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cfg
	next.Branches = map[string]string{}
	for k, v := range s.cfg.Branches {
		next.Branches[k] = v
	}
	if branch == "" {
		delete(next.Branches, repo)
	} else {
		if _, ok := next.Branches[repo]; !ok && len(next.Branches) >= 50 {
			return fmt.Errorf("%w：最多为 50 个仓库指定分支", ErrInvalid)
		}
		next.Branches[repo] = branch
	}
	if len(next.Branches) == 0 {
		next.Branches = nil
	}
	if err := configKind.Write(s.opts.ConfigFile, next); err != nil {
		return err
	}
	s.cfg = next
	return nil
}

// Report builds one window for the HTTP API and CLI.
func (s *Service) Report(w Window, ws string) (Report, error) { return s.report(w, ws) }

// Settings returns the current configuration and durable scheduler state.
func (s *Service) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.NextPlan
	if next == nil && s.cfg.Enabled {
		n := s.nextAfter(s.opts.Now())
		next = &n
	}
	return Settings{
		Enabled:         s.cfg.Enabled,
		Time:            s.cfg.Time,
		Targets:         append([]string{}, s.cfg.Targets...),
		OnlyWhenContent: s.cfg.OnlyWhenContent,
		Days:            daysName(s.cfg.Days),
		Timezone:        s.loc().String(),
		NextPlan:        localPtr(next, s.loc()),
		LastSentPlan:    localPtr(s.state.LastSentPlan, s.loc()),
		LastSentAt:      localPtr(s.state.LastSentAt, s.loc()),
		LastOK:          s.state.LastOK,
		LastError:       s.state.LastError,
		LastSkipped:     s.state.LastSkipped,
		LastResults:     append([]DeliveryState{}, s.state.LastResults...),
		Missed:          localList(s.state.Missed, s.loc()),
	}
}

// Save replaces the schedule settings. Enabling or changing the clock
// recomputes the next plan from now; it never fires a catch-up round.
func (s *Service) Save(in Config) (Settings, error) {
	timeText, err := normalizeClock(in.Time)
	if err != nil {
		return Settings{}, err
	}
	days := in.Days
	switch days {
	case "", "daily":
		days = ""
	case DaysWeekdays:
	default:
		return Settings{}, fmt.Errorf("%w：发送日只能是 daily 或 weekdays", ErrInvalid)
	}
	targets := unique(in.Targets)
	if len(targets) > 5 {
		return Settings{}, fmt.Errorf("%w：最多选择 5 个通知目标", ErrInvalid)
	}
	if in.Enabled && len(targets) == 0 {
		return Settings{}, fmt.Errorf("%w：启用每日回顾前至少选择一个通知目标", ErrInvalid)
	}
	if s.opts.ValidTargets != nil {
		if err := s.opts.ValidTargets(targets); err != nil {
			return Settings{}, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
	}
	// Deferred first so it runs after both unlocks: the switch decides
	// whether a failure warns.
	saved := false
	defer func() {
		if saved {
			s.healthChanged()
		}
	}()
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.cfg
	nextCfg := Config{Version: configVersion, Enabled: in.Enabled, Time: timeText, Targets: targets, OnlyWhenContent: in.OnlyWhenContent, Days: days, Branches: old.Branches}
	nextState := s.state
	loc := s.loc()
	now := s.opts.Now().In(loc)
	switch {
	case !nextCfg.Enabled:
		nextState.NextPlan = nil
	case !old.Enabled || old.Time != timeText || old.Days != days || nextState.NextPlan == nil:
		next := nextAfterFor(nextCfg, loc, now)
		nextState.NextPlan = &next
	}
	if err := s.persistLocked(nextCfg, nextState); err != nil {
		return Settings{}, err
	}
	s.cfg = nextCfg
	s.state = nextState
	saved = true
	// Return the same projection as GET without re-locking.
	next := localPtr(s.state.NextPlan, loc)
	return Settings{
		Enabled: s.cfg.Enabled, Time: s.cfg.Time, Targets: append([]string{}, s.cfg.Targets...),
		OnlyWhenContent: s.cfg.OnlyWhenContent, Days: daysName(s.cfg.Days), Timezone: loc.String(),
		NextPlan: next, LastSentPlan: localPtr(s.state.LastSentPlan, loc),
		LastSentAt: localPtr(s.state.LastSentAt, loc), LastOK: s.state.LastOK,
		LastError: s.state.LastError, LastSkipped: s.state.LastSkipped,
		LastResults: append([]DeliveryState{}, s.state.LastResults...),
		Missed:      localList(s.state.Missed, loc),
	}, nil
}

// SendResponse is POST /api/digest/send and `loomd digest send`.
type SendResponse struct {
	At       time.Time       `json:"at"`
	Results  []DeliveryState `json:"results"`
	Skipped  string          `json:"skipped,omitempty"`
	Markdown string          `json:"markdown"`
}

// SendNow renders one window and sends it to the chosen targets (the saved
// targets when none is given). A manual send does not consume the scheduled
// plan.
func (s *Service) SendNow(targets []string, w Window, ws string) (SendResponse, error) {
	s.mu.Lock()
	if len(targets) == 0 {
		targets = append([]string{}, s.cfg.Targets...)
	}
	onlyWhenContent := s.cfg.OnlyWhenContent
	s.mu.Unlock()
	targets = unique(targets)
	if len(targets) == 0 {
		return SendResponse{}, fmt.Errorf("%w：没有选择通知目标", ErrInvalid)
	}
	if s.opts.ValidTargets != nil {
		if err := s.opts.ValidTargets(targets); err != nil {
			return SendResponse{}, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
	}
	report, err := s.report(w, ws)
	if err != nil {
		return SendResponse{}, err
	}
	now := s.opts.Now().In(s.loc())
	resp := SendResponse{At: now, Markdown: report.OutboundMarkdown(), Results: []DeliveryState{}}
	if report.Empty() && onlyWhenContent {
		resp.Skipped = "empty"
		return resp, nil
	}
	resp.Results = s.opts.Send.SendDigest(targets, report.Title(), resp.Markdown, report.PlainSummary())
	defer s.healthChanged()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.LastSentAt = timePtr(now)
	s.state.LastResults = append([]DeliveryState{}, resp.Results...)
	ok, errText := deliveryOutcome(resp.Results)
	s.state.LastOK = ok
	s.state.LastError = errText
	if ok {
		s.state.Missed = nil
	}
	if err := s.persistStateLocked(); err != nil {
		s.opts.Logf("digest: 保存调度状态失败：%v", err)
	}
	return resp, nil
}

func deliveryOutcome(results []DeliveryState) (bool, string) {
	if len(results) == 0 {
		return false, "没有发送结果"
	}
	failures := []string{}
	for _, r := range results {
		if !r.OK {
			detail := r.Error
			if detail == "" && r.Status != 0 {
				detail = fmt.Sprintf("HTTP %d", r.Status)
			}
			failures = append(failures, firstNonEmpty(r.Name, r.Target)+"："+firstNonEmpty(detail, "发送失败"))
		}
	}
	if len(failures) > 0 {
		return false, strings.Join(failures, "；")
	}
	return true, ""
}

func normalizeClock(text string) (string, error) {
	hour, minute, err := parseClock(text)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%02d:%02d", hour, minute), nil
}

func parseClock(text string) (int, int, error) {
	text = strings.TrimSpace(text)
	parts := strings.Split(text, ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("%w：时间必须是 HH:MM", ErrInvalid)
	}
	hour, err1 := strconv.Atoi(parts[0])
	minute, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, fmt.Errorf("%w：时间必须是 00:00–23:59", ErrInvalid)
	}
	return hour, minute, nil
}

func unique(list []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func timePtr(t time.Time) *time.Time { v := t; return &v }

func localPtr(t *time.Time, loc *time.Location) *time.Time {
	if t == nil {
		return nil
	}
	v := t.In(loc)
	return &v
}

func localList(list []time.Time, loc *time.Location) []time.Time {
	out := make([]time.Time, len(list))
	for i, t := range list {
		out[i] = t.In(loc)
	}
	return out
}
