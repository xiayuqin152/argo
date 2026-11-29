package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(out, "xdg-state"))
	if err := saveRace(RaceRecord{ID: "login-fix", Repo: "/work/repo-a", Base: "main", BaseCommit: "0123456789abcdef0123456789abcdef01234567",
		Created: time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC), Members: []RaceMember{
			{Name: "a", CLI: "claude", Task: "login-fix-a", Branch: "race/login-fix-a", Path: "/work/repo-a-wt/a"},
			{Name: "b", CLI: "codex", Task: "login-fix-b", Branch: "race/login-fix-b", Path: "/work/repo-a-wt/b"},
		}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(out, "xdg-config"))
	if err := SaveRoles([]Role{{Name: "tester", CLI: "Claude Code", Desc: "专门跑测试", Autonomy: AutonomyWorkspace}, {Name: "reviewer", CLI: "Codex", Desc: "只读审查", Autonomy: AutonomyReadonly}}); err != nil {
		t.Fatal(err)
	}
	dir, err := taskDir("t-a2done")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(dir, 0700)
	if err := writeTask(TaskMeta{ID: "t-a2done", TaskID: "t-a2done", Name: "补测试", CLI: "claude", Engine: "claude", Profile: "Claude Code",
		Autonomy: AutonomyWorkspace, Workdir: "/work/repo-a", Status: TaskDone, ProtocolVersion: TaskProtocolVersion,
		Created: time.Date(2026, 11, 4, 11, 0, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}
}
