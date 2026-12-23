package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
)

// 「工作区详情」 and the read-only manual status for argo-cli (WN): one
// Markdown note and a set of titled requirement / MR / document links, kept in
// the workspace record. The help stays short and is only read on demand, like
// every argo-cli group. Manual status has no CLI setter: it is a user action.
const argoWorkspaceDetailsHelp = `argo-cli workspace status get [<id>] [--json]
argo-cli workspace notes get [<id>] [--json]
argo-cli workspace notes set [<id>] (--text TEXT | --file FILE) [--force] [--json]
argo-cli workspace links list [<id>] [--json]
argo-cli workspace links add [<id>] --kind requirement|mr|doc --title TITLE --url URL [--force] [--json]
argo-cli workspace links remove [<id>] LINK_ID [--force] [--json]
`

// argoWorkspaceDetails handles `workspace status …`, `workspace notes …` and
// `workspace links …`. The workspace id is optional inside a managed session
// (the bound workspace); outside one it is required.
func argoWorkspaceDetails(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	section, rest := args[0], args[1:]
	if len(rest) == 0 {
		return usageError(fmt.Errorf("用法：argo-cli workspace %s get|set|list|add|remove；运行 argo-cli workspace --help", section))
	}
	if rest[0] == "--help" || rest[0] == "-h" {
		fmt.Fprint(stdout, argoWorkspaceDetailsHelp)
		return nil
	}
	action := rest[0]
	switch section {
	case "status":
		if action == "get" {
			return argoWorkspaceStatusGet(rest[1:], stdout, stderr)
		}
	case "notes":
		switch action {
		case "get":
			return argoWorkspaceNotesGet(rest[1:], stdout, stderr)
		case "set":
			return argoWorkspaceNotesSet(rest[1:], stdin, stdout, stderr)
		}
	case "links":
		switch action {
		case "list":
			return argoWorkspaceLinksList(rest[1:], stdout, stderr)
		case "add":
			return argoWorkspaceLinksAdd(rest[1:], stdout, stderr)
		case "remove":
			return argoWorkspaceLinksRemove(rest[1:], stdout, stderr)
		}
	}
	// A --help anywhere after a section name without a known action verb is
	// honored only when flag parsing actually hits flag.ErrHelp.
	if detailsHelpWanted(rest) {
		f := flag.NewFlagSet("argo-cli workspace "+section, flag.ContinueOnError)
		f.SetOutput(stderr)
		f.Bool("json", true, "JSON")
		f.String("text", "", "备注正文")
		f.String("file", "", "备注正文文件，- 为标准输入")
		f.String("kind", "", "requirement、mr 或 doc")
		f.String("title", "", "链接标题")
		f.String("url", "", "http(s) 链接")
		f.Bool("force", false, "明确覆盖最新备注或链接")
		f.Usage = func() { fmt.Fprint(stdout, argoWorkspaceDetailsHelp) }
		if _, err := parseInterleaved(f, rest, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) }); errors.Is(err, flag.ErrHelp) {
			return err
		}
	}
	return suggestSubcommandError("workspace "+section, action, workspaceDetailActions(section))
}

// workspaceDetailActions lists the accepted verbs for one workspace detail
// section so a typo gets a registry-backed hint.
func workspaceDetailActions(section string) []string {
	switch section {
	case "status":
		return []string{"get"}
	case "notes":
		return []string{"get", "set"}
	default:
		return []string{"add", "list", "remove"}
	}
}

func detailsHelpWanted(args []string) bool {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			return true
		}
	}
	return false
}

// argoWorkspaceID reads the optional workspace id; without one the managed
// session's own workspace is used.
func argoWorkspaceID(pos []string) (string, error) {
	if len(pos) > 1 {
		return "", usageError(fmt.Errorf("最多给一个工作区 ID；运行 argo-cli workspace --help"))
	}
	if len(pos) == 1 && pos[0] != "" {
		return pos[0], nil
	}
	var current map[string]any
	if err := argoControl("cli.context", nil, &current); err != nil {
		return "", err
	}
	id, _ := current["workspace"].(string)
	if id == "" {
		return "", usageError(fmt.Errorf("当前进程未绑定 Argo 工作区；给一个工作区 ID（argo-cli workspace list）"))
	}
	return id, nil
}

func argoWorkspaceStatusGet(args []string, stdout, stderr io.Writer) error {
	f := argoDetailsFlags("argo-cli workspace status get", stdout)
	f.SetOutput(stderr)
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	id, err := argoWorkspaceID(pos)
	if err != nil {
		return err
	}
	raw, err := argoRequest("GET", "/api/workspaces", nil)
	if err != nil {
		return err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		var head struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(row, &head); err != nil {
			return err
		}
		if head.ID == id {
			return argoPrint(stdout, row)
		}
	}
	return fmt.Errorf("没有 ID 为 %s 的 workspace", id)
}

func argoDetailsFlags(name string, stdout io.Writer) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.Bool("json", true, "JSON")
	f.Usage = func() { fmt.Fprint(stdout, argoWorkspaceDetailsHelp) }
	return f
}

// argoDetailsWrite closes the CLI's read/modify/write window with the same
// If-Match contract as the page. --force is the explicit If-Match: * escape.
func argoDetailsWrite(id, method, suffix string, body any, force bool) (json.RawMessage, error) {
	revision := "*"
	if !force {
		raw, err := argoRequest("GET", "/api/workspaces/"+url.PathEscape(id)+"/links", nil)
		if err != nil {
			return nil, err
		}
		var current struct {
			Revision *string `json:"revision"`
		}
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.Revision == nil || *current.Revision == "" {
			return nil, fmt.Errorf("工作区详情未返回 revision")
		}
		revision = *current.Revision
	}
	res, err := argoRequestIfMatch(method, "/api/workspaces/"+url.PathEscape(id)+suffix, body, revision)
	if err != nil && strings.Contains(err.Error(), "HTTP 409:") {
		return nil, fmt.Errorf("%w；确认用自己的修改覆盖最新详情时，请加 --force", err)
	}
	return res, err
}

func argoWorkspaceNotesGet(args []string, stdout, stderr io.Writer) error {
	f := argoDetailsFlags("argo-cli workspace notes get", stdout)
	f.SetOutput(stderr)
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	id, err := argoWorkspaceID(pos)
	if err != nil {
		return err
	}
	raw, err := argoRequest("GET", "/api/workspaces/"+url.PathEscape(id)+"/notes", nil)
	if err != nil {
		return err
	}
	return argoPrint(stdout, raw)
}

func argoWorkspaceNotesSet(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	f := argoDetailsFlags("argo-cli workspace notes set", stdout)
	f.SetOutput(stderr)
	text := f.String("text", "", "备注正文")
	file := f.String("file", "", "备注正文文件，- 为标准输入")
	force := f.Bool("force", false, "明确覆盖最新备注")
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	visited := map[string]bool{}
	f.Visit(func(v *flag.Flag) { visited[v.Name] = true })
	if visited["text"] && visited["file"] {
		return usageError(fmt.Errorf("--text 和 --file 只能给一个"))
	}
	if !visited["text"] && !visited["file"] {
		return usageError(fmt.Errorf("workspace notes set 需要 --text 或 --file"))
	}
	body := *text
	if visited["file"] {
		raw, err := argoReadFile(*file, stdin)
		if err != nil {
			return err
		}
		body = string(raw)
	}
	id, err := argoWorkspaceID(pos)
	if err != nil {
		return err
	}
	res, err := argoDetailsWrite(id, "PUT", "/notes", map[string]any{"text": body}, *force)
	if err != nil {
		return err
	}
	return argoPrint(stdout, res)
}

func argoWorkspaceLinksList(args []string, stdout, stderr io.Writer) error {
	f := argoDetailsFlags("argo-cli workspace links list", stdout)
	f.SetOutput(stderr)
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	id, err := argoWorkspaceID(pos)
	if err != nil {
		return err
	}
	raw, err := argoRequest("GET", "/api/workspaces/"+url.PathEscape(id)+"/links", nil)
	if err != nil {
		return err
	}
	return argoPrint(stdout, raw)
}

func argoWorkspaceLinksAdd(args []string, stdout, stderr io.Writer) error {
	f := argoDetailsFlags("argo-cli workspace links add", stdout)
	f.SetOutput(stderr)
	kind := f.String("kind", "", "requirement、mr 或 doc")
	title := f.String("title", "", "链接标题")
	link := f.String("url", "", "http(s) 链接")
	force := f.Bool("force", false, "明确覆盖最新链接列表")
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	if *kind == "" || *title == "" || *link == "" {
		return usageError(fmt.Errorf("workspace links add 需要 --kind、--title 和 --url"))
	}
	id, err := argoWorkspaceID(pos)
	if err != nil {
		return err
	}
	res, err := argoDetailsWrite(id, "POST", "/links", map[string]any{"kind": *kind, "title": *title, "url": *link}, *force)
	if err != nil {
		return err
	}
	return argoPrint(stdout, res)
}

func argoWorkspaceLinksRemove(args []string, stdout, stderr io.Writer) error {
	f := argoDetailsFlags("argo-cli workspace links remove", stdout)
	f.SetOutput(stderr)
	force := f.Bool("force", false, "明确覆盖最新链接列表")
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	if len(pos) == 0 || len(pos) > 2 {
		return usageError(fmt.Errorf("用法：argo-cli workspace links remove [<id>] LINK_ID [--force] [--json]"))
	}
	linkID := pos[len(pos)-1]
	id, err := argoWorkspaceID(pos[:len(pos)-1])
	if err != nil {
		return err
	}
	res, err := argoDetailsWrite(id, "DELETE", "/links/"+url.PathEscape(linkID), nil, *force)
	if err != nil {
		return err
	}
	return argoPrint(stdout, res)
}
