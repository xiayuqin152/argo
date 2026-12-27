// cli-parse-exception: raw re-parsing of a recorded argv for the supervisor;
// errors are compared, not reported as CLI usage.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"
)

// These flags must survive both supervisor handover and stack restart.
// --daemon belongs only to the launcher.
func (o *serveOptions) bindServeFlags(f *flag.FlagSet, port int) {
	f.IntVar(&o.port, "port", port, "loopback HTTP API port")
	f.BoolVar(&o.local, "local", false, "skip the TLS gateway, pairing and Tailcat")
	f.StringVar(&o.tokenFile, "token-file", "", "access token file (default: token in the state directory)")
	f.StringVar(&o.link, "link", "", "supervisor's symlink for upgrade rollback (default: ~/.local/bin/argo)")
}

func (o serveOptions) serveFlags() []string {
	args := []string{"--port", strconv.Itoa(o.port), "--token-file", o.tokenFile}
	if o.local {
		args = append(args, "--local")
	}
	if o.link != "" {
		args = append(args, "--link", o.link)
	}
	return args
}

// The verifier parses the recorded argv with the same FlagSet as serve.
func parseServeFlags(name string, args []string, helpOutput io.Writer) (serveOptions, error) {
	var v serveOptions
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	v.bindServeFlags(f, defaultPort)
	f.BoolVar(&v.daemon, "daemon", false, "run in the background and wait for readiness")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			f.SetOutput(helpOutput)
			f.Usage()
		}
		return serveOptions{}, err
	}
	if f.NArg() > 0 {
		return serveOptions{}, errors.New("unexpected positional arguments")
	}
	return v, nil
}

// superviseFlagValues is the exact flag surface of `loomd _supervise`.
type superviseFlagValues struct {
	serveOptions
	upgradeGrace time.Duration
}

func parseSuperviseFlags(name string, args []string) (superviseFlagValues, error) {
	var v superviseFlagValues
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	v.bindServeFlags(f, defaultPort)
	f.DurationVar(&v.upgradeGrace, "upgrade-grace", 30*time.Second, "health check deadline")
	if err := f.Parse(args); err != nil {
		return superviseFlagValues{}, err
	}
	if f.NArg() > 0 {
		return superviseFlagValues{}, errors.New("unexpected positional arguments")
	}
	return v, nil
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
	var o serveOptions
	var err error
	switch args[1] {
	case "serve":
		o, err = parseServeFlags("argo serve (recorded)", args[2:], io.Discard)
	case "_supervise":
		var v superviseFlagValues
		v, err = parseSuperviseFlags("argo _supervise (recorded)", args[2:])
		o = v.serveOptions
	default:
		return recordedFlags{}, fmt.Errorf("unexpected argo subcommand %q", args[1])
	}
	if err != nil {
		return recordedFlags{}, fmt.Errorf("%s argv: %w", args[1], err)
	}
	return recordedFlags{role: args[1], port: o.port, local: o.local, link: o.link, tokenFile: o.tokenFile}, nil
}
