package debate

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)

func marks(p Parsed) string {
	var parts []string
	for _, m := range p.Marks {
		parts = append(parts, m.ID+":"+m.Verb)
	}
	return strings.Join(parts, ",")
}

func TestParseLenientLayout(t *testing.T) {
	reviewer := strings.Join([]string{
		"我看完了。",
		"[F1][阻塞] 缺少空指针判断，见 a.go:12",
		"  续行：复现是传入 nil。",
		"- **[F2][建议]** 变量名可以更清楚",
		"1. 【F3】【风险】 与简报里「不做缓存」冲突",
		"> [f4] [阻塞]：全角括号也行",
		"（F5）（撤回） 我看错了",
		"[F6][坚持] 证据在 b.go:3",
		"[F7][确认] 已修复",
		"关于 [F9][阻塞] 的说法只是行内引用，不是标记",
	}, "\n")
	p := Parse(RoleReviewer, reviewer)
	if got, want := marks(p), "F1:block,F2:suggest,F3:risk,F4:block,F5:withdraw,F6:insist,F7:confirm"; got != want {
		t.Fatalf("marks = %s, want %s", got, want)
	}
	if !strings.Contains(p.Marks[0].Text, "复现是传入 nil") {
		t.Fatalf("continuation line lost: %q", p.Marks[0].Text)
	}
	if p.Unmarked || p.Conclusion {
		t.Fatalf("flags: %+v", p)
	}
}

func TestParseRolesAndFences(t *testing.T) {
	author := "[F1][接受] 已改 a.go\n[F2][反驳] 这是已确认的取舍\n[F3][撤回] 作者不能撤回\n```\n[F4][接受] 代码块里的不算\n```"
	p := Parse(RoleAuthor, author)
	if got := marks(p); got != "F1:accept,F2:rebut" {
		t.Fatalf("author marks = %s", got)
	}
	if len(p.Ignored) != 1 || p.Ignored[0].ID != "F3" {
		t.Fatalf("ignored = %+v", p.Ignored)
	}
	if Parse(RoleAuthor, "【审阅结论】无阻塞问题").Conclusion {
		t.Fatal("the author's conclusion line must not count")
	}
}

func TestParseConclusionForms(t *testing.T) {
	for _, line := range []string{"【审阅结论】无阻塞问题", "**【审阅结论】无阻塞问题**", "审阅结论：无阻塞问题", "> 【审阅结论】 无阻塞问题。"} {
		if p := Parse(RoleReviewer, "已复核。\n"+line); !p.Conclusion || p.Unmarked {
			t.Errorf("%q: %+v", line, p)
		}
	}
	for _, line := range []string{"【审阅结论】存在阻塞问题", "我的审阅结论是无阻塞问题"} {
		if Parse(RoleReviewer, line).Conclusion {
			t.Errorf("%q must not conclude", line)
		}
	}
}

func TestParseUnmarked(t *testing.T) {
	if p := Parse(RoleReviewer, "代码整体不错，但有几处值得注意。"); !p.Unmarked || len(p.Marks) != 0 {
		t.Fatalf("%+v", p)
	}
	if Parse(RoleReviewer, "  \n").Unmarked {
		t.Fatal("an empty answer is not unmarked prose")
	}
}

func newDebate(cfg Config) *Debate {
	d := &Debate{ID: "d1", WS: "w1", Status: StatusRunning, Config: cfg, Round: 1}
	d.Author, d.Reviewer = Side{Role: RoleAuthor}, Side{Role: RoleReviewer}
	return d
}

func review(d *Debate, answer string) Decision {
	o := d.ApplyTurn(RoleReviewer, answer, t0)
	return d.Decide(RoleReviewer, o)
}

func author(d *Debate, answer string) Decision {
	o := d.ApplyTurn(RoleAuthor, answer, t0)
	return d.Decide(RoleAuthor, o)
}

func TestDisputeLifecycle(t *testing.T) {
	d := newDebate(DefaultConfig())
	o := d.ApplyTurn(RoleReviewer, "[F1][阻塞] a\n[F2][阻塞] b\n[F3][建议] c\n[F4][风险] d", t0)
	if o.NewBlocking != 2 || o.NewSuggestions != 1 || o.NewRisks != 1 {
		t.Fatalf("outcome %+v", o)
	}
	d.ApplyTurn(RoleAuthor, "[F1][接受] 已改\n[F2][反驳] 理由\n[F9][接受] 不存在", t0)
	if d.Dispute("F1").Status != DisputeAccepted || d.Dispute("F2").Status != DisputeRebutted || d.Dispute("F3").Status != DisputeOpen {
		t.Fatalf("after author: %+v", d.Disputes)
	}
	if !strings.Contains(d.Notice, "F9") {
		t.Fatalf("unknown id not flagged: %q", d.Notice)
	}
	d.Round = 2
	d.ApplyTurn(RoleReviewer, "[F2][撤回] 你是对的", t0)
	if d.Dispute("F2").Status != DisputeWithdrawn {
		t.Fatalf("F2 = %+v", d.Dispute("F2"))
	}
	s := d.Summarize()
	if len(s.Accepted) != 1 || len(s.Withdrawn) != 1 || len(s.Disputed) != 0 || len(s.Advice) != 2 {
		t.Fatalf("summary %+v", s)
	}
}

func TestUnmarkedIsListedNotInterpreted(t *testing.T) {
	d := newDebate(DefaultConfig())
	o := d.ApplyTurn(RoleReviewer, "我觉得有几个问题，但是没按格式写。", t0)
	if !o.Unmarked || o.NewBlocking != 0 {
		t.Fatalf("%+v", o)
	}
	s := d.Summarize()
	if len(s.Unmarked) != 1 || s.Unmarked[0].Status != DisputeUnmarked || len(s.Disputed) != 0 {
		t.Fatalf("summary %+v", s)
	}
	if !strings.Contains(s.Unmarked[0].Text, "第 1 轮审阅方") {
		t.Fatalf("text %q", s.Unmarked[0].Text)
	}
}

// An unreadable reply is not evidence that the reviewer has nothing left to
// say: it is relayed and counted as no quiet round, and only the round limit
// ends a debate whose reviewer never uses the marks.
func TestUnmarkedReplyIsNotAQuietRound(t *testing.T) {
	d := newDebate(Config{MaxRounds: 2, QuietRounds: 1})
	d.Round = 1
	if dec := d.StepReply(RoleReviewer, "整体不错，但有几处值得注意。", t0); dec.Action != ActionForward || d.Quiet != 0 {
		t.Fatalf("unmarked reviewer turn: %+v quiet %d", dec, d.Quiet)
	}
	d.StepReply(RoleAuthor, "好的。", t0)
	if dec := d.StepReply(RoleReviewer, "还是有些问题。", t0); dec.Action != ActionForward || !d.Final {
		t.Fatalf("second unmarked turn: %+v final %v", dec, d.Final)
	}
	if dec := d.StepReply(RoleAuthor, "已处理。", t0); dec.Action != ActionStop || dec.Reason != StopMaxRounds {
		t.Fatalf("round limit: %+v", dec)
	}
}

// Each stop condition on its own, and each one configurable.

func TestStopConclusionMarker(t *testing.T) {
	d := newDebate(Config{MaxRounds: 9, QuietRounds: 9})
	if dec := review(d, "[F1][阻塞] x"); dec.Action != ActionForward {
		t.Fatalf("first review: %+v", dec)
	}
	d.Round = 2
	if dec := review(d, "已复核\n【审阅结论】无阻塞问题"); dec.Action != ActionStop || dec.Reason != StopConclusion {
		t.Fatalf("conclusion: %+v", dec)
	}
}

func TestConclusionWithBlockingClaimIsNotUsed(t *testing.T) {
	d := newDebate(Config{MaxRounds: 9, QuietRounds: 9})
	review(d, "[F1][阻塞] x")
	d.ApplyTurn(RoleAuthor, "[F1][反驳] 不对", t0)
	d.Round = 2
	o := d.ApplyTurn(RoleReviewer, "[F1][坚持] 证据\n【审阅结论】无阻塞问题", t0)
	if o.Conclusion || !o.ConclusionIgnored {
		t.Fatalf("%+v", o)
	}
	if dec := d.Decide(RoleReviewer, o); dec.Action == ActionStop {
		t.Fatalf("a contradictory conclusion must not stop: %+v", dec)
	}
	if !strings.Contains(d.Notice, "结论没有采用") {
		t.Fatalf("notice %q", d.Notice)
	}
}

func TestStopQuietRoundsConfigurable(t *testing.T) {
	for _, quiet := range []int{1, 2, 3} {
		d := newDebate(Config{MaxRounds: 10, QuietRounds: quiet})
		if dec := review(d, "[F1][阻塞] x"); dec.Action != ActionForward {
			t.Fatalf("quiet=%d first: %+v", quiet, dec)
		}
		stopped := 0
		for round := 2; round <= 8; round++ {
			d.Round = round
			author(d, "[F1][接受] 已改")
			if dec := review(d, "复核无新问题\n[F1][确认] ok"); dec.Action == ActionStop {
				stopped = round
				if dec.Reason != StopQuiet {
					t.Fatalf("reason %s", dec.Reason)
				}
				break
			}
		}
		// The quiet counter counts reviewer turns without a new issue: round 2
		// is the first, so the debate ends in round quiet+1.
		if stopped != quiet+1 {
			t.Fatalf("quietRounds=%d stopped in round %d, want %d", quiet, stopped, quiet+1)
		}
	}
}

func TestNewBlockingResetsQuiet(t *testing.T) {
	d := newDebate(Config{MaxRounds: 10, QuietRounds: 2})
	review(d, "[F1][阻塞] x")
	d.Round = 2
	if dec := review(d, "[F1][确认] ok"); dec.Action != ActionForward || d.Quiet != 1 {
		t.Fatalf("%+v quiet=%d", dec, d.Quiet)
	}
	d.Round = 3
	if dec := review(d, "[F2][阻塞] 新的"); dec.Action != ActionForward || d.Quiet != 0 {
		t.Fatalf("%+v quiet=%d", dec, d.Quiet)
	}
}

func TestStopMaxRoundsConfigurable(t *testing.T) {
	for _, max := range []int{1, 2, 4} {
		d := newDebate(Config{MaxRounds: max, QuietRounds: 10})
		var last Decision
		reviewerTurns := 0
		for round := 1; round <= 12; round++ {
			d.Round = round
			// A new blocking issue every round, so only the limit can stop it.
			last = review(d, "[F"+string(rune('0'+round))+"][阻塞] 新问题")
			reviewerTurns++
			if last.Action != ActionForward {
				t.Fatalf("max=%d round %d: %+v", max, round, last)
			}
			last = author(d, "[F"+string(rune('0'+round))+"][接受] 已改")
			if last.Action == ActionStop {
				break
			}
		}
		if last.Reason != StopMaxRounds || reviewerTurns != max {
			t.Fatalf("maxRounds=%d: reason %q after %d reviewer turns", max, last.Reason, reviewerTurns)
		}
	}
}

func TestArgueSuggestionsConfigurable(t *testing.T) {
	// Without it a new suggestion is no new issue: the debate stops quietly,
	// and the suggestion goes to the author once in a closing relay.
	d := newDebate(Config{MaxRounds: 10, QuietRounds: 1})
	dec := review(d, "[F1][建议] 命名")
	if dec.Action != ActionClosing || dec.Reason != StopQuiet {
		t.Fatalf("no argue: %+v", dec)
	}
	// With it the same answer is a new issue and the debate goes on.
	d = newDebate(Config{MaxRounds: 10, QuietRounds: 1, ArgueSuggestions: true})
	if dec := review(d, "[F1][建议] 命名"); dec.Action != ActionForward {
		t.Fatalf("argue: %+v", dec)
	}
	// Suggestions are listed once, not disputed, when not argued.
	d = newDebate(DefaultConfig())
	d.ApplyTurn(RoleReviewer, "[F1][建议] 命名", t0)
	if s := d.Summarize(); len(s.Advice) != 1 || len(s.Disputed) != 0 {
		t.Fatalf("%+v", s)
	}
	d.Config.ArgueSuggestions = true
	if s := d.Summarize(); len(s.Disputed) != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestStopTokenBudgetConfigurable(t *testing.T) {
	d := newDebate(Config{MaxRounds: 3, QuietRounds: 1})
	d.Author.Tokens, d.Reviewer.Tokens = 4000, 5000
	if d.OverBudget() {
		t.Fatal("no budget is never over")
	}
	d.Config.TokenBudget = 9001
	if d.OverBudget() {
		t.Fatal("9000 < 9001")
	}
	d.Config.TokenBudget = 9000
	if !d.OverBudget() {
		t.Fatal("9000 >= 9000 must stop")
	}
}

func TestInsistedAfterRebuttalStopsQuietAndGoesToUser(t *testing.T) {
	d := newDebate(DefaultConfig())
	review(d, "[F1][阻塞] x")
	author(d, "[F1][反驳] 已确认的取舍")
	d.Round = 2
	dec := review(d, "[F1][坚持] 取舍并不覆盖这里")
	if dec.Action != ActionClosing || dec.Reason != StopQuiet {
		t.Fatalf("%+v", dec)
	}
	if s := d.Summarize(); len(s.Disputed) != 1 || s.Disputed[0].Status != DisputeInsisted {
		t.Fatalf("%+v", s)
	}
}

func TestVerdictMovesItems(t *testing.T) {
	d := newDebate(DefaultConfig())
	d.ApplyTurn(RoleReviewer, "[F1][阻塞] a\n[F2][阻塞] b", t0)
	d.ApplyTurn(RoleAuthor, "[F1][反驳] r1\n[F2][反驳] r2", t0)
	if err := d.ApplyVerdict([]Rule{{"F1", "accept"}, {"F3", "reject"}}, t0); err == nil {
		t.Fatal("an unknown item must be refused")
	}
	if d.Dispute("F1").Status != DisputeRebutted {
		t.Fatal("a refused ruling must change nothing")
	}
	if err := d.ApplyVerdict([]Rule{{"F1", "accept"}, {"F2", "reject"}}, t0); err != nil {
		t.Fatal(err)
	}
	if d.Dispute("F1").Status != DisputeAdopted || d.Dispute("F2").Status != DisputeDismissed {
		t.Fatalf("%+v", d.Disputes)
	}
	if s := d.Summarize(); len(s.Disputed) != 0 || len(s.Adjudicated) != 2 {
		t.Fatalf("%+v", s)
	}
	if err := d.ApplyVerdict([]Rule{{"F1", "accept"}}, t0); err == nil {
		t.Fatal("a ruled item is settled")
	}
	msg := VerdictToAuthor(d.Marker(9), d, []Rule{{"F1", "accept"}, {"F2", "reject"}})
	if !strings.Contains(msg, "[F1] 接受") || !strings.Contains(msg, "[F2] 驳回") || !strings.Contains(msg, "#d1/9") {
		t.Fatalf("author message %q", msg)
	}
}

func TestConfigValidate(t *testing.T) {
	good := DefaultConfig()
	if good.MaxRounds != 3 || good.QuietRounds != 1 || good.ArgueSuggestions || good.TokenBudget != 0 {
		t.Fatalf("defaults are the cheap ones: %+v", good)
	}
	for _, bad := range []Config{{MaxRounds: 0, QuietRounds: 1}, {MaxRounds: 11, QuietRounds: 1}, {MaxRounds: 3, QuietRounds: 0}, {MaxRounds: 3, QuietRounds: 1, TokenBudget: 5}} {
		if bad.Validate() == nil {
			t.Errorf("%+v must be refused", bad)
		}
	}
	if (Config{MaxRounds: 3, QuietRounds: 2, TokenBudget: 2000}).Validate() != nil {
		t.Fatal("valid config refused")
	}
}

func TestMessagesCarryMarkersAndNoHistory(t *testing.T) {
	base := Base{Ref: "origin/main", Commit: "0123456789abcdef", Label: "origin/main"}
	first := ReviewRequest("(#d1/2)", DefaultConfig(), base, "需求：X\n已确认：Y")
	for _, want := range []string{"#d1/2", "git diff 0123456789abcdef", "<brief>", "已确认：Y", "[F1][阻塞]", "【审阅结论】无阻塞问题", "[F3][风险]", "不需要你再复核"} {
		if !strings.Contains(first, want) {
			t.Errorf("first message lacks %q", want)
		}
	}
	relay := ToAuthor("(#d1/3)", 1, "[F1][阻塞] x", DefaultConfig())
	if strings.Contains(relay, "已确认：Y") || !strings.HasPrefix(relay, "【对抗审阅 第 1 轮 · 来自审阅方】(#d1/3)\n") {
		t.Fatalf("relay %q", relay)
	}
	if r := ToReviewer("(#d1/4)", 1, "ok", base); strings.Contains(r, "<brief>") || !strings.HasPrefix(r, "【对抗审阅 第 1 轮 · 来自作者】(#d1/4)\n") {
		t.Fatal("the brief is sent once, in the first message only")
	}
	long := ToAuthor("#d1/5", 1, strings.Repeat("字", MaxRelay), DefaultConfig())
	if !strings.Contains(long, "已截断") || len(long) > MaxRelay+1024 {
		t.Fatalf("long relay %d bytes", len(long))
	}
}

func TestPendingAndAwaiting(t *testing.T) {
	d := newDebate(DefaultConfig())
	a := d.Enqueue(RoleReviewer, OutReview, "x", true)
	b := d.Enqueue(RoleAuthor, OutRelay, "y", true)
	if a.Seq != 1 || b.Seq != 2 || d.Pending().Seq != 1 || d.Awaiting() != nil {
		t.Fatalf("%+v", d.Outs)
	}
	d.Outs[0].Sent = true
	if d.Pending().Seq != 2 || d.Awaiting() != nil {
		t.Fatal("an unsent later message hides the earlier wait")
	}
	d.Outs[1].Sent = true
	if d.Awaiting().Seq != 2 {
		t.Fatalf("%+v", d.Outs)
	}
	d.Outs[1].Done = true
	if d.Awaiting() != nil || d.Pending() != nil {
		t.Fatal("collected")
	}
}

// A marker is closed, so (#d1/1) never matches inside (#d1/12); a side that
// quotes a marker in its answer does not carry it into the relay.
func TestMarkerIsUnambiguousAndStrippedFromRelays(t *testing.T) {
	if strings.Contains("【…】"+Marker("d1", 12), Marker("d1", 1)) {
		t.Fatal("marker 1 matches inside marker 12")
	}
	d := newDebate(DefaultConfig())
	d.ID = "d1"
	d.Round = 1
	d.StepReply(RoleReviewer, "[F1][阻塞] 引用了 "+Marker("d1", 3)+" 的内容 "+Marker("d9", 3), time.Now())
	var relay *Out
	for i := range d.Outs {
		if d.Outs[i].Kind == OutRelay {
			relay = &d.Outs[i]
		}
	}
	if relay == nil {
		t.Fatal("no relay queued")
	}
	if strings.Contains(relay.Text, "(#d1/3)") || !strings.Contains(relay.Text, "(#d9/3)") {
		t.Fatalf("relay keeps this debate's marker or drops another's: %q", relay.Text)
	}
}
