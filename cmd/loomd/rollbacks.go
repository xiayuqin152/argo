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
			"                       list argo versions the supervisor rolled back (the gateway refuses to install them again); clear forgets them\n"
	})
}

// rollbacksCommand lists or forgets supervise/rolledback.json (IN-06). The
// gateway reads the file on every hello and upgrade, so a clear takes effect
// on the next connection without restarting serve.
func rollbacksCommand(args []string, stdout io.Writer) error {
	dir, err := superviseDir()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		list := supervise.ReadRolledBack(dir)
		if len(list) == 0 {
			fmt.Fprintln(stdout, "没有已回滚的 Argo 版本。")
			return nil
		}
		for _, rb := range list {
			fmt.Fprintf(stdout, "%s  %s  %s\n  %s\n", rb.At.Local().Format("2006-01-02 15:04:05"), rb.SHA256, rb.Exe, rb.Reason)
		}
		fmt.Fprintln(stdout, "这些版本不会再被安装；确认原因已排除后运行 argo rollbacks clear。")
		return nil
	case len(args) == 1 && args[0] == "clear":
		if err := supervise.ClearRolledBack(dir); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "已清除回滚记录；下次连接时 Argo 会重新推送并检查这些版本。")
		return nil
	}
	return usageError(errors.New("usage: argo rollbacks [clear]"))
}
