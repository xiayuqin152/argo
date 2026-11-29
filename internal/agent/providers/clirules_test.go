package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestCLIRulesClassifyWaitAndEffects(t *testing.T) {
	ClearCLIRules()
	t.Cleanup(ClearCLIRules)

	RegisterCLIRules(CLIRuleSet{
		CLIs: []CLIDef{
			{
				Binary:      "acme-cli",
				ValueFlags:  []string{"--profile", "--site"},
				HelpText:    "看 acme-cli 帮助",
				DefaultText: "acme-cli {{group}} {{sub}}",
				BareText:    "acme-cli",
				EffectVerbs: []string{"deploy", "delete"},
				DeclaredWait: &DeclaredWaitRule{
					TimeoutFlag: "--timeout",
					SubcommandWaits: map[string]SubcommandWait{
						"upgrade-and-wait": {Flag: "--wait-seconds", DefaultSeconds: 600},
					},
				},
				Rules: []CLISubRule{
					{Path: []string{"env", "deploy"}, Text: "部署测试环境", TargetFlag: []string{"--env-id"}, EnvPrefix: "env ", External: true, DryRunSuffix: "（预演）"},
					{Path: []string{"log"}, Text: "查日志", TargetFlag: []string{"--psm"}, TargetRegex: `^[A-Za-z0-9_.-]+$`},
				},
			},
		},
		EphemeralEnvs: []EphemeralEnvRule{
			{
				Binary:      "acme-env",
				Groups:      []string{"env"},
				IDFlags:     []string{"--env-id"},
				IDRegex:     `^[0-9]{3,12}$`,
				DeploySubs:  []string{"deploy"},
				ReleaseSubs: []string{"release"},
			},
		},
		InstanceCommands: []InstanceCmdRule{
			{
				QuickTokens: []string{"acme-exec", "tool_use"},
				MatchRegex:  `acme-exec\s+run\b`,
				JobFlag:     "job-id",
				RegionFlag:  "region",
				CommandFlag: "command",
			},
		},
		SCMBuilds: []SCMBuildRule{
			{
				Binary:      "acme-cli",
				ValueFlags:  []string{"--site"},
				Path:        []string{"build", "submit"},
				RepoPos:     2,
				BranchFlags: []string{"--branch", "-b"},
				TypeFlags:   []string{"--type", "-t"},
				SiteFlags:   []string{"--site"},
				DefaultType: "test",
			},
		},
		Lanes: []LaneRule{
			{
				Binary:     "acme-cli",
				QuickToken: "lane-log",
				Path:       []string{"log", "lane-log"},
				EnvFlag:    "--env",
				EnvRegex:   `^lane_[a-z0-9_]+$`,
				PSMPos:     2,
			},
		},
	})

	if got := describeCommand("acme-cli --profile dev log --psm acme.api.svc"); got != "查日志 · acme.api.svc" {
		t.Fatalf("describeCommand = %q", got)
	}
	if got := describeCommand("acme-cli env deploy --env-id 12345 --dry-run"); got != "部署测试环境 · env 12345（预演）" {
		t.Fatalf("dry-run describeCommand = %q", got)
	}
	if cliExternal([]string{"acme-cli", "env", "deploy", "--env-id", "12345", "--dry-run"}) {
		t.Fatalf("dry-run should not be external")
	}
	if !cliExternal([]string{"acme-cli", "env", "deploy", "--env-id", "12345"}) {
		t.Fatalf("real deploy should be external")
	}
	if w := waitOf("acme-cli env upgrade-and-wait --timeout 120"); w.Declared != 600*time.Second {
		t.Fatalf("declared wait = %v, want 600s", w.Declared)
	}

	// Ephemeral env lifecycle
	t0 := time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC)
	var a model.Agent
	ops := ephemeralOps("acme-env env deploy --env-id 42001")
	if len(ops) != 1 || ops[0].Op != "deploy" {
		t.Fatalf("ephemeralOps = %+v", ops)
	}
	noteEphemeralEnv(&a, ephemeralCall{ops: ops, at: t0}, `{"status":"success","data":{"env_id":"42001","expiration_time":"2026-10-14 12:00:00","now":"2026-10-14 06:00:00"}}`, false, t0)
	if !a.EphemeralDeployed || len(a.EphemeralEnvs) != 1 || a.EphemeralEnvs[0].ID != "42001" {
		t.Fatalf("agent envs = %+v, deployed=%v", a.EphemeralEnvs, a.EphemeralDeployed)
	}

	// RuleCommandReader for builds and lanes
	reader := RuleCommandReader{}
	reader.Started(&a, "c1", "acme-cli --site us build submit org/svc -b feat/x", t0)
	reader.Returned(&a, "c1", func() (bool, string) { return false, `{"data":{"version":"1.2.3.4"}}` })
	if len(a.SCMBuilds) != 1 || a.SCMBuilds[0].Repo != "org/svc" || a.SCMBuilds[0].Version != "1.2.3.4" {
		t.Fatalf("SCMBuilds = %+v", a.SCMBuilds)
	}
	reader.Started(&a, "c2", "acme-cli log lane-log acme.api.svc --env lane_canary", t0)
	if len(a.Lanes) != 1 || a.Lanes[0].Env != "lane_canary" || a.Lanes[0].PSM != "acme.api.svc" {
		t.Fatalf("Lanes = %+v", a.Lanes)
	}

	// Instance command transcript reader
	tr := filepath.Join(t.TempDir(), "session.jsonl")
	data := `{"timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"acme-exec run --job-id j1 --region us --command 'uptime'"}}]}}` + "\n" +
		`{"timestamp":"2026-10-14T06:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"{\"status\":\"success\",\"data\":{\"output\":\"up 5 days\",\"durationMs\":42}}"}]}}` + "\n"
	if err := os.WriteFile(tr, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cmds, warn, err := ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(cmds) != 1 || cmds[0].JobID != "j1" || cmds[0].Command != "uptime" || cmds[0].State != "ok" {
		t.Fatalf("ClaudeInstanceCommands = %+v, warn=%q, err=%v", cmds, warn, err)
	}
}
