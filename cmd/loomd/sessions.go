package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

const sessionsUsage = `usage: argo sessions external [--json]

  external   native Claude Code / Codex conversations outside Argo: live CLI
             processes (Claude's process registry, Codex's open rollout) and
             conversations that ended in the last 30 minutes. Read-only: no
             process is signalled and no native file is written.`

func sessionsCommand(args []string) error {
	if len(args) == 0 || args[0] != "external" {
		return usageError(errors.New(sessionsUsage))
	}
	f := flag.NewFlagSet("argo sessions external", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "machine-readable list")
	if err := parseCommand(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New(sessionsUsage))
	}
	rep, err := externalSessions(context.Background())
	if err != nil {
		return err
	}
	return printExternal(os.Stdout, rep, *asJSON)
}

// externalSessions scans the history library once (a one-shot command has no
// warm index), then takes one observation.
func externalSessions(ctx context.Context) (sessions.ExternalReport, error) {
	ix := sessions.New(sessions.Options{})
	if profiles, err := providers.Profiles(); err == nil {
		for _, p := range profiles {
			if p.NativeHome != "" && (p.Engine == "claude" || p.Engine == "codex") {
				ix.AddHome(p.Engine, p.NativeHome)
			}
		}
	}
	if err := ix.Scan(ctx); err != nil {
		return sessions.ExternalReport{}, err
	}
	owned, err := providers.ArgoSessions()
	if err != nil {
		return sessions.ExternalReport{}, err
	}
	live := sessions.NewLive(ix)
	defer live.Close()
	return live.External(ctx, owned, time.Now())
}

// externalRow is the CLI's JSON row: the local user may see their own
// transcript paths, which the HTTP API keeps to the daemon.
type externalRow struct {
	sessions.External
	Transcript string `json:"transcript,omitempty"`
}

func printExternal(w io.Writer, rep sessions.ExternalReport, asJSON bool) error {
	if asJSON {
		out := struct {
			sessions.ExternalReport
			Sessions []externalRow `json:"sessions"`
		}{ExternalReport: rep, Sessions: make([]externalRow, 0, len(rep.Sessions))}
		for _, s := range rep.Sessions {
			out.Sessions = append(out.Sessions, externalRow{External: s, Transcript: s.Transcript})
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if !rep.Supported {
		_, err := fmt.Fprintln(w, "此平台不支持列出本地其他会话（需要 Linux /proc）")
		return err
	}
	for _, s := range rep.Sessions {
		state := "已结束"
		if s.Live {
			state = "运行中"
			if s.Status != "" {
				state = s.Status
			}
			if s.WaitingFor != "" {
				state += "（" + s.WaitingFor + "）"
			}
		}
		title := s.Title
		if title == "" {
			title = "新会话"
		}
		cli := s.CLI
		if cli == "" {
			cli = s.Engine
		}
		fmt.Fprintf(w, "%-8s %-36s %-14s %s  %s\n", cli, s.ID, state, model.Clip(title, 60), s.CWD)
	}
	if len(rep.Sessions) == 0 {
		fmt.Fprintln(w, "没有 Argo 之外的会话")
	}
	if rep.Unrecognized > 0 {
		fmt.Fprintf(w, "%d 条 Claude 登记无法识别（格式与本版本不符）\n", rep.Unrecognized)
	}
	for _, engine := range []string{"claude", "codex"} {
		if n := rep.Unbound[engine]; n > 0 {
			fmt.Fprintf(w, "另有 %d 个 %s 进程无法确定会话（wrapper 改写原生环境时，请在 profile 里设置 native_home）\n", n, engine)
		}
	}
	return nil
}
