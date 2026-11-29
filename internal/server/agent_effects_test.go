package server

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT4-03: the team view lists every agent's effects newest first (at most
// 50), the card carries only the latest three destructive ones, and a
// permission's risk reaches the ask.
func TestTeamEffectsAndRiskyCard(t *testing.T) {
	t.Parallel()
	at := func(s int) time.Time { return time.Date(2026, 1, 1, 0, 0, s, 0, time.UTC) }
	lead := model.Agent{ID: "root", Status: model.Active, Ask: &model.Ask{Kind: "permission", Text: "⚠ 危险：强制推送 · 要执行：git push -f", Risk: "destructive", At: at(9)}}
	for i := range 48 {
		lead.Effects = append(lead.Effects, model.Effect{ID: fmt.Sprint(i), At: at(0), Kind: "external", What: "推送到远端", Text: "git push"})
	}
	lead.Effects = append(lead.Effects, model.Effect{At: at(5), Kind: "destructive", What: "丢弃本地改动", Text: "git reset --hard"},
		model.Effect{At: at(8), Kind: "external", What: "创建 MR", Text: "gh pr create"})
	member := model.Agent{ID: "m1", ParentID: "root", Name: "reviewer", Kind: "subagent", Status: model.Active, Effects: []model.Effect{
		{At: at(3), Kind: "destructive", What: "强制推送", Text: "git push -f", Failed: true},
		{At: at(4), Kind: "destructive", What: "递归删除", Text: "rm -rf build"},
		{At: at(2), Kind: "destructive", What: "强删分支", Text: "git branch -D x"},
	}}
	v := buildTeam(model.Manifest{ID: "run", Profile: model.Profile{Engine: "claude"}}, "", model.Snapshot{Agents: []model.Agent{lead, member}}, time.Now(), "")
	if len(v.Effects) != 50 || v.Effects[0].What != "创建 MR" || v.Effects[1].What != "丢弃本地改动" || v.Effects[1].Agent != "" || v.Effects[2].Agent != "m1" || v.Effects[2].Name != "reviewer" || !v.Effects[3].Failed {
		t.Fatalf("effects: %d %+v", len(v.Effects), v.Effects[:4])
	}
	card := summarize(v)
	var what []string
	for _, e := range card.Risky {
		what = append(what, e.What)
	}
	if fmt.Sprint(what) != "[丢弃本地改动 递归删除 强制推送]" || card.Ask == nil || card.Ask.Risk != "destructive" {
		t.Fatalf("card: %v %+v", what, card.Ask)
	}
	raw, _ := json.Marshal(summarize(buildTeam(model.Manifest{ID: "quiet"}, "", model.Snapshot{}, time.Now(), "")))
	var quiet map[string]any
	if json.Unmarshal(raw, &quiet) != nil || quiet["risky"] != nil {
		t.Fatalf("a card without destructive effects carries risky: %s", raw)
	}
}
