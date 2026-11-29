package main

import (
	"context"
	"errors"
	"io"

	"loom/internal/ptyd"
)

func parseAgentCommand(args []string) (run string, argv []string, viewer bool, err error) {
	if len(args) >= 4 && args[1] == "--await-viewer" {
		viewer = true
		args = append([]string{args[0]}, args[2:]...)
	}
	if len(args) < 3 || args[1] != "--" {
		return "", nil, false, errors.New("usage: argo _agent <run> [--await-viewer] -- <command> [args…]")
	}
	return args[0], args[2:], viewer, nil
}

// The production wrapper passes cmd.Start here; tests control only the
// transport wait and start side effect, without running a CLI or PTY.
func startViewerCLI(ctx context.Context, wait func(context.Context) error, start func() error, output io.Writer, launch string) error {
	if err := wait(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Keep the child attached directly to its PTY. The in-band boundary orders
	// every earlier wrapper byte before native output, without proxying stdio
	// or discarding a prompt that reaches ptyd before the started RPC.
	if _, err := io.WriteString(output, ptyd.ViewerStartBoundary(launch)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return start()
}
