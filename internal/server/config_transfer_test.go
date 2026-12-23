package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/configfile"
	"loom/internal/configxfer"
	"loom/internal/fetch"
	"loom/internal/heal"
	"loom/internal/notify"
	"loom/internal/paths"
	"loom/internal/quickcommands"
	"loom/internal/tpsmeter"
	"loom/internal/usagestats"
	"loom/internal/worktreesetup"
)

// fakeConfirm stands in for a feature-owned switch and records every write.
type fakeConfirm struct {
	on    bool
	calls []bool
	err   error
}

func (f *fakeConfirm) SetConfirmBeforeEdit(v bool) error {
	f.calls = append(f.calls, v)
	if f.err != nil {
		return f.err
	}
	f.on = v
	return nil
}

// longInit is longer than any preview excerpt and has multi-byte text.
var longInit = "set -e\nmake deps\n" + strings.Repeat("echo 初始化步骤完成；", 12)

// Credentials the fixture stores; none may appear in an export.
var fixtureSecrets = []string{"pw-XYZ", "TOK-123", "Q-SECRET", "SECRET-ABC", "HOOKTOKEN", "SIGNSECRET"}

type transferFixture struct {
	e       *env
	confirm *fakeConfirm
	notify  *notify.Service
	a, b    string // repositories; a is the project
	project string
	cli     string // absolute path of a configured CLI
}

// newTransferFixture gives every section of the export something to carry,
// including one credential each that the export must leave out.
func newTransferFixture(t *testing.T) *transferFixture {
	e := newHandlerEnv(t, New)
	e.s.ExtConfigKeys = []ExtConfigKey{{
		Key: "example.ext", Label: "示例扩展",
		Set: func(v bool) error {
			return configfile.Update(func(cfg map[string]json.RawMessage) error {
				b, err := json.Marshal(v)
				if err != nil {
					return err
				}
				cfg["example.ext"] = b
				return nil
			})
		},
	}}
	f := &transferFixture{e: e, confirm: &fakeConfirm{on: true}}
	f.a, f.b = e.repos()
	f.project = quickTestProject(t, e, f.a)
	f.cli = filepath.Join(e.home, "bin", "my cc")
	write(t, f.cli, "#!/bin/sh\n")
	cfgDir, _ := paths.ConfigDir()
	cfg := map[string]any{
		"profiles": []map[string]any{
			{"name": "我的 CC", "engine": "claude", "command": f.cli, "args": []string{"--model", "opus"}},
			{"name": "Key CC", "engine": "claude", "command": "keycc", "args": []string{"--api-key", "SECRET-ABC"}},
		},
		"example.ext": false,
		"network":     map[string]any{"mode": "custom", "proxy": "http://user:pw-XYZ@127.0.0.1:7890"},
		"tps":         map[string]any{"gatewayMetricsURL": "https://gw.example.com/metrics"},
		"heal": map[string]any{"rules": []map[string]any{
			{"id": "r1", "match": "x", "command": []string{"echo", "hi"}},
			{"id": "r2", "match": "y", "command": []string{"login", "--token", "TOK-123"}},
		}},
		"unknown": "kept out",
	}
	b, _ := json.Marshal(cfg)
	write(t, filepath.Join(cfgDir, "config.json"), string(b))
	if err := providers.SaveRoles([]providers.Role{
		{Name: "writer", CLI: "Codex", Desc: "写文档", Autonomy: providers.AutonomyReadonly, Check: "make verify"},
		{Name: "leaky", CLI: "Codex", Autonomy: providers.AutonomyReadonly, Check: "curl -H 'Authorization: Bearer abcdefghijklmn' https://ci"},
	}); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "构建 *?[x]", "command": "make build"}), nil)
	e.api(http.MethodPost, "/api/quick-commands", quickBody(f.project, map[string]any{"name": "测试", "command": "go test ./...", "cwd": map[string]any{"kind": "path", "path": f.a}}), nil)
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "登录", "command": "export API_TOKEN=Q-SECRET"}), nil)
	if _, err := worktreesetup.SaveConfig(f.a, worktreesetup.Config{Init: longInit, Copy: []string{".env.local"}, Check: "go vet ./..."}); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.SaveConfig(f.b, worktreesetup.Config{Init: "npm ci", Check: "npm test"}); err != nil {
		t.Fatal(err)
	}
	plan, limit, errs := true, 5, true
	if _, err := e.s.continues.updateSettings(&plan, &limit, &errs); err != nil {
		t.Fatal(err)
	}
	n, err := notify.New(notify.Options{ConfigFile: filepath.Join(cfgDir, "notify.json")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	secret := "SIGNSECRET"
	if _, err := n.SetTargets(nil, []notify.TargetRequest{{Name: "飞书群", Kind: notify.KindLark, URL: "https://open.feishu.cn/open-apis/bot/v2/hook/HOOKTOKEN", Secret: &secret, Events: []string{notify.EventAgentQuestion}}}); err != nil {
		t.Fatal(err)
	}
	f.notify = n
	e.s.ConfigSwitches = []ConfigSwitch{{ID: "confirmBeforeEdit", Label: "Agent 改文件前要我确认", File: statePath("ide-settings.json"),
		Get: func() (bool, error) { return f.confirm.on, nil }, Set: f.confirm.SetConfirmBeforeEdit}}
	e.s.ConfigNotify = n
	return f
}

func (f *transferFixture) export() (configxfer.Machine, string) {
	f.e.t.Helper()
	w := f.e.do(http.MethodGet, "/api/config/export", nil, bearer)
	if w.Code != http.StatusOK {
		f.e.t.Fatalf("export: %d %s", w.Code, w.Body)
	}
	var m configxfer.Machine
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		f.e.t.Fatal(err)
	}
	return m, w.Body.String()
}

// becomeOtherHost replaces this host's configuration with another host's:
// files gone, switches the other way, the notification target pointing
// elsewhere with other events.
func (f *transferFixture) becomeOtherHost() {
	t := f.e.t
	cfgDir, _ := paths.ConfigDir()
	for _, p := range []string{filepath.Join(cfgDir, "config.json"), filepath.Join(cfgDir, "roles.json"), f.e.s.quick.Path()} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	wp, _ := worktreesetup.StatePath()
	if err := os.Remove(wp); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.SaveNetworkSettings(fetch.NetworkSettings{Mode: "custom", Proxy: "http://user:OLD@127.0.0.1:7890", NoProxy: []string{"corp.example"}}); err != nil {
		t.Fatal(err)
	}
	plan, limit, errs := false, 3, false
	if _, err := f.e.s.continues.updateSettings(&plan, &limit, &errs); err != nil {
		t.Fatal(err)
	}
	f.confirm.on = false
	if _, err := f.notify.SetTargets(nil, []notify.TargetRequest{{Name: "飞书群", Kind: notify.KindLark, URL: "https://open.feishu.cn/open-apis/bot/v2/hook/OTHER", Events: []string{notify.EventAgentError}}}); err != nil {
		t.Fatal(err)
	}
}

type previewSection struct {
	ID    string            `json:"id"`
	Token string            `json:"token"`
	Items []configxfer.Item `json:"items"`
}

func (f *transferFixture) preview(m configxfer.Machine) []previewSection {
	f.e.t.Helper()
	var out struct {
		Sections []previewSection `json:"sections"`
	}
	f.e.api(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": m}, &out)
	return out.Sections
}

func importBody(m configxfer.Machine, plans []previewSection) map[string]any {
	apply, tokens := map[string]any{}, map[string]string{}
	for _, p := range plans {
		apply[p.ID] = map[string]bool{"overwrite": true}
		tokens[p.ID] = p.Token
	}
	return map[string]any{"machine": m, "apply": apply, "tokens": tokens, "page": map[string]any{"loom.settings": `{"termFont":14}`}}
}

type importResult struct {
	Backup  string `json:"backup"`
	Results []struct {
		ID, Status, Error string
		Applied           []string
	} `json:"results"`
}

func TestConfigExportLeavesCredentialsOut(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, body := f.export()
	for _, s := range fixtureSecrets {
		if strings.Contains(body, s) {
			t.Errorf("export carries %q", s)
		}
	}
	if strings.Contains(body, "kept out") || strings.Contains(body, "open.feishu.cn") {
		t.Errorf("export carries an unlisted key or a target address: %s", body)
	}
	var labels []string
	for _, o := range m.Omitted {
		labels = append(labels, o.Label)
	}
	if got := strings.Join(labels, ","); got != "Key CC,远程代理的密码,自愈规则 r2,leaky,登录" {
		t.Fatalf("omitted: %s", got)
	}
}

// BG58-01: every field that runs on the importing host goes through the
// credential filter, one field per case (the shared fixture covers a shell
// command, a role check, a profile argument and a heal rule).
func TestConfigExportFiltersCredentialsInEveryRunField(t *testing.T) {
	if isolate(t) {
		return
	}
	const secret = "export API_TOKEN=ZZ-SECRET"
	quick := func(fields map[string]any) func(*env, string) {
		return func(e *env, _ string) {
			body := quickBody("", fields)
			delete(body, "target")
			e.api(http.MethodPost, "/api/quick-commands", body, nil)
		}
	}
	worktree := func(c worktreesetup.Config) func(*env, string) {
		return func(e *env, repo string) {
			if _, err := worktreesetup.SaveConfig(repo, c); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name, section string
		setup         func(e *env, repo string)
	}{
		{"agent prompt", "quickCommands", quick(map[string]any{"kind": "agent", "cli": "Fixture CLI", "prompt": secret, "cwd": map[string]any{"kind": "project"}})},
		{"message text", "quickCommands", quick(map[string]any{"kind": "message", "text": secret})},
		{"worktree init", "worktreeSetup", worktree(worktreesetup.Config{Init: secret})},
		{"worktree archive", "worktreeSetup", worktree(worktreesetup.Config{Init: "npm ci", Archive: secret})},
		{"worktree check", "worktreeSetup", worktree(worktreesetup.Config{Init: "npm ci", Check: secret})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			repo, _ := e.repos()
			cfgDir, _ := paths.ConfigDir()
			write(t, filepath.Join(cfgDir, "config.json"), `{"profiles":[{"name":"Fixture CLI","engine":"other","command":"/bin/sh"}]}`)
			c.setup(e, repo)
			w := e.do(http.MethodGet, "/api/config/export", nil, bearer)
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "ZZ-SECRET") {
				t.Fatalf("export carries the credential: %d %s", w.Code, w.Body)
			}
			var m configxfer.Machine
			if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
				t.Fatal(err)
			}
			if len(m.Omitted) != 1 || m.Omitted[0].Section != c.section {
				t.Fatalf("omitted: %+v", m.Omitted)
			}
		})
	}
}

// BG58-01: a new Agent or message quick command lists the text it sends in
// the preview's runs, like a shell command's (the shared preview test has
// only shell commands).
func TestConfigPreviewListsQuickCommandTexts(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	cfgDir, _ := paths.ConfigDir()
	write(t, filepath.Join(cfgDir, "config.json"), `{"profiles":[{"name":"Fixture CLI","engine":"other","command":"/bin/sh"}]}`)
	for _, fields := range []map[string]any{
		{"name": "开场", "kind": "agent", "cli": "Fixture CLI", "prompt": "先读 README", "cwd": map[string]any{"kind": "project"}},
		{"name": "复核", "kind": "message", "text": "先跑相关单测"},
	} {
		body := quickBody("", fields)
		delete(body, "target")
		e.api(http.MethodPost, "/api/quick-commands", body, nil)
	}
	f := &transferFixture{e: e}
	m, _ := f.export()
	if err := os.Remove(e.s.quick.Path()); err != nil {
		t.Fatal(err)
	}
	runs := map[string]string{}
	for _, p := range f.preview(m) {
		for _, it := range p.Items {
			for _, r := range it.Runs {
				runs[p.ID+" "+it.Label+" "+r.Label] = r.Text
			}
		}
	}
	want := map[string]string{
		"quickCommands 开场 开场 prompt（发给 Fixture CLI）": "先读 README",
		"quickCommands 复核 发给 Agent 的消息":              "先跑相关单测",
	}
	for k, v := range want {
		if runs[k] != v {
			t.Errorf("%s: %q, want %q (runs %v)", k, runs[k], v, runs)
		}
	}
}

// Every section round-trips: export, become another host, preview, import.
func TestConfigImportRoundTripsEverySection(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	// The other Mac reaches the same project through a symlinked path
	// (macOS /tmp is /private/tmp); the repository b does not exist there.
	link := filepath.Join(f.e.home, "link-a")
	if err := os.Symlink(f.a, link); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	raw = []byte(strings.ReplaceAll(string(raw), f.a, link))
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	f.becomeOtherHost()
	if err := os.RemoveAll(f.b); err != nil {
		t.Fatal(err)
	}

	plans := f.preview(m)
	status := map[string]string{}
	for _, p := range plans {
		for _, it := range p.Items {
			status[p.ID+" "+it.Label] = it.Status
		}
	}
	want := map[string]string{
		"profiles 我的 CC": "new", "switches 示例扩展": "new", "switches 远程代理": "differs",
		"switches TPS 网关校准": "new", "switches 上游错误自愈规则": "new", "roles writer": "new",
		"quickCommands 构建 *?[x]": "new", "quickCommands 命令项目 · 测试": "new",
		"worktreeSetup " + link: "new", "worktreeSetup " + f.b: "skipped",
		"agentSwitches Agent 改文件前要我确认": "differs", "autoContinue 自动续跑（计划没做完时、出错后）": "differs", "notify 飞书群": "differs",
	}
	for k, v := range want {
		if status[k] != v {
			t.Errorf("%s: %q, want %q (all: %v)", k, status[k], v, status)
		}
	}
	if len(status) != len(want) {
		t.Errorf("items: %v", status)
	}

	var res importResult
	f.e.api(http.MethodPost, "/api/config/import", importBody(m, plans), &res)
	for _, r := range res.Results {
		if r.Status != "done" {
			t.Fatalf("result: %+v", res.Results)
		}
	}

	profiles, _ := providers.ConfiguredProfiles()
	if len(profiles) != 1 || profiles[0].Command != f.cli || strings.Join(profiles[0].Args, " ") != "--model opus" {
		t.Errorf("profiles: %+v", profiles)
	}
	if cfg, _, _ := configfile.Read(); string(cfg["example.ext"]) != "false" {
		t.Errorf("example.ext: %s", string(cfg["example.ext"]))
	}
	if st, _ := fetch.LoadNetworkSettings(); st.Proxy != "http://user:OLD@127.0.0.1:7890" {
		t.Errorf("proxy (password kept from this host): %q", st.Proxy)
	}
	if g, _ := tpsmeter.LoadGatewaySettings(); g.MetricsURL != "https://gw.example.com/metrics" {
		t.Errorf("tps: %+v", g)
	}
	if rules, def, _, _ := heal.Rules(); def || len(rules) != 1 || rules[0].ID != "r1" {
		t.Errorf("heal: %+v", rules)
	}
	if r, err := providers.FindRole("writer"); err != nil || r.Desc != "写文档" {
		t.Errorf("roles: %+v %v", r, err)
	}
	global, projects, _ := f.e.s.quick.All()
	if len(global) != 1 || global[0].Name != "构建 *?[x]" || len(projects[f.project]) != 1 || projects[f.project][0].CWD.Path == "" {
		t.Errorf("quick: %+v %+v", global, projects)
	}
	if cfg, _, _ := worktreesetup.LoadConfig(f.a); cfg.Init != longInit || cfg.Check != "go vet ./..." {
		t.Errorf("worktree setup: %+v", cfg)
	}
	if strings.Join(fmtBools(f.confirm.calls), ",") != "true" {
		t.Errorf("confirm writes: %v", f.confirm.calls)
	}
	if st, _ := f.e.s.continues.settingsSnapshot(); !st.Plan || st.PlanLimit != 5 || !st.Errors {
		t.Errorf("continue: %+v", st)
	}
	targets := f.notify.ExportTargetOptions()
	if len(targets) != 1 || strings.Join(targets[0].Events, ",") != notify.EventAgentQuestion {
		t.Errorf("notify: %+v", targets)
	}
	b, _ := os.ReadFile(f.notify.ConfigFile())
	if !strings.Contains(string(b), "hook/OTHER") {
		t.Errorf("notify address replaced: %s", b)
	}
	// The backup holds this host's files as they were before the import.
	if b, _ := os.ReadFile(filepath.Join(res.Backup, "config.json")); !strings.Contains(string(b), "OLD") {
		t.Errorf("config.json backup: %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(res.Backup, "page.json")); !strings.Contains(string(b), "termFont") {
		t.Errorf("page backup: %s", b)
	}

	// A second preview of the same file finds nothing left to write.
	for _, p := range f.preview(m) {
		for _, it := range p.Items {
			if it.Status != "same" && it.Status != "skipped" {
				t.Errorf("after import %s %s: %s", p.ID, it.Label, it.Status)
			}
		}
	}
}

func fmtBools(list []bool) []string {
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = map[bool]string{true: "true", false: "false"}[v]
	}
	return out
}

// The host changes between the preview the user confirmed and the import:
// nothing is written, not even a backup.
func TestConfigImportRefusesAChangedHost(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	f.becomeOtherHost()
	plans := f.preview(m)
	if err := providers.SaveRoles([]providers.Role{{Name: "late", CLI: "Codex", Autonomy: providers.AutonomyReadonly}}); err != nil {
		t.Fatal(err)
	}
	w := f.e.do(http.MethodPost, "/api/config/import", importBody(m, plans), bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "config_changed") || !strings.Contains(w.Body.String(), "角色") {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(f.e.s.quick.Path()); !os.IsNotExist(err) {
		t.Errorf("quick commands written: %v", err)
	}
	root, _ := paths.State("config-backups")
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("backup made: %v", err)
	}
}

// A write fails half way: the sections before it stay written, the rest do
// not run, nothing temporary is left, and the same import then completes.
func TestConfigImportStopsAtAFailedWriteAndRetries(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	f.becomeOtherHost()
	f.confirm.err = os.ErrPermission
	var res importResult
	f.e.api(http.MethodPost, "/api/config/import", importBody(m, f.preview(m)), &res)
	got := map[string]string{}
	for _, r := range res.Results {
		got[r.ID] = r.Status
	}
	if got["worktreeSetup"] != "done" || got["agentSwitches"] != "failed" || got["autoContinue"] != "notRun" || got["notify"] != "notRun" {
		t.Fatalf("results: %+v", res.Results)
	}
	if st, _ := f.e.s.continues.settingsSnapshot(); st.Plan {
		t.Errorf("a section after the failure ran: %+v", st)
	}
	cfgDir, _ := paths.ConfigDir()
	stateDir, _ := paths.State("")
	for _, dir := range []string{cfgDir, stateDir, filepath.Dir(res.Backup)} {
		list, _ := os.ReadDir(dir)
		for _, d := range list {
			if strings.HasPrefix(d.Name(), ".") && !strings.HasSuffix(d.Name(), ".lock") {
				t.Errorf("left behind: %s/%s", dir, d.Name())
			}
		}
	}

	f.confirm.err = nil
	res = importResult{}
	f.e.api(http.MethodPost, "/api/config/import", importBody(m, f.preview(m)), &res)
	for _, r := range res.Results {
		if r.Status != "done" {
			t.Fatalf("retry: %+v", res.Results)
		}
		if r.ID == "profiles" && len(r.Applied) != 0 {
			t.Errorf("retry rewrote an imported section: %+v", r)
		}
	}
	if !f.confirm.on {
		t.Error("retry did not write the failed section")
	}
	if st, _ := f.e.s.continues.settingsSnapshot(); !st.Plan || st.PlanLimit != 5 {
		t.Errorf("retry continue: %+v", st)
	}
}

// Without overwrite a different item keeps this host's value; a section the
// Argo does not know is refused before anything is read.
func TestConfigImportSkipsSameNamesAndUnknownSections(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	f.becomeOtherHost()
	plans := f.preview(m)
	body := importBody(m, plans)
	body["apply"] = map[string]any{"autoContinue": map[string]bool{"overwrite": false}, "roles": map[string]bool{"overwrite": false}}
	var res importResult
	f.e.api(http.MethodPost, "/api/config/import", body, &res)
	if st, _ := f.e.s.continues.settingsSnapshot(); st.Plan {
		t.Errorf("skip overwrote: %+v", st)
	}
	if _, err := providers.FindRole("writer"); err != nil {
		t.Errorf("new role not added: %v", err)
	}
	if _, err := os.Stat(f.e.s.quick.Path()); !os.IsNotExist(err) {
		t.Errorf("an unselected section was written: %v", err)
	}
	// A notification target this host does not have cannot be created
	// without its address: skipped, never written.
	if _, err := f.notify.SetTargets(nil, []notify.TargetRequest{{Name: "别的群", Kind: notify.KindLark, URL: "https://open.feishu.cn/open-apis/bot/v2/hook/OTHER", Events: []string{notify.EventAgentError}}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range f.preview(m) {
		if p.ID == "notify" && (p.Items[0].Status != "skipped" || !strings.Contains(p.Items[0].Reason, "凭据需重新填写")) {
			t.Errorf("missing target: %+v", p.Items[0])
		}
	}
	m.Sections["fromTheFuture"] = []configxfer.Entry{{Key: "k", Value: json.RawMessage(`1`)}}
	if w := f.e.do(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": m}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown section: %d %s", w.Code, w.Body)
	}
}

// BG58-01: what an import makes this host run is shown in full, for new
// items and, field by field, for different ones; nothing else carries a run.
func TestConfigPreviewShowsWhatWillRunHere(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	f.becomeOtherHost()
	// Same check here, other init: only the init is a changed run.
	if _, err := worktreesetup.SaveConfig(f.a, worktreesetup.Config{Init: "make old", Copy: []string{".env.local"}, Check: "go vet ./..."}); err != nil {
		t.Fatal(err)
	}
	runs := map[string]string{}
	var changed []string
	for _, p := range f.preview(m) {
		for _, it := range p.Items {
			for _, r := range it.Runs {
				runs[p.ID+" "+it.Label+" "+r.Label] = r.Text + "|" + r.Current
			}
			if it.Status == configxfer.StatusDiffers && p.ID == "worktreeSetup" {
				for _, c := range it.Changes {
					changed = append(changed, c.Path)
				}
			}
		}
	}
	want := map[string]string{
		"profiles 我的 CC 启动命令":                         "'" + f.cli + "' --model opus|",
		"switches 上游错误自愈规则 自愈规则 r1":                   "echo hi|",
		"roles writer 复核命令":                           "make verify|",
		"quickCommands 构建 *?[x] 命令":                   "make build|",
		"quickCommands 命令项目 · 测试 命令":                  "go test ./...|",
		"worktreeSetup " + f.a + " 初始化脚本（新建工作树时自动执行）": longInit + "|make old",
		"worktreeSetup " + f.b + " 初始化脚本（新建工作树时自动执行）": "npm ci|",
		"worktreeSetup " + f.b + " 复核命令（后台任务完成后自动执行）": "npm test|",
	}
	for k, v := range want {
		if runs[k] != v {
			t.Errorf("%s: %q, want %q", k, runs[k], v)
		}
	}
	if len(runs) != len(want) {
		t.Errorf("runs: %v", runs)
	}
	if strings.Join(changed, ",") != "init" {
		t.Errorf("changed fields: %v", changed)
	}
}

// BG482-02: an autoContinue entry without errors (or with null) is
// invalid, not "leave this host's switch alone".
func TestConfigPreviewSkipsAContinueEntryWithoutErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	for _, v := range []string{`{"plan":true,"planLimit":2}`, `{"plan":true,"planLimit":2,"errors":null}`} {
		m := configxfer.Machine{Sections: map[string][]configxfer.Entry{"autoContinue": {{Key: "plan", Label: "x", Value: json.RawMessage(v)}}}}
		it := f.preview(m)[0].Items[0]
		if it.Status != configxfer.StatusSkipped || it.Reason != "已跳过：内容无效" {
			t.Errorf("%s: %+v", v, it)
		}
	}
}

// A failed write of the settings leaves the engine on this host's values
// (no half-applied import in memory), nothing temporary on disk, and the
// same entry then applies.
func TestConfigImportOfContinueSettingsIsAllOrNothing(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	f.becomeOtherHost()
	before, _ := f.e.s.continues.settingsSnapshot()
	path := statePath("auto-continue.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(path, "block"), "x") // rename onto a non-empty directory fails
	sec := f.e.s.continueSection()
	if err := sec.apply(m.Sections["autoContinue"]); err == nil {
		t.Fatal("apply over a blocked file succeeded")
	}
	if st, _ := f.e.s.continues.settingsSnapshot(); st != before {
		t.Errorf("after a failed write: %+v, want %+v", st, before)
	}
	list, _ := os.ReadDir(filepath.Dir(path))
	for _, d := range list {
		if strings.HasPrefix(d.Name(), ".") && !strings.HasSuffix(d.Name(), ".lock") {
			t.Errorf("left behind: %s", d.Name())
		}
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := sec.apply(m.Sections["autoContinue"]); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.e.s.continues.settingsSnapshot(); !st.Plan || st.PlanLimit != 5 || !st.Errors {
		t.Errorf("retry: %+v", st)
	}
}

func TestConfigTransferLegacyAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/false")
	t.Cleanup(providers.WaitDetectedCLIs)
	path, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, `{"profiles":[{"command":"persona","args":["file"]}]}`)
	p := model.Profile{Command: "persona", NativeHome: t.TempDir(), Alias: true, Hidden: true}
	old, err := entryOf(p.Command, p.Command, p, p.NativeHome)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	t.Cleanup(s.bg.Wait)
	plan := func(entries ...configxfer.Entry) configPlan {
		t.Helper()
		m := configxfer.Machine{Sections: map[string][]configxfer.Entry{"profiles": entries}}
		plans, _, err := s.planConfig(m, nil, true)
		if err != nil || len(plans) != 1 || len(plans[0].Items) != len(entries) {
			t.Fatalf("plan: %+v, %v", plans, err)
		}
		return plans[0]
	}
	current := old
	current.Key = providers.ProfileID(p)
	for _, pair := range [][]configxfer.Entry{{old, current}, {current, old}} {
		for i, item := range plan(pair...).Items {
			if item.Key != pair[i].Key || item.Key == old.Key && item.Status != configxfer.StatusSkipped ||
				item.Key == current.Key && item.Status != configxfer.StatusNew {
				t.Errorf("colliding keys: %+v", item)
			}
		}
	}
	wrongKey, missingPath := old, old
	wrongKey.Key, missingPath.Paths = "unrelated", nil
	for _, entry := range []configxfer.Entry{wrongKey, missingPath} {
		if item := plan(entry).Items[0]; item.Status != configxfer.StatusSkipped {
			t.Errorf("accepted invalid legacy alias: %+v", item)
		}
	}
	preview := plan(old)
	if item := preview.Items[0]; item.Key != current.Key || item.Status != configxfer.StatusNew {
		t.Fatalf("alias would overwrite file: %+v", item)
	}
	if err := s.profilesSection().apply(preview.entries); err != nil {
		t.Fatal(err)
	}
	list, err := providers.ConfiguredProfiles()
	if err != nil || len(list) != 2 || list[0].Alias || strings.Join(list[0].Args, " ") != "file" ||
		!list[1].Alias || !list[1].Hidden || list[1].NativeHome != p.NativeHome {
		t.Fatalf("legacy import: %+v, %v", list, err)
	}
}

func TestConfigTransferKeepsAliasAndFileOverrides(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/false")
	t.Cleanup(providers.WaitDetectedCLIs)
	path, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, `{"profiles":[{"command":"persona","alias":true,"hidden":true},{"command":"persona","args":["--model","file"]}]}`)
	s := &Server{}
	t.Cleanup(s.bg.Wait)
	sec := s.profilesSection()
	entries, _, err := sec.export()
	if err != nil || len(entries) != 2 {
		t.Fatalf("export: %+v, %v", entries, err)
	}
	m := configxfer.Machine{Sections: map[string][]configxfer.Entry{"profiles": entries}}
	if err := m.Validate(); err != nil {
		t.Errorf("alias and file export keys collided: %v", err)
	}
	for _, entry := range entries {
		if reason := sec.skip(entry); reason != "" {
			t.Errorf("exported profile rejected on import: %s", reason)
		}
	}
	write(t, path, `{"profiles":[]}`)
	if err := sec.apply(entries); err != nil {
		t.Fatal(err)
	}
	list, err := providers.ConfiguredProfiles()
	if err != nil || len(list) != 2 || !list[0].Alias || !list[0].Hidden || list[1].Alias || strings.Join(list[1].Args, " ") != "--model file" {
		t.Errorf("import merged alias and file overrides: %+v, %v", list, err)
	}
}

// BG482-01: a profile is its name. Two profiles of one command export,
// preview and import side by side; a host profile of the same command under
// another name is a different item and stays.
func TestConfigImportKeepsProfilesOfOneCommandApart(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	setProfiles := func(list ...map[string]any) {
		cfgDir, _ := paths.ConfigDir()
		b, _ := json.Marshal(map[string]any{"profiles": list})
		write(t, filepath.Join(cfgDir, "config.json"), string(b))
	}
	prof := func(name, command string, args ...string) map[string]any {
		return map[string]any{"name": name, "engine": "claude", "command": command, "args": args}
	}
	unnamed := func(args ...string) map[string]any { return map[string]any{"command": "codex", "args": args} }
	setProfiles(prof("Opus", f.cli, "--model", "opus"), prof("Sonnet", f.cli, "--model", "sonnet"), unnamed("--search"))
	m, _ := f.export()
	keys := []string{}
	for _, e := range m.Sections["profiles"] {
		keys = append(keys, e.Key)
	}
	if strings.Join(keys, ",") != "Opus,Sonnet,codex" {
		t.Fatalf("keys: %v", keys)
	}
	setProfiles(prof("Opus", f.cli, "--model", "old"), prof("Haiku", f.cli, "--model", "haiku"), unnamed("--old"))
	plans := f.preview(m)
	status := map[string]string{}
	for _, p := range plans {
		for _, it := range p.Items {
			if p.ID == "profiles" {
				status[it.Key] = it.Status
			}
		}
	}
	if status["Opus"] != "differs" || status["Sonnet"] != "new" || status["codex"] != "differs" || len(status) != 3 {
		t.Fatalf("preview: %v", status)
	}
	body := importBody(m, plans)
	body["apply"] = map[string]any{"profiles": map[string]bool{"overwrite": true}}
	var res importResult
	f.e.api(http.MethodPost, "/api/config/import", body, &res)
	if len(res.Results) != 1 || res.Results[0].Status != "done" {
		t.Fatalf("import: %+v", res.Results)
	}
	got := map[string]string{}
	list, _ := providers.ConfiguredProfiles()
	for _, p := range list {
		got[p.Name+"|"+p.Command] = strings.Join(p.Args, " ")
	}
	want := map[string]string{"Opus|" + f.cli: "--model opus", "Haiku|" + f.cli: "--model haiku", "|codex": "--search", "Sonnet|" + f.cli: "--model sonnet"}
	if len(got) != len(want) || len(list) != len(want) {
		t.Fatalf("profiles: %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
}

// The TPS gateway URL carries its credential in its query string or userinfo;
// the whole item is omitted (not re-exported under another field name) and
// recorded in Omitted, so an export file never takes the secret off host.
func TestConfigExportOmitsTPSURLCredentials(t *testing.T) {
	if isolate(t) {
		return
	}
	cases := []struct {
		name       string
		rawURL     string
		secret     string
		acceptedBy bool // the current Validate accepts this value on save
	}{
		{"query token", "https://metrics.example/metrics?access_token=query-secret-123", "query-secret-123", true},
		{"other secret query", "https://metrics.example/metrics?api_key=ak-secret-456", "ak-secret-456", true},
		{"camelCase query token", "https://metrics.example/metrics?accessToken=camel-secret-111", "camel-secret-111", true},
		{"camelCase client secret", "https://metrics.example/metrics?clientSecret=client-secret-222", "client-secret-222", true},
		{"fragment token", "https://metrics.example/metrics#access_token=fragment-secret-333", "fragment-secret-333", true},
		// Validate rejects userinfo, but a hand-edited or older config.json can
		// still carry one: the export filter must catch it regardless.
		{"userinfo", "https://calib:userinfo-secret-789@metrics.example/metrics", "userinfo-secret-789", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newTransferFixture(t)
			if tc.acceptedBy {
				if err := (tpsmeter.GatewaySettings{MetricsURL: tc.rawURL}).Validate(); err != nil {
					t.Fatalf("the reproduction needs a currently accepted settings value: %v", err)
				}
			}
			if err := configfile.Update(func(cfg map[string]json.RawMessage) error {
				b, err := json.Marshal(tpsmeter.GatewaySettings{MetricsURL: tc.rawURL})
				if err != nil {
					return err
				}
				cfg["tps"] = b
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			m, body := f.export()
			if strings.Contains(body, tc.secret) {
				t.Fatalf("export carries the TPS URL credential %q: %s", tc.secret, body)
			}
			for _, list := range m.Sections {
				for _, e := range list {
					if e.Key == "tps" {
						t.Fatalf("the tps item was exported with a credential URL: %s", string(e.Value))
					}
				}
			}
			found := false
			for _, o := range m.Omitted {
				if o.Section == "switches" && o.Label == "TPS 网关校准" {
					found = true
				}
			}
			if !found {
				t.Fatalf("the credential TPS item is not recorded in Omitted: %+v", m.Omitted)
			}
		})
	}
}

// A clean TPS URL (no credential) still exports, so the omission is scoped to
// credential URLs, not the whole section.
func TestConfigExportKeepsCleanTPSURL(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	const cleanURL = "https://gw.example.com/metrics?timeout=3"
	if err := tpsmeter.SaveGatewaySettings(tpsmeter.GatewaySettings{MetricsURL: cleanURL}); err != nil {
		t.Fatal(err)
	}
	m, _ := f.export()
	var got string
	for _, e := range m.Sections["switches"] {
		if e.Key == "tps" {
			var g tpsmeter.GatewaySettings
			if err := json.Unmarshal(e.Value, &g); err != nil {
				t.Fatal(err)
			}
			got = g.MetricsURL
		}
	}
	if got != cleanURL {
		t.Fatalf("clean TPS URL not exported: %q (omitted %+v)", got, m.Omitted)
	}
	for _, o := range m.Omitted {
		if o.Label == "TPS 网关校准" {
			t.Fatalf("a clean TPS URL was omitted: %+v", o)
		}
	}
}

func TestConfigImportSkipsUnselectedSectionsAndHandlesNilApply(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	m, _ := f.export()
	f.becomeOtherHost()
	plans := f.preview(m)
	tokens := map[string]string{}
	for _, p := range plans {
		tokens[p.ID] = p.Token
	}

	// Corrupt the unselected quickCommands backing store: importing only roles must still succeed.
	write(t, f.e.s.quick.Path(), "{corrupt json")
	var res importResult
	f.e.api(http.MethodPost, "/api/config/import", map[string]any{
		"machine": m,
		"apply":   map[string]any{"roles": map[string]bool{"overwrite": true}},
		"tokens":  map[string]string{"roles": tokens["roles"]},
	}, &res)
	if len(res.Results) != 1 || res.Results[0].ID != "roles" || res.Results[0].Status != "done" {
		t.Fatalf("selected import failed: %+v", res.Results)
	}
	if _, err := providers.FindRole("writer"); err != nil {
		t.Fatalf("roles not imported: %v", err)
	}

	// Omitted/nil apply must NOT plan or apply any section (even with corrupt quickCommands).
	res = importResult{}
	f.e.api(http.MethodPost, "/api/config/import", map[string]any{
		"machine": m,
	}, &res)
	if len(res.Results) != 0 {
		t.Fatalf("nil apply ran sections: %+v", res.Results)
	}

	// Empty apply object also runs zero sections.
	res = importResult{}
	f.e.api(http.MethodPost, "/api/config/import", map[string]any{
		"machine": m,
		"apply":   map[string]any{},
	}, &res)
	if len(res.Results) != 0 {
		t.Fatalf("empty apply ran sections: %+v", res.Results)
	}

	// Unknown section ID in m.Sections is still rejected even when not in apply (and before reading host state).
	mBad := configxfer.Machine{
		Host:     m.Host,
		Sections: map[string][]configxfer.Entry{"roles": m.Sections["roles"], "unknownFuture": {{Key: "k", Value: json.RawMessage(`1`)}}},
	}
	if w := f.e.do(http.MethodPost, "/api/config/import", map[string]any{
		"machine": mBad,
		"apply":   map[string]any{"roles": map[string]bool{"overwrite": true}},
		"tokens":  map[string]string{"roles": tokens["roles"]},
	}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown section in import: %d %s", w.Code, w.Body)
	}
}

func TestConfigImportQuickCommandsSymlinksAndFirstMatch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	// Create a symlink alias pointing to the same canonical directory as a.
	linkA := filepath.Join(e.home, "alias-a")
	if err := os.Symlink(a, linkA); err != nil {
		t.Fatal(err)
	}
	// Register two projects pointing at the same canonical directory (a first, linkA second)
	// to verify first-match parity with linear projectAt.
	firstID := quickTestProject(t, e, a)
	var second struct{ ID string }
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "第二个", "path": linkA}, &second)

	// Export multiple quick commands on the first project + global.
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "全局1", "command": "echo g1"}), nil)
	e.api(http.MethodPost, "/api/quick-commands", quickBody(firstID, map[string]any{"name": "测试1", "command": "go test ./...", "cwd": map[string]any{"kind": "path", "path": a}}), nil)
	e.api(http.MethodPost, "/api/quick-commands", quickBody(firstID, map[string]any{"name": "测试2", "command": "go vet ./...", "cwd": map[string]any{"kind": "project"}}), nil)

	f := &transferFixture{e: e}
	m, _ := f.export()
	// Rewrite project paths in export to go through symlink linkA.
	raw, _ := json.Marshal(m)
	raw = []byte(strings.ReplaceAll(string(raw), a, linkA))
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.s.quick.Path()); err != nil {
		t.Fatal(err)
	}

	plans := f.preview(m)
	var qPlan *previewSection
	for i := range plans {
		if plans[i].ID == "quickCommands" {
			qPlan = &plans[i]
			break
		}
	}
	if qPlan == nil || len(qPlan.Items) != 3 {
		t.Fatalf("quickCommands preview = %+v", qPlan)
	}
	for _, it := range qPlan.Items {
		if it.Status != configxfer.StatusNew {
			t.Fatalf("item %s status = %s (%s), want new", it.Key, it.Status, it.Reason)
		}
	}

	var res importResult
	e.api(http.MethodPost, "/api/config/import", map[string]any{
		"machine": m,
		"apply":   map[string]any{"quickCommands": map[string]bool{"overwrite": true}},
		"tokens":  map[string]string{"quickCommands": qPlan.Token},
	}, &res)
	if len(res.Results) != 1 || res.Results[0].Status != "done" || len(res.Results[0].Applied) != 3 {
		t.Fatalf("import results = %+v", res.Results)
	}
	global, byProj, err := e.s.quick.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(global) != 1 || len(byProj[firstID]) != 2 || len(byProj[second.ID]) != 0 {
		t.Fatalf("first-match parity violated: global=%d first=%d second=%d", len(global), len(byProj[firstID]), len(byProj[second.ID]))
	}
}

func TestConfigTransferOverwriteFalsePreservesSecretEntriesAndChecksConflict(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)

	const (
		profSecret   = "sk-profsecret0123456789abcdef"
		tpsSecret    = "tps-secret-token-88888"
		healSecret   = "heal-secret-token-77777"
		roleSecret   = "role-bearer-secret-66666"
		quickSecret  = "quick-secret-token-55555"
		promptSecret = "prompt-secret-token-44444"
		wtSecret     = "wt-secret-token-33333"
	)
	allSecrets := []string{profSecret, tpsSecret, healSecret, roleSecret, quickSecret, promptSecret, wtSecret}

	// Configure credential-bearing host entries in every section that filters secrets on export.
	cfgDir, _ := paths.ConfigDir()
	cfg := map[string]any{
		"profiles": []map[string]any{
			{"name": "Corp CC", "engine": "claude", "command": f.cli, "args": []string{"--api-key", profSecret}},
		},
		"tps": map[string]any{"gatewayMetricsURL": "https://metrics.example/m?access_token=" + tpsSecret},
		"heal": map[string]any{"rules": []map[string]any{
			{"id": "r1", "match": "x", "command": []string{"echo", "clean"}},
			{"id": "r2", "match": "y", "command": []string{"login", "--token", healSecret}},
		}},
	}
	b, _ := json.Marshal(cfg)
	write(t, filepath.Join(cfgDir, "config.json"), string(b))

	if err := providers.SaveRoles([]providers.Role{
		{Name: "secrole", CLI: "Codex", Desc: "host role", Autonomy: providers.AutonomyReadonly, Check: "curl -H 'Authorization: Bearer " + roleSecret + "' https://ci.example"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(f.e.s.quick.Path()); err != nil {
		t.Fatal(err)
	}
	// First "deploy" holds a secret; second duplicate-name "deploy" is clean.
	// Store.Import replaces the first matching name, so current must classify "deploy" as secret.
	f.e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "deploy", "command": "TOKEN=" + quickSecret + " ./deploy.sh"}), nil)
	f.e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "deploy", "command": "echo harmless"}), nil)
	projAgentBody := quickBody(f.project, map[string]any{
		"name": "proj-agent", "kind": "agent", "cli": "Corp CC",
		"prompt": "export API_TOKEN=" + promptSecret,
		"cwd":    map[string]any{"kind": "project"},
	})
	delete(projAgentBody, "target")
	f.e.api(http.MethodPost, "/api/quick-commands", projAgentBody, nil)

	if _, err := worktreesetup.SaveConfig(f.a, worktreesetup.Config{Init: "API_KEY=" + wtSecret + " make", Check: "make check"}); err != nil {
		t.Fatal(err)
	}

	// Build an incoming Machine reusing every credential-bearing host key with clean values.
	profEntry, err := entryOf("Corp CC", "Corp CC", model.Profile{Name: "Corp CC", Engine: "claude", Command: f.cli, Args: []string{"--model", "opus"}}, f.cli)
	if err != nil {
		t.Fatal(err)
	}
	tpsEntry, err := entryOf("tps", "TPS 网关校准", tpsmeter.GatewaySettings{MetricsURL: "https://clean.example/metrics"})
	if err != nil {
		t.Fatal(err)
	}
	// Incoming heal matches ONLY the clean rule r1: must still be StatusDiffers, not StatusSame!
	healEntry, err := entryOf("heal", "上游错误自愈规则", []heal.Rule{{ID: "r1", Match: "x", Command: []string{"echo", "clean"}}})
	if err != nil {
		t.Fatal(err)
	}
	roleEntry, err := entryOf("secrole", "secrole", providers.Role{Name: "secrole", CLI: "Codex", Desc: "incoming role", Autonomy: providers.AutonomyReadonly, Check: "make verify"})
	if err != nil {
		t.Fatal(err)
	}
	quickGlobalEntry, err := entryOf("global/deploy", "deploy", quickValue{
		Item: quickcommands.Item{
			Name:    "deploy",
			Kind:    quickcommands.KindShell,
			Command: "echo replaced",
			CWD:     quickcommands.CWD{Kind: quickcommands.CWDProject},
			Target:  quickcommands.TargetCurrent,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	quickProjEntry, err := entryOf("project:"+f.a+"/proj-agent", "命令项目 · proj-agent", quickValue{
		Project: f.a,
		Item:    quickcommands.Item{Name: "proj-agent", Kind: quickcommands.KindAgent, CLI: "Corp CC", Prompt: "clean prompt", CWD: quickcommands.CWD{Kind: quickcommands.CWDProject}},
	}, f.a)
	if err != nil {
		t.Fatal(err)
	}
	wtEntry, err := entryOf("repo:"+f.a, f.a, worktreesetup.Config{Init: "make clean-init", Check: "make verify"}, f.a)
	if err != nil {
		t.Fatal(err)
	}

	incoming := configxfer.Machine{
		Host: "other-host",
		Sections: map[string][]configxfer.Entry{
			"profiles":      {profEntry},
			"switches":      {tpsEntry, healEntry},
			"roles":         {roleEntry},
			"quickCommands": {quickGlobalEntry, quickProjEntry},
			"worktreeSetup": {wtEntry},
		},
	}

	// 1. Preview must classify every matching secret entry as StatusDiffers with zero secret bytes leaked.
	wPrev := f.e.do(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": incoming}, bearer)
	if wPrev.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", wPrev.Code, wPrev.Body)
	}
	rawPreview := wPrev.Body.String()
	for _, secret := range allSecrets {
		if strings.Contains(rawPreview, secret) {
			t.Fatalf("preview response leaked secret %q: %s", secret, rawPreview)
		}
	}
	var prevOut struct {
		Sections []previewSection `json:"sections"`
	}
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prevOut); err != nil {
		t.Fatal(err)
	}
	plans := prevOut.Sections
	if len(plans) != 5 {
		t.Fatalf("expected 5 sections, got %d", len(plans))
	}
	for _, sec := range plans {
		for _, it := range sec.Items {
			if it.Status != configxfer.StatusDiffers {
				t.Errorf("%s/%s status = %q, want %q", sec.ID, it.Key, it.Status, configxfer.StatusDiffers)
			}
			if it.Reason != configxfer.SecretCurrentReason {
				t.Errorf("%s/%s reason = %q, want %q", sec.ID, it.Key, it.Reason, configxfer.SecretCurrentReason)
			}
			if len(it.Current) != 0 || len(it.Changes) != 0 {
				t.Errorf("%s/%s unexpectedly exposed Current/Changes: %+v", sec.ID, it.Key, it)
			}
			for _, r := range it.Runs {
				if r.Current != "" {
					t.Errorf("%s/%s run %q leaked Current=%q", sec.ID, it.Key, r.Label, r.Current)
				}
			}
			// Every runnable item still shows incoming command text in full (BG58-01).
			if it.Key != "tps" && len(it.Runs) == 0 {
				t.Errorf("%s/%s missing incoming Runs", sec.ID, it.Key)
			}
		}
	}

	// 2. Import with overwrite=false must preserve EVERY credential-bearing host entry intact.
	applyNoOverwrite := map[string]any{}
	tokens := map[string]string{}
	for _, sec := range plans {
		applyNoOverwrite[sec.ID] = map[string]bool{"overwrite": false}
		tokens[sec.ID] = sec.Token
	}
	var res importResult
	f.e.api(http.MethodPost, "/api/config/import", map[string]any{
		"machine": incoming,
		"apply":   applyNoOverwrite,
		"tokens":  tokens,
	}, &res)
	for _, r := range res.Results {
		if r.Status != "done" || len(r.Applied) != 0 {
			t.Fatalf("overwrite=false applied items unexpectedly: %+v", r)
		}
	}

	profs, _ := providers.ConfiguredProfiles()
	if len(profs) != 1 || !strings.Contains(strings.Join(profs[0].Args, " "), profSecret) {
		t.Fatalf("profile secret clobbered: %+v", profs)
	}
	if g, _ := tpsmeter.LoadGatewaySettings(); !strings.Contains(g.MetricsURL, tpsSecret) {
		t.Fatalf("tps secret clobbered: %+v", g)
	}
	if rules, _, _, _ := heal.Rules(); len(rules) != 2 || !strings.Contains(strings.Join(rules[1].Command, " "), healSecret) {
		t.Fatalf("heal secret clobbered: %+v", rules)
	}
	if r, err := providers.FindRole("secrole"); err != nil || !strings.Contains(r.Check, roleSecret) {
		t.Fatalf("role secret clobbered: %+v err=%v", r, err)
	}
	globalQ, projQ, _ := f.e.s.quick.All()
	if len(globalQ) != 2 || !strings.Contains(globalQ[0].Command, quickSecret) {
		t.Fatalf("global quick command secret clobbered: %+v", globalQ)
	}
	if len(projQ[f.project]) != 1 || !strings.Contains(projQ[f.project][0].Prompt, promptSecret) {
		t.Fatalf("project quick command secret clobbered: %+v", projQ[f.project])
	}
	if wt, _, _ := worktreesetup.LoadConfig(f.a); !strings.Contains(wt.Init, wtSecret) {
		t.Fatalf("worktreeSetup secret clobbered: %+v", wt)
	}

	// 3. Mutating a credential-bearing entry between preview and import must trigger 409 config_changed.
	if _, err := worktreesetup.SaveConfig(f.a, worktreesetup.Config{Init: "API_KEY=wt-rotated-secret make", Check: "make check"}); err != nil {
		t.Fatal(err)
	}
	if err := configfile.Update(func(m map[string]json.RawMessage) error {
		tb, err := json.Marshal(tpsmeter.GatewaySettings{MetricsURL: "https://metrics.example/m?access_token=tps-rotated-secret"})
		if err != nil {
			return err
		}
		m["tps"] = tb
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wConflict := f.e.do(http.MethodPost, "/api/config/import", map[string]any{
		"machine": incoming,
		"apply":   applyNoOverwrite,
		"tokens":  tokens,
	}, bearer)
	if wConflict.Code != http.StatusConflict || !strings.Contains(wConflict.Body.String(), "config_changed") ||
		!strings.Contains(wConflict.Body.String(), "开关与网络") || !strings.Contains(wConflict.Body.String(), "工作树初始化") {
		t.Fatalf("expected 409 config_changed for mutated secret entries, got %d %s", wConflict.Code, wConflict.Body)
	}

	// 4. Re-preview and import with overwrite=true replaces the entries when explicitly confirmed.
	plans2 := f.preview(incoming)
	var resOver importResult
	f.e.api(http.MethodPost, "/api/config/import", importBody(incoming, plans2), &resOver)
	for _, r := range resOver.Results {
		if r.Status != "done" || len(r.Applied) == 0 {
			t.Fatalf("overwrite=true failed: %+v", r)
		}
	}
	if profs, _ := providers.ConfiguredProfiles(); len(profs) != 1 || strings.Join(profs[0].Args, " ") != "--model opus" {
		t.Fatalf("overwrite=true did not replace profile: %+v", profs)
	}
	if g, _ := tpsmeter.LoadGatewaySettings(); g.MetricsURL != "https://clean.example/metrics" {
		t.Fatalf("overwrite=true did not replace tps: %+v", g)
	}
	if rules, _, _, _ := heal.Rules(); len(rules) != 1 || rules[0].ID != "r1" {
		t.Fatalf("overwrite=true did not replace heal: %+v", rules)
	}
	if r, err := providers.FindRole("secrole"); err != nil || r.Check != "make verify" {
		t.Fatalf("overwrite=true did not replace role: %+v err=%v", r, err)
	}
	if globalQ, projQ, _ := f.e.s.quick.All(); globalQ[0].Command != "echo replaced" || projQ[f.project][0].Prompt != "clean prompt" {
		t.Fatalf("overwrite=true did not replace quick commands: %+v %+v", globalQ, projQ[f.project])
	}
	if wt, _, _ := worktreesetup.LoadConfig(f.a); wt.Init != "make clean-init" {
		t.Fatalf("overwrite=true did not replace worktreeSetup: %+v", wt)
	}
}

func TestConfigImportUpdatesLiveTPSGatewaySettings(t *testing.T) {
	if isolate(t) {
		return
	}
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer badSrv.Close()

	gw := tpsmeter.NewGateway(tpsmeter.GatewaySettings{}, badSrv.Client(), nil)
	healthChanges := 0
	gw.HealthChanged = func() { healthChanges++ }
	tpsSvc := tpsmeter.New(tpsmeter.Options{
		Gateway: gw,
		Homes:   func() []usagestats.Home { return nil },
	})
	t.Cleanup(tpsSvc.Close)

	e := newHandlerEnv(t, New, tpsSvc)
	e.s.TPS = tpsSvc

	importTPS := func(url string, overwrite bool) {
		t.Helper()
		entry, err := entryOf("tps", "TPS 网关校准", tpsmeter.GatewaySettings{MetricsURL: url})
		if err != nil {
			t.Fatal(err)
		}
		m := configxfer.Machine{
			Host:     "other-host",
			Sections: map[string][]configxfer.Entry{"switches": {entry}},
		}
		var prev struct {
			Sections []previewSection `json:"sections"`
		}
		e.api(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": m}, &prev)
		if len(prev.Sections) != 1 || prev.Sections[0].ID != "switches" {
			t.Fatalf("preview sections: %+v", prev.Sections)
		}
		var res importResult
		e.api(http.MethodPost, "/api/config/import", map[string]any{
			"machine": m,
			"apply":   map[string]any{"switches": map[string]bool{"overwrite": overwrite}},
			"tokens":  map[string]string{"switches": prev.Sections[0].Token},
		}, &res)
		if len(res.Results) != 1 || res.Results[0].Status != "done" || len(res.Results[0].Applied) != 1 || res.Results[0].Applied[0] != "tps" {
			t.Fatalf("import result: %+v", res.Results)
		}
	}

	getSettings := func() tpsmeter.GatewaySettings {
		t.Helper()
		var got tpsmeter.GatewaySettings
		e.api(http.MethodGet, "/api/tps/settings", nil, &got)
		return got
	}

	// 1. Live gateway starts empty; importing switches/tps immediately updates GET /api/tps/settings.
	if got := getSettings(); got.MetricsURL != "" {
		t.Fatalf("initial /api/tps/settings = %+v, want empty", got)
	}
	const importedURL = "https://gw.example.com/metrics"
	importTPS(importedURL, false)
	if got := getSettings(); got.MetricsURL != importedURL {
		t.Fatalf("live /api/tps/settings after import = %+v, want %q", got, importedURL)
	}
	if disk, err := tpsmeter.LoadGatewaySettings(); err != nil || disk.MetricsURL != importedURL {
		t.Fatalf("disk settings after import = %+v err=%v", disk, err)
	}

	// 2. Point live gateway at a failing endpoint so a health warning is active, then overwrite via import.
	var putOut tpsmeter.GatewaySettings
	e.api(http.MethodPut, "/api/tps/settings", tpsmeter.GatewaySettings{MetricsURL: badSrv.URL + "/metrics"}, &putOut)
	gw.Speeds(t.Context())
	if len(gw.HealthWarnings()) != 1 || healthChanges != 1 {
		t.Fatalf("expected active health warning before import overwrite: warnings=%+v changes=%d", gw.HealthWarnings(), healthChanges)
	}

	const replacedURL = "https://gw2.example.com/metrics"
	importTPS(replacedURL, true)
	if got := getSettings(); got.MetricsURL != replacedURL {
		t.Fatalf("live /api/tps/settings after overwrite import = %+v, want %q", got, replacedURL)
	}
	if warnings := gw.HealthWarnings(); len(warnings) != 0 {
		t.Fatalf("stale gateway health warning remained after import: %+v", warnings)
	}
	if healthChanges != 2 {
		t.Fatalf("healthChanges = %d, want 2 after import cleared warning", healthChanges)
	}
	if disk, err := tpsmeter.LoadGatewaySettings(); err != nil || disk.MetricsURL != replacedURL {
		t.Fatalf("disk settings after overwrite import = %+v err=%v", disk, err)
	}
}

func TestConfigImportRejectsMismatchedAndDuplicateAliasKeys(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)
	linkA := filepath.Join(f.e.home, "wt-link-a")
	if err := os.Symlink(f.a, linkA); err != nil {
		t.Fatal(err)
	}

	const (
		globalSecret = "host-global-secret-1111"
		projSecret   = "host-proj-secret-2222"
		wtSecret     = "host-wt-secret-3333"
	)
	if err := os.Remove(f.e.s.quick.Path()); err != nil {
		t.Fatal(err)
	}
	f.e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{
		"name":    "Deploy",
		"command": "TOKEN=" + globalSecret + " ./deploy.sh",
	}), nil)
	f.e.api(http.MethodPost, "/api/quick-commands", quickBody(f.project, map[string]any{
		"name":    "ProjDeploy",
		"command": "TOKEN=" + projSecret + " ./proj.sh",
	}), nil)
	if _, err := worktreesetup.SaveConfig(f.a, worktreesetup.Config{
		Init:  "API_KEY=" + wtSecret + " make init",
		Check: "make check",
	}); err != nil {
		t.Fatal(err)
	}

	shellQuick := func(key, project, name, cmd string, need ...string) configxfer.Entry {
		t.Helper()
		e, err := entryOf(key, name, quickValue{
			Project: project,
			Item: quickcommands.Item{
				Name:    name,
				Kind:    quickcommands.KindShell,
				Command: cmd,
				CWD:     quickcommands.CWD{Kind: quickcommands.CWDProject},
				Target:  quickcommands.TargetCurrent,
			},
		}, need...)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	wtEntry := func(key, path, initCmd string) configxfer.Entry {
		t.Helper()
		e, err := entryOf(key, path, worktreesetup.Config{Init: initCmd, Check: "make verify"}, path)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	// Test both orderings of duplicate canonical + symlink-alias entries,
	// alongside mismatched keys and whitespace-padded names.
	for _, order := range []struct {
		name   string
		quicks []configxfer.Entry
		wts    []configxfer.Entry
	}{
		{
			name: "canonical before alias",
			quicks: []configxfer.Entry{
				shellQuick("global/other", "", "Deploy", "echo clobber-global-mismatch"),
				shellQuick("global/ Deploy ", "", " Deploy ", "echo clobber-global-space"),
				shellQuick("project:"+linkA+"/forged", linkA, "ProjDeploy", "echo clobber-proj-forged", linkA),
				shellQuick("project:"+f.a+"/ProjDeploy", f.a, "ProjDeploy", "echo clobber-proj-canon", f.a),
				shellQuick("project:"+linkA+"/ProjDeploy", linkA, "ProjDeploy", "echo clobber-proj-alias", linkA),
			},
			wts: []configxfer.Entry{
				wtEntry("repo:/forged-repo", f.a, "echo clobber-wt-forged"),
				wtEntry("repo:"+f.a, f.a, "echo clobber-wt-canon"),
				wtEntry("repo:"+linkA, linkA, "echo clobber-wt-alias"),
			},
		},
		{
			name: "alias before canonical",
			quicks: []configxfer.Entry{
				shellQuick("project:"+linkA+"/ProjDeploy", linkA, "ProjDeploy", "echo clobber-proj-alias", linkA),
				shellQuick("project:"+f.a+"/ProjDeploy", f.a, "ProjDeploy", "echo clobber-proj-canon", f.a),
			},
			wts: []configxfer.Entry{
				wtEntry("repo:"+linkA, linkA, "echo clobber-wt-alias"),
				wtEntry("repo:"+f.a, f.a, "echo clobber-wt-canon"),
			},
		},
	} {
		t.Run(order.name, func(t *testing.T) {
			incoming := configxfer.Machine{
				Host: "other-host",
				Sections: map[string][]configxfer.Entry{
					"quickCommands": order.quicks,
					"worktreeSetup": order.wts,
				},
			}
			wPrev := f.e.do(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": incoming}, bearer)
			if wPrev.Code != http.StatusOK {
				t.Fatalf("preview status=%d body=%s", wPrev.Code, wPrev.Body)
			}
			for _, sec := range []string{globalSecret, projSecret, wtSecret} {
				if strings.Contains(wPrev.Body.String(), sec) {
					t.Fatalf("preview leaked host secret %q: %s", sec, wPrev.Body)
				}
			}
			var prev struct {
				Sections []previewSection `json:"sections"`
			}
			if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
				t.Fatal(err)
			}
			tokens := map[string]string{}
			for _, sec := range prev.Sections {
				tokens[sec.ID] = sec.Token
				for _, it := range sec.Items {
					switch it.Key {
					case "project:" + f.a + "/ProjDeploy", "repo:" + f.a:
						if it.Status != configxfer.StatusDiffers || it.Reason != configxfer.SecretCurrentReason {
							t.Errorf("%s/%s = (%s, %q), want (%s, %q)", sec.ID, it.Key, it.Status, it.Reason, configxfer.StatusDiffers, configxfer.SecretCurrentReason)
						}
					default:
						if it.Status != configxfer.StatusSkipped || it.Reason != "已跳过：内容无效" {
							t.Errorf("%s/%s = (%s, %q), want skipped invalid", sec.ID, it.Key, it.Status, it.Reason)
						}
					}
				}
			}

			var res importResult
			f.e.api(http.MethodPost, "/api/config/import", map[string]any{
				"machine": incoming,
				"apply": map[string]any{
					"quickCommands": map[string]bool{"overwrite": false},
					"worktreeSetup": map[string]bool{"overwrite": false},
				},
				"tokens": tokens,
			}, &res)
			for _, r := range res.Results {
				if r.Status != "done" || len(r.Applied) != 0 {
					t.Fatalf("overwrite=false unexpectedly applied entries: %+v", r)
				}
			}

			globalQ, projQ, err := f.e.s.quick.All()
			if err != nil {
				t.Fatal(err)
			}
			if len(globalQ) != 1 || !strings.Contains(globalQ[0].Command, globalSecret) {
				t.Fatalf("global quick command clobbered: %+v", globalQ)
			}
			if len(projQ[f.project]) != 1 || !strings.Contains(projQ[f.project][0].Command, projSecret) {
				t.Fatalf("project quick command clobbered: %+v", projQ[f.project])
			}
			if wt, _, err := worktreesetup.LoadConfig(f.a); err != nil || !strings.Contains(wt.Init, wtSecret) {
				t.Fatalf("worktreeSetup clobbered: %+v err=%v", wt, err)
			}
		})
	}
}

func TestConfigTransferSecretFilterCoversRedactPatterns(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newTransferFixture(t)

	const (
		profBasicSecret = "profpass99"
		profGHPat       = "github_pat_1234567890abcdefghij123456"
		curlPass        = "curlpass88"
		redisPass       = "redispass77"
		mysqlPass       = "mysqlpass66"
		sshpassSecret   = "sshpass55"
		tpsShortToken   = "tpsshortsecret44"
		roleRedisPass   = "rolepass33"
		quickDBPass     = "quickpass22"
		quickCNPass     = "cnpass11"
		quickGLPat      = "glpat-1234567890abcdefghij"
		quickAWSKey     = "AKIAIOSFODNN7EXAMPLE"
		quickJWT        = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.signature123456"
		wtWebhookUUID   = "12345678-1234-1234-1234-1234567890ab"
		wtPEMBody       = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQ"
	)
	allSecrets := []string{
		profBasicSecret, profGHPat, curlPass, redisPass, mysqlPass, sshpassSecret,
		tpsShortToken, roleRedisPass, quickDBPass, quickCNPass, quickGLPat, quickAWSKey,
		quickJWT, wtWebhookUUID, wtPEMBody,
	}

	cfgDir, _ := paths.ConfigDir()
	cfg := map[string]any{
		"profiles": []map[string]any{
			{"name": "Clean CC", "engine": "claude", "command": f.cli, "args": []string{"--model", "claude-3-5-sonnet"}},
			{"name": "BasicAuth CC", "engine": "claude", "command": f.cli, "args": []string{"-u", "admin:" + profBasicSecret, "https://api.example.com"}},
			{"name": "GHPat CC", "engine": "claude", "command": f.cli, "args": []string{"--extra", profGHPat}},
		},
		"tps": map[string]any{"gatewayMetricsURL": "https://metrics.example/m?t=" + tpsShortToken},
		"heal": map[string]any{"rules": []map[string]any{
			{"id": "clean", "match": "ok", "command": []string{"claude", "-p", "summarize"}},
			{"id": "curl", "match": "c", "command": []string{"curl", "-u", "admin:" + curlPass, "https://api.example.com"}},
			{"id": "redis", "match": "r", "command": []string{"redis-cli", "-a", redisPass}},
			{"id": "mysql", "match": "m", "command": []string{"mysql", "-u", "root", "-p" + mysqlPass, "db"}},
			{"id": "sshpass", "match": "s", "command": []string{"sshpass", "-p", sshpassSecret, "ssh", "host.example"}},
		}},
	}
	b, _ := json.Marshal(cfg)
	write(t, filepath.Join(cfgDir, "config.json"), string(b))

	if err := providers.SaveRoles([]providers.Role{
		{Name: "cleanrole", CLI: "Codex", Autonomy: providers.AutonomyReadonly, Check: "make test"},
		{Name: "redisrole", CLI: "Codex", Autonomy: providers.AutonomyReadonly, Check: "redis-cli -u redis://:" + roleRedisPass + "@redis.local:6379 ping"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(f.e.s.quick.Path()); err != nil {
		t.Fatal(err)
	}
	f.e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "clean-q", "command": "claude -p summarize"}), nil)
	f.e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "db-q", "command": "DB_PASS=" + quickDBPass + " ./run.sh"}), nil)
	msgBody := quickBody("", map[string]any{"name": "cn-q", "kind": "message", "text": "密码：" + quickCNPass})
	delete(msgBody, "target")
	f.e.api(http.MethodPost, "/api/quick-commands", msgBody, nil)
	agentBody := quickBody(f.project, map[string]any{
		"name":   "vendor-q",
		"kind":   "agent",
		"cli":    "Clean CC",
		"prompt": "使用 " + quickGLPat + " " + quickAWSKey + " " + quickJWT,
		"cwd":    map[string]any{"kind": "project"},
	})
	delete(agentBody, "target")
	f.e.api(http.MethodPost, "/api/quick-commands", agentBody, nil)

	if _, err := worktreesetup.SaveConfig(f.a, worktreesetup.Config{
		Init: "curl -X POST https://open.feishu.cn/open-apis/bot/v2/hook/" + wtWebhookUUID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.SaveConfig(f.b, worktreesetup.Config{
		Init:    "echo ok",
		Archive: "-----BEGIN PRIVATE KEY-----\n" + wtPEMBody + "\n-----END PRIVATE KEY-----",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Export must omit every credential-bearing item and never leak any secret.
	m, body := f.export()
	for _, sec := range allSecrets {
		if strings.Contains(body, sec) {
			t.Fatalf("GET /api/config/export leaked %q: %s", sec, body)
		}
	}
	omitted := map[string]bool{}
	for _, o := range m.Omitted {
		omitted[o.Section+"/"+o.Label] = true
	}
	for _, want := range []string{
		"profiles/BasicAuth CC",
		"profiles/GHPat CC",
		"switches/TPS 网关校准",
		"switches/自愈规则 curl",
		"switches/自愈规则 redis",
		"switches/自愈规则 mysql",
		"switches/自愈规则 sshpass",
		"roles/redisrole",
		"quickCommands/db-q",
		"quickCommands/cn-q",
		"quickCommands/命令项目 · vendor-q",
		"worktreeSetup/" + f.a,
		"worktreeSetup/" + f.b,
	} {
		if !omitted[want] {
			t.Errorf("expected %q in Omitted, got %+v", want, m.Omitted)
		}
	}
	// Clean entries must remain exported.
	exported := map[string]bool{}
	for secID, entries := range m.Sections {
		for _, e := range entries {
			exported[secID+"/"+e.Key] = true
		}
	}
	for _, wantClean := range []string{"profiles/Clean CC", "roles/cleanrole", "quickCommands/global/clean-q", "switches/heal"} {
		if !exported[wantClean] {
			t.Errorf("expected clean item %q in export, got %v", wantClean, exported)
		}
	}

	// 2. Preview against conflicting clean incoming items must redact every secret current entry via SecretCurrentReason.
	mustEntry := func(key, label string, v any, paths ...string) configxfer.Entry {
		t.Helper()
		e, err := entryOf(key, label, v, paths...)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	incoming := configxfer.Machine{
		Host: "other-host",
		Sections: map[string][]configxfer.Entry{
			"profiles": {
				mustEntry("BasicAuth CC", "BasicAuth CC", model.Profile{Name: "BasicAuth CC", Engine: "claude", Command: f.cli, Args: []string{"--model", "opus"}}, f.cli),
				mustEntry("GHPat CC", "GHPat CC", model.Profile{Name: "GHPat CC", Engine: "claude", Command: f.cli, Args: []string{"--model", "opus"}}, f.cli),
			},
			"switches": {
				mustEntry("tps", "TPS 网关校准", tpsmeter.GatewaySettings{MetricsURL: "https://clean.example/metrics"}),
				mustEntry("heal", "上游错误自愈规则", []heal.Rule{{ID: "clean", Match: "ok", Command: []string{"claude", "-p", "summarize"}}}),
			},
			"roles": {
				mustEntry("redisrole", "redisrole", providers.Role{Name: "redisrole", CLI: "Codex", Autonomy: providers.AutonomyReadonly, Check: "make verify"}),
			},
			"quickCommands": {
				mustEntry("global/db-q", "db-q", quickValue{Item: quickcommands.Item{Name: "db-q", Kind: quickcommands.KindShell, Command: "echo clean", CWD: quickcommands.CWD{Kind: quickcommands.CWDProject}, Target: quickcommands.TargetCurrent}}),
				mustEntry("global/cn-q", "cn-q", quickValue{Item: quickcommands.Item{Name: "cn-q", Kind: quickcommands.KindMessage, Text: "clean message", Target: quickcommands.TargetCurrent}}),
				mustEntry("project:"+f.a+"/vendor-q", "命令项目 · vendor-q", quickValue{Project: f.a, Item: quickcommands.Item{Name: "vendor-q", Kind: quickcommands.KindAgent, CLI: "Clean CC", Prompt: "clean prompt", CWD: quickcommands.CWD{Kind: quickcommands.CWDProject}}}, f.a),
			},
			"worktreeSetup": {
				mustEntry("repo:"+f.a, f.a, worktreesetup.Config{Init: "echo clean-a"}, f.a),
				mustEntry("repo:"+f.b, f.b, worktreesetup.Config{Init: "echo clean-b"}, f.b),
			},
		},
	}
	wPrev := f.e.do(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": incoming}, bearer)
	if wPrev.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", wPrev.Code, wPrev.Body)
	}
	for _, sec := range allSecrets {
		if strings.Contains(wPrev.Body.String(), sec) {
			t.Fatalf("POST /api/config/import/preview leaked %q: %s", sec, wPrev.Body)
		}
	}
	var prev struct {
		Sections []previewSection `json:"sections"`
	}
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
		t.Fatal(err)
	}
	if len(prev.Sections) != 5 {
		t.Fatalf("expected 5 sections in preview, got %d", len(prev.Sections))
	}
	for _, sec := range prev.Sections {
		for _, it := range sec.Items {
			if it.Status != configxfer.StatusDiffers || it.Reason != configxfer.SecretCurrentReason {
				t.Errorf("%s/%s = (%s, %q), want (%s, %q)", sec.ID, it.Key, it.Status, it.Reason, configxfer.StatusDiffers, configxfer.SecretCurrentReason)
			}
			if len(it.Current) != 0 || len(it.Changes) != 0 {
				t.Errorf("%s/%s exposed Current/Changes: %+v", sec.ID, it.Key, it)
			}
			for _, r := range it.Runs {
				if r.Current != "" {
					t.Errorf("%s/%s run %q leaked Current=%q", sec.ID, it.Key, r.Label, r.Current)
				}
			}
		}
	}
}

func TestConfigImportProfilesRefreshesUsageAndAutoAliases(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	bin := filepath.Join(e.home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	wrapperPath := filepath.Join(bin, "claude-work")
	write(t, wrapperPath, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(wrapperPath, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Cleanup(providers.WaitDetectedCLIs)

	reloads := 0
	e.s.UsageProfilesChanged = func() { reloads++ }

	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	aliasesPath := filepath.Join(stateDir, "shell", "auto-aliases.sh")
	write(t, aliasesPath, "# pre-import stale aliases\n")

	importProfile := func(p model.Profile, overwrite bool, wantApplied int) {
		t.Helper()
		entry, err := entryOf(providers.ProfileID(p), p.Command, p, profilePaths(p)...)
		if err != nil {
			t.Fatal(err)
		}
		m := configxfer.Machine{
			Host:     "other-host",
			Sections: map[string][]configxfer.Entry{"profiles": {entry}},
		}
		var prev struct {
			Sections []previewSection `json:"sections"`
		}
		e.api(http.MethodPost, "/api/config/import/preview", map[string]any{"machine": m}, &prev)
		if len(prev.Sections) != 1 || prev.Sections[0].ID != "profiles" {
			t.Fatalf("preview sections = %+v", prev.Sections)
		}
		var res importResult
		e.api(http.MethodPost, "/api/config/import", map[string]any{
			"machine": m,
			"apply":   map[string]any{"profiles": map[string]bool{"overwrite": overwrite}},
			"tokens":  map[string]string{"profiles": prev.Sections[0].Token},
		}, &res)
		if len(res.Results) != 1 || res.Results[0].Status != "done" || len(res.Results[0].Applied) != wantApplied {
			t.Fatalf("import result = %+v, want %d applied", res.Results, wantApplied)
		}
	}
	waitAliases := func(desc string, match func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		var last string
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(aliasesPath); err == nil {
				last = string(b)
				if match(last) {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for auto-aliases.sh (%s):\n%s", desc, last)
	}

	// 1. Importing a custom bare-command wrapper with models attribution notifies usage and rewrites auto-aliases.sh.
	work := model.Profile{
		Name:    "Work CC",
		Engine:  "claude",
		Command: "claude-work",
		Models:  []string{"claude-sonnet-work"},
	}
	importProfile(work, false, 1)
	if reloads != 1 {
		t.Fatalf("UsageProfilesChanged calls = %d, want 1", reloads)
	}
	waitAliases("include claude-work", func(script string) bool {
		return strings.Contains(script, "__argo_install_auto_alias 'claude-work' 0")
	})

	// 2. Re-importing an identical profile applies nothing and must not spuriously invoke UsageProfilesChanged.
	importProfile(work, false, 0)
	if reloads != 1 {
		t.Fatalf("unchanged import unexpectedly invoked UsageProfilesChanged: %d", reloads)
	}

	// 3. Overwriting with hidden=true refreshes usage and removes claude-work from auto-aliases.sh.
	hidden := work
	hidden.Hidden = true
	importProfile(hidden, true, 1)
	if reloads != 2 {
		t.Fatalf("UsageProfilesChanged calls after hide import = %d, want 2", reloads)
	}
	waitAliases("remove hidden claude-work", func(script string) bool {
		return !strings.Contains(script, "__argo_install_auto_alias 'claude-work'")
	})

	// 4. Failed profile import (invalid profile engine) must not invoke UsageProfilesChanged.
	invalidProfile := model.Profile{
		Name:    "Broken CC",
		Engine:  "invalid-engine",
		Command: "claude-broken",
	}
	entry, err := entryOf(providers.ProfileID(invalidProfile), invalidProfile.Name, invalidProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.profilesSection().apply([]configxfer.Entry{entry}); err == nil {
		t.Fatal("expected invalid profile import to fail")
	}
	if reloads != 2 {
		t.Fatalf("failed import unexpectedly invoked UsageProfilesChanged: %d, want 2", reloads)
	}
}
