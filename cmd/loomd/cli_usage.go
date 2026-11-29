package main

import (
	"errors"
	"flag"

	"loom/internal/control"
)

// parseCommand parses one command's flags. Bad flags and malformed values are
// always usage errors (exit 2). An explicit -h/--help returns flag.ErrHelp,
// which main treats as success after the FlagSet has printed its usage.
func parseCommand(f *flag.FlagSet, args []string) error {
	err := f.Parse(args)
	if err == nil {
		return nil
	}
	if errors.Is(err, flag.ErrHelp) {
		return flag.ErrHelp
	}
	return usageError(err)
}

// commandExitCode maps a command error to the process status. Help is not an
// error; everything else follows control's 0/1/2/3/124 contract.
func commandExitCode(err error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return control.ExitCode(err)
}
