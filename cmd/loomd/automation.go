package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/automation"
	"loom/internal/extmgr"
	"loom/internal/gitx"
	"loom/internal/server"
	"loom/internal/workspace"
)

func newAutomation(f *features, ws *workspace.Store, exe string) (*automation.Service, error) {
	failures := []automation.FailureSource{commandFailures{f}}
	failures = append(failures, f.ext.FailureSources(extmgr.AutomationHost{
		BranchAt: f.branchAt,
		LiveCWDs: func(ctx context.Context) ([]extmgr.AgentCWD, error) {
			views, err := f.srv.Load().AgentSnapshots(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]extmgr.AgentCWD, len(views))
			for i, v := range views {
				out[i] = extmgr.AgentCWD{WorkspaceID: v.Manifest.WorkspaceID, CWD: v.Manifest.CWD}
			}
			return out, nil
		},
	})...)
	return automation.New(automation.Options{
		Agents: nativeAutomationAgents{f}, Owners: nativeAutomationAgents{f},
		Changes: automation.LocalChanges{Store: ws}, Notes: automation.LocalNotes{Review: f.review},
		Roles: taskRoles{}, Reviewer: taskReviewer{exe: exe},
		Delivery: automationQueue{f},
		Failures: failures,
	})
}

// taskRoles reads roles only from the v1.23 task records and role table: a
// member is a coder because it was started with --role coder, never because
// of its name. Native terminal members have no role.
type taskRoles struct{}

func (taskRoles) ForAgent(ctx context.Context, run, member string) (automation.Role, error) {
	id, ok := strings.CutPrefix(member, "task:")
	if !ok {
		return automation.Role{}, nil
	}
	t, err := providers.ReadTaskReadOnly(id)
	if err != nil {
		return automation.Role{}, err
	}
	if run == "" || t.Run == "" {
		return automation.Role{}, fmt.Errorf("任务 %s 不属于 %s", id, run)
	}
	if t.Run != run {
		if err := ctx.Err(); err != nil {
			return automation.Role{}, err
		}
		runs, _, err := providers.WorkspaceTeamRuns(ctx, run, "")
		if err != nil {
			return automation.Role{}, err
		}
		if !runs[t.Run] {
			return automation.Role{}, fmt.Errorf("任务 %s 不属于 %s", id, run)
		}
	}
	return automation.Role{Name: strings.ToLower(t.Role), CLI: t.CLI, ReadOnly: t.Autonomy == providers.AutonomyReadonly}, nil
}

func (taskRoles) Reviewer(context.Context) (automation.Role, error) {
	r, err := providers.FindRole("reviewer")
	if err != nil {
		return automation.Role{}, err
	}
	p, err := providers.TaskProfile(r.CLI)
	if err != nil {
		return automation.Role{}, err
	}
	return automation.Role{Name: strings.ToLower(r.Name), CLI: p.Command, ReadOnly: r.Autonomy == providers.AutonomyReadonly}, nil
}

// taskReviewer dispatches the reviewer as a readonly background task in the
// coder's team, so its steps and answer show up like any other worker.
type taskReviewer struct{ exe string }

func (r taskReviewer) Review(ctx context.Context, req automation.ReviewRequest) (automation.ReviewResult, error) {
	t, err := providers.StartTaskSpec(providers.TaskSpec{
		// The role table selects the exact profile. req.Role.CLI is the
		// command used for cross-review separation, which can be ambiguous
		// when multiple model profiles share one native executable.
		Role: "reviewer", Autonomy: providers.AutonomyReadonly, Run: req.Agent.Run,
		Workdir: req.Changes.Repo, Prompt: req.Prompt, Name: fmt.Sprintf("交叉审阅 %d/%d", req.Round, automation.MaxReviewRounds),
	}, r.exe)
	if err != nil {
		return automation.ReviewResult{}, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return automation.ReviewResult{}, err // stop waiting; the task keeps its result
		}
		tasks, err := providers.WaitTaskResults([]string{t.ID}, time.Second)
		if errors.Is(err, providers.ErrWaitTimeout) {
			continue
		}
		if err != nil {
			return automation.ReviewResult{}, err
		}
		t = tasks[0]
		break
	}
	if t.Outcome != providers.OutcomeReportedDone {
		return automation.ReviewResult{}, fmt.Errorf("reviewer 任务 %s process=%s outcome=%s；检查 task events/status：%s", t.ID, t.Status, t.Outcome, t.Error)
	}
	path, err := providers.TaskFile(t.ID, "output.md")
	if err != nil {
		return automation.ReviewResult{}, err
	}
	out, err := os.ReadFile(path)
	if err != nil {
		return automation.ReviewResult{}, err
	}
	result, err := automation.ParseReviewResult(string(out))
	if err != nil {
		return result, fmt.Errorf("reviewer 任务 %s：%w", t.ID, err)
	}
	result.TaskID = t.ID
	return result, nil
}

type nativeAutomationAgents struct{ f *features }

func (n nativeAutomationAgents) SubscribeAgents(ctx context.Context) (<-chan automation.AgentEvent, error) {
	started := time.Now()
	snapshots, err := n.f.srv.Load().SubscribeAgentSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan automation.AgentEvent)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case view, ok := <-snapshots:
				if !ok {
					return
				}
				if view.Removed {
					continue
				}
				if view.Error != nil {
					select {
					case out <- automation.AgentEvent{Error: view.Error}:
					case <-ctx.Done():
						return
					}
					continue
				}
				for _, a := range view.Snapshot.Agents {
					ev := automation.AgentEvent{Run: view.Manifest.ID, Member: a.ID, WS: view.Manifest.WorkspaceID, CWD: view.Manifest.CWD, CLI: view.Manifest.Profile.Command,
						Status: string(a.Status), At: a.StatusAt, Started: a.Started, Interrupted: a.Interrupted, Initial: view.Initial || a.StatusAt.Before(started)}
					if strings.HasPrefix(a.ID, "task:") {
						meta, err := providers.ReadTaskReadOnly(strings.TrimPrefix(a.ID, "task:"))
						if err != nil {
							select {
							case out <- automation.AgentEvent{Error: fmt.Errorf("读取任务 %s：%w", a.ID, err)}:
							case <-ctx.Done():
								return
							}
							continue
						}
						ev.CWD, ev.CLI = meta.Workdir, meta.CLI
						if ev.Chain, err = taskChain(meta); err != nil {
							select {
							case out <- automation.AgentEvent{Error: fmt.Errorf("读取任务 %s 的来源：%w", a.ID, err)}:
							case <-ctx.Done():
								return
							}
							continue
						}
						if a.Status == model.Complete && meta.Finished != nil {
							ev.Status, ev.At = "done", *meta.Finished
						}
					}
					ev.Initial = view.Initial || ev.At.Before(started)
					for _, change := range a.Changes {
						ev.Paths = append(ev.Paths, change.Path)
					}
					select {
					case out <- ev:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return out, nil
}

// taskChain is the member ID of the first task of a send/--again chain, so a
// coder fixing review findings in a continued task spends the same two
// review rounds instead of starting a fresh budget each time.
func taskChain(t providers.TaskMeta) (string, error) {
	for range 64 {
		prev := t.Prev
		if prev == "" {
			prev = t.Again
		}
		if prev == "" {
			return providers.TaskMemberID(t.ID), nil
		}
		next, err := providers.ReadTaskReadOnly(prev)
		if err != nil {
			return "", err
		}
		t = next
	}
	return "", errors.New("任务链超过 64 层")
}

// Owner requires a unique live managed Agent in the exact source worktree.
// A focus/MRU heuristic could send logs to another task; ambiguity is explicit.
func (n nativeAutomationAgents) Owner(ctx context.Context, branch automation.Branch) (string, error) {
	ws, err := n.f.srv.Load().WS.Get(branch.WS)
	if err != nil {
		return "", err
	}
	root, err := ws.Resolve(branch.Repo)
	if err != nil {
		return "", err
	}
	views, err := n.f.srv.Load().AgentSnapshots(ctx)
	if err != nil {
		return "", err
	}
	return ownerInSnapshots(ctx, root.Real, branch, views)
}

// headBranch returns the local branch checked out at dir. It reads the full
// symbolic-ref target (not --short) so a same-named tag cannot make git return
// "heads/<branch>".
func headBranch(ctx context.Context, dir string) (string, error) {
	out, err := gitx.Run(ctx, dir, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", err
	}
	ref := strings.TrimSpace(string(out))
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" {
		return "", fmt.Errorf("%s 的 HEAD 指向 %q，未检出本地分支", dir, ref)
	}
	return branch, nil
}

func ownerInSnapshots(ctx context.Context, root string, branch automation.Branch, views []server.AgentSnapshot) (string, error) {
	var owner string
	for _, view := range views {
		if view.Manifest.WorkspaceID != branch.WS {
			continue
		}
		if len(view.Snapshot.Agents) == 0 || view.Snapshot.Agents[0].Interrupted {
			continue
		}
		if view.Manifest.CWD == "" {
			continue
		}
		cwd, err := filepath.EvalSymlinks(view.Manifest.CWD)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			return "", err
		}
		rel, err := filepath.Rel(root, cwd)
		if err != nil || rel != "." && !filepath.IsLocal(rel) {
			continue
		}
		top, err := gitx.TopLevel(ctx, cwd)
		if err != nil {
			if ctx.Err() == nil && (errors.Is(err, gitx.ErrNotWorkTree) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
				continue
			}
			return "", err
		}
		if filepath.Clean(top) != root {
			continue
		}
		current, err := headBranch(ctx, root)
		if err != nil {
			return "", err
		}
		if current != branch.Name {
			continue
		}
		if owner != "" {
			return "", fmt.Errorf("分支 %s 有多个负责 Agent，请先明确负责人", branch.Name)
		}
		owner = view.Manifest.ID
	}
	if owner == "" {
		return "", errors.New("该分支没有在线的负责 Agent")
	}
	return owner, nil
}
