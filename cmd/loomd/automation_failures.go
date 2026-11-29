package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/automation"
	"loom/internal/gitx"
	"loom/internal/ptyd"
	"loom/internal/server"
)

type automationQueue struct{ f *features }

func (q automationQueue) Deliver(ctx context.Context, run, text string, o automation.Origin) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := q.f.srv.Load().Deliver(run, text, server.DeliverOptions{When: "queue", Submit: true, Source: "automation",
		Origin: &server.QueueOrigin{Switch: o.Switch, Label: o.Label, Why: o.Why, Kind: o.Kind, Ref: o.Ref}})
	return err
}

// branchAt binds producer metadata to an exact, workspace-scoped checkout.
// Checking HEAD again here (and in Owner) refuses a branch switched since the
// execution. OSC cwd/command text is only evidence, never executable input.
func (f *features) branchAt(ctx context.Context, wsID, cwd, want string) (automation.Branch, error) {
	ws, err := f.srv.Load().WS.Get(wsID)
	if err != nil {
		return automation.Branch{}, err
	}
	res, err := ws.Resolve(cwd)
	if err != nil {
		return automation.Branch{}, err
	}
	out, err := gitx.Run(ctx, res.Real, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return automation.Branch{}, err
	}
	top, err := ws.Resolve(strings.TrimSpace(string(out)))
	if err != nil {
		return automation.Branch{}, err
	}
	out, err = gitx.Run(ctx, top.Real, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return automation.Branch{}, err
	}
	branch := strings.TrimSpace(string(out))
	if want != "" && want != branch {
		return automation.Branch{}, fmt.Errorf("%s 当前分支 %s 与失败来源分支 %s 不一致", top.Real, branch, want)
	}
	return automation.Branch{WS: wsID, Repo: top.Real, Name: branch}, nil
}

func sendFailure(ctx context.Context, out chan<- automation.Failure, ev automation.Failure, err error) bool {
	ev.Error = err
	select {
	case out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

type commandFailures struct{ f *features }

func (commandFailures) Kind() automation.FailureKind { return automation.Command }
func (c commandFailures) SubscribeFailures(ctx context.Context) (<-chan automation.Failure, error) {
	events, err := c.f.srv.Load().PTY.Subscribe(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan automation.Failure)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				if ev.Type != "command_failed" {
					continue
				}
				failure, err := c.failure(ctx, ev)
				if !sendFailure(ctx, out, failure, err) {
					return
				}
			}
		}
	}()
	return out, nil
}

// Every command failure carries its terminal and block, and the run when the
// terminal is a managed Agent's own; automation decides from these whether
// it may go to an Agent at all (D80: the user's own shell only when handed off).
func (c commandFailures) failure(ctx context.Context, ev ptyd.Event) (automation.Failure, error) {
	failure := automation.Failure{Kind: automation.Command}
	b, info := ev.Block, ev.Terminal
	if info != nil {
		failure.Terminal, failure.Run = info.ID, server.AgentRunOf(*info)
	}
	if b != nil {
		failure.Seq = b.Seq
	}
	if b == nil || info == nil || b.State != "done" || b.Exit == nil || *b.Exit == 0 || b.Seq <= 0 {
		return failure, errors.New("命令块失败事件缺少执行记录")
	}
	failure.ID = info.ID + ":" + strconv.FormatInt(b.Seq, 10)
	failure.Ref = "term:" + failure.ID
	if strings.TrimSpace(b.Command) == "" {
		return failure, fmt.Errorf("命令块 %s 未报告命令，无法确定稳定失败签名", failure.ID)
	}
	cwd := b.CWD
	if cwd == "" {
		cwd = info.CWD
	}
	branch, err := c.f.branchAt(ctx, info.WS, cwd, "")
	if err != nil {
		return failure, fmt.Errorf("命令块 %s：%w", failure.ID, err)
	}
	failure.Branch = branch
	failure.Signature = b.Command + "\x00exit=" + strconv.Itoa(*b.Exit)
	failure.Title = fmt.Sprintf("命令 %s（exit %d，cwd %s）", b.Command, *b.Exit, cwd)
	failure.Snippet = model.Clean(ev.Output)
	if strings.TrimSpace(failure.Snippet) == "" {
		return failure, fmt.Errorf("命令块 %s 退出码 %d，缓冲中没有输出片段", failure.ID, *b.Exit)
	}
	return failure, nil
}
