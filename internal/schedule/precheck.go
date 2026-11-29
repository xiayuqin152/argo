package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PrecheckStatus is one read-only environment observation. Warning and
// skipped are shown, but only Failed blocks a save or manual run.
type PrecheckStatus string

const (
	PrecheckPassed  PrecheckStatus = "passed"
	PrecheckFailed  PrecheckStatus = "failed"
	PrecheckWarning PrecheckStatus = "warning"
	PrecheckSkipped PrecheckStatus = "skipped"
)

// PrecheckCheck is one actionable result. Fix is the required action for a
// failure or optional guidance for a warning; checks never fix or log in for
// the user.
type PrecheckCheck struct {
	ID     string         `json:"id"`
	Label  string         `json:"label"`
	Status PrecheckStatus `json:"status"`
	Detail string         `json:"detail,omitempty"`
	Fix    string         `json:"fix,omitempty"`
}

// PrecheckResult is returned both by the standalone check API and beside a
// refused save/run. Environment is a local comparison key, never sent to the
// browser: it can contain paths and CLI details.
type PrecheckResult struct {
	OK        bool            `json:"ok"`
	CheckedAt time.Time       `json:"checkedAt"`
	Checks    []PrecheckCheck `json:"checks"`
	Stale     bool            `json:"stale,omitempty"`

	environment   string
	resolveFailed bool
}

// Prechecker is implemented by loomd, which owns profiles, credentials and
// terminal readiness. Check may run read-only status commands, never a task or
// a login. Environment is the cheap, stat-only subset used by Snapshot to mark
// an item whose directory/CLI changed since its last full check.
type Prechecker interface {
	Check(ctx context.Context, item Item, resolvedDir string) []PrecheckCheck
	Environment(item Item) string
}

type precheckRecord struct {
	result      PrecheckResult
	environment string
}

// ErrPrecheck identifies a refused write or manual dispatch. The scheduled
// item and its run ledger have not been changed when this error is returned.
var ErrPrecheck = errors.New("定时任务预检未通过")

// ErrChanged protects the optimistic read/check/write sequence: a slow status
// probe must not let an older form overwrite a concurrent edit or run it.
var ErrChanged = errors.New("定时任务在预检期间已被修改，请重新读取后重试")

// PrecheckError carries the complete result through the normal API error path.
type PrecheckError struct {
	Operation string // save | run
	Result    PrecheckResult
	Target    bool // target resolution used to be an ErrInvalid save
}

func (e *PrecheckError) Error() string {
	var failed []string
	for _, c := range e.Result.Checks {
		if c.Status == PrecheckFailed {
			failed = append(failed, c.Label)
		}
	}
	return fmt.Sprintf("%s：%s", ErrPrecheck, strings.Join(failed, "、"))
}

func (e *PrecheckError) Unwrap() error { return ErrPrecheck }
func (e *PrecheckError) Is(target error) bool {
	return target == ErrPrecheck || target == ErrInvalid && e.Target
}
func (e *PrecheckError) Summary() string {
	if e.Operation == "run" {
		return "预检未通过，本次未运行"
	}
	return "预检未通过，未保存"
}
func (e *PrecheckError) Code() string { return "schedule_precheck_failed" }

// executionFingerprint includes fields that change what a round runs, not its
// name, cron or bookkeeping timestamps. Editing a name therefore does not
// claim that the machine changed; editing the command or target does.
func executionFingerprint(item Item) string {
	body, _ := json.Marshal(struct {
		ProjectID, WorkspaceID, Dir string
		Mode                        Mode
		Role, CLI, Autonomy         string
		Prompt, Command             string
	}{item.ProjectID, item.WorkspaceID, item.Dir, item.Mode, item.Role, item.CLI, item.Autonomy, item.Prompt, item.Command})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func (s *Service) environmentKey(item Item) string {
	environment := ""
	if s.opts.Precheck != nil {
		environment = s.opts.Precheck.Environment(item)
	}
	sum := sha256.Sum256([]byte(executionFingerprint(item) + "\x00" + environment))
	return hex.EncodeToString(sum[:])
}

// runPrecheck always resolves the target through the existing workspace scope
// check. The adapter still runs after a directory failure so one response can
// list every independent fix instead of making the user discover them one by
// one. Its own directory row is replaced by the scope-aware row here.
func (s *Service) runPrecheck(ctx context.Context, item Item) (string, PrecheckResult) {
	result := PrecheckResult{OK: true, CheckedAt: s.opts.Now().UTC(), Checks: []PrecheckCheck{
		{ID: "host", Label: "目标主机", Status: PrecheckPassed, Detail: "已连接到执行主机"},
	}}
	dir, resolveErr := s.resolveTarget(item)
	checkDir := item.Dir
	if resolveErr == nil {
		checkDir = dir
		result.Checks = append(result.Checks, PrecheckCheck{ID: "directory", Label: "工作目录", Status: PrecheckPassed, Detail: dir})
	} else {
		result.Checks = append(result.Checks, PrecheckCheck{
			ID: "directory", Label: "工作目录", Status: PrecheckFailed,
			Detail: resolveErr.Error(),
			Fix:    "选择工作区内存在且可访问的目录，或恢复目录后重试",
		})
	}
	if s.opts.Precheck != nil {
		for _, c := range s.opts.Precheck.Check(ctx, item, checkDir) {
			if c.ID == "directory" {
				if resolveErr == nil {
					// Scope resolution and filesystem accessibility are independent:
					// keep the adapter's stat/access result in the same row.
					result.Checks[1] = c
				}
				continue
			}
			result.Checks = append(result.Checks, c)
		}
	}
	for _, c := range result.Checks {
		if c.Status == PrecheckFailed {
			result.OK = false
		}
	}
	envItem := item
	if resolveErr == nil {
		envItem.Dir = dir
	}
	result.environment = s.environmentKey(envItem)
	result.resolveFailed = resolveErr != nil
	return dir, result
}

// PrecheckDraft checks an editor draft without creating an item or a run.
func (s *Service) PrecheckDraft(ctx context.Context, item Item) (PrecheckResult, error) {
	item.Enabled = false
	if item.Notify == "" {
		item.Notify = NotifyFailure
	}
	normalizeItem(&item)
	if err := validateItem(item, s.opts.Now()); err != nil {
		return PrecheckResult{}, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	_, result := s.runPrecheck(ctx, item)
	return result, nil
}

// PrecheckItem checks the saved definition and remembers it for the list's
// last-failure/environment-changed hint. The record is process-local: checking
// never rewrites the user's scheduled_tasks.json.
func (s *Service) PrecheckItem(ctx context.Context, itemID string) (PrecheckResult, error) {
	item, err := s.Item(itemID)
	if err != nil {
		return PrecheckResult{}, err
	}
	_, result := s.runPrecheck(ctx, item)
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.itemLocked(itemID)
	if err != nil {
		return PrecheckResult{}, err
	}
	if current != item {
		return PrecheckResult{}, ErrChanged
	}
	s.prechecks[item.ID] = precheckRecord{result: result, environment: result.environment}
	return result, nil
}

func (s *Service) itemLocked(itemID string) (Item, error) {
	for _, item := range s.doc.Items {
		if item.ID == itemID {
			return item, nil
		}
	}
	return Item{}, ErrNotFound
}

func (s *Service) rememberPrecheckForLocked(item Item, result PrecheckResult) {
	s.prechecks[item.ID] = precheckRecord{result: result, environment: result.environment}
}

func (s *Service) precheckViewLocked(item Item, environmentKey string, environmentValid bool) *PrecheckResult {
	record, ok := s.prechecks[item.ID]
	if !ok {
		return nil
	}
	result := record.result
	result.Stale = environmentValid && environmentKey != record.environment
	return &result
}
