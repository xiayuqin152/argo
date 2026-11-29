package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"loom/internal/control"
)

func TestArgoCLIBackgroundTerminalCreateGuidance(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, workspace := range []string{"", "verified-team"} {
		t.Run("workspace="+workspace, func(t *testing.T) {
			cliHome(t)
			for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
				t.Setenv(key, "")
			}
			c := control.NewServer()
			defer c.Close()
			c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
				return map[string]string{"task": "verified-worker", "workspace": workspace}, nil
			})
			c.Handle("cli.request", func(context.Context, control.Request) (any, error) {
				t.Error("task create guidance dispatched a terminal request")
				return nil, nil
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Listen(socket); err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			err = argoCLI([]string{"terminal", "create"}, nil, &output, io.Discard)
			if commandExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "原生 shell") || !strings.Contains(err.Error(), "--check") || output.Len() != 0 {
				t.Fatalf("task was sent toward workspace guessing instead of its shell: %v %q", err, output.String())
			}
		})
	}
}
