package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePrechecker struct {
	mu                sync.Mutex
	checks            []PrecheckCheck
	environment       string
	calls             int
	before            func(Item)
	beforeEnvironment func(Item)
}

func (p *fakePrechecker) Check(_ context.Context, item Item, _ string) []PrecheckCheck {
	p.mu.Lock()
	p.calls++
	before, checks := p.before, append([]PrecheckCheck(nil), p.checks...)
	p.mu.Unlock()
	if before != nil {
		before(item)
	}
	return checks
}

func (p *fakePrechecker) Environment(item Item) string {
	p.mu.Lock()
	environment, before := p.environment, p.beforeEnvironment
	p.beforeEnvironment = nil
	p.mu.Unlock()
	if before != nil {
		before(item)
	}
	return environment
}

func (p *fakePrechecker) set(checks []PrecheckCheck, environment string) {
	p.mu.Lock()
	p.checks, p.environment = checks, environment
	p.mu.Unlock()
}

func (p *fakePrechecker) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func failedCheck(id string) PrecheckCheck {
	return PrecheckCheck{ID: id, Label: "Agent 凭据", Status: PrecheckFailed, Detail: "尚未登录", Fix: "登录后重试"}
}

func passedCheck(id string) PrecheckCheck {
	return PrecheckCheck{ID: id, Label: "Agent 凭据", Status: PrecheckPassed, Detail: "已登录"}
}

func TestCreatePrecheckFailureDoesNotCreateItem(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{failedCheck("credentials")}, environment: "one"}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	_, err := f.svc.Create(agentItem("不能保存"))
	var check *PrecheckError
	if !errors.As(err, &check) || !errors.Is(err, ErrPrecheck) || check.Result.OK || check.Operation != "save" {
		t.Fatalf("Create error = %#v", err)
	}
	if got := len(f.svc.Snapshot().Items); got != 0 {
		t.Fatalf("failed precheck created %d items", got)
	}
	if got := f.agent.count(); got != 0 {
		t.Fatalf("failed precheck started %d tasks", got)
	}
}

func TestUnchangedExecutionSaveRechecksEnvironment(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("cli")}, environment: "before"}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("old wrapper"))
	pc.set([]PrecheckCheck{{ID: "cli", Label: "CLI 配置", Status: PrecheckFailed, Detail: "wrapper now bypasses readonly"}}, "after")
	_, err := f.svc.Update(item.ID, Patch{CLI: &item.CLI, Autonomy: &item.Autonomy})
	if !errors.Is(err, ErrPrecheck) {
		t.Fatalf("unchanged execution bypassed current environment check: %v", err)
	}
	if saved, _ := f.svc.Item(item.ID); saved != item {
		t.Fatalf("refused save changed item: %+v", saved)
	}
}

func TestUpdatePrecheckFailureKeepsSavedDefinition(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}, environment: "one"}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("原名"))
	pc.set([]PrecheckCheck{failedCheck("credentials")}, "broken")

	name, cron, notify := "新名称", "0 9 * * *", NotifyAlways
	calls := pc.callCount()
	got, err := f.svc.Update(item.ID, Patch{Name: &name, Cron: &cron, Notify: &notify})
	if err != nil {
		t.Fatalf("non-execution update was blocked by precheck: %v", err)
	}
	if got.Name != name || got.Cron != cron || got.Notify != notify {
		t.Fatalf("non-execution update was not saved: %+v", got)
	}
	if pc.callCount() != calls {
		t.Fatal("non-execution update ran environment probes")
	}

	prompt := "不应写入"
	_, err = f.svc.Update(item.ID, Patch{Prompt: &prompt})
	if !errors.Is(err, ErrPrecheck) {
		t.Fatalf("execution update error = %v", err)
	}
	saved, _ := f.svc.Item(item.ID)
	if saved != got {
		t.Fatalf("saved item changed after failed execution precheck: %+v", saved)
	}

	enabled := true
	_, err = f.svc.Update(item.ID, Patch{Enabled: &enabled})
	if !errors.Is(err, ErrPrecheck) {
		t.Fatalf("re-enable error = %v", err)
	}
	saved, _ = f.svc.Item(item.ID)
	if saved != got {
		t.Fatalf("saved item changed after failed re-enable precheck: %+v", saved)
	}
}

func TestDisableOnlyRemainsPossibleWithBrokenEnvironment(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("可停用"))
	f.enable(item.ID)
	pc.set([]PrecheckCheck{failedCheck("credentials")}, "broken")
	calls := pc.callCount()
	disabled := false
	got, err := f.svc.Update(item.ID, Patch{Enabled: &disabled})
	if err != nil || got.Enabled {
		t.Fatalf("disable-only = %+v, %v", got, err)
	}
	if pc.callCount() != calls {
		t.Fatal("disable-only ran environment probes")
	}
}

func TestRunNowPrecheckFailureWritesNoRunAndIsListed(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}, environment: "one"}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("手动"))
	pc.set([]PrecheckCheck{failedCheck("credentials")}, "two")
	_, err := f.svc.RunNow(item.ID)
	if !errors.Is(err, ErrPrecheck) {
		t.Fatalf("RunNow error = %v", err)
	}
	runs, _ := f.svc.Runs(item.ID, 10)
	if len(runs) != 0 || f.agent.count() != 0 {
		t.Fatalf("failed precheck dispatched work: runs=%d starts=%d", len(runs), f.agent.count())
	}
	view := f.svc.Snapshot().Items[0]
	if view.Precheck == nil || view.Precheck.OK || view.Precheck.Stale || len(view.Precheck.Checks) != 3 {
		t.Fatalf("list precheck = %+v", view.Precheck)
	}
}

func TestPrecheckEnvironmentChangeIsMarkedAndRecheckedWithoutStateWrite(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}, environment: "one"}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("巡检"))
	if got := f.svc.Snapshot().Items[0].Precheck; got == nil || got.Stale {
		t.Fatalf("fresh precheck = %+v", got)
	}
	pc.set(pc.checks, "two")
	if got := f.svc.Snapshot().Items[0].Precheck; got == nil || !got.Stale || !got.OK {
		t.Fatalf("changed environment = %+v", got)
	}
	before, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	checked, err := f.svc.PrecheckItem(context.Background(), item.ID)
	if err != nil || !checked.OK {
		t.Fatalf("PrecheckItem = %+v, %v", checked, err)
	}
	after, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("read-only precheck rewrote scheduled_tasks.json")
	}
	if got := f.svc.Snapshot().Items[0].Precheck; got == nil || got.Stale {
		t.Fatalf("rechecked environment = %+v", got)
	}
}

func TestAdapterDirectoryFailureIsNotHiddenByScopeResolution(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{{ID: "directory", Label: "工作目录", Status: PrecheckFailed, Detail: "permission denied"}}}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	result, err := f.svc.PrecheckDraft(context.Background(), agentItem("目录"))
	if err != nil || result.OK {
		t.Fatalf("PrecheckDraft = %+v, %v", result, err)
	}
	if len(result.Checks) != 2 || result.Checks[1].ID != "directory" || result.Checks[1].Detail != "permission denied" {
		t.Fatalf("directory check = %+v", result.Checks)
	}
}

func TestPrecheckDraftRouteOnlyChecks(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{failedCheck("credentials")}}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	mux := http.NewServeMux()
	f.svc.Register(mux)
	body, _ := json.Marshal(agentItem("草稿"))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/scheduled/precheck", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST precheck = %d: %s", rec.Code, rec.Body.String())
	}
	var result PrecheckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.OK || len(result.Checks) != 3 {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if len(f.svc.Snapshot().Items) != 0 || f.agent.count() != 0 {
		t.Fatal("draft precheck created an item or task")
	}
}

func TestSaveAndRunHTTPExposePrecheckFailure(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("巡检"))
	pc.set([]PrecheckCheck{failedCheck("credentials")}, "two")
	mux := http.NewServeMux()
	f.svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/scheduled/tasks/"+item.ID+"/run", nil))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"schedule_precheck_failed"`) || !strings.Contains(rec.Body.String(), `"precheck":{"ok":false`) {
		t.Fatalf("run response = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"run"`) {
		t.Fatalf("failed precheck returned a run: %s", rec.Body.String())
	}
	body, _ := json.Marshal(agentItem("新建"))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/scheduled/tasks", strings.NewReader(string(body))))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"precheck"`) {
		t.Fatalf("create response = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRunNowRefusesDefinitionChangedDuringPrecheck(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("orig"))
	started, release := make(chan struct{}), make(chan struct{})
	pc.before = func(candidate Item) {
		if candidate.Name == "orig" {
			close(started)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() { _, err := f.svc.RunNow(item.ID); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("RunNow did not reach precheck")
	}
	name := "other"
	if _, err := f.svc.Update(item.ID, Patch{Name: &name}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrChanged) {
		t.Fatalf("RunNow after concurrent update = %v", err)
	}
	runs, _ := f.svc.Runs(item.ID, 10)
	if len(runs) != 0 || f.agent.count() != 0 {
		t.Fatal("stale precheck dispatched the old definition")
	}
}

func TestSnapshotEnvironmentProbeOutsideLockDiscardsChangedItems(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}, environment: "one"}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	keep := f.create(agentItem("保留"))
	drop := f.create(agentItem("删除"))

	started, release := make(chan struct{}), make(chan struct{})
	pc.beforeEnvironment = func(Item) {
		close(started)
		<-release
	}
	snapshots := make(chan Snapshot, 1)
	go func() { snapshots <- f.svc.Snapshot() }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Snapshot did not reach Environment")
	}

	pc.set([]PrecheckCheck{passedCheck("credentials")}, "two")
	prompt := "修改后的提示词"
	edited := make(chan error, 1)
	go func() {
		if _, err := f.svc.Update(keep.ID, Patch{Prompt: &prompt}); err != nil {
			edited <- err
			return
		}
		edited <- f.svc.Delete(drop.ID)
	}()
	select {
	case err := <-edited:
		if err != nil {
			close(release)
			<-snapshots
			t.Fatalf("concurrent edit/delete: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		<-snapshots
		t.Fatal("Snapshot environment probe held the scheduler lock")
	}
	close(release)
	snap := <-snapshots
	if len(snap.Items) != 1 || snap.Items[0].ID != keep.ID || snap.Items[0].Prompt != prompt {
		t.Fatalf("snapshot used a stale item set: %+v", snap.Items)
	}
	if check := snap.Items[0].Precheck; check == nil || check.Stale {
		t.Fatalf("snapshot compared an old environment sample with a new definition: %+v", check)
	}
}

func TestUpdateRefusesConcurrentEditDuringPrecheck(t *testing.T) {
	pc := &fakePrechecker{checks: []PrecheckCheck{passedCheck("credentials")}}
	f := newFixture(t, func(o *Options) { o.Precheck = pc })
	item := f.create(agentItem("orig"))
	started, release := make(chan struct{}), make(chan struct{})
	pc.before = func(candidate Item) {
		if candidate.Prompt == "slow" {
			close(started)
			<-release
		}
	}
	slow := "slow"
	done := make(chan error, 1)
	go func() { _, err := f.svc.Update(item.ID, Patch{Prompt: &slow}); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Update did not reach precheck")
	}
	// Snapshot must remain readable while the status probe is blocked.
	read := make(chan struct{})
	go func() { _ = f.svc.Snapshot(); close(read) }()
	select {
	case <-read:
	case <-time.After(time.Second):
		t.Fatal("precheck held the scheduler lock")
	}
	off := NotifyOff
	if _, err := f.svc.Update(item.ID, Patch{Notify: &off}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrChanged) {
		t.Fatalf("concurrent Update = %v", err)
	}
	got, _ := f.svc.Item(item.ID)
	if got.Name != "orig" || got.Notify != NotifyOff || got.Prompt != item.Prompt {
		t.Fatalf("older update overwrote newer state: %+v", got)
	}
}
