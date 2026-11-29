package server

// Native delivery for the Agent message queue (docs/api.md v1.26 #11).
//
// The queue (v1.22 #6, internal/server/queue.go) normally holds messages
// until the Agent is idle and then pastes them into the PTY. When the run is
// Codex and the installed Codex supports `codex queue`, a complete
// instruction can instead be handed to Codex's own queue at any time: it
// waits there without interrupting the turn that is running. Anything the
// native path cannot take (another engine, no bound thread, an older Codex,
// a paste without Enter) falls back to the existing PTY delivery and its
// idle rules.
//
// The surface is a small interface so the queue depends on the capability,
// not on Codex:
//
//	handled, err := h.s.Native.DeliverNative(ctx, NativeMessage{Run: run, Text: it.Text, Submit: it.Submit})
//
// queue.go uses it on every delivery path:
//   - deliverReady (auto and the loop): a Submit item is offered to the native
//     queue before autoHold, so a working Codex receives it without a PTY
//     paste; native acceptance retains a read-only handoff record.
//   - Server.Deliver's direct path (auto while idle, when=now): native first,
//     then the PTY.
//   - sendQueue (one item, or flush all): native first, then the PTY.
//   - SubmittedAt/SubmittedRev are updated for native submits too, so a
//     following paste-only message still waits for this one to be worked.
//   - Items with Submit=false are deliberately not native: they are meant to
//     stay editable in the composer, and `codex queue` would send them.
//   - The native path never runs while the Agent waits on a question or sits
//     in error: that state keeps the old hold, so the queue cannot answer a
//     prompt.

import (
	"context"
	"os"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/codexqueue"
)

// NativeMessage is one message the queue may deliver through the Agent's own
// CLI.
type NativeMessage struct {
	Run    string
	Text   string
	Target *terminalAgentIdentity
	Home   string // server-captured native home; never accepted from a request
	Submit bool   // a complete instruction (Enter), not an editable paste
}

// NativeDeliverer is the pluggable native delivery path of the message queue.
// DeliverNative returns handled=true when the Agent's own queue took the
// message: the caller must not paste it and must not hold it until the Agent
// is idle. handled=false with a nil error means the caller uses the PTY path
// and its existing rules. An ErrOutcomeUnknown means the CLI may already
// have accepted it; the queue retains that outcome without resending.
type NativeDeliverer interface {
	DeliverNative(ctx context.Context, m NativeMessage) (handled bool, err error)
}

// CodexDeliverer delivers instructions to Codex with
// `codex queue --thread=<id> --message=<text>`.
type CodexDeliverer struct {
	Queue *codexqueue.Deliverer
}

// NewCodexDeliverer returns the production Codex deliverer.
func NewCodexDeliverer() *CodexDeliverer {
	return &CodexDeliverer{Queue: codexqueue.New()}
}

// DeliverNative implements NativeDeliverer.
func (d *CodexDeliverer) DeliverNative(ctx context.Context, m NativeMessage) (bool, error) {
	if d == nil || d.Queue == nil || !m.Submit {
		return false, nil
	}
	if providers.CodexSlashCommand(m.Text) {
		// `codex queue` hands it to the model as text; the TUI runs it
		// (FT118-02): paste it once the Agent is idle.
		return false, nil
	}
	manifest, err := store.Manifest(m.Run)
	if err != nil {
		return false, err
	}
	if m.Target != nil && m.Target.Engine != manifest.Profile.Engine {
		return false, errWakeOrigin
	}
	if manifest.Profile.Engine != "codex" {
		return false, nil
	}
	if m.Home != "" && providers.NativeHome(manifest) != m.Home {
		return false, errWakeOrigin
	}
	// The thread the process is on now: a /new inside Codex moves it, and a
	// queued message must not land in the conversation the user left.
	thread := providers.LiveCodexThread(manifest)
	if m.Target != nil {
		current := managedOrigin(manifest)
		current.Session = thread
		if !m.Target.Matches(current) {
			return false, errWakeOrigin
		}
	}
	if thread == "" {
		return false, nil // no native thread yet, or not the live one: paste like before
	}
	// The Agent was started from providers.Executable(profile): it prefers the
	// detected absolute Path (which can live outside PATH, e.g. LOOM_CLI_PATH
	// or ~/.local/bin) and only then resolves the command. Use the same file
	// for `codex queue`, so a different codex on PATH is never run instead.
	command, err := providers.Executable(manifest.Profile)
	if err != nil {
		return false, nil // the CLI is gone: the PTY path reports it
	}
	return d.Queue.Deliver(ctx, codexqueue.Message{
		Command: command,
		Cwd:     manifest.CWD,
		Thread:  thread,
		Text:    m.Text,
		Env:     codexEnvironment(manifest),
	})
}

// codexEnvironment is the environment of the Agent's Codex CLI. NativeHome
// is the CODEX_HOME captured when the Agent was launched, so the queue call
// finds the same sessions even if loomd's own environment changed.
func codexEnvironment(m model.Manifest) []string {
	env := providers.ChildEnvironment(os.Environ())
	if m.NativeHome == "" {
		return env
	}
	out := env[:0]
	for _, kv := range env {
		if key, _, _ := strings.Cut(kv, "="); key != "CODEX_HOME" {
			out = append(out, kv)
		}
	}
	return append(out, "CODEX_HOME="+m.NativeHome)
}
