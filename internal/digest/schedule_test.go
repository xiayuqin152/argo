package digest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/statefile"
)

type fakeSender struct {
	mu      sync.Mutex
	calls   [][3]string // title, markdown, plain
	results []DeliveryState
}

func (f *fakeSender) SendDigest(targets []string, title, markdown, plain string) []DeliveryState {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [3]string{title, markdown, plain})
	if f.results != nil {
		return append([]DeliveryState{}, f.results...)
	}
	out := make([]DeliveryState, len(targets))
	for i, id := range targets {
		out[i] = DeliveryState{Target: id, OK: true, At: time.Now()}
	}
	return out
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func contentBuilder(w Window, ws string, _ map[string]string) (Report, error) {
	// A schedule round is a change in the window; usage alone is not (FT148-04).
	return Report{From: w.From, To: w.To, Timezone: w.Loc.String(), Usage: Usage{HasData: true, Total: 1},
		Workspaces: []WorkspaceReport{{Name: "A", Schedules: []ScheduleRun{{ID: "r", Name: "日报", Status: "done", Plan: w.From}}}}}, nil
}

func emptyBuilder(w Window, ws string, _ map[string]string) (Report, error) {
	return Report{From: w.From, To: w.To, Timezone: w.Loc.String()}, nil
}

func newTestService(t *testing.T, now *time.Time, build Builder, send Sender) *Service {
	t.Helper()
	dir := t.TempDir()
	svc, err := New(Options{
		ConfigFile:   filepath.Join(dir, "digest.json"),
		StateFile:    filepath.Join(dir, "state.json"),
		Now:          func() time.Time { return *now },
		Loc:          loc(t),
		Build:        build,
		Send:         send,
		TickInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func enable(t *testing.T, svc *Service, now time.Time) {
	t.Helper()
	if _, err := svc.Save(Config{Enabled: true, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true}); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleSendsOnceAtPlanAndSurvivesRestart(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	enable(t, svc, now)
	if s := svc.Settings(); s.NextPlan == nil || !s.NextPlan.Equal(at(t, "2026-11-02T19:00:00+08:00")) {
		t.Fatalf("nextPlan = %v", s.NextPlan)
	}
	svc.Tick(at(t, "2026-11-02T18:59:00+08:00"))
	if send.count() != 0 {
		t.Fatal("sent before the plan")
	}
	svc.Tick(at(t, "2026-11-02T19:00:00+08:00"))
	if send.count() != 1 {
		t.Fatalf("sent %d times at the plan, want 1", send.count())
	}
	svc.Tick(at(t, "2026-11-02T19:00:30+08:00"))
	if send.count() != 1 {
		t.Fatal("sent twice in the same plan")
	}
	if s := svc.Settings(); s.LastSentPlan == nil || !s.LastSentPlan.Equal(at(t, "2026-11-02T19:00:00+08:00")) || !s.LastOK {
		t.Fatalf("settings = %#v", s)
	}

	// A new process reading the same files must not resend the plan.
	dir := filepath.Dir(svc.opts.ConfigFile)
	restarted, err := New(Options{
		ConfigFile: svc.opts.ConfigFile, StateFile: svc.opts.StateFile,
		Now: func() time.Time { return at(t, "2026-11-02T19:05:00+08:00") }, Loc: loc(t),
		Build: contentBuilder, Send: send,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = dir
	restarted.Tick(at(t, "2026-11-02T19:05:00+08:00"))
	if send.count() != 1 {
		t.Fatalf("restart resent: %d", send.count())
	}

	// The next day sends again.
	now = at(t, "2026-11-03T19:00:00+08:00")
	restarted.Tick(now)
	if send.count() != 2 {
		t.Fatalf("next day sent %d total, want 2", send.count())
	}
}

func TestScheduleSkipsOfflinePlanAndNotesIt(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	configKind.Write(svc.opts.ConfigFile, Config{Version: 1, Enabled: true, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true})
	stateKind.Write(svc.opts.StateFile, ScheduleState{Version: 1, NextPlan: timePtr(at(t, "2026-11-02T19:00:00+08:00"))})
	restarted, err := New(Options{
		ConfigFile: svc.opts.ConfigFile, StateFile: svc.opts.StateFile,
		Now: func() time.Time { return now }, Loc: loc(t), Build: contentBuilder, Send: send,
	})
	if err != nil {
		t.Fatal(err)
	}
	restarted.tick(now, true) // startup after the plan
	if send.count() != 0 {
		t.Fatal("a startup after the plan must not send late")
	}
	s := restarted.Settings()
	if len(s.Missed) != 1 || !s.Missed[0].Equal(at(t, "2026-11-02T19:00:00+08:00")) {
		t.Fatalf("missed = %#v", s.Missed)
	}
	if s.NextPlan == nil || !s.NextPlan.Equal(at(t, "2026-11-03T19:00:00+08:00")) {
		t.Fatalf("nextPlan = %v", s.NextPlan)
	}
	report, err := restarted.Report(Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: now, Loc: loc(t)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.Markdown(), "因 Argo 未运行已跳过") {
		t.Fatalf("missed note missing:\n%s", report.Markdown())
	}
	// A successful manual delivery mentions and clears the note.
	if _, err := restarted.SendNow([]string{"t1"}, Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: now, Loc: loc(t)}, ""); err != nil {
		t.Fatal(err)
	}
	if s := restarted.Settings(); len(s.Missed) != 0 {
		t.Fatalf("missed was not cleared: %#v", s.Missed)
	}
}

func TestScheduleLateRuntimeTickWithinGraceSends(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	enable(t, svc, now)
	svc.Tick(at(t, "2026-11-02T19:05:00+08:00")) // a runtime tick delayed 5m
	if send.count() != 1 {
		t.Fatalf("delayed tick did not send: %d", send.count())
	}
}

func TestScheduleMissedAfterGraceDuringRuntime(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	enable(t, svc, now)
	svc.Tick(at(t, "2026-11-02T19:20:00+08:00")) // 20m late
	if send.count() != 0 {
		t.Fatal("a tick past the grace window must skip")
	}
	if s := svc.Settings(); len(s.Missed) != 1 {
		t.Fatalf("missed = %#v", s.Missed)
	}
}

func TestScheduleFailureIsVisible(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{results: []DeliveryState{{Target: "t1", Name: "群", OK: false, Status: 500, Error: "boom"}}}
	svc := newTestService(t, &now, contentBuilder, send)
	enable(t, svc, now)
	svc.Tick(at(t, "2026-11-02T19:00:00+08:00"))
	s := svc.Settings()
	if s.LastOK || !strings.Contains(s.LastError, "群") || !strings.Contains(s.LastError, "boom") {
		t.Fatalf("failure not visible: %#v", s)
	}
	if len(s.LastResults) != 1 || s.LastResults[0].Status != 500 {
		t.Fatalf("lastResults = %#v", s.LastResults)
	}
}

func TestScheduleOnlyWhenContentSkipsEmpty(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, emptyBuilder, send)
	enable(t, svc, now)
	svc.Tick(at(t, "2026-11-02T19:00:00+08:00"))
	if send.count() != 0 {
		t.Fatal("empty review was sent")
	}
	s := svc.Settings()
	if s.LastSkipped != "empty" || !s.LastOK {
		t.Fatalf("settings = %#v", s)
	}
}

func TestSaveValidatesTargetsAndClock(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	svc := newTestService(t, &now, contentBuilder, &fakeSender{})
	if _, err := svc.Save(Config{Enabled: true, Time: "19:00", Targets: nil}); err == nil {
		t.Fatal("enabled with no target must fail")
	}
	if _, err := svc.Save(Config{Enabled: false, Time: "25:00"}); err == nil {
		t.Fatal("invalid clock must fail")
	}
	if _, err := svc.Save(Config{Enabled: true, Time: " 7:05 ", Targets: []string{"t1"}}); err != nil {
		t.Fatal(err)
	}
	if s := svc.Settings(); s.Time != "07:05" {
		t.Fatalf("time = %q", s.Time)
	}
}

func TestScheduleRestartWithUnadvancedCursorDoesNotMarkMissed(t *testing.T) {
	now := at(t, "2026-11-02T19:01:00+08:00")
	plan := at(t, "2026-11-02T19:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	configKind.Write(svc.opts.ConfigFile, Config{Version: 1, Enabled: true, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true})
	stateKind.Write(svc.opts.StateFile, ScheduleState{Version: 1, NextPlan: timePtr(plan), LastSentPlan: timePtr(plan)})
	restarted, err := New(Options{
		ConfigFile: svc.opts.ConfigFile, StateFile: svc.opts.StateFile,
		Now: func() time.Time { return now }, Loc: loc(t), Build: contentBuilder, Send: send,
	})
	if err != nil {
		t.Fatal(err)
	}
	restarted.tick(now, true)
	if send.count() != 0 {
		t.Fatal("a plan already sent must not be sent again")
	}
	if s := restarted.Settings(); len(s.Missed) != 0 {
		t.Fatalf("an already-sent plan was marked missed: %#v", s.Missed)
	}
	if s := restarted.Settings(); s.NextPlan == nil || !s.NextPlan.Equal(at(t, "2026-11-03T19:00:00+08:00")) {
		t.Fatalf("cursor was not advanced: %v", s.NextPlan)
	}
}

func TestCorruptOrNewerDigestFilesDoNotBlockStartup(t *testing.T) {
	for _, tc := range []struct {
		name, config, state string
	}{
		{"config-json", `{"enabled":`, ""},
		{"config-version", `{"version":99}`, ""},
		{"state-json", "", `{"version":`},
		{"state-version", "", `{"version":99}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg, state := filepath.Join(dir, "digest.json"), filepath.Join(dir, "digest-schedule.json")
			if tc.config != "" {
				if err := os.WriteFile(cfg, []byte(tc.config), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.state != "" {
				if err := os.WriteFile(state, []byte(tc.state), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// D68: startup goes on; bad bytes are set aside, a newer
			// build's file is left as it is (read-only).
			svc, err := New(Options{ConfigFile: cfg, StateFile: state})
			if err != nil {
				t.Fatalf("New error = %v", err)
			}
			svc.Close()
			for _, p := range []string{cfg, state} {
				q, _ := filepath.Glob(p + ".invalid-*")
				b, _ := os.ReadFile(p)
				if strings.HasSuffix(tc.name, "json") && (p == cfg) == strings.HasPrefix(tc.name, "config") && len(q) != 1 {
					t.Fatalf("%s not quarantined", p)
				}
				if strings.HasSuffix(tc.name, "version") && (p == cfg) == strings.HasPrefix(tc.name, "config") && string(b) != `{"version":99}` {
					t.Fatalf("%s changed: %s", p, b)
				}
			}
		})
	}
}

// Both off-machine entries (the scheduled round and a manual send) carry the
// requirement and 合入 counts only, never ledger wording or commit subjects.
func TestOutboundSendsCarryCountsOnly(t *testing.T) {
	withReq := func(w Window, ws string, _ map[string]string) (Report, error) {
		return Build(Input{Window: w, Requirements: []Requirement{
			{Run: "r1", ID: "1", Status: ReqDone, Summary: "私密原话", Evidence: "私密证据", Created: w.From, Updated: w.From},
		}, Agents: []Agent{{ID: "a", Title: "发版", State: StateRunning, Started: w.From, Effects: []Effect{
			{At: w.From, Kind: "external", What: "创建 MR", Command: "gh pr create --title 私密命令"},
		}}}, Merged: []Merged{{Repo: "/r", Name: "r", Branch: "next", Total: 1, Groups: []MergedGroup{
			{Type: "feat", Count: 1, Items: []MergedItem{{SHA: "a", Subject: "私密主题", Line: "- 私密主题"}}},
		}}}}, w.To), nil
	}
	check := func(name, md string) {
		t.Helper()
		if !strings.Contains(md, "- 完成 1") || !strings.Contains(md, "- feat 1") || !strings.Contains(md, "**发版** · 创建 MR ×1") || strings.Contains(md, "私密") {
			t.Fatalf("%s markdown:\n%s", name, md)
		}
	}
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, withReq, send)
	enable(t, svc, now)
	svc.Tick(at(t, "2026-11-02T19:00:00+08:00"))
	resp, err := svc.SendNow([]string{"t1"}, Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: now, Loc: loc(t)}, "")
	if err != nil || send.count() != 2 {
		t.Fatalf("sends = %d, err %v", send.count(), err)
	}
	check("scheduled", send.calls[0][1])
	check("manual", send.calls[1][1])
	check("manual response", resp.Markdown)
}

// FT24-02: a branch choice is saved only after the config file is written;
// a failed write leaves the old choice in use and a retry succeeds without
// leftovers. The validator sees the exact repository and branch.
func TestSetBranchValidatesPersistsAndSurvivesAFailedWrite(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	var seen []map[string]string
	build := func(w Window, ws string, branches map[string]string) (Report, error) {
		seen = append(seen, branches)
		return Report{}, nil
	}
	svc := newTestService(t, &now, build, &fakeSender{})
	var asked [][2]string
	svc.opts.ValidBranch = func(repo, branch string) error {
		asked = append(asked, [2]string{repo, branch})
		if branch != "next" {
			return errors.New("仓库里没有分支 " + branch)
		}
		return nil
	}
	for _, bad := range [][2]string{{"rel/path", "next"}, {"/r", "-x"}, {"/r", "a b"}, {"/r", "gone"}} {
		if err := svc.SetBranch(bad[0], bad[1]); !errors.Is(err, ErrInvalid) {
			t.Fatalf("SetBranch(%q, %q) = %v, want ErrInvalid", bad[0], bad[1], err)
		}
	}
	if !reflect.DeepEqual(asked, [][2]string{{"/r", "gone"}}) {
		t.Fatalf("validator asked %v; malformed input must not reach git", asked)
	}
	if err := svc.SetBranch("/r/", "next"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(svc.opts.ConfigFile)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetBranch("/r", ""); err == nil {
		t.Fatal("a failed write must be reported")
	}
	svc.report(Window{From: now.Add(-48 * time.Hour), To: now, Loc: loc(t)}, "")
	if got := seen[len(seen)-1]; got["/r"] != "next" {
		t.Fatalf("after a failed write branches = %v, want the saved choice", got)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetBranch("/r", ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(svc.opts.ConfigFile)
	if err != nil || len(cfg.Branches) != 0 {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
	// Saving the schedule keeps the branch choices.
	if err := svc.SetBranch("/r", "next"); err != nil {
		t.Fatal(err)
	}
	enable(t, svc, now)
	if cfg, _ := readConfig(svc.opts.ConfigFile); cfg.Branches["/r"] != "next" {
		t.Fatalf("settings save dropped branches: %+v", cfg)
	}
}

// TestScheduleFollowsTheUserZone covers US-07: the send time and 「今天」 are
// read in the user's zone, and a zone change re-plans 19:00 in the new zone
// without a catch-up round.
func TestScheduleFollowsTheUserZone(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	zone := loc(t)
	dir := t.TempDir()
	send := &fakeSender{}
	svc, err := New(Options{
		ConfigFile: filepath.Join(dir, "digest.json"), StateFile: filepath.Join(dir, "state.json"),
		Now: func() time.Time { return now }, Loc: time.UTC,
		Location: func() *time.Location { return zone },
		Build:    contentBuilder, Send: send, TickInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	enable(t, svc, now)
	if s := svc.Settings(); s.Timezone != "Asia/Shanghai" || !s.NextPlan.Equal(at(t, "2026-11-02T19:00:00+08:00")) {
		t.Fatalf("settings in Shanghai: %s %v", s.Timezone, s.NextPlan)
	}
	// The user is in UTC now (10:00Z): the next 19:00 is 19:00Z, not 11:00Z.
	zone = time.UTC
	svc.Relocate()
	want := time.Date(2026, 11, 2, 19, 0, 0, 0, time.UTC)
	if s := svc.Settings(); s.Timezone != "UTC" || !s.NextPlan.Equal(want) {
		t.Fatalf("settings in UTC: %s %v", s.Timezone, s.NextPlan)
	}
	svc.Tick(at(t, "2026-11-02T19:05:00+08:00"))
	if send.count() != 0 {
		t.Fatal("re-planning fired the old plan")
	}
	// A report window without from/to is today in the user's zone.
	w, err := ParseWindow("", "", svc.loc(), now)
	if err != nil || !w.From.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("today: %+v %v", w, err)
	}
}

// FT148-04: 「仅工作日」 plans 19:00 on Monday to Friday of the chosen zone:
// Friday's send is followed by Monday's, with no weekend round and no
// 「错过」 note for the skipped days. An unknown value is a 400.
func TestScheduleWeekdaysSkipsTheWeekend(t *testing.T) {
	now := at(t, "2026-11-06T18:00:00+08:00") // a Friday
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	if _, err := svc.Save(Config{Enabled: true, Time: "19:00", Targets: []string{"t1"}, Days: "weekdays"}); err != nil {
		t.Fatal(err)
	}
	if s := svc.Settings(); s.Days != "weekdays" || !s.NextPlan.Equal(at(t, "2026-11-06T19:00:00+08:00")) {
		t.Fatalf("friday: %s %v", s.Days, s.NextPlan)
	}
	svc.Tick(at(t, "2026-11-06T19:00:00+08:00"))
	if s := svc.Settings(); send.count() != 1 || !s.NextPlan.Equal(at(t, "2026-11-09T19:00:00+08:00")) {
		t.Fatalf("after friday: sent %d, next %v", send.count(), s.NextPlan)
	}
	for _, tick := range []string{"2026-11-07T19:00:00+08:00", "2026-11-08T19:00:00+08:00"} {
		svc.Tick(at(t, tick))
	}
	if s := svc.Settings(); send.count() != 1 || len(s.Missed) != 0 {
		t.Fatalf("weekend: sent %d, missed %v", send.count(), s.Missed)
	}
	svc.Tick(at(t, "2026-11-09T19:00:00+08:00"))
	if send.count() != 2 {
		t.Fatalf("monday: sent %d", send.count())
	}
	if _, err := svc.Save(Config{Enabled: true, Time: "19:00", Targets: []string{"t1"}, Days: "sometimes"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown days: %v", err)
	}
}

func TestScheduleFortyDayMissedCatchUpFlushesBeforeSendAndLeavesConfigUntouched(t *testing.T) {
	startPlan := at(t, "2026-10-01T19:00:00+08:00")
	now := at(t, "2026-11-10T20:00:00+08:00") // 40+ missed slots, past grace
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "digest.json")
	statePath := filepath.Join(dir, "state.json")
	if err := configKind.Write(cfgPath, Config{Version: 1, Enabled: true, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true}); err != nil {
		t.Fatal(err)
	}
	if err := stateKind.Write(statePath, ScheduleState{Version: 1, NextPlan: timePtr(startPlan)}); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(cfgPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	cfgBefore, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	send := &fakeSender{}
	svc, err := New(Options{
		ConfigFile: cfgPath, StateFile: statePath,
		Now: func() time.Time { return now }, Loc: loc(t),
		Build: contentBuilder, Send: send,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.tick(now, true)
	if send.count() != 0 {
		t.Fatalf("startup missed catch-up sent %d times", send.count())
	}
	st, err := readState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Missed) != maxMissedNotes {
		t.Fatalf("missed count = %d, want %d", len(st.Missed), maxMissedNotes)
	}
	if st.NextPlan == nil || !st.NextPlan.Equal(at(t, "2026-11-11T19:00:00+08:00")) {
		t.Fatalf("nextPlan = %v, want 2026-11-11T19:00:00+08:00", st.NextPlan)
	}
	cfgAfter, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(cfgBefore, cfgAfter) || !cfgAfter.ModTime().Equal(oldTime) {
		t.Fatalf("tick rewrote config file: same=%v mtime=%v want %v", os.SameFile(cfgBefore, cfgAfter), cfgAfter.ModTime(), oldTime)
	}

	// Verify durability before sending an in-grace slot following 40 missed days:
	// missed state must already be persisted on disk when Build runs.
	if err := stateKind.Write(statePath, ScheduleState{Version: 1, NextPlan: timePtr(startPlan)}); err != nil {
		t.Fatal(err)
	}
	inGraceNow := at(t, "2026-11-10T19:05:00+08:00")
	var persistedMissedBeforeBuild int
	svc2, err := New(Options{
		ConfigFile: cfgPath, StateFile: statePath,
		Now: func() time.Time { return inGraceNow }, Loc: loc(t),
		Build: func(w Window, ws string, b map[string]string) (Report, error) {
			diskState, err := readState(statePath)
			if err != nil {
				t.Errorf("readState during Build: %v", err)
			}
			persistedMissedBeforeBuild = len(diskState.Missed)
			return contentBuilder(w, ws, b)
		},
		Send: send,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc2.Tick(inGraceNow)
	if send.count() != 1 {
		t.Fatalf("in-grace send count = %d, want 1", send.count())
	}
	if persistedMissedBeforeBuild != maxMissedNotes {
		t.Fatalf("missed flushed before Build = %d, want %d", persistedMissedBeforeBuild, maxMissedNotes)
	}
}

func TestSendNowAndRelocateLeaveConfigFileUntouched(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{}
	svc := newTestService(t, &now, contentBuilder, send)
	enable(t, svc, now)

	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(svc.opts.ConfigFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(svc.opts.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}

	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: now, Loc: loc(t)}
	resp, err := svc.SendNow([]string{"t1"}, w, "")
	if err != nil || send.count() != 1 || resp.Markdown != send.calls[0][1] {
		t.Fatalf("SendNow err=%v sends=%d", err, send.count())
	}
	afterSend, err := os.Stat(svc.opts.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, afterSend) || !afterSend.ModTime().Equal(oldTime) {
		t.Fatalf("SendNow rewrote config file: same=%v mtime=%v want %v", os.SameFile(before, afterSend), afterSend.ModTime(), oldTime)
	}

	svc.Relocate()
	afterRelocate, err := os.Stat(svc.opts.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, afterRelocate) || !afterRelocate.ModTime().Equal(oldTime) {
		t.Fatalf("Relocate rewrote config file: same=%v mtime=%v want %v", os.SameFile(before, afterRelocate), afterRelocate.ModTime(), oldTime)
	}
}

// Bug #32: Service.Save must not mutate in-memory config, NextPlan, or
// broadcast HealthChanged when persisting digest.json or digest-schedule.json
// fails, and must not leave digest.json partially overwritten on disk.
func TestSaveDoesNotMutateStateOrDiskOnPersistenceFailure(t *testing.T) {
	t.Run("newer-version digest.json preserves memory and does not schedule", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "digest.json")
		statePath := filepath.Join(dir, "digest-schedule.json")
		newer := []byte(`{"version":99,"enabled":false,"time":"19:00","targets":[]}`)
		if err := os.WriteFile(cfgPath, newer, 0600); err != nil {
			t.Fatal(err)
		}
		now := at(t, "2026-11-02T18:59:00+08:00")
		send := &fakeSender{}
		healthCalls := 0
		svc, err := New(Options{
			ConfigFile: cfgPath, StateFile: statePath,
			Now: func() time.Time { return now }, Loc: loc(t),
			Build: contentBuilder, Send: send,
			HealthChanged: func() { healthCalls++ },
		})
		if err != nil {
			t.Fatal(err)
		}
		before := svc.Settings()
		_, err = svc.Save(Config{Enabled: true, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true})
		var ro *statefile.ReadOnlyError
		if !errors.As(err, &ro) {
			t.Fatalf("Save err = %v, want ReadOnlyError", err)
		}
		if healthCalls != 0 {
			t.Fatalf("HealthChanged called %d times on failed Save", healthCalls)
		}
		after := svc.Settings()
		if after.Enabled != before.Enabled || after.Time != before.Time || !reflect.DeepEqual(after.Targets, before.Targets) || after.NextPlan != nil {
			t.Fatalf("in-memory settings mutated on failed Save: before=%+v after=%+v", before, after)
		}
		// Background tick at 19:00 must not send using the unpersisted config.
		now = at(t, "2026-11-02T19:00:00+08:00")
		svc.Tick(now)
		if send.count() != 0 {
			t.Fatalf("scheduler sent %d digests using unpersisted config", send.count())
		}
		raw, err := os.ReadFile(cfgPath)
		if err != nil || !bytes.Equal(raw, newer) {
			t.Fatalf("newer digest.json modified: err=%v raw=%s", err, raw)
		}
	})

	t.Run("newer-version digest-schedule.json fails before modifying digest.json", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "digest.json")
		statePath := filepath.Join(dir, "digest-schedule.json")
		if err := configKind.Write(cfgPath, Config{Version: 1, Enabled: false, Time: "19:00", Targets: []string{}, OnlyWhenContent: true}); err != nil {
			t.Fatal(err)
		}
		cfgBefore, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		newerState := []byte(`{"version":99}`)
		if err := os.WriteFile(statePath, newerState, 0600); err != nil {
			t.Fatal(err)
		}
		now := at(t, "2026-11-02T18:00:00+08:00")
		healthCalls := 0
		svc, err := New(Options{
			ConfigFile: cfgPath, StateFile: statePath,
			Now: func() time.Time { return now }, Loc: loc(t),
			Build: contentBuilder, Send: &fakeSender{},
			HealthChanged: func() { healthCalls++ },
		})
		if err != nil {
			t.Fatal(err)
		}
		before := svc.Settings()
		_, err = svc.Save(Config{Enabled: true, Time: "20:00", Targets: []string{"t1"}, OnlyWhenContent: true})
		var ro *statefile.ReadOnlyError
		if !errors.As(err, &ro) {
			t.Fatalf("Save err = %v, want ReadOnlyError", err)
		}
		if healthCalls != 0 {
			t.Fatalf("HealthChanged called %d times on failed Save", healthCalls)
		}
		after := svc.Settings()
		if after.Enabled != before.Enabled || after.Time != before.Time || after.NextPlan != nil {
			t.Fatalf("in-memory settings mutated on read-only state file: before=%+v after=%+v", before, after)
		}
		cfgAfter, err := os.ReadFile(cfgPath)
		if err != nil || !bytes.Equal(cfgAfter, cfgBefore) {
			t.Fatalf("digest.json was partially overwritten when digest-schedule.json was read-only")
		}
	})

	t.Run("unwritable state directory rolls back digest.json and preserves memory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("permission-based state write failure requires non-root")
		}
		base := t.TempDir()
		cfgDir := filepath.Join(base, "cfg")
		stateDir := filepath.Join(base, "state")
		if err := os.MkdirAll(cfgDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(cfgDir, "digest.json")
		statePath := filepath.Join(stateDir, "digest-schedule.json")
		now := at(t, "2026-11-02T18:00:00+08:00")
		healthCalls := 0
		svc, err := New(Options{
			ConfigFile: cfgPath, StateFile: statePath,
			Now: func() time.Time { return now }, Loc: loc(t),
			Build: contentBuilder, Send: &fakeSender{},
			HealthChanged: func() { healthCalls++ },
		})
		if err != nil {
			t.Fatal(err)
		}

		// Case 1: digest.json did not exist beforehand -> rollback removes it.
		if err := os.Chmod(stateDir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stateDir, 0700) })

		if _, err := svc.Save(Config{Enabled: true, Time: "20:00", Targets: []string{"t1"}, OnlyWhenContent: true}); err == nil {
			t.Fatal("expected Save to fail when state directory is read-only")
		}
		if healthCalls != 0 {
			t.Fatalf("HealthChanged called %d times on failed Save", healthCalls)
		}
		if st := svc.Settings(); st.Enabled || st.Time != DefaultTime || st.NextPlan != nil {
			t.Fatalf("in-memory state mutated on stateDir write error: %+v", st)
		}
		if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("newly created digest.json was not rolled back: err=%v", err)
		}

		// Case 2: digest.json existed beforehand -> rollback restores previous saved config.
		if err := os.Chmod(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		saved1, err := svc.Save(Config{Enabled: true, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true})
		if err != nil {
			t.Fatal(err)
		}
		healthCalls = 0
		if err := os.Chmod(stateDir, 0500); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Save(Config{Enabled: true, Time: "21:30", Targets: []string{"t2"}, OnlyWhenContent: false}); err == nil {
			t.Fatal("expected second Save to fail when state directory is read-only")
		}
		if healthCalls != 0 {
			t.Fatalf("HealthChanged called %d times on second failed Save", healthCalls)
		}
		after := svc.Settings()
		if !after.Enabled || after.Time != "19:00" || !reflect.DeepEqual(after.Targets, []string{"t1"}) || after.NextPlan == nil || !after.NextPlan.Equal(*saved1.NextPlan) {
			t.Fatalf("in-memory settings/NextPlan mutated: got=%+v want=%+v", after, saved1)
		}
		diskCfg, err := readConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if diskCfg.Time != "19:00" || !reflect.DeepEqual(diskCfg.Targets, []string{"t1"}) {
			t.Fatalf("digest.json not rolled back to previous config: %+v", diskCfg)
		}
	})
}

func TestPlanWindowMidnightAndRegular(t *testing.T) {
	shanghai := loc(t)
	cases := []struct {
		name     string
		plan     time.Time
		loc      *time.Location
		wantFrom time.Time
		wantTo   time.Time
	}{
		{
			name:     "midnight rolls back to previous local day",
			plan:     at(t, "2026-11-03T00:00:00+08:00"),
			loc:      shanghai,
			wantFrom: at(t, "2026-11-02T00:00:00+08:00"),
			wantTo:   at(t, "2026-11-03T00:00:00+08:00"),
		},
		{
			name:     "utc instant at local midnight converts to loc",
			plan:     time.Date(2026, 11, 2, 16, 0, 0, 0, time.UTC),
			loc:      shanghai,
			wantFrom: at(t, "2026-11-02T00:00:00+08:00"),
			wantTo:   at(t, "2026-11-03T00:00:00+08:00"),
		},
		{
			name:     "00:01 keeps same local day",
			plan:     at(t, "2026-11-03T00:01:00+08:00"),
			loc:      shanghai,
			wantFrom: at(t, "2026-11-03T00:00:00+08:00"),
			wantTo:   at(t, "2026-11-03T00:01:00+08:00"),
		},
		{
			name:     "regular evening plan keeps same local day",
			plan:     at(t, "2026-11-02T19:00:00+08:00"),
			loc:      shanghai,
			wantFrom: at(t, "2026-11-02T00:00:00+08:00"),
			wantTo:   at(t, "2026-11-02T19:00:00+08:00"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := planWindow(tc.plan, tc.loc)
			if !w.From.Equal(tc.wantFrom) || !w.To.Equal(tc.wantTo) {
				t.Fatalf("planWindow = [%v, %v), want [%v, %v)", w.From, w.To, tc.wantFrom, tc.wantTo)
			}
			if w.Loc != tc.loc || w.From.Location() != tc.loc || w.To.Location() != tc.loc {
				t.Fatalf("locations = (Loc:%v From:%v To:%v), want %v", w.Loc, w.From.Location(), w.To.Location(), tc.loc)
			}
			if w.MultiDay() {
				t.Fatalf("planWindow(%v) unexpectedly marked MultiDay", tc.plan)
			}
		})
	}
	// nil location defaults to time.Local and remains non-empty at midnight.
	localMidnight := time.Date(2026, 11, 3, 0, 0, 0, 0, time.Local)
	w := planWindow(localMidnight, nil)
	if w.Loc != time.Local || !w.From.Before(w.To) || !w.To.Equal(localMidnight) {
		t.Fatalf("nil loc midnight window = %+v", w)
	}
}

func TestScheduleMidnightSendsPreviousDayWindow(t *testing.T) {
	now := at(t, "2026-11-02T23:30:00+08:00")
	send := &fakeSender{}
	var windows []Window
	build := func(w Window, ws string, _ map[string]string) (Report, error) {
		windows = append(windows, w)
		return Build(Input{
			Window: w,
			Agents: []Agent{{
				ID:      "a1",
				Title:   "修复登录",
				Kind:    KindAgent,
				State:   StateDone,
				Started: at(t, "2026-11-02T14:00:00+08:00"),
				Ended:   at(t, "2026-11-02T15:00:00+08:00"),
			}},
		}, w.To), nil
	}
	svc := newTestService(t, &now, build, send)
	if _, err := svc.Save(Config{Enabled: true, Time: "00:00", Targets: []string{"t1"}, OnlyWhenContent: true}); err != nil {
		t.Fatal(err)
	}
	if s := svc.Settings(); s.NextPlan == nil || !s.NextPlan.Equal(at(t, "2026-11-03T00:00:00+08:00")) {
		t.Fatalf("nextPlan = %v, want 2026-11-03T00:00:00+08:00", s.NextPlan)
	}

	now = at(t, "2026-11-03T00:00:00+08:00")
	svc.Tick(now)

	if len(windows) != 1 {
		t.Fatalf("Build called %d times, want 1", len(windows))
	}
	got := windows[0]
	wantFrom := at(t, "2026-11-02T00:00:00+08:00")
	wantTo := at(t, "2026-11-03T00:00:00+08:00")
	if !got.From.Equal(wantFrom) || !got.To.Equal(wantTo) {
		t.Fatalf("window = [%v, %v), want [%v, %v)", got.From, got.To, wantFrom, wantTo)
	}
	if got.MultiDay() {
		t.Fatalf("midnight window must stay single-day: %+v", got)
	}
	if send.count() != 1 {
		t.Fatalf("sent %d times, want 1 (settings=%+v)", send.count(), svc.Settings())
	}
	s := svc.Settings()
	if s.LastSkipped != "" || !s.LastOK {
		t.Fatalf("settings = %+v, want delivered non-empty report", s)
	}
	if s.LastSentPlan == nil || !s.LastSentPlan.Equal(wantTo) {
		t.Fatalf("lastSentPlan = %v, want %v", s.LastSentPlan, wantTo)
	}
	if s.NextPlan == nil || !s.NextPlan.Equal(at(t, "2026-11-04T00:00:00+08:00")) {
		t.Fatalf("nextPlan = %v, want 2026-11-04T00:00:00+08:00", s.NextPlan)
	}
}
