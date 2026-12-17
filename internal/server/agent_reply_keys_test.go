package server

import (
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// The expected bytes are the sequences measured on Claude Code 2.1.289 and
// Codex 0.163.0-alpha.5 through their real dialogs (wf_small report, WF-09).
func TestAnswerKeysChooseTheClickedOptionPerCLI(t *testing.T) {
	paste := func(s string) string { return "\x1b[200~" + s + "\x1b[201~\r" }
	opts := []string{"Alpha", "Beta", "Gamma"}
	q := func(mod func(*model.Ask)) *model.Ask {
		a := &model.Ask{Kind: "question", Text: "Which?", Options: opts}
		if mod != nil {
			mod(a)
		}
		return a
	}
	many := make([]string, 10)
	for i := range many {
		many[i] = string(rune('a' + i))
	}
	for _, c := range []struct {
		name, engine string
		ask          *model.Ask
		text, want   string
		fails        bool
	}{
		{"claude option is its number", "claude", q(nil), "Beta", "2", false},
		{"claude duplicate option label is ambiguous", "claude", q(func(a *model.Ask) { a.Options = []string{"Beta", "Beta"} }), "Beta", "", true},
		{"codex option is its number", "codex", q(nil), "Gamma", "3", false},
		// Review WF-1, measured with option previews: a number only moves the
		// highlight, Enter submits, and there is no "Type something" row.
		{"claude preview option is its number then Enter", "claude", q(func(a *model.Ask) { a.Preview = true }), "Beta", "2\r", false},
		{"claude preview free text stays in the terminal", "claude", q(func(a *model.Ask) { a.Preview = true }), "my own", "", true},
		{"claude single-select of several questions answers only this one", "claude", q(func(a *model.Ask) { a.Questions = 2 }), "Alpha", "1", false},
		{"claude free text goes to Type something", "claude", q(nil), "my own", "4" + paste("my own"), false},
		{"codex free text goes to None of the above notes", "codex", q(nil), "my own", "\x7f\x1b[B\x1b[B\x1b[B\x1b[B" + paste("my own"), false},
		{"question without options is typed", "claude", &model.Ask{Kind: "question", Text: "MCP 请求输入"}, "token", paste("token"), false},
		{"other CLI keeps typed text", "gemini", q(nil), "Beta", paste("Beta"), false},
		{"no ask keeps typed text", "claude", nil, "hi", paste("hi"), false},
		{"tenth option has no number key", "codex", &model.Ask{Kind: "question", Options: many}, "j", "", true},
		{"ninth option still has one", "codex", &model.Ask{Kind: "question", Options: many}, "i", "9", false},
	} {
		got, err := answerKeys(c.engine, c.ask, c.text)
		if c.fails {
			if err == nil {
				t.Errorf("%s: want an error, got %q", c.name, got)
			}
			continue
		}
		if err != nil || string(got) != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

func TestAnswerKeyStepsSplitClaudeInteractiveSequences(t *testing.T) {
	opts := []string{"Alpha", "Beta", "Gamma"}
	stepData := func(steps []replyKeyStep) []string {
		out := make([]string, len(steps))
		for i, s := range steps {
			out[i] = string(s.data)
		}
		return out
	}
	for _, tc := range []struct {
		name, engine string
		ask          *model.Ask
		text         string
		want         []string
	}{
		{"claude normal option is one step", "claude", &model.Ask{Options: opts}, "Beta", []string{"2"}},
		{"claude preview option splits number and Enter", "claude", &model.Ask{Options: opts, Preview: true}, "Beta", []string{"2", "\r"}},
		{"claude custom text splits open, paste, Enter", "claude", &model.Ask{Options: opts}, "my own", []string{"4", "\x1b[200~my own\x1b[201~", "\r"}},
		{"codex option is one step", "codex", &model.Ask{Options: opts}, "Gamma", []string{"3"}},
		{"codex custom text stays one step", "codex", &model.Ask{Options: opts}, "my own", []string{"\x7f\x1b[B\x1b[B\x1b[B\x1b[B\x1b[200~my own\x1b[201~\r"}},
		{"no options stays one step", "claude", &model.Ask{Text: "token?"}, "tok", []string{"\x1b[200~tok\x1b[201~\r"}},
	} {
		steps, err := answerKeySteps(tc.engine, tc.ask, tc.text)
		if err != nil {
			t.Fatalf("%s: unexpected err %v", tc.name, err)
		}
		got := stepData(steps)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: got %d steps %q, want %d steps %q", tc.name, len(got), got, len(tc.want), tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("%s step %d: got %q, want %q", tc.name, i, got[i], tc.want[i])
			}
		}
	}
}

func TestReviewPositionRefusal(t *testing.T) {
	if err := reviewPositionRefusal(providers.DialogPosition{}, false); err != errScreenUnknown {
		t.Fatalf("unknown screen: got %v, want %v", err, errScreenUnknown)
	}
	if err := reviewPositionRefusal(providers.DialogPosition{Index: 1}, true); err != errMovedOn(1) {
		t.Fatalf("not on review: got %v, want %v", err, errMovedOn(1))
	}
	if err := reviewPositionRefusal(providers.DialogPosition{Review: true}, true); err != nil {
		t.Fatalf("on review: got %v, want nil", err)
	}
}

// The refusals every remote entry shares (D69, WF-2/WF-4, BG1-02, BG1-20).
func TestRemoteRefusal(t *testing.T) {
	reset := time.Now().Add(-time.Minute)
	now := time.Now()
	question := &model.Ask{Kind: "question", Options: []string{"A"}, At: now}
	lead := func(ask, beside *model.Ask) model.Agent { return model.Agent{ID: "root", Ask: ask, Permission: beside} }
	claude := model.Manifest{Profile: model.Profile{Engine: "claude"}}
	for _, c := range []struct {
		name string
		m    model.Manifest
		snap []model.Agent
		ask  *model.Ask
		want error
	}{
		{"one question", claude, []model.Agent{lead(question, nil)}, question, nil},
		{"permission dialog", claude, []model.Agent{lead(&model.Ask{Kind: "permission", At: now}, nil)}, nil, errRemotePermission},
		{"permission beside the question", claude, []model.Agent{lead(question, &model.Ask{Kind: "permission", At: now})}, question, errRemotePermission},
		{"permission before the reset", claude, []model.Agent{lead(question, &model.Ask{Kind: "permission", At: reset.Add(-time.Second)})}, question, nil},
		{"ended member's permission", claude, []model.Agent{lead(question, nil), {ID: "w", ParentID: "root", Status: model.Complete, Ask: &model.Ask{Kind: "permission", At: now}}}, question, nil},
		{"two questions", claude, []model.Agent{lead(question, nil), {ID: "w", ParentID: "root", Ask: question}}, question, errQueuedDialogs},
		{"external runner permission", claude, []model.Agent{lead(question, nil), {ID: "w", ParentID: "root", Kind: "external:cli", Permission: &model.Ask{Kind: "permission", At: now}}}, question, nil},
		{"native member permission", claude, []model.Agent{lead(question, nil), {ID: "w", ParentID: "root", Permission: &model.Ask{Kind: "permission", At: now}}}, question, errRemotePermission},
		{"multiSelect", claude, []model.Agent{lead(question, nil)}, &model.Ask{Multi: true}, errMultiSelect},
		{"codex showing approvals", model.Manifest{Profile: model.Profile{Engine: "codex", Args: []string{"--full-auto"}}}, []model.Agent{lead(question, nil)}, question, errCodexApprovals},
		{"codex default launch", model.Manifest{Profile: model.Profile{Engine: "codex"}}, []model.Agent{lead(question, nil)}, question, nil},
		// FT104-03 ②: an async Codex question has no dialog to take keys.
		{"codex async question", model.Manifest{Profile: model.Profile{Engine: "codex"}}, []model.Agent{lead(question, nil)}, &model.Ask{Kind: "question", Options: []string{"A"}, Async: true}, errAsyncQuestion},
		{"codex async, second of two questions", model.Manifest{Profile: model.Profile{Engine: "codex"}}, []model.Agent{lead(question, nil)},
			itemAsk(&model.Ask{Kind: "question", Async: true, Items: []model.AskItem{{Text: "1", Options: []string{"A"}}, {Text: "2", Options: []string{"B"}}}}, 1), errAsyncQuestion},
	} {
		if got := remoteRefusal(c.m, model.Snapshot{Agents: c.snap}, reset, c.ask); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// BG158-01: the submit key follows the screen's tab bar.
func TestSubmitsAfter(t *testing.T) {
	at := func(answered ...bool) providers.DialogPosition {
		return providers.DialogPosition{Index: 2, Answered: answered}
	}
	for _, c := range []struct {
		name, engine string
		pos          providers.DialogPosition
		k            int
		want         bool
	}{
		{"last, others answered", "claude", at(true, true, false), 2, true},
		{"last, one skipped in the terminal", "claude", at(true, false, false), 2, false},
		{"not the last", "claude", at(false, false, false), 1, false},
		{"codex submits by itself", "codex", providers.DialogPosition{Index: 2}, 2, false},
	} {
		if got := submitsAfter(c.engine, c.pos, c.k, 3); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
