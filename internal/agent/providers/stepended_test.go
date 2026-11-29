package providers

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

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
