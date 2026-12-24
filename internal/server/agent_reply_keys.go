package server

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// Terminal keys the native dialogs read.
const (
	keyDown      = "\x1b[B"
	keyBackspace = "\x7f"

	reviewConfirmText   = "全部问题已选完，确认提交答案？"
	reviewConfirmOption = "提交答案"
)

// Timing for multi-step PTY replies and multi-question screen transitions.
// Vars so unit tests can exercise timeout and step paths without slow sleeps.
var (
	replyPollInterval  = 25 * time.Millisecond
	replyReviewWait    = 1200 * time.Millisecond
	replyAdvanceWait   = 450 * time.Millisecond
	replyPreviewPoll   = 15 * time.Millisecond
	replyPreviewPause  = 40 * time.Millisecond
	replyTypeOpenMin   = 50 * time.Millisecond
	replyTypeOpenMax   = 250 * time.Millisecond
	replyPasteEnterMin = 25 * time.Millisecond
	replyPasteEnterMax = 150 * time.Millisecond
)

type replyKeyStep struct {
	data       []byte
	minWait    time.Duration
	maxWait    time.Duration
	poll       time.Duration
	waitOutput bool
}

// terminalOnly is a question only the terminal may answer: /reply returns it
// with its status before any claim or key, and the attention snapshot and the
// Agent card carry its reason so no entry offers a reply that would fail
// (D69, review WF-2/WF-4, BG1-20, BG1-21).
type terminalOnly struct {
	reason string
	status int
}

func (e terminalOnly) Error() string { return e.reason }

var (
	errRemotePermission = terminalOnly{"这是权限请求，不接受远程回答：请在终端里批准或拒绝", http.StatusConflict}
	errQueuedDialogs    = terminalOnly{"这个终端里有多个待处理的对话框，按键可能落到别的对话框上：请在终端里回答", http.StatusConflict}
	errCodexApprovals   = terminalOnly{"这个 Codex 会话没有关闭审批，审批框不会显示在 loom 里，按键可能落到审批框上：请在终端里回答", http.StatusConflict}
	errMultiSelect      = terminalOnly{"多选问题请在终端里完成", http.StatusBadRequest}
	errRemaining        = terminalOnly{"从这一题起请在终端里回答：多选或带预览的题目只能在终端里选", http.StatusBadRequest}
	errReviewPage       = terminalOnly{"终端停在「提交答案」确认页，请在终端里确认", http.StatusConflict}
	errScreenUnknown    = terminalOnly{"看不清终端当前停在哪一题，请在终端里回答", http.StatusConflict}
	errAsyncQuestion    = terminalOnly{"它问完没停下，这个问题没有对话框：请在终端里按 ⇧← 回答，或直接给它发消息", http.StatusConflict}
)

// errMovedOn: the dialog is on another question than the one answered (the
// user answered or moved in the terminal); the entries refresh to it.
func errMovedOn(index int) terminalOnly {
	return terminalOnly{"终端里已经在第 " + strconv.Itoa(index+1) + " 题，界面已刷新，请重新选择", http.StatusConflict}
}

// askScreen is the terminal's screen, replaceable in tests.
var askScreen = (*ptyd.Client).ScreenContext

// dialogPosition reads where a several-question dialog stands on the
// terminal's screen (BG158-01): the screen, not Argo's count of answers, is
// where a key lands. An unreadable screen is an unknown position.
func (s *Server) dialogPosition(terminal, engine string, items []model.AskItem) (providers.DialogPosition, bool) {
	return s.dialogPositionContext(context.Background(), terminal, engine, items)
}

func (s *Server) dialogPositionContext(ctx context.Context, terminal, engine string, items []model.AskItem) (providers.DialogPosition, bool) {
	screen, err := askScreen(s.PTY, ctx, terminal)
	if err != nil {
		return providers.DialogPosition{}, false
	}
	return providers.QuestionOnScreen(engine, screen.Lines, items)
}

// submitsAfter reports that answering question k of n at pos leaves
// Claude's 「Ready to submit your answers?」 page, where 1 is 「Submit
// answers」 (measured on 2.1.289): the last question, every other one
// already answered on the tab bar. Codex submits by itself; with a question
// left open nothing more is sent and the terminal shows the rest.
func submitsAfter(engine string, pos providers.DialogPosition, k, n int) bool {
	if engine != "claude" || k != n-1 || len(pos.Answered) != n {
		return false
	}
	for i, done := range pos.Answered {
		if i != k && !done {
			return false
		}
	}
	return true
}

// positionRefusal is why question k may not be answered at pos.
func positionRefusal(pos providers.DialogPosition, ok bool, k int) error {
	switch {
	case !ok:
		return errScreenUnknown
	case pos.Review:
		return errReviewPage
	case pos.Index != k:
		return errMovedOn(pos.Index)
	}
	return nil
}

// reviewPositionRefusal is why the Review confirmation step may not be sent at pos.
func reviewPositionRefusal(pos providers.DialogPosition, ok bool) error {
	switch {
	case !ok:
		return errScreenUnknown
	case !pos.Review:
		return errMovedOn(pos.Index)
	}
	return nil
}

// reviewAsk projects Claude's 「Review your answers」 page as an actionable ask
// so ChatUI can confirm submission directly when the terminal is already on it.
func reviewAsk(ask *model.Ask) *model.Ask {
	return &model.Ask{
		ID:        ask.ID,
		Kind:      ask.Kind,
		Text:      reviewConfirmText,
		Options:   []string{reviewConfirmOption},
		Questions: len(ask.Items),
		Items:     ask.Items,
		Async:     ask.Async,
		At:        ask.At,
	}
}

// A request that asks several questions is answered one question at a time
// (FT76-04). Question k has its own id — the request's id, then "#k" from
// the second question on. The question the dialog is on is read from the
// screen (BG158-01).
func itemID(base string, k int) string {
	if k == 0 {
		return base
	}
	return base + "#" + strconv.Itoa(k)
}

// splitItemID returns the request id and question index of id; -1 for an
// index that names no question.
func splitItemID(id string) (string, int) {
	base, n, ok := strings.Cut(id, "#")
	if !ok {
		return id, 0
	}
	// Reply claims compare exact IDs. Reject aliases such as #01 and #+1.
	if k, err := strconv.Atoi(n); err == nil && k > 0 && n == strconv.Itoa(k) {
		return base, k
	}
	return base, -1
}

// itemAsk is question k of ask as an Ask of its own (Items kept, so the
// refusal knows it is one of several).
func itemAsk(ask *model.Ask, k int) *model.Ask {
	it := ask.Items[k]
	return &model.Ask{ID: ask.ID, Kind: ask.Kind, Text: it.Text, Options: it.Options, OptionNotes: it.OptionNotes,
		OptionPreviews: it.OptionPreviews, Multi: it.Multi, Preview: it.Preview, Questions: len(ask.Items), Items: ask.Items, Async: ask.Async, At: ask.At}
}

// remoteRefusal is why no remote answer may reach this run's terminal now,
// judged on the native snapshot (a key typed in the terminal is no answer to
// a permission dialog, BG1-03), then why ask itself may not take one. nil
// means /reply may answer ask.
//   - Any pending permission dialog, as the Ask or beside a question
//     (BG1-02): Claude records no event when the user approves, so one stays
//     pending until its tool finishes; refusing then is the safe side.
//   - A Codex launch that shows approvals: they never become an Ask.
//   - Several waiting dialogs: the CLI shows them one at a time.
//   - A multiSelect question: a number toggles a box ticked in the terminal.
//   - An async Codex question (FT104-03): it has no dialog to take keys,
//     during the turn or after it.
func remoteRefusal(m model.Manifest, snap model.Snapshot, reset time.Time, ask *model.Ask) error {
	open := 0
	for _, a := range snap.Agents {
		if a.OwnsRunner() || a.Status.Ended() {
			continue
		}
		for _, p := range []*model.Ask{a.Ask, a.Permission} {
			if p != nil && p.Kind == "permission" && p.At.After(reset) {
				return errRemotePermission
			}
		}
		if a.Ask != nil && a.Ask.At.After(reset) {
			open++
		}
	}
	switch {
	case ask != nil && ask.Async:
		return errAsyncQuestion
	case providers.CodexApprovalsShown(m):
		return errCodexApprovals
	case open > 1:
		return errQueuedDialogs
	case ask != nil && len(ask.Items) > 1 && (ask.Multi || ask.Preview):
		// From this question on the dialog needs the terminal (FT76-04).
		return errRemaining
	case ask != nil && ask.Multi:
		return errMultiSelect
	}
	return nil
}

// answerKeys is the PTY input that gives the waiting dialog this reply
// (WF-09). Measured on the real CLIs (Claude Code 2.1.289, Codex
// 0.163.0-alpha.5): typing or pasting an option's label does not choose it —
// both dialogs submit the highlighted row on Enter (Codex adds the label as a
// note) — and Enter on a Claude permission dialog approves the tool call.
//   - An option is chosen by its number key, which is absolute; arrows are
//     relative to a highlight the user may have moved in the terminal. The
//     number answers the current question; a later question of the same
//     request stays open in the terminal. With option previews Claude shows
//     another dialog where the number only moves the highlight, so Enter
//     follows it.
//   - Free text goes into the dialog's own free-form row: Claude's "Type
//     something" (the number after the options), Codex's "None of the above"
//     notes (Backspace clears the highlight, so the first Down is row 1). The
//     preview dialog has no such row.
//   - An async question (Codex request_user_input_async) has no dialog: the
//     TUI answers it from a ⇧← panel while the turn runs, and keys sent now
//     would be typed into the composer (FT104-03). remoteRefusal refuses it;
//     a new message is the remote answer.
//   - remoteRefusal has already left permission dialogs and multiSelect
//     questions to the terminal.
//
// Known limit (review WF-3): when the user has already moved into the
// dialog's own text field (Claude's "Type something" input, Codex's open
// notes) the keys are typed into it; the terminal shows the result.
//
// Questions without options and other CLIs keep the pasted text and Enter.
// answerKeySteps splits the PTY input for a waiting dialog into discrete writes
// when the CLI's TUI requires separate stdin chunks (Claude Code Ink useInput
// parses one chunk at a time: preview option pick needs number then Enter;
// custom "Type something" text needs the option digit to mount <TextInput />,
// then bracketed paste, then Enter).
func answerKeySteps(engine string, ask *model.Ask, text string) ([]replyKeyStep, error) {
	typed := append(bracketedPaste(text), '\r')
	if ask == nil || len(ask.Options) == 0 || engine != "claude" && engine != "codex" {
		return []replyKeyStep{{data: typed}}, nil
	}
	if i := slices.Index(ask.Options, text); i >= 0 {
		// Clients submit the label, not its row. Duplicate labels can carry
		// different descriptions or previews, so choosing the first is unsafe.
		if slices.Contains(ask.Options[i+1:], text) {
			return nil, invalid("相同标签的选项请在终端里选择")
		}
		if i >= 9 {
			return nil, invalid("第 10 个及以后的选项请在终端里选择")
		}
		if engine == "claude" && ask.Preview {
			return []replyKeyStep{
				{data: []byte{byte('1' + i)}, maxWait: replyPreviewPause, poll: replyPreviewPoll, waitOutput: true},
				{data: []byte{'\r'}},
			}, nil
		}
		return []replyKeyStep{{data: []byte{byte('1' + i)}}}, nil
	}
	if engine == "claude" {
		if ask.Preview || len(ask.Options) >= 9 {
			return nil, invalid("这个问题的自定义回答请在终端里填写")
		}
		return []replyKeyStep{
			{data: []byte{byte('1' + len(ask.Options))}, minWait: replyTypeOpenMin, maxWait: replyTypeOpenMax, poll: replyPollInterval, waitOutput: true},
			{data: bracketedPaste(text), minWait: replyPasteEnterMin, maxWait: replyPasteEnterMax, poll: replyPollInterval, waitOutput: true},
			{data: []byte{'\r'}},
		}, nil
	}
	keys := []byte(keyBackspace)
	for range len(ask.Options) + 1 {
		keys = append(keys, keyDown...)
	}
	return []replyKeyStep{{data: append(keys, typed...)}}, nil
}

// answerKeys returns the concatenated PTY bytes of answerKeySteps.
func answerKeys(engine string, ask *model.Ask, text string) ([]byte, error) {
	steps, err := answerKeySteps(engine, ask, text)
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, step := range steps {
		out = append(out, step.data...)
	}
	return out, nil
}

type dialogCache struct {
	terminal, ask     string
	outputAt, inputAt time.Time
	pos               providers.DialogPosition
	ok                bool
}

// dialogPosition is the screen position for a view, read again only when
// the terminal printed or took input since the last read. Called with e.mu
// held.
func (h *agentHub) dialogPosition(e *agentRun, terminal, ask string, items []model.AskItem) (providers.DialogPosition, bool) {
	if terminal == "" {
		return providers.DialogPosition{}, false
	}
	info, err := h.s.PTY.Get(terminal)
	if err != nil {
		return providers.DialogPosition{}, false
	}
	c := &e.position
	if c.terminal != terminal || c.ask != ask || !c.outputAt.Equal(info.OutputAt) || !c.inputAt.Equal(info.InputAt) {
		pos, ok := h.s.dialogPosition(terminal, e.manifest.Profile.Engine, items)
		*c = dialogCache{terminal: terminal, ask: ask, outputAt: info.OutputAt, inputAt: info.InputAt, pos: pos, ok: ok}
	}
	return c.pos, c.ok
}

func (h *agentHub) clearDialogPosition(run string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	e := h.runs[run]
	h.mu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	e.position = dialogCache{}
	e.mu.Unlock()
}
