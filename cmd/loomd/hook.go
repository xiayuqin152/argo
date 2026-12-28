package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"loom/internal/agent/providers"
	"loom/internal/agent/usage"
	"loom/internal/review"
)

// hookCommand is `argo hook`: Claude's native hook for an Argo run. The
// caller's kernel identity is verified before accepting the event; a
// PreToolUse of a file edit then snapshots the file's repository before the
// edit runs (FT174-01, review.RecordEditBase) only when the current launch
// accepted the event.
func hookCommand(in io.Reader) error {
	return hookCommandWithWriter(in, os.Stdout)
}

func hookCommandWithWriter(in io.Reader, out io.Writer) error {
	run := os.Getenv("LOOM_RUN_ID")
	if run == "" {
		return errors.New("LOOM_RUN_ID is missing")
	}
	if err := providers.VerifyAgentRunCaller(os.Getpid(), run, os.Getenv("LOOM_TASK_ID")); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(in, 16<<20+1))
	if err != nil {
		return err
	}
	accepted, err := providers.ReceiveHookForRun(run, os.Getenv("LOOM_LAUNCH_ID"), bytes.NewReader(b))
	if err != nil {
		return err
	}
	if accepted {
		review.RecordEditBase(context.Background(), run, b)
		if reason, block := providers.StopHookBlockReason(run, b); block && out != nil {
			_ = json.NewEncoder(out).Encode(map[string]string{"decision": "block", "reason": reason})
		}
	}
	return nil
}

// statuslineCommand is `argo statusline`: verifies kernel caller identity
// before storing statusline.json or executing the run's chained statusLine
// command, while preserving usage.Receive's exit-0 fallback line contract.
func statuslineCommand(in io.Reader, out io.Writer) error {
	verifiedRun := os.Getenv("LOOM_RUN_ID")
	if verifiedRun != "" {
		if err := providers.VerifyAgentRunCaller(os.Getpid(), verifiedRun, os.Getenv("LOOM_TASK_ID")); err != nil {
			verifiedRun = ""
		}
	}
	return usage.ReceiveForRun(verifiedRun, os.Getenv("LOOM_LAUNCH_ID"), in, out)
}
