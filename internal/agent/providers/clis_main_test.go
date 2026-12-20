package providers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"loom/internal/testisolate"
	"loom/internal/worktrees/protection"
)

func TestMain(m *testing.M) {
	IgnoreOuterTermScopeForTest()
	if len(os.Args) > 1 && os.Args[1] == taskGroupAnchorArg {
		if dir := os.Getenv("LOOM_TEST_OWNER_ANCHOR_WAIT"); dir != "" {
			if err := os.WriteFile(dir+"/anchor-ready", nil, 0600); err != nil {
				panic(err)
			}
			for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(dir + "/anchor-release"); err == nil {
					break
				}
				if time.Now().After(deadline) {
					panic("private anchor setup gate timed out")
				}
			}
		}
	}
	if TaskGroupAnchorCommand(os.Args[1:]) {
		os.Exit(0)
	}
	// Removal fixtures hold no non-Git work. Tests of the protection hook set
	// their own reader and restore it; production wires the daemon or the
	// control socket (a nil reader refuses every removal).
	WorktreeProtection = func(_ context.Context, paths []string) (map[string]protection.Protection, error) {
		out := make(map[string]protection.Protection, len(paths))
		for _, path := range paths {
			out[path] = protection.Protection{}
		}
		return out, nil
	}
	// The process-table seam is wired by cmd/loomd in production. Package
	// fixtures have no outside processes; tests that need them set their own.
	OccupantsIn = func(context.Context, []string, []int) (map[string][]OccupantInfo, error) { return nil, nil }
	if len(os.Args) > 1 && os.Args[1] == "_test-task-owner-actor" {
		os.Exit(testisolate.Helper(func() int { return taskOwnerTestActor(os.Args[2:]) }))
	}
	if len(os.Args) > 1 && os.Args[1] == taskProcessOwnerArg {
		os.Exit(testisolate.Helper(func() int {
			// The retry clock is a test seam; preserve it across the new
			// process boundary without adding a production environment knob.
			if value := os.Getenv("LOOM_TEST_TASK_RETRY_BASE"); value != "" {
				var err error
				taskRetryBase, err = time.ParseDuration(value)
				if err != nil {
					panic(err)
				}
			}
			_, err := TaskProcessOwnerCommand(os.Args[1:])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}))
	}
	// These helpers operate on the spawning test's private task store and CLI.
	if os.Getenv("LOOM_TASK_TEST_RUNNER") == "1" || os.Getenv("ARGO_TASK_SEND_PROBE") == "1" {
		os.Exit(testisolate.Helper(m.Run))
	}
	os.Exit(testisolate.Main(m.Run))
}
