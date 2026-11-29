package schedule

import (
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	path := filepath.Join(out, "state", "scheduled_tasks.json")
	os.MkdirAll(filepath.Dir(path), 0700)
	f := newFixture(t, func(o *Options) { o.StateFile = path })
	a := f.create(agentItem("每日检查"))
	f.enable(a.ID)
	f.create(agentItem("周报"))
}
