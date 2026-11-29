// Package debate is the pure part of the adversarial review (对抗审阅): an
// author Agent and a read-only reviewer Agent argue over the author's changes
// while Argo only relays each side's last answer to the other. This package
// holds the records, the structured-mark parser, the dispute list, the stop
// conditions and the texts; loomd's engine (internal/server/debate*.go) does
// the reading, delivery and persistence.
package debate

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// Status of a debate.
const (
	StatusBriefing    = "briefing"    // the author was asked for the decision brief
	StatusBriefReady  = "brief-ready" // a brief exists; the user confirms or edits it
	StatusRunning     = "running"     // the reviewer is started; answers are relayed
	StatusPaused      = "paused"      // the user paused the relay
	StatusStopped     = "stopped"     // done; Stop says why
	StatusInterrupted = "interrupted" // a side is gone or loomd could not follow it
)

// Stop reasons.
const (
	StopConclusion  = "conclusion"  // the reviewer wrote 【审阅结论】无阻塞问题
	StopQuiet       = "quiet"       // quietRounds rounds without a new issue
	StopMaxRounds   = "maxRounds"   // the author answered round maxRounds
	StopTokenBudget = "tokenBudget" // both sides together reached the budget
	StopUser        = "user"        // 「结束并汇总」
)

// Dispute severities and statuses.
const (
	SevBlocking   = "blocking"
	SevSuggestion = "suggestion"
	SevRisk       = "risk"
	SevUnmarked   = "unmarked"

	DisputeOpen      = "open"      // raised, the author has not answered it
	DisputeAccepted  = "accepted"  // the author accepted (and changed the code) or the reviewer confirmed
	DisputeRebutted  = "rebutted"  // the author rebutted; the reviewer has not answered
	DisputeInsisted  = "insisted"  // the reviewer insists after a rebuttal or an accepted-but-unfixed answer
	DisputeWithdrawn = "withdrawn" // the reviewer retracted it
	DisputeAdopted   = "adopted"   // the user ruled: change it
	DisputeDismissed = "dismissed" // the user ruled: leave it
	DisputeUnmarked  = "unmarked"  // a reply without marks, listed but never interpreted
)

// Kinds of an outgoing message (Out.Kind).
const (
	OutBrief   = "brief"   // to the author: write the decision brief
	OutReview  = "review"  // to the reviewer: the first message
	OutRelay   = "relay"   // the other side's last answer
	OutClosing = "closing" // the reviewer's last answer, no reply wanted
	OutVerdict = "verdict" // the user's ruling
)

// Limits of the configurable stop conditions.
const (
	DefaultMaxRounds   = 3
	DefaultQuietRounds = 1
	MaxRoundsLimit     = 10
	QuietRoundsLimit   = 10
	MinTokenBudget     = 1000
	MaxTokenBudget     = 1_000_000_000
)

// Config holds the stop conditions; every one is chosen per debate with the
// settings' values as defaults, and the defaults are the cheap ones.
type Config struct {
	MaxRounds        int   `json:"maxRounds"`
	QuietRounds      int   `json:"quietRounds"`
	ArgueSuggestions bool  `json:"argueSuggestions"`
	TokenBudget      int64 `json:"tokenBudget,omitempty"` // 0: no budget
}

func DefaultConfig() Config {
	return Config{MaxRounds: DefaultMaxRounds, QuietRounds: DefaultQuietRounds}
}

func (c Config) Validate() error {
	switch {
	case c.MaxRounds < 1 || c.MaxRounds > MaxRoundsLimit:
		return fmt.Errorf("最多轮数需要 1–%d", MaxRoundsLimit)
	case c.QuietRounds < 1 || c.QuietRounds > QuietRoundsLimit:
		return fmt.Errorf("连续无新问题轮数需要 1–%d", QuietRoundsLimit)
	case c.TokenBudget != 0 && (c.TokenBudget < MinTokenBudget || c.TokenBudget > MaxTokenBudget):
		return fmt.Errorf("token 预算需要 %d–%d，或留空表示不限", MinTokenBudget, MaxTokenBudget)
	}
	return nil
}

// Side is one participant. A managed Agent has Run; an Agent CLI started by
// hand in an Argo terminal has only its Terminal.
type Side struct {
	Role     string                      `json:"role"`
	Run      string                      `json:"run,omitempty"`
	Terminal string                      `json:"terminal"`
	Engine   string                      `json:"engine"`
	Name     string                      `json:"name"`
	Profile  string                      `json:"profile,omitempty"`
	CWD      string                      `json:"cwd,omitempty"`
	Session  string                      `json:"session,omitempty"` // display hint; Origin is the binding authority
	Origin   model.TerminalAgentIdentity `json:"origin,omitzero"`   // managed run or unmanaged process, plus native session
	// BindPending permits only the newly launched reviewer's first task to
	// establish a native session. It is not a wildcard for subsequent relays.
	BindPending bool `json:"bindPending,omitempty"`
	// ReadOnly: the reviewer was started at the read-only permission level.
	ReadOnly bool `json:"readonly,omitempty"`
	// BaseTokens is the session's count when the debate began; Tokens is what
	// it used since (input + output + cache writes, the budget's caliber).
	BaseTokens int64 `json:"baseTokens,omitempty"`
	Tokens     int64 `json:"tokens,omitempty"`
}

// Base is the comparison base the reviewer is told to diff against.
type Base struct {
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
	Label  string `json:"label,omitempty"`
}

// Out is one message loomd writes to a side. Text is dropped once it went
// out. A message that expects a reply is correlated with the answer by its
// marker (Marker), so the reply is read from the right native turn even if
// the user typed in between.
type Out struct {
	Seq    int       `json:"seq"`
	To     string    `json:"to"`
	Kind   string    `json:"kind"`
	Round  int       `json:"round,omitempty"`
	Text   string    `json:"text,omitempty"`
	Expect bool      `json:"expect,omitempty"`
	Sent   bool      `json:"sent,omitempty"`
	SentAt time.Time `json:"sentAt,omitzero"`
	Done   bool      `json:"done,omitempty"`
}

// Note is one step of a dispute's history.
type Note struct {
	Round int    `json:"round"`
	By    string `json:"by"` // reviewer, author, user
	Verb  string `json:"verb"`
	Text  string `json:"text,omitempty"`
}

// Dispute is one item of the dispute list.
type Dispute struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Status   string `json:"status"`
	Text     string `json:"text"`
	Round    int    `json:"round"`
	Notes    []Note `json:"notes,omitempty"`
}

// LogEntry is one line of the relay's history.
type LogEntry struct {
	At    time.Time `json:"at"`
	Round int       `json:"round,omitempty"`
	Text  string    `json:"text"`
}

// Stop records how the debate ended.
type Stop struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
	Detail string    `json:"detail,omitempty"`
}

// Debate is one adversarial review.
type Debate struct {
	ID       string    `json:"id"`
	WS       string    `json:"ws"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	Status   string    `json:"status"`
	Author   Side      `json:"author"`
	Reviewer Side      `json:"reviewer"`
	Base     Base      `json:"base"`
	Config   Config    `json:"config"`
	Brief    string    `json:"brief,omitempty"`
	BriefBy  string    `json:"briefBy,omitempty"` // author or user
	// Round is the round in progress; 0 before the first review is asked.
	Round int `json:"round"`
	// Quiet counts the reviewer turns in a row without a new issue.
	Quiet int `json:"quiet"`
	// Final: the round limit is reached, the author's answer ends the debate.
	Final bool `json:"final,omitempty"`
	// Closing is the stop reason the debate finishes with once its closing
	// message is out: the reviewer's last answer goes to the author once,
	// with no reply asked for.
	Closing  string     `json:"closing,omitempty"`
	Outs     []Out      `json:"outs,omitempty"`
	Disputes []Dispute  `json:"disputes,omitempty"`
	Log      []LogEntry `json:"log,omitempty"`
	Stop     *Stop      `json:"stop,omitempty"`
	// Notice is the latest thing the user should know (an unmarked reply, a
	// conclusion that was not used); cleared by the next turn.
	Notice string `json:"notice,omitempty"`
}

const maxLog = 200

// Active reports a debate that still moves (the engine looks at it).
func (d *Debate) Active() bool {
	switch d.Status {
	case StatusBriefing, StatusBriefReady, StatusRunning, StatusPaused:
		return true
	}
	return false
}

// Busy reports a debate the engine still works on: an active one, or a
// finished one with a message (the user's ruling) not written yet.
func (d *Debate) Busy() bool {
	return d.Active() && d.Status != StatusBriefReady || d.Status == StatusStopped && d.Pending() != nil
}

// Marker is the token a message carries, right after its header; the native
// user turn that holds it is the turn the reply belongs to. The closing
// parenthesis keeps (#d1/1) from matching inside (#d1/12).
func Marker(id string, seq int) string { return fmt.Sprintf("(#%s/%d)", id, seq) }

// StripMarkers removes the markers of debate id from an answer about to be
// relayed: a side that quotes one must not make the next message look like the
// turn that marker belongs to.
func StripMarkers(id, answer string) string {
	return regexp.MustCompile(`\(#`+regexp.QuoteMeta(id)+`/\d+\)`).ReplaceAllString(answer, "")
}

func (d *Debate) Marker(seq int) string { return Marker(d.ID, seq) }

func (d *Debate) side(role string) *Side {
	if role == RoleAuthor {
		return &d.Author
	}
	return &d.Reviewer
}

// Side returns the participant of role.
func (d *Debate) Side(role string) Side { return *d.side(role) }

// Other is the opposite role.
func Other(role string) string {
	if role == RoleAuthor {
		return RoleReviewer
	}
	return RoleAuthor
}

// Enqueue appends an outgoing message and returns its sequence number.
func (d *Debate) Enqueue(to, kind, text string, expect bool) *Out {
	seq := 1
	if n := len(d.Outs); n > 0 {
		seq = d.Outs[n-1].Seq + 1
	}
	d.Outs = append(d.Outs, Out{Seq: seq, To: to, Kind: kind, Round: d.Round, Text: text, Expect: expect})
	return &d.Outs[len(d.Outs)-1]
}

// Pending is the first message not yet written, nil when none.
func (d *Debate) Pending() *Out {
	for i := range d.Outs {
		if !d.Outs[i].Sent {
			return &d.Outs[i]
		}
	}
	return nil
}

// Awaiting is the latest message that expects a reply, when it went out and
// the reply is not collected yet; nil otherwise.
func (d *Debate) Awaiting() *Out {
	for i := len(d.Outs) - 1; i >= 0; i-- {
		o := &d.Outs[i]
		if !o.Expect {
			continue
		}
		if o.Sent && !o.Done {
			return o
		}
		return nil
	}
	return nil
}

// Say adds one history line.
func (d *Debate) Say(now time.Time, format string, args ...any) {
	d.Log = append(d.Log, LogEntry{At: now, Round: d.Round, Text: fmt.Sprintf(format, args...)})
	if len(d.Log) > maxLog {
		d.Log = slices.Clone(d.Log[len(d.Log)-maxLog:])
	}
	d.Updated = now
}

func (d *Debate) dispute(id string) *Dispute {
	for i := range d.Disputes {
		if d.Disputes[i].ID == id {
			return &d.Disputes[i]
		}
	}
	return nil
}

// Dispute returns the item id, nil when unknown.
func (d *Debate) Dispute(id string) *Dispute { return d.dispute(id) }

// Outcome is what one completed turn changed.
type Outcome struct {
	NewBlocking    int
	NewSuggestions int
	NewRisks       int
	Insisted       int
	Withdrawn      int
	Accepted       int
	Rebutted       int
	Confirmed      int
	// Conclusion: the reviewer wrote 【审阅结论】无阻塞问题 and claimed no
	// blocking issue in the same answer.
	Conclusion bool
	// ConclusionIgnored: the conclusion came with blocking claims.
	ConclusionIgnored bool
	Unmarked          bool
	Unknown           []string // ids the list does not have
}

// Claimed reports that the answer claims a blocking issue (new or insisted).
func (o Outcome) Claimed() bool { return o.NewBlocking > 0 || o.Insisted > 0 }

// ApplyTurn folds a finished answer of role into the dispute list. It never
// reads prose: only marks change the list; an answer without any is listed as
// unmarked for the user to look at.
func (d *Debate) ApplyTurn(role, answer string, now time.Time) Outcome {
	p := Parse(role, answer)
	var o Outcome
	for _, m := range p.Marks {
		it := d.dispute(m.ID)
		note := Note{Round: d.Round, By: role, Verb: m.Verb, Text: m.Text}
		switch m.Verb {
		case VerbBlock, VerbSuggest, VerbRisk:
			sev := map[string]string{VerbBlock: SevBlocking, VerbSuggest: SevSuggestion, VerbRisk: SevRisk}[m.Verb]
			if it == nil {
				d.Disputes = append(d.Disputes, Dispute{ID: m.ID, Severity: sev, Status: DisputeOpen, Text: m.Text, Round: d.Round, Notes: []Note{note}})
				switch sev {
				case SevBlocking:
					o.NewBlocking++
				case SevSuggestion:
					o.NewSuggestions++
				default:
					o.NewRisks++
				}
				continue
			}
			// The same id raised again is the reviewer standing by it.
			it.Notes = append(it.Notes, note)
			if it.Severity == SevRisk {
				it.Text = m.Text
				continue
			}
			it.Status = DisputeInsisted
			if it.Severity == SevBlocking {
				o.Insisted++
			}
		case VerbWithdraw:
			if it == nil {
				o.Unknown = append(o.Unknown, m.ID)
				continue
			}
			it.Status = DisputeWithdrawn
			it.Notes = append(it.Notes, note)
			o.Withdrawn++
		case VerbInsist:
			if it == nil {
				o.Unknown = append(o.Unknown, m.ID)
				continue
			}
			it.Status = DisputeInsisted
			it.Notes = append(it.Notes, note)
			if it.Severity == SevBlocking {
				o.Insisted++
			}
		case VerbConfirm:
			if it == nil {
				o.Unknown = append(o.Unknown, m.ID)
				continue
			}
			it.Status = DisputeAccepted
			it.Notes = append(it.Notes, note)
			o.Confirmed++
		case VerbAccept:
			if it == nil {
				o.Unknown = append(o.Unknown, m.ID)
				continue
			}
			it.Status = DisputeAccepted
			it.Notes = append(it.Notes, note)
			o.Accepted++
		case VerbRebut:
			if it == nil {
				o.Unknown = append(o.Unknown, m.ID)
				continue
			}
			it.Status = DisputeRebutted
			it.Notes = append(it.Notes, note)
			o.Rebutted++
		}
	}
	if p.Conclusion {
		if o.Claimed() {
			o.ConclusionIgnored = true
		} else {
			o.Conclusion = true
		}
	}
	if p.Unmarked {
		o.Unmarked = true
		n := 1
		for _, x := range d.Disputes {
			if x.Severity == SevUnmarked {
				n++
			}
		}
		who := "审阅方"
		if role == RoleAuthor {
			who = "作者"
		}
		d.Disputes = append(d.Disputes, Dispute{ID: fmt.Sprintf("U%d", n), Severity: SevUnmarked, Status: DisputeUnmarked, Round: d.Round,
			Text: fmt.Sprintf("第 %d 轮%s的回复没有按标记写：%s", d.Round, who, p.Excerpt)})
	}
	d.Notice = ""
	switch {
	case o.ConclusionIgnored:
		d.Notice = "审阅方同时写了结论和阻塞问题，结论没有采用"
	case o.Unmarked:
		d.Notice = "这一轮的回复没有按标记写，没有被解析；请在终端里查看原文"
	case len(o.Unknown) > 0:
		d.Notice = "回复里的 " + strings.Join(o.Unknown, "、") + " 不在争议清单里，已忽略"
	}
	d.Updated = now
	return o
}

// Decision is what happens after a turn.
type Decision struct {
	// Action: forward (relay to the other side and wait for its answer),
	// closing (relay once, expect no reply, then stop) or stop.
	Action string
	Reason string
}

const (
	ActionForward = "forward"
	ActionClosing = "closing"
	ActionStop    = "stop"
)

// Decide applies the stop conditions after role's completed turn (already
// folded in by ApplyTurn). Token budget and the user's stop are the engine's.
func (d *Debate) Decide(role string, o Outcome) Decision {
	if role == RoleAuthor {
		if d.Final {
			return Decision{ActionStop, StopMaxRounds}
		}
		return Decision{ActionForward, ""}
	}
	// What the author has not seen yet (new suggestions and risks, an insisted
	// item) goes out once when the debate ends on this turn, with no reply
	// asked for: suggestions are the author's own call.
	unseen := o.NewSuggestions+o.NewRisks+o.Insisted > 0
	stop := func(reason string) Decision {
		if unseen {
			return Decision{ActionClosing, reason}
		}
		return Decision{ActionStop, reason}
	}
	if o.Conclusion {
		return stop(StopConclusion)
	}
	issues := o.NewBlocking
	if d.Config.ArgueSuggestions {
		issues += o.NewSuggestions
	}
	switch {
	case issues > 0:
		d.Quiet = 0
	case o.Unmarked:
		// Prose the parser cannot read says nothing about new issues: it is
		// neither a quiet round nor an issue. The round limit still bounds it.
	default:
		d.Quiet++
	}
	if d.Quiet >= d.Config.QuietRounds {
		return stop(StopQuiet)
	}
	if d.Round >= d.Config.MaxRounds {
		d.Final = true
	}
	return Decision{ActionForward, ""}
}

// OverBudget reports that the sides' tokens together reached the budget.
func (d *Debate) OverBudget() bool {
	return d.Config.TokenBudget > 0 && d.Author.Tokens+d.Reviewer.Tokens >= d.Config.TokenBudget
}

// Tokens is what both sides used since the debate began.
func (d *Debate) Tokens() int64 { return d.Author.Tokens + d.Reviewer.Tokens }

// Finish ends the debate.
func (d *Debate) Finish(now time.Time, reason, detail string) {
	d.Status = StatusStopped
	d.Stop = &Stop{Reason: reason, At: now, Detail: detail}
	d.Say(now, "已结束：%s", ReasonText(reason))
}

// ReasonText is the sentence the status bar shows for a stop reason.
func ReasonText(reason string) string {
	switch reason {
	case StopConclusion:
		return "审阅方给出结论：无阻塞问题"
	case StopQuiet:
		return "连续无新问题，按设置停止"
	case StopMaxRounds:
		return "达到最多轮数"
	case StopTokenBudget:
		return "两边 token 合计达到预算"
	case StopUser:
		return "你结束了对抗审阅"
	}
	return reason
}

// Summary groups the dispute list at the end. Computed from the list, never
// stored, so a ruling moves an item at once.
type Summary struct {
	Accepted    []Dispute `json:"accepted"`    // 已接受并修改
	Withdrawn   []Dispute `json:"withdrawn"`   // 审阅方撤回（含被反驳后撤回）
	Disputed    []Dispute `json:"disputed"`    // 仍有争议：待你裁决
	Adjudicated []Dispute `json:"adjudicated"` // 你已裁决
	Advice      []Dispute `json:"advice"`      // 建议与风险提示：只列一次
	Unmarked    []Dispute `json:"unmarked"`    // 没有按标记写的回复
}

// Summarize groups the list.
func (d *Debate) Summarize() Summary {
	s := Summary{Accepted: []Dispute{}, Withdrawn: []Dispute{}, Disputed: []Dispute{}, Adjudicated: []Dispute{}, Advice: []Dispute{}, Unmarked: []Dispute{}}
	for _, it := range d.Disputes {
		switch {
		case it.Severity == SevUnmarked:
			s.Unmarked = append(s.Unmarked, it)
		case it.Status == DisputeAdopted || it.Status == DisputeDismissed:
			s.Adjudicated = append(s.Adjudicated, it)
		case it.Status == DisputeWithdrawn:
			s.Withdrawn = append(s.Withdrawn, it)
		case it.Status == DisputeAccepted:
			s.Accepted = append(s.Accepted, it)
		case it.Severity == SevRisk, it.Severity == SevSuggestion && !d.Config.ArgueSuggestions:
			s.Advice = append(s.Advice, it)
		default:
			s.Disputed = append(s.Disputed, it)
		}
	}
	return s
}

// Rule is the user's ruling on one disputed item.
type Rule struct {
	ID      string `json:"id"`
	Verdict string `json:"verdict"` // accept or reject
}

// ApplyVerdict records the user's rulings on the items that are still
// disputed. An item that is not disputed (or unknown) is an error: a ruling
// must not silently land on something settled.
func (d *Debate) ApplyVerdict(rules []Rule, now time.Time) error {
	if len(rules) == 0 {
		return fmt.Errorf("没有要裁决的条目")
	}
	open := map[string]bool{}
	for _, it := range d.Summarize().Disputed {
		open[it.ID] = true
	}
	seen := map[string]bool{}
	for _, r := range rules {
		if !open[r.ID] || seen[r.ID] {
			return fmt.Errorf("%s 不是待裁决的条目", r.ID)
		}
		if r.Verdict != "accept" && r.Verdict != "reject" {
			return fmt.Errorf("裁决只能是 accept 或 reject")
		}
		seen[r.ID] = true
	}
	for _, r := range rules {
		it := d.dispute(r.ID)
		it.Status = DisputeDismissed
		if r.Verdict == "accept" {
			it.Status = DisputeAdopted
		}
		it.Notes = append(it.Notes, Note{Round: d.Round, By: "user", Verb: r.Verdict})
	}
	d.Say(now, "你裁决了 %d 条", len(rules))
	return nil
}

// StepReply folds role's completed answer into the debate and does what the
// stop conditions say: queue the relay to the other side, queue the closing
// message, or finish. It is the whole relay rule in one place.
func (d *Debate) StepReply(role, answer string, now time.Time) Decision {
	o := d.ApplyTurn(role, answer, now)
	d.Say(now, "%s", turnLine(role, d.Round, o))
	dec := d.Decide(role, o)
	answer = StripMarkers(d.ID, answer)
	switch dec.Action {
	case ActionStop:
		d.Finish(now, dec.Reason, "")
	case ActionClosing:
		out := d.Enqueue(RoleAuthor, OutClosing, "", false)
		out.Text = Closing(d.Marker(out.Seq), d.Round, answer)
		d.Closing = dec.Reason
	case ActionForward:
		if role == RoleReviewer {
			out := d.Enqueue(RoleAuthor, OutRelay, "", true)
			out.Text = ToAuthor(d.Marker(out.Seq), d.Round, answer, d.Config)
			break
		}
		round := d.Round
		d.Round++
		out := d.Enqueue(RoleReviewer, OutRelay, "", true)
		out.Text = ToReviewer(d.Marker(out.Seq), round, answer, d.Base)
	}
	return dec
}

func turnLine(role string, round int, o Outcome) string {
	var parts []string
	add := func(n int, word string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", word, n))
		}
	}
	if role == RoleReviewer {
		add(o.NewBlocking, "新阻塞")
		add(o.NewSuggestions, "新建议")
		add(o.NewRisks, "风险提示")
		add(o.Insisted, "坚持")
		add(o.Withdrawn, "撤回")
		add(o.Confirmed, "确认修复")
		if o.Conclusion {
			parts = append(parts, "结论：无阻塞问题")
		}
	} else {
		add(o.Accepted, "接受")
		add(o.Rebutted, "反驳")
	}
	if o.Unmarked {
		parts = append(parts, "没有按标记写")
	}
	if len(parts) == 0 {
		parts = append(parts, "没有可解析的标记")
	}
	return fmt.Sprintf("第 %d 轮%s：%s", round, map[string]string{RoleReviewer: "审阅方", RoleAuthor: "作者"}[role], strings.Join(parts, "、"))
}
