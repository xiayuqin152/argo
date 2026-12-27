package main

import (
	"errors"
	"flag"
	"net"
	"testing"

	"loom/internal/control"
)

func TestReviewOpenCommand(t *testing.T) {
	cliHome(t)
	for _, prefix := range [][]string{nil, {"open"}} {
		if err := reviewCommand(append(prefix, "--mr", "g/r!1", "--fetch", "--help")); !errors.Is(err, flag.ErrHelp) {
			t.Errorf("review %v --mr ... --help: %v", prefix, err)
		}
		if err := reviewCommand(append(prefix, "--mr", "g/r!1", "--base", "main")); control.ExitCode(err) != control.CodeUsage {
			t.Errorf("review %v: expected conflicting flags, got %v", prefix, err)
		}
		// Valid requests reach the control socket, absent in this private home.
		for _, args := range [][]string{prefix, append(prefix, "--base", "main", "--head", "HEAD")} {
			var op *net.OpError
			if err := reviewCommand(args); !errors.As(err, &op) || op.Op != "dial" || op.Net != "unix" {
				t.Errorf("review %v: expected control call, got %v", args, err)
			}
		}
	}
}
