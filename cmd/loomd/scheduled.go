package main

import (
	"errors"
	"os"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
	"loom/internal/schedule"
	"loom/internal/workspace"
)

// newSchedules wires the opt-in scheduled-task scheduler to the same task
// launcher, ptyd terminals and workspace scope checks as the rest of loomd.
func newSchedules(f *features, ws *workspace.Store, exe string) (*schedule.Service, error) {
	opts := schedule.Options{
		Validate: scheduledTargets{Store: ws},
		Precheck: scheduledPrechecker{f: f},
		Agent:    scheduledAgent{Exe: exe},
		Shell:    scheduledShell{f: f},
	}
	// Acceptance tests inject a fixed clock so a one-minute schedule can be
	// driven through the public test hook without waiting. Production never
	// sets this.
	if v := os.Getenv("LOOM_SCHEDULE_TEST_NOW"); v != "" {
		if at, err := time.Parse(time.RFC3339, v); err == nil {
			opts.Now = func() time.Time { return at }
		}
	}
	return schedule.New(opts)
}

type scheduledTargets struct{ Store *workspace.Store }

func (v scheduledTargets) Resolve(projectID, workspaceID, dir string) (string, error) {
	ws, err := v.Store.Get(workspaceID)
	if err != nil {
		return "", err
	}
	if ws.ProjectID != projectID {
		return "", errors.New("工作区不属于选中的项目")
	}
	resolved, err := ws.Resolve(dir)
	if err != nil {
		return "", err
	}
	return resolved.Path, nil
}

// scheduledAgent is exactly `loomd task start`: the schedule never owns a
// second launcher, prompt wrapper or permission model.
type scheduledAgent struct{ Exe string }

func (a scheduledAgent) Start(spec schedule.AgentSpec) (string, error) {
	t, err := providers.StartTaskSpec(providers.TaskSpec{
		Name: spec.Name, Role: spec.Role, CLI: spec.CLI, Autonomy: spec.Autonomy,
		Workdir: spec.Workdir, Prompt: spec.Prompt, Origin: providers.TaskOriginSchedule,
	}, a.Exe)
	if err != nil {
		return "", err
	}
	return t.ID, nil
}

func (a scheduledAgent) Status(taskID string) (schedule.AgentState, error) {
	t, err := providers.RefreshTask(taskID)
	if err != nil {
		return schedule.AgentState{}, err
	}
	st := schedule.AgentState{Ended: t.Ended(), Outcome: t.Outcome}
	switch {
	case t.Status == providers.TaskFailed || t.Status == providers.TaskCrashed || t.Status == providers.TaskCancelled:
		st.Failed = true
	case t.Ended() && t.Outcome != providers.OutcomeReportedDone:
		// blocked, partial, protocol error or an unreported ending all need the
		// user's attention; only a reported done round counts as success.
		st.Failed = true
	}
	if t.Report != nil {
		st.Summary = model.Clean(t.Report.Summary)
	}
	if st.Summary == "" {
		st.Summary = model.Clean(t.Outcome)
	}
	if t.Error != "" {
		st.Error, st.ErrorSummary, st.ErrorCode = model.Clean(t.Error), t.ErrorSummary, t.ErrorCode
	} else if st.Failed && t.ReportError != "" {
		st.Error = model.Clean(t.ReportError)
	}
	return st, nil
}

// scheduledShell starts a plain background terminal: no Agent metadata, no
// prompt injection, no task protocol.
type scheduledShell struct{ f *features }

func (s scheduledShell) Start(spec schedule.ShellSpec) (string, error) {
	srv := s.f.srv.Load()
	if srv == nil || srv.PTY == nil {
		return "", errors.New("终端守护进程尚未就绪")
	}
	info, err := srv.PTY.Create(ptyd.CreateSpec{
		WS: spec.WS, WSName: srv.WorkspaceName(spec.WS), CWD: spec.CWD, Command: []string{"/bin/sh", "-c", spec.Command},
		Env: srv.TerminalEnv(), Cols: 100, Rows: 30, Title: spec.Title,
	})
	if err != nil {
		return "", err
	}
	return info.ID, nil
}

func (s scheduledShell) Status(terminalID string) (schedule.ShellState, error) {
	srv := s.f.srv.Load()
	if srv == nil || srv.PTY == nil {
		return schedule.ShellState{}, errors.New("终端守护进程尚未就绪")
	}
	info, err := srv.PTY.Get(terminalID)
	if err != nil {
		if ptyd.NotFound(err) {
			return schedule.ShellState{Alive: false}, nil
		}
		return schedule.ShellState{}, err
	}
	return schedule.ShellState{Alive: info.Alive, ExitCode: info.ExitCode}, nil
}

func (s scheduledShell) Kill(terminalID string) error {
	srv := s.f.srv.Load()
	if srv == nil || srv.PTY == nil {
		return errors.New("终端守护进程尚未就绪")
	}
	err := srv.PTY.Kill(terminalID)
	if ptyd.NotFound(err) {
		return nil
	}
	return err
}
