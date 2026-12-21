package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"loom/internal/control"
	"loom/internal/index"
)

const indexHelp = `argo index — look up symbols in Argo's code index (read-only)

Usage:
  argo index def <name> [--kind k[,k]] [--workspace <id>] [--json]
                       find definitions by exact name, Pkg.Name, Type.Method or ns::Name
  argo index symbols <query> [--workspace <id>] [--json]
                       fuzzy symbol search

Example:
  argo index def ServeHTTP --kind method,function --workspace ID --json

Only the roots of the caller's workspace are searched (the Agent's or
terminal's workspace; elsewhere the one workspace whose roots contain the
current directory, or --workspace). Each line is "path:line kind container"
(symbols adds the name), at most 50. While a repository's first index is
still being built the command says 「索引还在建（N%）」 and does not grep.
Exit status: 0 found, 1 nothing found (or failed), 2 usage.
`

type indexReply struct {
	Matches  []index.Match `json:"matches"`
	Total    int           `json:"total"`
	Building *struct {
		Percent int      `json:"percent"`
		Roots   []string `json:"roots"`
	} `json:"building,omitempty"`
	Errors []struct {
		Root  string `json:"root"`
		Error string `json:"error"`
	} `json:"errors,omitempty"`
}

func indexUsage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...) + "（argo index --help）", Code: control.CodeUsage}
}

func indexCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, indexHelp)
		if len(args) == 0 {
			return indexUsage("缺少子命令")
		}
		return nil
	}
	cmd, rest := args[0], args[1:]
	if cmd != "def" && cmd != "symbols" {
		return indexUsage("未知子命令 %q", cmd)
	}
	f := flag.NewFlagSet("argo index "+cmd, flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print JSON")
	ws := f.String("workspace", "", "workspace id")
	var kind *string
	if cmd == "def" {
		kind = f.String("kind", "", "comma-separated kinds")
	}
	pos, err := parseInterleaved(f, rest, indexUsage)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, indexHelp)
		return nil
	}
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return indexUsage("用法：argo index %s <%s>", cmd, map[string]string{"def": "名字", "symbols": "查询"}[cmd])
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	params := map[string]any{"ws": *ws, "cwd": cwd}
	if cmd == "def" {
		params["name"] = pos[0]
		if *kind != "" {
			params["kinds"] = strings.Split(*kind, ",")
		}
	} else {
		params["query"] = pos[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var res indexReply
	if err := control.Call(ctx, "index."+cmd, params, &res); err != nil {
		return err
	}
	if *asJSON {
		b, err := json.Marshal(res)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(b))
	} else {
		for _, m := range res.Matches {
			fields := []string{fmt.Sprintf("%s:%d", m.Path, m.Line), m.Kind.String()}
			if cmd == "symbols" {
				fields = append(fields, m.Name)
			}
			if m.Container != "" {
				fields = append(fields, m.Container)
			}
			fmt.Fprintln(stdout, strings.Join(fields, " "))
		}
		if res.Total > len(res.Matches) {
			fmt.Fprintf(stdout, "共 %d 处，只列前 %d 处；用 --kind 或限定名（Pkg.Name、ns::Name）缩小\n", res.Total, len(res.Matches))
		}
		for _, e := range res.Errors {
			fmt.Fprintf(stderr, "%s 的索引出错：%s\n", e.Root, e.Error)
		}
	}
	building := ""
	if res.Building != nil {
		roots := res.Building.Roots
		list := strings.Join(roots[:min(len(roots), 3)], "、")
		if len(roots) > 3 {
			list += fmt.Sprintf(" 等 %d 个仓库", len(roots))
		}
		building = fmt.Sprintf("索引还在建（%d%%）：%s", res.Building.Percent, list)
	}
	if len(res.Matches) == 0 {
		msg := fmt.Sprintf("没有找到 %s", pos[0])
		if building != "" {
			msg = building + "，暂时查不到 " + pos[0] + "；稍后再查"
		}
		return &control.Error{Msg: msg, Code: control.CodeFailed}
	}
	if building != "" && !*asJSON {
		fmt.Fprintln(stderr, building+"，结果可能不全")
	}
	return nil
}
