package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/preflight"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/statefile"
	"loom/internal/supervise"
)

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo state list [--json] | backup | restore <类别> [--at 时间] [--only 路径] [--include-deleted]\n" +
			"                       user-state versions and rolling backups; restore one class\n" +
			"                       (argo must be stopped; terminals keep running in ptyd)\n"
	})
}

const stateUsage = "usage: argo state list [--json] | argo state backup | argo state restore <类别> [--at 时间] [--only 路径] [--include-deleted]"

// stateCommand is `loomd state` (D68): the inventory of user-state files and
// their versions, the rolling backups, and per-class restore.
func stateCommand(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageError(errors.New(stateUsage))
	}
	d, err := statefile.DefaultDirs()
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		f := flag.NewFlagSet("argo state list", flag.ContinueOnError)
		asJSON := f.Bool("json", false, "machine-readable")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return usageError(errors.New(stateUsage))
		}
		return stateList(d, stdout, *asJSON)
	case "backup":
		if len(args) != 1 {
			return usageError(errors.New(stateUsage))
		}
		if err := requireOperatorCLI("argo state backup", false, "备份状态目录属于主机运维操作，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
		s, err := statefile.TakeSnapshot(d, statefile.ReasonManual, buildLabel(), false)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "已备份 %d 个文件：%s\n", len(s.Files), s.Dir)
		return err
	case "restore":
		f := flag.NewFlagSet("argo state restore", flag.ContinueOnError)
		at := f.String("at", "", "restore from the newest backup taken at or before this time (2006-01-02 15:04[:05], RFC 3339 or a backup id)")
		only := f.String("only", "", "restore this one file of the class (its path relative to the state or config directory, as the recovery hints write it)")
		withDeleted := f.Bool("include-deleted", false, "also bring back records deleted since the backup")
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return usageError(errors.New(stateUsage))
		}
		class := args[1]
		if err := parseCommand(f, args[2:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return usageError(errors.New(stateUsage))
		}
		if err := requireOperatorCLI("argo state restore", false, "恢复状态目录属于破坏性运维操作，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
		// Keep both the direct serve and a supervisor in restart backoff
		// out until the last restored file is in place.
		launch, err := lockLaunch()
		if err != nil {
			return err
		}
		defer launch.Close()
		d.State = filepath.Dir(launch.Name())
		when, err := parseAt(d, *at)
		if err != nil {
			return usageError(err)
		}
		unlock, err := lockIdleServe()
		if err != nil {
			return fmt.Errorf("无法确认服务与看护进程均已停止，拒绝恢复：%w；若在运行，请先执行 argo stop（终端留在 ptyd 里继续运行），恢复后再启动", err)
		}
		defer unlock()
		res, err := statefile.Restore(d, class, when, buildLabel(), statefile.RestoreOptions{Only: *only, IncludeDeleted: *withDeleted})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "已从备份 %s（%s）恢复 %s 的 %d 个文件：\n", res.From.ID, res.From.Created.Local().Format("2006-01-02 15:04:05"), class, len(res.Files))
		for _, p := range res.Files {
			fmt.Fprintln(stdout, "  "+p)
		}
		if len(res.Broken) > 0 {
			fmt.Fprintf(stdout, "注意：其中 %d 个文件在这份备份里本身就读不出（备份拍于损坏之后），恢复后仍是坏的；argo state list 里找更早的一份，用 --at 指定：\n", len(res.Broken))
			for _, p := range res.Broken {
				fmt.Fprintln(stdout, "  "+p)
			}
		}
		if len(res.Skipped) > 0 {
			fmt.Fprintf(stdout, "备份之后已删除的 %d 条记录没有恢复（要一起恢复加 --include-deleted）：\n", len(res.Skipped))
			for _, p := range res.Skipped {
				fmt.Fprintln(stdout, "  "+p)
			}
		}
		undo := ""
		if *only != "" {
			undo = " --only " + *only // undo that one file, not the whole class (BG103-05)
		}
		_, err = fmt.Fprintf(stdout, "恢复前的状态在备份 %s；要撤销：argo state restore %s --at %s%s\n", res.Saved.ID, class, res.Saved.ID, undo)
		return err
	}
	return usageError(errors.New(stateUsage))
}

func stateList(d statefile.Dirs, stdout io.Writer, asJSON bool) error {
	snaps, err := statefile.Snapshots(d)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(map[string]any{"declared": statefile.Declared(), "backups": snaps})
	}
	fmt.Fprintln(stdout, "状态类别（本版本写的版本 / 能升级的最低版本）：")
	for _, k := range statefile.Kinds() {
		if k.Cache {
			fmt.Fprintf(stdout, "  %-15s %-22s 缓存，不备份\n", "-", k.Name)
			continue
		}
		fmt.Fprintf(stdout, "  %-15s %-22s v%d（从 v%d 起）  %s\n", k.Class, k.Name, k.Current, k.Min(), k.Label)
	}
	if len(snaps) == 0 {
		_, err := fmt.Fprintln(stdout, "还没有备份。")
		return err
	}
	fmt.Fprintln(stdout, "备份（新的在前）：")
	for _, s := range snaps {
		kept := ""
		if s.Pinned {
			kept = "  （隔离提示指向它，不参与轮换）"
		}
		fmt.Fprintf(stdout, "  %s  %-11s %3d 个文件  %s%s\n", s.Created.Local().Format("2006-01-02 15:04:05"), s.Reason, len(s.Files), s.ID, kept)
	}
	return nil
}

// parseAt accepts a backup id, RFC 3339, or local "2006-01-02 15:04[:05]".
func parseAt(d statefile.Dirs, at string) (time.Time, error) {
	if at == "" {
		return time.Time{}, nil
	}
	if list, err := statefile.Snapshots(d); err == nil {
		for _, s := range list {
			if s.ID == at {
				return s.Created, nil
			}
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, at, time.Local); err == nil {
			if !strings.Contains(layout, ":05") {
				t = t.Add(time.Minute - time.Nanosecond) // the whole minute
			} else {
				t = t.Add(time.Second - time.Nanosecond)
			}
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("--at %q 不是时间（例如 2026-11-05 14:00）或备份 id（argo state list）", at)
}

func buildLabel() string { return server.Version + "-" + server.Commit }

// localTarget is this build's declaration (`loomd version --json`).
func localTarget() preflight.Target {
	return preflight.Target{Version: server.Version, Commit: server.Commit, PTYD: ptyd.Version, Build: server.Build,
		PTYDAttachable: []int{ptyd.Version}, State: statefile.Declared()}
}

// admitUpgrade is the preflight every upgrade entry runs (D68): refuse a
// target that cannot read the state, or that strands live terminals unless
// confirm names exactly them; then snapshot the state before the switch.
func admitUpgrade(t preflight.Target, confirm string) error {
	e, err := preflight.DefaultEnv()
	if err != nil {
		return err
	}
	if err := checkUpgrade(e, t, confirm); err != nil {
		return err
	}
	if _, err := statefile.TakeSnapshot(e.Dirs, statefile.ReasonPreUpgrade, buildLabel()+"→"+t.Version+"-"+t.Commit, false); err != nil {
		return fmt.Errorf("升级前备份状态失败，未升级：%w", err)
	}
	return nil
}

// The rolling-backup timer: first a minute after serve starts, then hourly.
var snapshotFirst, snapshotEvery = time.Minute, time.Hour

// hourlySnapshots keeps one rolling backup per hour while serve runs (only
// when something changed).
func hourlySnapshots(stop <-chan struct{}) {
	d, err := statefile.DefaultDirs()
	if err != nil {
		log.Printf("state backup: %v", err)
		return
	}
	wait := snapshotFirst
	for {
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
		wait = snapshotEvery
		if _, err := statefile.TakeSnapshot(d, statefile.ReasonHourly, buildLabel(), true); err != nil {
			log.Printf("state backup: %v", err)
		}
	}
}

// rollbackPutBack is the supervisor's BeforeRollback (BG53-01): the state
// files prev cannot read go back to their pre-upgrade copies before prev
// starts again (the new build's files were copied aside just before). prev
// declares what it reads; a build without a declaration reads each kind's
// Legacy version. A failed probe tells us nothing about that version.
func rollbackPutBack(prev string, image os.FileInfo) (string, error) {
	// An install can move or replace the file during backup or the probe.
	if err := supervise.CheckRollbackBinary(prev, image); err != nil {
		return "", err
	}
	t, err := preflight.Probe(prev)
	if err != nil {
		return "", fmt.Errorf("%s version --json 失败：%w", prev, err)
	}
	if err := supervise.CheckRollbackBinary(prev, image); err != nil {
		return "", err
	}
	d, err := statefile.DefaultDirs()
	if err != nil {
		return "", err
	}
	put, failed, err := statefile.PutBack(d, t.State)
	if err != nil {
		return "", fmt.Errorf("没能检查旧版本能否读现有状态：%w", err)
	}
	var note string
	if len(put) > 0 {
		note = fmt.Sprintf("；旧版本读不了的 %d 个状态文件已换回升级前的副本：%s", len(put), strings.Join(put, "、"))
	}
	if len(failed) > 0 {
		note += fmt.Sprintf("；%d 个状态文件旧版本读不了、也没有旧副本可换：%s", len(failed), strings.Join(failed, "；"))
	}
	return note, nil
}

// handoverPreflight is the supervisor's check before it starts the binary
// serve handed over: the same rules as the other entries, without a second
// snapshot (the entry that installed it took one).
func handoverPreflight(exe, confirm string) error {
	t, err := preflight.Probe(exe)
	if err != nil {
		return fmt.Errorf("%s 不是可运行的 Argo：%w", exe, err)
	}
	e, err := preflight.DefaultEnv()
	if err != nil {
		return err
	}
	return checkUpgrade(e, t, confirm)
}

func checkUpgrade(e preflight.Env, t preflight.Target, confirm string) error {
	r, err := preflight.Check(e, t)
	if err != nil {
		return fmt.Errorf("升级预检失败：%w", err)
	}
	return r.Err(t, confirm)
}
