package providers

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestClaudeToolLineage(t *testing.T) {
	call := func(id, uuid, parent string) object {
		o := claudeTool(id, "Bash", object{"command": "gh pr create --fill"}, 1)
		o["uuid"], o["parentUuid"], o["sessionId"] = uuid, parent, "s"
		return o
	}
	receipt := func(id, parent string, failed bool) object {
		o := claudeResult(id, failed, nil, 2)
		o["uuid"], o["parentUuid"], o["sessionId"] = "r-"+parent, parent, "s"
		return o
	}
	first, next := call("same", "a", "q1"), call("same", "b", "q2")
	old := receipt("same", "a", true)
	other := receipt("same", "b", true)
	other["sessionId"] = "other"
	rows := []any{claudeUserRecord("q1", "old", 0, nil), first, claudeUserRecord("q2", "new", 1, nil), next,
		receipt("same", "", true), old, first, old, other, receipt("same", "q1", true), receipt("same", "unknown", true)}
	a, _ := claudeStateOf(t, rows...)
	if len(a.Steps) != 2 || len(a.Commands) != 2 || !a.Steps[0].Failed || !a.Commands[0].Failed || a.Steps[1].Ended || a.Commands[1].Done {
		t.Errorf("wrong invocation closed: steps=%+v commands=%+v", a.Steps, a.Commands)
	}
	if len(a.Effects) != 2 || !a.Effects[0].Failed || a.Effects[1].Failed {
		t.Errorf("wrong command effect failed: %+v", a.Effects)
	}

	// Even after both UUIDs of the completed call have left the recent
	// window, an explicit old parent never settles the new call.
	rows = []any{first, old}
	for i := range recentKeep + 1 {
		id := fmt.Sprint(i)
		rows = append(rows, call(id, id, ""), receipt(id, id, false))
	}
	rows = append(rows, next, old)
	a, _ = claudeStateOf(t, rows...)
	if step := a.Steps[len(a.Steps)-1]; step.Ended {
		t.Errorf("stale result after %d calls closed the new step", recentKeep+1)
	}
	reader := NewSessionReader("claude")
	for _, row := range rows[:len(rows)-1] {
		reader.Record(row.(object))
	}
	_, _, late, _ := reader.Record(old)
	reader.Record(object{"type": "progress", "uuid": "bridge", "parentUuid": "b"})
	_, _, current, _ := reader.Record(receipt("same", "bridge", false))
	if len(late) != 0 || len(current) != 1 || current[0].Failed {
		t.Errorf("export settled wrong branch: late=%d current=%d", len(late), len(current))
	}
}

func TestClaudeToolReplay(t *testing.T) {
	makeCall := func(uuid string) object {
		c := claudeTool("id", "WebSearch", object{"query": "same"}, 1)
		c["uuid"] = uuid
		return c
	}
	old := claudeResult("id", false, searched(0), 2)
	old["uuid"], old["parentUuid"] = "result", "a"
	retry := claudeResult("id", true, nil, 3)
	retry["uuid"], retry["parentUuid"] = "retry", "a"
	current := claudeResult("id", false, searched(1), 4)
	current["uuid"], current["parentUuid"] = "result", "b"
	a, _ := claudeStateOf(t, makeCall("a"), old, makeCall("b"), old, retry, current)
	if len(a.Steps) != 2 || !a.Steps[0].Ended || !strings.HasSuffix(a.Steps[0].Text, model.Unsearched) ||
		!a.Steps[1].Ended || a.Steps[1].Failed || a.Steps[1].Text != "搜索 same" || a.WebSearch.Known != 2 || a.WebSearch.Empty != 1 {
		t.Fatalf("replayed result closed a new call: steps=%+v searches=%+v", a.Steps, a.WebSearch)
	}
}

func TestClaudeToolImagesAcrossTurns(t *testing.T) {
	first := claudeTool("same", "Read", nil, 1)
	first["uuid"] = "a"
	rows := []any{claudeUserRecord("q1", "check", 0, nil), first, claudeUserRecord("q2", "next", 2, nil)}
	for i := range model.MaxSteps {
		rows = append(rows, claudeTool(fmt.Sprint(i), "Read", nil, 3))
	}
	// A replayed prompt carries fresh results even after the original
	// step fell out of the live window. Each image has a different owner.
	one := base64.StdEncoding.EncodeToString(testPNGBytes(t, 1, 1))
	two := base64.StdEncoding.EncodeToString(testPNGBytes(t, 2, 1))
	result := func(id, data string) object {
		image := object{"type": "image", "source": object{"type": "base64", "data": data}}
		return object{"type": "tool_result", "tool_use_id": id, "content": []any{image}}
	}
	content := []any{object{"type": "text", "text": "check"}, result("same", one), result("1", two)}
	rows = append(rows, object{"type": "user", "uuid": "q1", "toolUseResult": object{"success": false}, "message": object{"content": content}})
	f := newClaudeFile(streamFile(t, encoded(t, rows...)))
	old := &model.Agent{}
	f.owners.index = &promptIndex{history: map[string]*model.Agent{"q1": old}}
	var a model.Agent
	if err := f.parse(&a, nil, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if len(old.Steps) != 1 || !old.Steps[0].Ended || old.Steps[0].Failed || len(old.Entries) != 1 ||
		len(old.Entries[0].Images) != 1 || old.Entries[0].Images[0].Data != one ||
		old.Entries[0].Call != old.Steps[0].Call || f.owners.links.m["q1"] != old.Steps[0].Owner {
		t.Fatalf("wrong historical step or image: %+v %+v", old.Steps, old.Entries)
	}
	if len(a.Entries) != 4 || a.Entries[3].Owner != a.LatestPrompt().Owner || len(a.Entries[3].Images) != 1 || a.Entries[3].Images[0].Data != two ||
		!a.Steps[1].Ended || a.Steps[1].Failed || a.Entries[3].Call != a.Steps[1].Call {
		t.Fatalf("wrong current step or image: entries=%d", len(a.Entries))
	}
}

func TestClaudeToolImageKeepsKnownParentAndHistoryBudget(t *testing.T) {
	// A partial transcript can lack the tool_use while retaining its branch.
	data := base64.StdEncoding.EncodeToString(testPNGBytes(t, 1, 2))
	image := object{"type": "image", "source": object{"type": "base64", "data": data}}
	result := object{"type": "tool_result", "tool_use_id": "missing", "content": []any{image}}
	row := object{"type": "user", "uuid": "r", "parentUuid": "q1", "message": object{"content": []any{result}}}
	a, _ := claudeStateOf(t, claudeUserRecord("q1", "first", 0, nil), claudeUserRecord("q2", "second", 1, nil),
		row, row,
		object{"type": "assistant", "parentUuid": "r", "message": object{"content": "answer"}})
	if len(a.UserTurns) != 2 || len(a.Entries) != 4 || len(a.Entries[2].Images) != 1 || a.Entries[2].Images[0].Data != data {
		t.Fatal("missing tool image or reply")
	}
	if owner := a.UserTurns[0].Owner; owner == nil || a.Entries[2].Owner != owner || a.Entries[3].Owner != owner {
		t.Fatal("the image and its follow-up should belong to the first prompt")
	}

	// History also enforces the per-agent image budget when binding tool images.
	big := base64.StdEncoding.EncodeToString(append(testPNGBytes(t, 2, 3), make([]byte, 7<<20)...))
	var live model.Agent
	live.Entries = []model.Entry{{Role: "user", Images: []model.Image{{Type: "image/png", Data: strings.Repeat("x", base64.StdEncoding.EncodedLen(20<<20))}}}}
	history := live.Clone()
	addClaudeImages(&live, []any{object{"type": "image", "source": object{"type": "base64", "data": big}}}, model.Entry{Role: "user"})
	owner := &model.PromptRef{ID: "q"}
	owners := promptOwners{current: owner, index: &promptIndex{history: map[string]*model.Agent{"q": &history}}}
	owners.bind(&live, &jsonlFile{}, owner)
	if len(history.Entries) != 1 || history.Entries[0].Images[0].Data != big {
		t.Fatal("history exceeded the image budget")
	}
}

func TestClaudeToolReceipt(t *testing.T) {
	for _, tc := range []struct {
		receipt object
		failed  bool
	}{
		{object{"success": false}, true},
		{object{"tool_use_id": "t", "status": "failed"}, true},
		{object{"toolUseId": "other", "success": false}, false},
		{object{"tool_use_id": nil, "isError": true}, false},
		{object{"status": "completed", "error": "denied"}, true},
	} {
		call, result := claudeTool("t", "Read", nil, 1), claudeResult("t", false, tc.receipt, 2)
		a, _ := claudeStateOf(t, call, result)
		r := NewSessionReader("claude")
		r.Record(call)
		_, _, results, _ := r.Record(result)
		items := ChatRecord("claude", result)
		if len(a.Steps) != 1 || !a.Steps[0].Ended || a.Steps[0].Failed != tc.failed || len(results) != 1 || results[0].Failed != tc.failed ||
			len(items) != 1 || items[0].Failed != tc.failed {
			t.Errorf("inconsistent receipt %v: steps=%+v results=%+v chat=%+v", tc.receipt, a.Steps, results, items)
		}
	}
}

// FT17-01: a step says whether its call has ended, so 复制摘要 can tell 通过
// (ended, not failed) from a call still running or never reported.
func TestStepsSayWhetherTheirCallEnded(t *testing.T) {
	t.Parallel()
	records := []any{
		claudeTool("a", "Bash", object{"command": "go test ./x"}, 1), claudeResult("a", false, nil, 2),
		claudeTool("b", "Bash", object{"command": "go build ./..."}, 3), claudeResult("b", true, nil, 4),
		claudeTool("c", "Bash", object{"command": "go vet ./..."}, 5),
	}
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, records...)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(path, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, st := range s.Agents[0].Steps {
		got = append(got, st.Text+map[[2]bool]string{{true, false}: " 通过", {true, true}: " 失败", {false, false}: " 未结束"}[[2]bool{st.Ended, st.Failed}])
	}
	if strings.Join(got, ",") != "跑测试 ./x 通过,编译 失败,检查代码 未结束" {
		t.Fatalf("steps %v", got)
	}
	raw, _ := json.Marshal(s.Agents[0].Steps[0])
	if !strings.Contains(string(raw), `"ended":true`) {
		t.Fatalf("json %s", raw)
	}
}

func TestToolResultsStayWithInvocation(t *testing.T) {
	// Same native ID, activity and timestamp. Only the parent or turn
	// distinguishes the late failure from the successful second call.
	first := claudeTool("id", "Bash", object{"command": "go test ./x"}, 1)
	second := claudeTool("id", "Bash", object{"command": "go test ./x"}, 1)
	first["uuid"], second["uuid"] = "a", "b"
	old := claudeResult("id", false, object{"success": false}, 2)
	now := claudeResult("id", false, object{"toolUseId": "other", "success": false}, 3)
	old["parentUuid"], now["parentUuid"] = "a", "b"
	old["uuid"], now["uuid"] = "r", "r"
	a, _ := claudeStateOf(t, first, second, claudeResult("id", false, nil, 1), old, first, old, now)
	if len(a.Commands) != 2 || !a.Commands[0].Failed || !a.Commands[1].Done || a.Commands[1].Failed {
		t.Errorf("Claude command ownership: %+v", a.Commands)
	}
	check := func(name string, a model.Agent) {
		t.Helper()
		if len(a.Steps) != 2 || len(a.Results) != 2 || !a.Steps[0].Failed || !a.Steps[1].Ended || a.Steps[1].Failed {
			t.Errorf("%s invocation ownership: steps=%+v results=%+v", name, a.Steps, a.Results)
		}
	}
	check("Claude", a)
	for _, kind := range []string{"function_call", "custom_tool_call"} {
		use := func(turn string) string {
			return encoded0(native("response_item", object{"type": kind, "call_id": "id", "turn_id": turn, "name": "read", "input": "read", "arguments": "{}"}, 1))
		}
		result := func(turn, output string) string {
			return encoded0(native("response_item", object{"type": kind + "_output", "call_id": "id", "turn_id": turn, "output": output}, 2))
		}
		failure, success := `{"success":false}`, `{"success":true}`
		if kind == "custom_tool_call" {
			failure, success = "Script failed", "Script completed"
		}
		check(kind, codexLead(t, use("a"), use("b"), result("", "ignored"), result("a", failure), result("a", failure), result("b", success)))
	}
}
