package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
)

// FT61-01: a card whose lead finished a turn carries that turn's answer gist
// as reply (the screen reader says it); stateText stays the state label.
func TestCardReplyIsTheFinishedTurnsAnswer(t *testing.T) {
	t.Parallel()
	at := func(s int) time.Time { return time.Date(2026, 11, 6, 10, 0, s, 0, time.UTC) }
	msg := func(s int, role, id, text string) model.Entry {
		return model.Entry{Time: at(s), Role: role, NativeID: id, Text: text}
	}
	turns := []model.Entry{msg(0, "user", "u0", "上一轮"), msg(10, "user", "u1", "修登录")}
	long := strings.Repeat("中", 300)
	for _, c := range []struct {
		name    string
		status  model.Status
		entries []model.Entry
		steps   []model.Entry
		want    string
	}{
		{"done", model.Done, []model.Entry{msg(10, "user", "u1", ""), msg(12, "assistant", "a1", "已修好登录超时。\n\n细节如下")}, nil, "已修好登录超时。 细节如下"},
		{"task complete", model.Complete, []model.Entry{msg(10, "user", "u1", ""), msg(12, "assistant", "a1", "summary: 三个文件已改\n其余略")}, nil, "三个文件已改"},
		{"still working", model.Active, []model.Entry{msg(10, "user", "u1", ""), msg(12, "assistant", "a1", "先看看代码")}, nil, ""},
		{"turn without text keeps no stale reply", model.Done, []model.Entry{msg(1, "assistant", "old", "上一轮的回答"), msg(10, "user", "u1", "")}, []model.Entry{{Time: at(11), Role: "Bash", Text: "go test"}}, ""},
		{"a step after the text is not the answer", model.Done, []model.Entry{msg(10, "user", "u1", ""), msg(11, "assistant", "a1", "我先跑测试")}, []model.Entry{{Time: at(12), Role: "Bash", Text: "go test"}}, ""},
		{"long reply is clipped on a rune", model.Done, []model.Entry{msg(10, "user", "u1", ""), msg(12, "assistant", "a1", long)}, nil, strings.Repeat("中", replyRunes) + "…"},
	} {
		snap := model.Snapshot{Revision: "rev", Agents: []model.Agent{{ID: "root", Status: c.status, Entries: c.entries, Steps: c.steps, UserTurns: turns}}}
		m := model.Manifest{ID: "run", RootSessionID: "root", Profile: model.Profile{Engine: "claude", Command: "claude"}}
		card := summarize(buildTeam(m, "term", snap, at(20), ""))
		if card.Reply != c.want || !utf8.ValidString(card.Reply) {
			t.Fatalf("%s: reply %q, want %q", c.name, card.Reply, c.want)
		}
		b, _ := json.Marshal(card)
		if has := strings.Contains(string(b), `"reply":`); has != (c.want != "") {
			t.Fatalf("%s: json reply present=%v: %s", c.name, has, b)
		}
	}
}
