package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"loom/internal/ptyd"
	"sync/atomic"
	"testing"
)

func TestViewerWrapperArgumentIntent(t *testing.T) {
	for _, protected := range []bool{false, true} {
		args := []string{"run", "--", "codex"}
		if protected {
			args = []string{"run", "--await-viewer", "--", "codex"}
		}
		run, argv, wait, err := parseAgentCommand(args)
		if err != nil || run != "run" || len(argv) != 1 || argv[0] != "codex" || wait != protected {
			t.Fatal(run, argv, wait, err)
		}
		// The accepted 4432 wrapper's exact argument guard: a new request
		// through an older stable link fails before it can start the CLI.
		if protected && args[1] == "--" {
			t.Fatal("old wrapper could accept protected argv")
		}
	}
}

func TestViewerWrapperStartsOnlyAfterReady(t *testing.T) {
	entered, ready := make(chan struct{}), make(chan struct{})
	var starts atomic.Int32
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- startViewerCLI(context.Background(), func(context.Context) error { close(entered); <-ready; return nil }, func() error {
			if output.String() != ptyd.ViewerStartBoundary("launch") {
				return errors.New("native start did not follow the exact launch boundary")
			}
			starts.Add(1)
			return nil
		}, &output, "launch")
	}()
	<-entered
	if starts.Load() != 0 || output.Len() != 0 {
		t.Fatal("CLI started before viewer")
	}
	close(ready)
	if e := <-done; e != nil || starts.Load() != 1 {
		t.Fatal(e, starts.Load())
	}
}

func TestViewerWrapperFailureAndCancelDoNotStart(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		starts := 0
		var output bytes.Buffer
		err := startViewerCLI(ctx, func(context.Context) error {
			if cancelled {
				cancel()
				return nil
			}
			return errors.New("no viewer")
		}, func() error { starts++; return nil }, &output, "launch")
		cancel()
		if err == nil || starts != 0 || output.Len() != 0 {
			t.Fatal(err, starts)
		}
	}
}

type viewerBoundaryWriteError struct{}

func (viewerBoundaryWriteError) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestViewerWrapperBoundaryWriteFailureDoesNotStart(t *testing.T) {
	starts := 0
	err := startViewerCLI(context.Background(), func(context.Context) error { return nil }, func() error { starts++; return nil }, viewerBoundaryWriteError{}, "launch")
	if !errors.Is(err, io.ErrClosedPipe) || starts != 0 {
		t.Fatal(err, starts)
	}
}
