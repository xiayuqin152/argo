package providers

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
)

func TestModelTierDefaultsUseDeclaredModels(t *testing.T) {
	catalog := []ProfileInfo{
		{Profile: model.Profile{Name: "Native", Command: "codex", Engine: "codex"}, Available: true},
		{Profile: model.Profile{Name: "Bulk", Command: "fake-cc", Engine: "claude", Args: []string{"--model=deepseek-flash"}}, Available: true},
		{Profile: model.Profile{Name: "Long", Command: "fake-long", Engine: "claude", Models: []string{"kimi-*", "kimi-k3.1-pro", "gemini-4-carbon"}}, Available: true},
		{Profile: model.Profile{Name: "claude-opus-5-5", Command: "fake-unknown", Engine: "claude"}, Available: true},
		{Profile: model.Profile{Name: "Hidden", Command: "claude", Engine: "claude", Hidden: true}, Available: true},
		{Profile: model.Profile{Name: "Missing", Command: "claude", Engine: "claude"}},
	}
	got := DefaultModelTiers(catalog)
	if len(got) != 8 {
		t.Fatalf("defaults: %+v", got)
	}
	for _, tier := range got {
		if tier.Quota != "unknown" {
			t.Fatalf("guessed an account quota: %+v", tier)
		}
		if strings.Contains(tier.Model, "*") {
			t.Fatalf("used an attribution wildcard as a model: %+v", tier)
		}
	}
	if got[1].Model != "gpt-6.1-sol" || got[4].Rank != 3 || got[4].Speed != "fast" || got[5].Rank != 2 || got[6].Rank != 1 || got[7].Rank != 0 || got[7].Model != "" {
		t.Fatalf("family inference used a name/command instead of a model: %+v", got)
	}
	if err := ValidateModelTiers(got); err != nil {
		t.Fatal(err)
	}
}

func TestModelTierStorageResetAndFutureVersion(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	tier := initialModelTier("gpt-6.1-sol")
	tier.ID, tier.CLI, tier.Model, tier.Quota = "engineering", "Codex", "gpt-6.1-sol", "unlimited"
	want := []ModelTier{tier}
	if err := SaveModelTiers(want); err != nil {
		t.Fatal(err)
	}
	path, _ := ModelTiersPath()
	before, _ := os.ReadFile(path)
	got, custom, err := LoadModelTiers()
	if err != nil || !custom || !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip: %+v %v %v", got, custom, err)
	}
	backup, err := ResetModelTiers()
	kept, readErr := os.ReadFile(backup)
	if err != nil || readErr != nil || !bytes.Equal(before, kept) {
		t.Fatalf("reset did not retain original bytes: %s %v %v", backup, err, readErr)
	}
	if _, custom, err := LoadModelTiers(); err != nil || custom {
		t.Fatalf("reset: %v %v", custom, err)
	}
	if err := SaveModelTiers(want); err != nil { // settings' undo
		t.Fatal(err)
	}
	future := bytes.Replace(before, []byte(`"version": 1`), []byte(`"version": 2`), 1)
	if err := os.WriteFile(path, future, 0600); err != nil {
		t.Fatal(err)
	}
	if err := SaveModelTiers(nil); err == nil {
		t.Fatal("a future model table was overwritten")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, future) {
		t.Fatal("refused write changed future data")
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"tiers":[{"id":"bad"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadModelTiers(); err == nil {
		t.Fatal("malformed table silently fell back to defaults")
	}
}

func TestModelTierNativeClaudeDefaults(t *testing.T) {
	tiers := DefaultModelTiers([]ProfileInfo{{Profile: model.Profile{Name: "Claude", Command: "claude", Engine: "claude"}, Available: true}})
	if len(tiers) != 3 || tiers[0].Model != "claude-opus-5-5" || tiers[0].Rank != 1 || tiers[1].Model != "claude-sonnet-5-5" || tiers[1].Rank != 2 || tiers[2].Model != "claude-haiku-5-5" || tiers[2].Rank != 3 {
		t.Fatalf("native model families lost their initial tiers: %+v", tiers)
	}
	tiers = DefaultModelTiers([]ProfileInfo{{Profile: model.Profile{Name: "Shell", Command: "claude", Engine: "claude", Alias: true}, Available: true}})
	if len(tiers) != 1 || tiers[0].Model != "" {
		t.Fatalf("same-name alias inherited native model assumptions: %+v", tiers)
	}
}

func TestTaskModelOverridesNativeSelectors(t *testing.T) {
	for _, tc := range []struct {
		engine string
		args   []string
		flag   string
	}{
		{"claude", []string{"--model=old", "--verbose", "--model", "older"}, "--model"},
		{"codex", []string{"-mold", "-c", `model = "older"`, "--config=model='oldest'", `-cmodel="old"`, "-c", "features.multi_agent=false"}, "-m"},
	} {
		p, err := taskModelProfile(model.Profile{Engine: tc.engine, Args: tc.args}, "new-model")
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(p.Args, " ")
		if strings.Contains(joined, "old") || !slices.Contains(p.Args, tc.flag) || !slices.Contains(p.Args, "new-model") || len(p.Args) < 3 {
			t.Fatalf("override discarded other arguments or kept old selectors: %q", p.Args)
		}
	}
	for _, name := range []string{"-unsafe", "two words", "gpt-*", "x\n--permission-mode"} {
		if _, err := taskModelProfile(model.Profile{Engine: "claude"}, name); err == nil {
			t.Fatalf("accepted invalid model %q", name)
		}
	}
}

func modelTierTaskFixture(t *testing.T) (string, string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	t.Setenv("LOOM_CLI_PATH", dir)
	profiles := []model.Profile{
		{Name: "Writer", Command: "fake-cc", Engine: "claude", Args: []string{"--model", "old"}, NativeHome: filepath.Join(dir, ".claude")},
		{Name: "Analyst", Command: "fake-code", Engine: "codex", Args: []string{"-m", "old"}, NativeHome: filepath.Join(dir, ".codex")},
	}
	b, _ := json.Marshal(map[string]any{"profiles": profiles})
	path, _ := ConfigPath()
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(dir, "calls")
	fakeCLI(t, filepath.Join(dir, "fake-cc"), filepath.Join(dir, "claude-calls"), jsonLines(t, claudeStream(reportBlock, false)...), reportBlock, "", 0)
	fakeCLI(t, filepath.Join(dir, "fake-code"), rec, jsonLines(t,
		object{"type": "thread.started", "thread_id": "th-tier"},
		object{"type": "item.completed", "item": object{"type": "agent_message", "text": reportBlock}},
		object{"type": "turn.completed"}), reportBlock, "", 0)
	return dir, rec
}

func TestTaskModelTierDispatchAndContinuation(t *testing.T) {
	if isolate(t) {
		return
	}
	dir, rec := modelTierTaskFixture(t)
	writeRoles(t, []Role{{Name: "reviewer", CLI: "Writer", Autonomy: AutonomyReadonly}})
	tier := initialModelTier("gpt-6.1-sol")
	tier.ID, tier.CLI, tier.Model = "engineering", "Analyst", "gpt-6.1-sol"
	if err := SaveModelTiers([]ModelTier{tier}); err != nil {
		t.Fatal(err)
	}
	runner := testRunner(t, dir)
	for _, spec := range []TaskSpec{{Tier: tier.ID, CLI: "Writer"}, {Tier: tier.ID, Model: "other"}} {
		if _, err := StartTaskSpec(spec, runner); err == nil {
			t.Fatalf("conflicting selectors were accepted: %+v", spec)
		}
	}
	done := tasker{t}.await(StartTaskSpec(TaskSpec{Role: "reviewer", Tier: tier.ID, Workdir: dir, Prompt: "review fixture"}, runner))
	if done.Model != tier.Model || done.Profile != "Analyst" || done.Autonomy != AutonomyReadonly || done.Role != "reviewer" {
		t.Fatalf("tier changed role permissions or selected wrong model: %+v", done)
	}
	if err := SaveModelTiers([]ModelTier{}); err != nil {
		t.Fatal(err)
	}
	next := tasker{t}.await(SendTask(done.ID, "review again", runner))
	if next.Model != tier.Model || next.SessionID != done.SessionID {
		t.Fatalf("continuation lost its model/session when tiers changed: %+v", next)
	}
	reported := next
	reported.AutoLimit, reported.AutoContinue = 1, 1
	if reported.Report == nil || autoContinueReason(reported) != "" {
		t.Fatal("a reported result must not trigger automatic continuation")
	}
	// The automatic continuation must follow a genuinely unreported round,
	// rather than relabel a persisted reported result in memory.
	text := "review completed without a result frame"
	fakeCLI(t, filepath.Join(dir, "fake-code"), rec, jsonLines(t,
		object{"type": "thread.started", "thread_id": "th-tier"},
		object{"type": "item.completed", "item": object{"type": "agent_message", "text": text}},
		object{"type": "turn.completed"}), text, "", 0)
	again := tasker{t}.await(AgainTask(next.ID, TaskSpec{}, runner))
	if again.Model != tier.Model {
		t.Fatalf("--again lost selected model: %+v", again)
	}
	again, err := updateTask(again.ID, func(cur *TaskMeta) bool {
		cur.AutoLimit, cur.AutoContinue, cur.AutoPending = 1, 1, true
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Outcome != OutcomeUnreported || autoContinueReason(again) != autoUnreported {
		t.Fatalf("automatic continuation fixture is not eligible: %+v", again)
	}
	auto := tasker{t}.await(startAutoContinue(again, autoUnreported))
	if auto.Model != tier.Model || auto.SessionID != again.SessionID {
		t.Fatalf("automatic continuation lost model/session: %+v", auto)
	}
	for i := 0; i < 4; i++ {
		args := argList(t, rec, i)
		if !slices.Contains(args, tier.Model) || slices.Contains(args, "old") || !strings.Contains(strings.Join(args, " "), "read-only") || !slices.Contains(args, "features.multi_agent=false") {
			t.Fatalf("dispatch %d lost native model or readonly boundary: %q", i, args)
		}
	}
	for _, spec := range []TaskSpec{{Tier: "missing"}, {Tier: tier.ID, Model: "other"}, {CLI: "Analyst", Model: "-bad"}} {
		if _, err := StartTaskSpec(spec, runner); err == nil {
			t.Fatalf("bad selection started: %+v", spec)
		}
	}
}

func TestLeadModelTierOrchestrationContract(t *testing.T) {
	if isolate(t) {
		return
	}
	modelTierTaskFixture(t)
	text, err := LeadPromptFor("/fixture/argo")
	if err != nil || strings.Contains(text, "{{") || !strings.Contains(text, "--tier 'Analyst/old'") {
		t.Fatalf("missing table or unresolved placeholders: %v\n%s", err, text)
	}
	for _, want := range []string{"不等用户说", "不限量档位有活在跑", "不向用户询问派几个、派给谁", "只有 quota=limited 的档位受额度约束", "不臆设额度门槛", "最多 L3", "按难度选档", "上级核实现场后升档重派", "第一行写", "什么情况上报", "只有三类继续上报", "不可逆且代价高", "预授权范围内", "线上变更、发布、配置修改不外派", "同一个仓库或文件同一时间只能有一个写入者", "task wait <id…> --any", "退出码 0", "124 是观察超时", "task events", "task ack", "task answer", "ledger list --open", "可展开的团队面板"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing orchestration contract %q", want)
		}
	}
	for _, prefix := range []string{"ds", "kimi", "gemini", "doubao", "kiro", "trae"} {
		if strings.Contains(defaultLeadPrompt, prefix+"cc") {
			t.Errorf("default prompt contains a personal wrapper name")
		}
	}
	if utf8.RuneCountInString(defaultLeadPrompt) > 8000 {
		t.Fatal("lead template exceeds its 8000-character budget")
	}
}

func TestModelTierPromptQuotesShellArguments(t *testing.T) {
	if isolate(t) {
		return
	}
	dir, _ := modelTierTaskFixture(t)
	tier := initialModelTier("gpt-6.1-sol")
	tier.ID, tier.CLI = "review' $(touch quote-marker) `uname`", "Analyst"
	if err := SaveModelTiers([]ModelTier{tier}); err != nil {
		t.Fatal(err)
	}
	text := modelTiersSection()
	_, line, found := strings.Cut(text, "\n- ")
	if !found {
		t.Fatal("missing task selection line")
	}
	arg, _, _ := strings.Cut(line, " → ")
	cmd := exec.Command("/bin/sh", "-c", "set -- "+arg+`; printf '%s\n' "$1" "$2"`)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil || string(out) != "--tier\n"+tier.ID+"\n" {
		t.Fatalf("copying the prompt changed the tier argument: %q %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "quote-marker")); !os.IsNotExist(err) {
		t.Fatal("the tier ID ran a command substitution")
	}
}

// A broken config.json must reach the lead prompt as a catalog error, not as
// a table where every saved CLI looks unavailable.
func TestModelTiersSectionReportsCatalogError(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	tier := initialModelTier("gpt-6.1-sol")
	tier.ID, tier.CLI, tier.Model = "engineering", "Codex", "gpt-6.1-sol"
	if err := SaveModelTiers([]ModelTier{tier}); err != nil {
		t.Fatal(err)
	}
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	text := modelTiersSection()
	if !strings.Contains(text, "模型档位表读取失败") || strings.Contains(text, "CLI 不可用") {
		t.Fatalf("lead prompt hid the catalog error: %s", text)
	}
}
