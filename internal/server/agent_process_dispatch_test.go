package server

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestProcessDispatchKeepsMessagesStepsAndErrors(t *testing.T) {
	for _, dispatch := range []string{"synthetic prompt", strings.Repeat("synthetic prompt\n", 2048), "\x1b[31msynthetic\x1b[0m prompt", " \t\n"} {
		t.Run(dispatch[:min(len(dispatch), 24)], func(t *testing.T) {
			at := time.Unix(100, 0)
			step := model.Entry{Time: at, Role: "tool", Text: "streaming step"}
			agent := model.Agent{
				Steps: []model.Entry{step},
				Entries: []model.Entry{
					{Time: at, Role: "user", Text: "prefix " + dispatch + " suffix"},
					{Time: at, Role: "assistant", Text: dispatch},
					{Time: at, Role: "assistant", Text: "complete response", Images: []model.Image{{}}},
					{Time: at, Role: "error", Text: "original failure"},
				},
			}
			got := process(agent, dispatch)
			if len(got) != 3 || got[0].Type != "steps" || !reflect.DeepEqual(got[0].Steps, []model.Entry{step}) || got[1].Text != "complete response" || got[2].Text != "original failure" || len(got[1].Images) != 1 {
				t.Fatalf("process changed history: %+v", got)
			}
			if len(process(model.Agent{}, dispatch)) != 0 {
				t.Fatal("empty history changed")
			}
		})
	}
	agent := model.Agent{Entries: []model.Entry{{Role: "user", Text: "synthetic prompt"}}}
	if len(process(agent, "")) != 1 || len(process(agent, "another prompt")) != 1 || len(process(agent, "synthetic prompt")) != 0 {
		t.Fatal("dispatch normalization leaked across calls")
	}
}
