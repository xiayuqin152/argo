package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

func registerTestInstanceRule(t *testing.T) {
	t.Helper()
	ClearCLIRules()
	t.Cleanup(ClearCLIRules)
	RegisterCLIRules(CLIRuleSet{
		InstanceCommands: []InstanceCmdRule{
			{
				QuickTokens: []string{"acme-exec", "tool_use"},
				MatchRegex:  `acme-exec\s+run\b`,
				JobFlag:     "job-id",
				RegionFlag:  "region",
				CommandFlag: "command",
			},
		},
	})
}

func TestClaudeInstanceCommandsIncrementalAndCacheIsolation(t *testing.T) {
	registerTestInstanceRule(t)
	tr := filepath.Join(t.TempDir(), "session.jsonl")
	callLine := `{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"acme-exec run --job-id j1 --region us --command 'uptime'"}}]}}` + "\n"
	if err := os.WriteFile(tr, []byte(callLine), 0o600); err != nil {
		t.Fatal(err)
	}

	cmds, warn, err := ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(cmds) != 1 || cmds[0].State != "running" {
		t.Fatalf("call 1 = %+v, warn=%q, err=%v", cmds, warn, err)
	}

	// Mutating the returned slice must not affect subsequent cache hits.
	cmds[0].State = "mutated"
	cmds[0].Output = "tampered"

	hit, warn, err := ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(hit) != 1 || hit[0].State != "running" || hit[0].Output != "" {
		t.Fatalf("cache hit mutated: %+v, warn=%q, err=%v", hit, warn, err)
	}

	// Append tool_result incrementally.
	resLine := `{"type":"user","timestamp":"2026-10-14T06:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"{\"status\":\"success\",\"data\":{\"output\":\"up 5 days\",\"durationMs\":42}}"}]}}` + "\n"
	f, err := os.OpenFile(tr, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(resLine); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	cmds, warn, err = ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(cmds) != 1 || cmds[0].State != "ok" || cmds[0].Output != "up 5 days" || cmds[0].DurationMs != 42 {
		t.Fatalf("call 2 after append = %+v, warn=%q, err=%v", cmds, warn, err)
	}
}

func TestClaudeInstanceCommandsTruncationDeletionAndSameSizeRewrite(t *testing.T) {
	registerTestInstanceRule(t)
	tr := filepath.Join(t.TempDir(), "session.jsonl")
	lineA := `{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"acme-exec run --job-id jA --region us --command 'cmdA'"}}]}}` + "\n"
	lineB := `{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u2","name":"Bash","input":{"command":"acme-exec run --job-id jB --region us --command 'cmdB'"}}]}}` + "\n"
	if len(lineA) != len(lineB) {
		t.Fatalf("test lines must have identical byte length: %d vs %d", len(lineA), len(lineB))
	}

	if err := os.WriteFile(tr, []byte(lineA), 0o600); err != nil {
		t.Fatal(err)
	}
	cmds, _, err := ClaudeInstanceCommands(tr)
	if err != nil || len(cmds) != 1 || cmds[0].JobID != "jA" {
		t.Fatalf("initial = %+v, err=%v", cmds, err)
	}

	// Same-size in-place rewrite with bumped mtime.
	if err := os.WriteFile(tr, []byte(lineB), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(tr, future, future); err != nil {
		t.Fatal(err)
	}
	cmds, _, err = ClaudeInstanceCommands(tr)
	if err != nil || len(cmds) != 1 || cmds[0].JobID != "jB" || cmds[0].Command != "cmdB" {
		t.Fatalf("same-size rewrite = %+v, err=%v", cmds, err)
	}

	// Truncation to a shorter file triggers reset + rescan.
	short := `{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u3","name":"Bash","input":{"command":"acme-exec run --job-id j3 --command 'ls'"}}]}}` + "\n"
	if err := os.WriteFile(tr, []byte(short), 0o600); err != nil {
		t.Fatal(err)
	}
	cmds, _, err = ClaudeInstanceCommands(tr)
	if err != nil || len(cmds) != 1 || cmds[0].JobID != "j3" || cmds[0].Command != "ls" {
		t.Fatalf("truncated = %+v, err=%v", cmds, err)
	}

	// Deletion resets cache and returns ErrNotExist.
	if err := os.Remove(tr); err != nil {
		t.Fatal(err)
	}
	cmds, _, err = ClaudeInstanceCommands(tr)
	if !errors.Is(err, os.ErrNotExist) || cmds != nil {
		t.Fatalf("deleted = %+v, err=%v", cmds, err)
	}
}

func TestClaudeInstanceCommandsRuleInvalidation(t *testing.T) {
	registerTestInstanceRule(t)
	tr := filepath.Join(t.TempDir(), "session.jsonl")
	data := `{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"beta-exec run --job-id j9 --command 'df'"}}]}}` + "\n"
	if err := os.WriteFile(tr, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	cmds, _, err := ClaudeInstanceCommands(tr)
	if err != nil || len(cmds) != 0 {
		t.Fatalf("before rule register = %+v, err=%v", cmds, err)
	}

	// Registering a new rule bumps cliRulesGen and invalidates cached empty result.
	RegisterCLIRules(CLIRuleSet{
		InstanceCommands: []InstanceCmdRule{
			{
				QuickTokens: []string{"beta-exec", "tool_use"},
				MatchRegex:  `beta-exec\s+run\b`,
			},
		},
	})
	cmds, _, err = ClaudeInstanceCommands(tr)
	if err != nil || len(cmds) != 1 || cmds[0].JobID != "j9" {
		t.Fatalf("after rule register = %+v, err=%v", cmds, err)
	}

	ClearCLIRules()
	cmds, _, err = ClaudeInstanceCommands(tr)
	if err != nil || cmds != nil {
		t.Fatalf("after ClearCLIRules = %+v, err=%v", cmds, err)
	}
}

func TestClaudeInstanceCommandsPolymorphicAndPersistedOutput(t *testing.T) {
	registerTestInstanceRule(t)
	dir := t.TempDir()
	tr := filepath.Join(dir, "session.jsonl")
	trDir := filepath.Join(dir, "session", "tool-results")
	saved1 := filepath.Join(trDir, "out1.txt")
	saved2 := filepath.Join(trDir, "out2.txt")

	// Start with plain-string user message mentioning quick tokens (must not warn),
	// failed command with string toolUseResult, array tool_result.content with non-plain tool_use_id,
	// and a persisted output call whose tool-results dir does not exist yet on first pass.
	lines := strings.Join([]string{
		`{"type":"user","timestamp":"2026-10-14T06:00:00Z","message":{"content":"please check acme-exec and tool_use logs"}}`,
		`{"type":"assistant","timestamp":"2026-10-14T06:00:01Z","message":{"content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"acme-exec run --job-id j1 --command 'fail'"}}]}}`,
		`{"type":"user","timestamp":"2026-10-14T06:00:02Z","toolUseResult":"Error: Exit code 2","message":{"content":[{"type":"tool_result","tool_use_id":"u1","is_error":true,"content":"Exit code 2\nboom"}]}}`,
		`{"type":"assistant","timestamp":"2026-10-14T06:00:03Z","message":{"content":[{"type":"tool_use","id":"u<2>","name":"Bash","input":{"command":"acme-exec run --job-id j2 --command 'blocks'"}}]}}`,
		`{"type":"user","timestamp":"2026-10-14T06:00:04Z","message":{"content":["ignored",{"type":"tool_result","tool_use_id":"u<2>","content":[{"type":"text","text":"{\"status\":\"success\",\"data\":{\"output\":\"from blocks\"}}"}]}]}}`,
		`{"type":"assistant","timestamp":"2026-10-14T06:00:05Z","message":{"content":[{"type":"tool_use","id":"u3","name":"Bash","input":{"command":"acme-exec run --job-id j3 --command 'big1'"}}]}}`,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-10-14T06:00:06Z","toolUseResult":{"persistedOutputPath":%q},"message":{"content":[{"type":"tool_result","tool_use_id":"u3","content":"fallback1"}]}}`, saved1),
	}, "\n") + "\n"
	if err := os.WriteFile(tr, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	cmds, warn, err := ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(cmds) != 3 {
		t.Fatalf("pass 1 = %+v, warn=%q, err=%v", cmds, warn, err)
	}
	if cmds[0].State != "error" || !strings.Contains(cmds[0].Output, "boom") {
		t.Fatalf("cmd 0 failed string toolUseResult: %+v", cmds[0])
	}
	if cmds[1].State != "ok" || cmds[1].Output != "from blocks" {
		t.Fatalf("cmd 1 array content + escaped id: %+v", cmds[1])
	}
	if cmds[2].State != "text" || cmds[2].Output != "fallback1" {
		t.Fatalf("cmd 2 missing tool-results fallback: %+v", cmds[2])
	}

	// Now lazily create tool-results directory and append two persisted output commands
	// to verify toolResultsDir was not negatively cached and is reused across persisted outputs.
	if err := os.MkdirAll(trDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saved1, []byte(`{"status":"success","data":{"output":"persisted-one"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saved2, []byte(`{"status":"success","data":{"output":"persisted-two"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	more := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-10-14T06:00:07Z","message":{"content":[{"type":"tool_use","id":"u4","name":"Bash","input":{"command":"acme-exec run --job-id j4 --command 'p1'"}}]}}`,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-10-14T06:00:08Z","toolUseResult":{"persistedOutputPath":%q},"message":{"content":[{"type":"tool_result","tool_use_id":"u4","content":"inline"}]}}`, saved1),
		`{"type":"assistant","timestamp":"2026-10-14T06:00:09Z","message":{"content":[{"type":"tool_use","id":"u5","name":"Bash","input":{"command":"acme-exec run --job-id j5 --command 'p2'"}}]}}`,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-10-14T06:00:10Z","toolUseResult":{"persistedOutputPath":%q},"message":{"content":[{"type":"tool_result","tool_use_id":"u5","content":"inline"}]}}`, saved2),
	}, "\n") + "\n"
	f, err := os.OpenFile(tr, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(more); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	cmds, warn, err = ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(cmds) != 5 {
		t.Fatalf("pass 2 = %+v, warn=%q, err=%v", cmds, warn, err)
	}
	if cmds[3].State != "ok" || cmds[3].Output != "persisted-one" {
		t.Fatalf("cmd 3 persisted output: %+v", cmds[3])
	}
	if cmds[4].State != "ok" || cmds[4].Output != "persisted-two" {
		t.Fatalf("cmd 4 persisted output: %+v", cmds[4])
	}
}

func TestClaudeInstanceCommandsOversizedRecords(t *testing.T) {
	registerTestInstanceRule(t)
	tr := filepath.Join(t.TempDir(), "session.jsonl")
	pad := strings.Repeat("x", 300<<10) // >256 KiB forces bufio.ErrBufferFull in keep

	lines := strings.Join([]string{
		// Oversized irrelevant records skipped in keep before long buffer copies them.
		`{"type":"progress","payload":"` + pad + `"}`,
		`{"type":"file-history-snapshot","snapshot":"` + pad + `"}`,
		`{"type":"user","message":{"content":"` + pad + `"}}`,
		// Oversized assistant record with tool_use placed AFTER byte 256 KiB.
		`{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"thinking","thinking":"` + pad + `"},{"type":"tool_use","id":"u_big","name":"Bash","input":{"command":"acme-exec run --job-id jbig --command 'echo ok'"}}]}}`,
		// Oversized user record with pending tool_result placed AFTER byte 256 KiB.
		`{"type":"user","timestamp":"2026-10-14T06:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"other","content":"` + pad + `"},{"type":"tool_result","tool_use_id":"u_big","content":"{\"status\":\"success\",\"data\":{\"output\":\"matched-late\"}}"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(tr, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	cmds, warn, err := ClaudeInstanceCommands(tr)
	if err != nil || warn != "" || len(cmds) != 1 {
		t.Fatalf("oversized = %+v, warn=%q, err=%v", cmds, warn, err)
	}
	if cmds[0].ID != "u_big" || cmds[0].JobID != "jbig" || cmds[0].State != "ok" || cmds[0].Output != "matched-late" {
		t.Fatalf("oversized cmd = %+v", cmds[0])
	}
}

func TestClaudeInstanceCommandsConcurrentRace(t *testing.T) {
	registerTestInstanceRule(t)
	dir := t.TempDir()
	paths := make([]string, 6)
	for i := range paths {
		p := filepath.Join(dir, fmt.Sprintf("s%d.jsonl", i))
		data := fmt.Sprintf(`{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u%d","name":"Bash","input":{"command":"acme-exec run --job-id j%d --command 'ok'"}}]}}`+"\n"+
			`{"type":"user","timestamp":"2026-10-14T06:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"u%d","content":"{\"status\":\"success\",\"data\":{\"output\":\"done\"}}"}]}}`+"\n", i, i, i)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		paths[i] = p
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 20; iter++ {
				p := paths[(id+iter)%len(paths)]
				cmds, warn, err := ClaudeInstanceCommands(p)
				if err != nil || warn != "" || len(cmds) != 1 || cmds[0].State != "ok" {
					t.Errorf("concurrent read %s = %+v, warn=%q, err=%v", p, cmds, warn, err)
					return
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for iter := 0; iter < 10; iter++ {
			RegisterCLIRules(CLIRuleSet{
				InstanceCommands: []InstanceCmdRule{
					{
						QuickTokens: []string{"acme-exec", "tool_use"},
						MatchRegex:  `acme-exec\s+run\b`,
					},
				},
			})
		}
	}()
	wg.Wait()
}

func TestCodexCodeModeRuleCommandReaderPopulatesSCMResultAfterCommandExecution(t *testing.T) {
	ClearCLIRules()
	t.Cleanup(ClearCLIRules)
	RegisterCLIRules(CLIRuleSet{
		SCMBuilds: []SCMBuildRule{{
			Binary:      "acme-cli",
			ValueFlags:  []string{"--site"},
			Path:        []string{"build", "submit"},
			RepoPos:     2,
			BranchFlags: []string{"--branch", "-b"},
			TypeFlags:   []string{"--type", "-t"},
			SiteFlags:   []string{"--site"},
			DefaultType: "test",
		}},
	})
	SetCommandReader(RuleCommandReader{})
	t.Cleanup(func() { SetCommandReader(nil) })

	path := filepath.Join(t.TempDir(), "codemode-scm.jsonl")
	writeLines(t, path,
		codexMeta("root", "", ""),
		// Build 1: succeeds with version after CommandExecution increments script.Commands.
		native("response_item", object{
			"type": "custom_tool_call", "name": "exec", "call_id": "call_ok",
			"input": `await tools.exec_command({cmd:"acme-cli --site us build submit org/svc -b feat/a"})`,
		}, 1),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "ce1", "command": []any{"/bin/bash", "-lc", "acme-cli --site us build submit org/svc -b feat/a"},
			"status": "completed", "exit_code": 0, "aggregated_output": "submitted\n",
		}}, 2),
		native("response_item", object{
			"type": "custom_tool_call_output", "call_id": "call_ok",
			"output": "Script completed\nOutput:\n{\"data\":{\"version\":\"2.3.4.5\"}}",
		}, 3),
		// Build 2: fails after CommandExecution increments script.Commands.
		native("response_item", object{
			"type": "custom_tool_call", "name": "exec", "call_id": "call_fail",
			"input": `await tools.exec_command({cmd:"acme-cli --site us build submit org/svc -b feat/b"})`,
		}, 4),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "ce2", "command": []any{"/bin/bash", "-lc", "acme-cli --site us build submit org/svc -b feat/b"},
			"status": "failed", "exit_code": 1, "aggregated_output": "rejected\n",
		}}, 5),
		native("response_item", object{
			"type": "custom_tool_call_output", "call_id": "call_fail",
			"output": "Script failed\nOutput:\n{\"exit_code\":1,\"output\":\"rejected\"}",
		}, 6),
	)
	c := newCodexCollector(model.Agent{ID: "root"})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := c.agents["root"]
	if len(a.SCMBuilds) != 2 {
		t.Fatalf("SCMBuilds = %+v, want 2 builds", a.SCMBuilds)
	}
	if a.SCMBuilds[0].Result != model.SCMSubmitted || a.SCMBuilds[0].Version != "2.3.4.5" {
		t.Fatalf("build[0] = %+v, want submitted version 2.3.4.5", a.SCMBuilds[0])
	}
	if a.SCMBuilds[1].Result != model.SCMRejected || a.SCMBuilds[1].Version != "" {
		t.Fatalf("build[1] = %+v, want rejected with empty version", a.SCMBuilds[1])
	}
}

func TestCodexCodeModeEphemeralEnvAndLongEnvelopeTrimming(t *testing.T) {
	ClearCLIRules()
	t.Cleanup(ClearCLIRules)
	RegisterCLIRules(CLIRuleSet{
		EphemeralEnvs: []EphemeralEnvRule{{
			Binary:      "acme-env",
			Groups:      []string{"env"},
			IDFlags:     []string{"--env-id"},
			IDRegex:     `^[0-9]{3,12}$`,
			DeploySubs:  []string{"deploy"},
			ReleaseSubs: []string{"release"},
		}},
	})

	path := filepath.Join(t.TempDir(), "codemode-ephemeral.jsonl")
	longPad := strings.Repeat("p", 320)
	// Raw >256-byte leading-envelope CommandExecution record (non-ephemeral) whose
	// aggregated_output is huge and non-empty with exit_code=1 so trimming removes
	// the payload while preserving silent=false (Result.Failed stays true).
	longEnvelopeCmd := fmt.Sprintf(
		`{"extra_envelope_metadata":%q,"type":"event_msg","timestamp":"2026-10-14T06:00:05Z","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"ce_big","command":["/bin/bash","-lc","grep foo bar"],"status":"failed","exit_code":1,"aggregated_output":%q}}}`,
		longPad, strings.Repeat("output-line\n", 128),
	)
	if trimmed := trimCodexCommand([]byte(longEnvelopeCmd)); len(trimmed) >= len(longEnvelopeCmd) {
		t.Fatalf("trimCodexCommand did not trim >256-byte leading-envelope command: len %d -> %d", len(longEnvelopeCmd), len(trimmed))
	}

	writeLines(t, path,
		codexMeta("root", "", ""),
		// 1) Deploy command: output names the newly created env_id 51001 and expiration_time.
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "ce_deploy",
			"command":           []any{"/bin/bash", "-lc", "acme-env env deploy"},
			"status":            "completed",
			"exit_code":         0,
			"aggregated_output": "{\"status\":\"success\",\"data\":{\"env_id\":\"51001\",\"expiration_time\":\"2026-10-14 12:00:00\",\"now\":\"2026-10-14 06:00:00\"}}\n",
		}}, 1),
		// 2) Query command: updates expiry for env_id 51001 from output.
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "ce_query",
			"command":           []any{"/bin/bash", "-lc", "acme-env env query --env-id 51001"},
			"status":            "completed",
			"exit_code":         0,
			"aggregated_output": "{\"status\":\"success\",\"data\":{\"env_id\":\"51001\",\"expiration_time\":\"2026-10-14 14:00:00\",\"now\":\"2026-10-14 06:05:00\"}}\n",
		}}, 2),
		// 3) Release command returning exit_code=0 but JSON status=error in output:
		//    preserving output ensures ephemeralOutputFailed detects the error and does NOT mark Released.
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "ce_release_err",
			"command":           []any{"/bin/bash", "-lc", "acme-env env release --env-id 51001"},
			"status":            "completed",
			"exit_code":         0,
			"aggregated_output": "{\"status\":\"error\",\"error\":{\"code\":\"BUSY\",\"message\":\"still in use\"}}\n",
		}}, 3),
		// 4) Non-ephemeral command with >256-byte leading envelope.
		json.RawMessage(longEnvelopeCmd),
	)

	cWire := newCodexCollector(model.Agent{ID: "root"})
	if err := cWire.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	cRef := newCodexCollector(model.Agent{ID: "root"})
	if err := codexParseReference(cRef, path, "root"); err != nil {
		t.Fatal(err)
	}

	got := cWire.agents["root"]
	want := cRef.agents["root"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("codexCollector.parse diverged from codexParseReference:\ngot=%+v\nwant=%+v", got, want)
	}
	if !got.EphemeralDeployed || len(got.EphemeralEnvs) != 1 {
		t.Fatalf("EphemeralEnvs = %+v, deployed=%v, want 1 deployed env", got.EphemeralEnvs, got.EphemeralDeployed)
	}
	env := got.EphemeralEnvs[0]
	wantExpires := time.Date(2026, 10, 14, 14, 0, 0, 0, time.UTC)
	if env.ID != "51001" || !env.Deployed || env.Released || !env.ExpiresAt.Equal(wantExpires) {
		t.Fatalf("env = %+v, want ID=51001 Deployed=true Released=false ExpiresAt=%v", env, wantExpires)
	}
	if len(got.Results) != 4 || !got.Results[3].Failed {
		t.Fatalf("results = %+v, want 4 results with 4th non-silent exit-1 Failed=true", got.Results)
	}
}

func TestClaudeInstanceCommandsCacheLRUEviction(t *testing.T) {
	ClearCLIRules()
	t.Cleanup(ClearCLIRules)
	prevEntries := clirulesMaxInstanceCmdCacheEntries
	prevBytes := clirulesMaxInstanceCmdCacheBytes
	t.Cleanup(func() {
		clirulesMaxInstanceCmdCacheEntries = prevEntries
		clirulesMaxInstanceCmdCacheBytes = prevBytes
	})
	RegisterCLIRules(CLIRuleSet{
		InstanceCommands: []InstanceCmdRule{{
			QuickTokens: []string{"acme-exec", "tool_use"},
			MatchRegex:  `acme-exec\s+run\b`,
		}},
	})

	dir := t.TempDir()
	makeFile := func(name string, payloadLen int) string {
		p := filepath.Join(dir, name+".jsonl")
		out := strings.Repeat("x", payloadLen)
		data := fmt.Sprintf(`{"type":"assistant","timestamp":"2026-10-14T06:00:00Z","message":{"content":[{"type":"tool_use","id":"u-%s","name":"Bash","input":{"command":"acme-exec run --job-id j-%s --command 'ok'"}}]}}`+"\n"+
			`{"type":"user","timestamp":"2026-10-14T06:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"u-%s","content":"{\"status\":\"success\",\"data\":{\"output\":\"%s\"}}"}]}}`+"\n", name, name, name, out)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Entry-count LRU: evicts only the oldest entry instead of clearing all.
	clirulesMaxInstanceCmdCacheEntries = 3
	clirulesMaxInstanceCmdCacheBytes = 256 << 20
	p0, p1, p2, p3 := makeFile("t0", 16), makeFile("t1", 16), makeFile("t2", 16), makeFile("t3", 16)
	for _, p := range []string{p0, p1, p2} {
		if cmds, _, err := ClaudeInstanceCommands(p); err != nil || len(cmds) != 1 {
			t.Fatalf("read %s: %+v %v", p, cmds, err)
		}
	}
	// Promote p0 to MRU so p1 is LRU.
	if cmds, _, err := ClaudeInstanceCommands(p0); err != nil || len(cmds) != 1 {
		t.Fatalf("hit %s: %+v %v", p0, cmds, err)
	}
	// Adding p3 must evict ONLY p1 while keeping hot p0, p2, p3 cached.
	if cmds, _, err := ClaudeInstanceCommands(p3); err != nil || len(cmds) != 1 {
		t.Fatalf("read %s: %+v %v", p3, cmds, err)
	}
	clirulesInstanceCmdCache.mu.Lock()
	_, has0 := clirulesInstanceCmdCache.byPath[p0]
	_, has1 := clirulesInstanceCmdCache.byPath[p1]
	_, has2 := clirulesInstanceCmdCache.byPath[p2]
	_, has3 := clirulesInstanceCmdCache.byPath[p3]
	gotLen := len(clirulesInstanceCmdCache.byPath)
	gotOrderLen := clirulesInstanceCmdCache.order.Len()
	gotTotal := clirulesInstanceCmdCache.totalBytes
	var sumBytes int64
	for _, e := range clirulesInstanceCmdCache.byPath {
		sumBytes += e.accountedBytes
	}
	clirulesInstanceCmdCache.mu.Unlock()
	if !has0 || has1 || !has2 || !has3 || gotLen != 3 || gotOrderLen != 3 || gotTotal != sumBytes {
		t.Fatalf("entry LRU mismatch: p0=%v p1=%v p2=%v p3=%v len=%d order=%d total=%d sum=%d", has0, has1, has2, has3, gotLen, gotOrderLen, gotTotal, sumBytes)
	}

	// 2. Byte-budget LRU: evicts oldest entries until totalBytes <= budget.
	ClearCLIRules()
	RegisterCLIRules(CLIRuleSet{
		InstanceCommands: []InstanceCmdRule{{
			QuickTokens: []string{"acme-exec", "tool_use"},
			MatchRegex:  `acme-exec\s+run\b`,
		}},
	})
	clirulesMaxInstanceCmdCacheEntries = 1024
	b0, b1, b2 := makeFile("b0", 1024), makeFile("b1", 1024), makeFile("b2", 1024)
	if _, _, err := ClaudeInstanceCommands(b0); err != nil {
		t.Fatal(err)
	}
	clirulesInstanceCmdCache.mu.Lock()
	oneEntryBytes := clirulesInstanceCmdCache.totalBytes
	clirulesInstanceCmdCache.mu.Unlock()
	// Allow 2 entries by byte budget, not 3.
	clirulesMaxInstanceCmdCacheBytes = oneEntryBytes*2 + oneEntryBytes/2
	if _, _, err := ClaudeInstanceCommands(b1); err != nil {
		t.Fatal(err)
	}
	// Promote b0 so b1 is LRU.
	if _, _, err := ClaudeInstanceCommands(b0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ClaudeInstanceCommands(b2); err != nil {
		t.Fatal(err)
	}
	clirulesInstanceCmdCache.mu.Lock()
	_, hb0 := clirulesInstanceCmdCache.byPath[b0]
	_, hb1 := clirulesInstanceCmdCache.byPath[b1]
	_, hb2 := clirulesInstanceCmdCache.byPath[b2]
	totalAfter := clirulesInstanceCmdCache.totalBytes
	clirulesInstanceCmdCache.mu.Unlock()
	if !hb0 || hb1 || !hb2 || totalAfter > clirulesMaxInstanceCmdCacheBytes {
		t.Fatalf("byte LRU mismatch: b0=%v b1=%v b2=%v total=%d cap=%d", hb0, hb1, hb2, totalAfter, clirulesMaxInstanceCmdCacheBytes)
	}

	// 3. Single oversize entry (> budget) must not flush existing cached entries
	// or leave totalBytes above clirulesMaxInstanceCmdCacheBytes.
	huge := makeFile("huge", int(clirulesMaxInstanceCmdCacheBytes)+1024)
	if cmds, _, err := ClaudeInstanceCommands(huge); err != nil || len(cmds) != 1 {
		t.Fatalf("read huge: %+v %v", cmds, err)
	}
	clirulesInstanceCmdCache.mu.Lock()
	_, hb0 = clirulesInstanceCmdCache.byPath[b0]
	_, hb2 = clirulesInstanceCmdCache.byPath[b2]
	_, hasHuge := clirulesInstanceCmdCache.byPath[huge]
	totalHuge := clirulesInstanceCmdCache.totalBytes
	lenHuge := len(clirulesInstanceCmdCache.byPath)
	orderHuge := clirulesInstanceCmdCache.order.Len()
	var sumHuge int64
	for _, e := range clirulesInstanceCmdCache.byPath {
		sumHuge += e.accountedBytes
	}
	clirulesInstanceCmdCache.mu.Unlock()
	if !hb0 || !hb2 || hasHuge || totalHuge > clirulesMaxInstanceCmdCacheBytes || totalHuge != sumHuge || lenHuge != orderHuge {
		t.Fatalf("oversize entry polluted cache: b0=%v b2=%v huge=%v total=%d sum=%d cap=%d len=%d order=%d", hb0, hb2, hasHuge, totalHuge, sumHuge, clirulesMaxInstanceCmdCacheBytes, lenHuge, orderHuge)
	}
}

func TestRuleCommandReaderSkipsEnabledForNonMatchingCommands(t *testing.T) {
	ClearCLIRules()
	t.Cleanup(ClearCLIRules)
	RegisterCLIRules(CLIRuleSet{
		SCMBuilds: []SCMBuildRule{{
			Binary:      "acme-cli",
			ValueFlags:  []string{"--site"},
			Path:        []string{"build", "submit"},
			RepoPos:     2,
			BranchFlags: []string{"--branch", "-b"},
			TypeFlags:   []string{"--type", "-t"},
			SiteFlags:   []string{"--site"},
			DefaultType: "test",
		}},
		Lanes: []LaneRule{
			{
				Binary:     "acme-cli",
				QuickToken: "lane-log",
				Path:       []string{"log", "lane-log"},
				EnvFlag:    "--env",
				EnvRegex:   `^lane_[a-z0-9_]+$`,
				PSMPos:     2,
			},
			{
				Binary:     "acme-lane",
				QuickToken: "",
				Path:       []string{"use"},
				EnvFlag:    "--env",
				EnvRegex:   `^lane_[a-z0-9_]+$`,
			},
		},
	})

	enabled := true
	enabledCalls := 0
	reader := RuleCommandReader{
		Enabled: func() bool {
			enabledCalls++
			return enabled
		},
	}

	var a model.Agent
	t0 := time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC)
	nonMatching := []string{
		"git status",
		"ls -la",
		"go build ./...",
		"npm run build",
		"acme-cli build submit --help",
		"echo lane-log",
		"acme-lane status",
	}
	for i := 0; i < 10; i++ {
		for j, cmd := range nonMatching {
			reader.Started(&a, fmt.Sprintf("nm-%d-%d", i, j), cmd, t0)
		}
	}
	if enabledCalls != 0 {
		t.Fatalf("Enabled called %d times for non-matching commands, want 0", enabledCalls)
	}
	if len(a.SCMBuilds) != 0 || len(a.Lanes) != 0 {
		t.Fatalf("unexpected matches: builds=%+v lanes=%+v", a.SCMBuilds, a.Lanes)
	}

	// Matching command when disabled invokes Enabled once and records nothing.
	enabled = false
	reader.Started(&a, "c-disabled", "acme-cli --site us build submit org/svc -b feat/x", t0)
	if enabledCalls != 1 || len(a.SCMBuilds) != 0 {
		t.Fatalf("disabled match: enabledCalls=%d builds=%+v", enabledCalls, a.SCMBuilds)
	}

	// Compound command matching BOTH build and lane invokes Enabled at most once.
	enabled = true
	reader.Started(&a, "c-both", "acme-cli --site us build submit org/svc -b feat/x && acme-cli log lane-log acme.api.svc --env lane_canary", t0)
	if enabledCalls != 2 {
		t.Fatalf("enabledCalls = %d, want 2 (at most once per matching Started call)", enabledCalls)
	}
	if len(a.SCMBuilds) != 1 || a.SCMBuilds[0].Repo != "org/svc" {
		t.Fatalf("SCMBuilds = %+v", a.SCMBuilds)
	}
	if len(a.Lanes) != 1 || a.Lanes[0].Env != "lane_canary" || a.Lanes[0].PSM != "acme.api.svc" {
		t.Fatalf("Lanes = %+v", a.Lanes)
	}
}
