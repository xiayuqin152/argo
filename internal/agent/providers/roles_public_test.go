package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestDefaultRolesUsePublicRegistry(t *testing.T) {
	t.Parallel()
	roles := DefaultRoles()
	if len(roles) != 4 {
		t.Fatalf("default roles: %+v", roles)
	}
	for _, r := range roles {
		command := "claude"
		if r.Name == "reviewer" {
			command = "codex"
		}
		spec, ok := agentCommandSpec(command)
		if !ok || r.CLI != spec.Name || AgentEngine(r.CLI) != spec.Engine {
			t.Fatalf("%s must use the public registry's %s: %+v", r.Name, command, r)
		}
	}
	if AgentEngine("unregistered-cli") != "" {
		t.Fatal("inferred an engine for an unknown profile")
	}
}

func TestTaskDefaultRoleUsesBuiltinCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "calls"), jsonLines(t, claudeStream(reportBlock, false)...), reportBlock, "", 0)
	meta, err := StartTaskSpec(TaskSpec{Role: "coder", Workdir: dir, Prompt: "implement fixture"}, testRunner(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Role != "coder" || meta.Profile != AgentDisplayName("claude") || meta.CLI != "claude" {
		t.Fatalf("default coder did not use built-in CLI: %+v", meta)
	}
	if _, err := WaitTasks([]string{meta.ID}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, custom, err := LoadRoles(); err != nil || custom {
		t.Fatalf("task startup wrote roles.json: %v %v", custom, err)
	}
}

func TestLeadRolesMarksUnavailableAndBypass(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("LOOM_CLI_PATH", dir)
	t.Setenv("SHELL", "/bin/false")
	t.Cleanup(DetectCLIsNow)
	profiles := []model.Profile{{Name: "Removed CLI", Command: "fake-missing", Engine: "claude"}, {Name: "Fixed wrapper", Command: "fake-cc", Engine: "claude"}}
	config, _ := ConfigPath()
	b, err := json.Marshal(map[string]any{"profiles": profiles})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, b, 0600); err != nil {
		t.Fatal(err)
	}
	taskTestScript(t, filepath.Join(dir, "fake-cc"), "exec native --dangerously-skip-permissions \"$@\"")
	writeRoles(t, []Role{{Name: "uninstalled", CLI: "Removed CLI", Autonomy: AutonomyReadonly}, {Name: "unresolved", CLI: "Unregistered CLI", Autonomy: AutonomyReadonly}, {Name: "guarded", CLI: "Fixed wrapper", Autonomy: AutonomyReadonly}})
	text := LeadRolesText()
	if !strings.Contains(text, "未安装") || !strings.Contains(text, "Unregistered CLI，需处理") || !strings.Contains(text, "--dangerously-skip-permissions") {
		t.Fatalf("lead lacks actionable role status: %s", text)
	}
}
