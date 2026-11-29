package providers

import (
	"sync/atomic"
	"time"

	"loom/internal/agent/model"
)

// CommandReader is what an optional extension reads from the shell commands an
// agent runs: providers names no tool, it only hands every command over. An
// extension registers one to extract remote builds and environment lanes.
type CommandReader interface {
	// Started gets the shell command text of a tool call when it starts
	// (one command per line for a Codex code-mode script).
	Started(a *model.Agent, call, command string, at time.Time)
	// Returned is told a call's result is in; result reads it only when the
	// reader asks: failed is a tool error or a non-zero exit (a command still
	// running is not failed), output the result's text.
	Returned(a *model.Agent, call string, result func() (failed bool, output string))
}

type readerBox struct{ r CommandReader }

var commandReader atomic.Pointer[readerBox]

// SetCommandReader registers r for every parser; nil removes it.
func SetCommandReader(r CommandReader) {
	if r == nil {
		commandReader.Store(nil)
		return
	}
	commandReader.Store(&readerBox{r})
}

func commandStarted(a *model.Agent, call, command string, at time.Time) {
	if b := commandReader.Load(); b != nil && command != "" {
		b.r.Started(a, call, command, at)
	}
}

func commandReturned(a *model.Agent, call string, result func() (bool, string)) {
	if b := commandReader.Load(); b != nil {
		b.r.Returned(a, call, result)
	}
}
