// Package procsig keeps a long-lived daemon alive through signals that would
// otherwise end it, without leaving them ignored for its children.
package procsig

import (
	"os"
	"os/signal"
)

// Absorb makes the process survive sigs (a vanished terminal, a closed pipe).
// It uses Notify rather than signal.Ignore on purpose: an ignored disposition
// is inherited across exec, so every program started by the daemon (a
// terminal's shell, its jobs) would never see Ctrl-C, SIGHUP or SIGPIPE; a
// caught one is reset to the default in the child.
func Absorb(sigs ...os.Signal) {
	ch := make(chan os.Signal, 8)
	signal.Notify(ch, sigs...)
	go func() {
		for range ch {
		}
	}()
}
