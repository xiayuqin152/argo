// cli-parse-exception: raw re-parsing of a recorded argv for the supervisor;
// errors are compared, not reported as CLI usage.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"time"
)

// serveFlagValues is the exact flag surface of `loomd serve`. The verifier
// parses a recorded argv with this same FlagSet, so --local=false, repeated
// flags, `--`, single-dash forms and malformed values have the same meaning
// as the process actually had at startup.
type serveFlagValues struct {
	port      int
	daemon    bool
	local     bool
	tokenFile string
	link      string
}

func newServeFlags(name string) (*flag.FlagSet, *serveFlagValues) {
	v := &serveFlagValues{port: defaultPort}
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.IntVar(&v.port, "port", defaultPort, "port on 127.0.0.1")
	f.BoolVar(&v.daemon, "daemon", false, "run detached")
	f.BoolVar(&v.local, "local", false, "loopback-only local mode")
	f.StringVar(&v.tokenFile, "token-file", "", "access token file")
	f.StringVar(&v.link, "link", "", "argo symlink for upgrade rollback")
	return f, v
}

func parseServeFlags(name string, args []string) (serveFlagValues, error) {
	f, v := newServeFlags(name)
	if err := f.Parse(args); err != nil {
		return serveFlagValues{}, err
	}
	if f.NArg() > 0 {
		return serveFlagValues{}, errors.New("unexpected positional arguments")
	}
	return *v, nil
}

// superviseFlagValues is the exact flag surface of `loomd _supervise`.
type superviseFlagValues struct {
	port         int
	local        bool
	tokenFile    string
	link         string
	upgradeGrace time.Duration
}

func newSuperviseFlags(name string) (*flag.FlagSet, *superviseFlagValues) {
	v := &superviseFlagValues{port: defaultPort, upgradeGrace: 30 * time.Second}
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.IntVar(&v.port, "port", defaultPort, "serve's port")
	f.BoolVar(&v.local, "local", false, "restart serve in local mode")
	f.StringVar(&v.tokenFile, "token-file", "", "access token file")
	f.StringVar(&v.link, "link", "", "argo symlink for upgrade rollback")
	f.DurationVar(&v.upgradeGrace, "upgrade-grace", 30*time.Second, "health check deadline")
	return f, v
}

func parseSuperviseFlags(name string, args []string) (superviseFlagValues, error) {
	f, v := newSuperviseFlags(name)
	if err := f.Parse(args); err != nil {
		return superviseFlagValues{}, err
	}
	if f.NArg() > 0 {
		return superviseFlagValues{}, errors.New("unexpected positional arguments")
	}
	return *v, nil
}

// recordedFlags is what a live process's argv says, parsed with the same
// FlagSet as the real command. It is not inferred from substring presence.
type recordedFlags struct {
	role      string
	port      int
	local     bool
	link      string
	tokenFile string
}

func parseRecordedLoomdArgs(args []string) (recordedFlags, error) {
	if len(args) < 2 {
		return recordedFlags{}, errors.New("argv has no argo subcommand")
	}
	switch args[1] {
	case "serve":
		v, err := parseServeFlags("argo serve (recorded)", args[2:])
		if err != nil {
			return recordedFlags{}, fmt.Errorf("serve argv: %w", err)
		}
		return recordedFlags{role: "serve", port: v.port, local: v.local, link: v.link, tokenFile: v.tokenFile}, nil
	case "_supervise":
		v, err := parseSuperviseFlags("argo _supervise (recorded)", args[2:])
		if err != nil {
			return recordedFlags{}, fmt.Errorf("_supervise argv: %w", err)
		}
		return recordedFlags{role: "_supervise", port: v.port, local: v.local, link: v.link, tokenFile: v.tokenFile}, nil
	default:
		return recordedFlags{}, fmt.Errorf("unexpected argo subcommand %q", args[1])
	}
}
