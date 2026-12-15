package main

import (
	"errors"
	"fmt"
	"io"

	"loom/internal/supervise"
)

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo rollbacks [clear]\n" +
			"                       list argo versions the supervisor rolled back (argo update skips these versions); clear forgets them\n"
	})
}

// rollbacksCommand manages the versions excluded from host updates.
func rollbacksCommand(args []string, stdout io.Writer) error {
	dir, err := superviseDir()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		list, err := supervise.LoadRolledBack(dir)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Fprintln(stdout, "没有已回滚的 Argo 版本。")
			return nil
		}
		for _, rb := range list {
			fmt.Fprintf(stdout, "%s  %s  %s\n  %s\n", rb.At.Local().Format("2006-01-02 15:04:05"), rb.SHA256, rb.Exe, rb.Reason)
		}
		fmt.Fprintln(stdout, "argo update 会跳过这些版本。确认问题解决后，执行 argo rollbacks clear。")
		return nil
	case len(args) == 1 && args[0] == "clear":
		if err := supervise.ClearRolledBack(dir); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "已清除回滚记录。可用 argo update 重新检查和安装。")
		return nil
	}
	return usageError(errors.New("usage: argo rollbacks [clear]"))
}
