package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/slots"
)

const slotHelp = `argo slot — machine-wide places for heavy work (FT20-04)

  argo slot run [--priority high] NAME -- COMMAND [ARGS…]
        wait for a place of NAME (first come, first served), then run COMMAND
        holding it; the place is freed when COMMAND and every child that
        inherited it have exited. --priority high queues ahead of everyone
        else and is accepted only inside a team Leader Agent's process tree.
        A command already holding a place of NAME runs nested ones at once.
  argo slot list [--json]
        who holds each place, who waits and for how long

Places: config.json {"slots": {"heavy": {"max": 2}}}. Exit status of run is
COMMAND's; 2 for a usage error or an undefined NAME.
`

func slotCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, slotHelp)
		return usageError(errors.New("缺少子命令；运行 argo slot --help"))
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, slotHelp)
		return nil
	case "run":
		return slotRun(args[1:], stderr)
	case "list", "ls":
		return slotList(args[1:], stdout)
	}
	return suggestSubcommandError("slot", args[0], nativeSubcommandNames("slot"))
}

func slotRun(args []string, stderr io.Writer) error {
	f := flag.NewFlagSet("argo slot run", flag.ContinueOnError)
	priority := f.String("priority", slots.PriorityNormal, "normal or high (team Lead only)")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	rest := f.Args()
	if len(rest) < 3 || rest[1] != "--" {
		return usageError(errors.New("usage: argo slot run [--priority high] NAME -- COMMAND [ARGS…]"))
	}
	if *priority != slots.PriorityNormal && *priority != slots.PriorityHigh {
		return usageError(fmt.Errorf("--priority 只能是 normal 或 high，不是 %q", *priority))
	}
	name, argv := rest[0], rest[2:]
	if _, err := exec.LookPath(argv[0]); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	h, err := slots.Acquire(ctx, slots.Request{
		Name: name, High: *priority == slots.PriorityHigh, Command: argv,
		Progress: func(p slots.Progress) {
			fmt.Fprintf(stderr, "argo slot: 等名额 %s（占用 %d/%d，前面 %d 个，已等 %s）%s\n", name, p.Busy, p.Max, p.Ahead, slotDuration(p.Waited), time.Now().Format("15:04:05"))
		},
	})
	if errors.Is(err, slots.ErrUnknown) {
		return usageError(err)
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("已取消排队")
	}
	if err != nil {
		return err
	}
	if h.Nested {
		fmt.Fprintf(stderr, "argo slot: 已在名额 %s #%d 里，直接运行\n", name, h.Slot)
	} else {
		fmt.Fprintf(stderr, "argo slot: 拿到名额 %s #%d（等了 %s）%s\n", name, h.Slot, slotDuration(h.Waited), time.Now().Format("15:04:05"))
	}
	stop()
	return slots.Exec(h, argv)
}

func slotList(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo slot list", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "machine-readable output")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo slot list [--json]"))
	}
	list, err := slots.List()
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"slots": list})
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, `没有定义名额；在 config.json 里加 {"slots":{"heavy":{"max":2}}}`)
		return nil
	}
	now := time.Now()
	for _, s := range list {
		fmt.Fprintf(stdout, "%s  占用 %d/%d · %d 个在等\n", s.Name, len(s.Holders), s.Max, len(s.Waiting))
		for _, h := range s.Holders {
			switch {
			case h.PID == 0:
				fmt.Fprintf(stdout, "  #%d  记录读不到\n", h.Slot)
			case !h.Alive:
				fmt.Fprintf(stdout, "  #%d  %s  pid %d 已退出，子进程仍占着  %s\n", h.Slot, slotDuration(now.Sub(*h.Acquired)), h.PID, slotWho(h.Entry))
			default:
				fmt.Fprintf(stdout, "  #%d  %s  pid %d  %s\n", h.Slot, slotDuration(now.Sub(*h.Acquired)), h.PID, slotWho(h.Entry))
			}
		}
		for i, w := range s.Waiting {
			fmt.Fprintf(stdout, "  等%d  已等 %s  pid %d  %s\n", i+1, slotDuration(now.Sub(w.Queued)), w.PID, slotWho(w))
		}
	}
	return nil
}

// slotWho is an entry's command, working directory and Lead mark on one line.
func slotWho(e slots.Entry) string {
	s := model.Clip(model.OneLine(strings.Join(e.Command, " ")), 80) + "  (" + e.Dir + ")"
	if e.Lead != "" {
		s += "  Lead " + e.Lead
	}
	return s
}

func slotDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	}
	return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
}
