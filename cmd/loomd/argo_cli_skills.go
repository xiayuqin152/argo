package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"

	"loom/internal/argocli"
	"loom/internal/skills"
)

func argoSkills(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(stdout, argoSkillsHelp)
		return err
	}
	f := flag.NewFlagSet("argo-cli skills", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Bool("json", false, "JSON")
	scope := f.String("scope", "builtin", "builtin|global|workspace")
	cli := f.String("cli", "", "claude|codex|gemini|agents")
	ws := f.String("workspace", "", "工作区 ID")
	root := f.String("root", "", "工作区内选定目录")
	profile := f.String("profile", "", "指定 profile 的原生目录")
	name := f.String("name", "", "技能目录名")
	kind := f.String("kind", "local", "local|git|builtin")
	source := f.String("source", "", "本地绝对路径或 git 地址")
	subdir := f.String("subdir", "", "git 中的技能子目录")
	review := f.String("review", "", "已审查的预览 ID")
	file := f.String("path", "", "查看包内单个文件的内容")
	confirm := f.Bool("confirm", false, "确认执行卸载这一破坏性操作")
	pos, err := parseInterleaved(f, args, terminalUsage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, argoSkillsHelp)
		}
		return err
	}
	if len(pos) < 1 {
		return usageError(fmt.Errorf("缺少 skills 操作"))
	}
	action := pos[0]
	if action == "get" {
		if len(pos) < 2 || len(pos) > 3 || pos[1] != "argo-cli" {
			return usageError(fmt.Errorf("用法：argo-cli skills get argo-cli [references/TOPIC.md]"))
		}
		ref := ""
		if len(pos) == 3 {
			ref = pos[2]
		}
		guide, err := argocli.ReadGuide(ref)
		if err != nil {
			return usageError(fmt.Errorf("没有内置参考文档 %q", ref))
		}
		if f.Lookup("json").Value.String() == "true" {
			return uiPrintJSON(stdout, map[string]string{"name": "argo-cli", "reference": ref, "content": guide})
		}
		_, err = io.WriteString(stdout, guide)
		return err
	}
	if len(pos) != 1 {
		return usageError(fmt.Errorf("多余的 skills 参数；使用 --name 指定技能"))
	}
	if action == "guides" {
		guides, err := argocli.Guides()
		if err != nil {
			return err
		}
		return uiPrintJSON(stdout, guides)
	}
	q := url.Values{"scope": {*scope}, "cli": {*cli}, "ws": {*ws}, "root": {*root}, "profile": {*profile}, "name": {*name}}
	if *file != "" {
		q.Set("content", *file)
	}
	var raw json.RawMessage
	switch action {
	case "list":
		if *scope == "builtin" {
			files, err := argocli.SkillFiles()
			if err != nil {
				return err
			}
			p, err := skills.FromFiles("argo-cli", "internal/argocli (内嵌)", files)
			if err != nil {
				return err
			}
			return uiPrintJSON(stdout, map[string]any{"skills": []skills.Package{p}})
		}
		raw, err = argoRequest("GET", "/api/skills?"+q.Encode(), nil)
	case "show":
		endpoint := "/api/skills/show"
		if *review != "" {
			endpoint = "/api/skills/reviews/" + url.PathEscape(*review)
		} else if *name == "" {
			return usageError(fmt.Errorf("show 需要 --name 或 --review"))
		}
		raw, err = argoRequest("GET", endpoint+"?"+q.Encode(), nil)
	case "install", "rollback":
		if *review != "" {
			if action == "rollback" {
				b, e := argoRequest("GET", "/api/skills/reviews/"+url.PathEscape(*review), nil)
				if e != nil {
					return e
				}
				var r skills.Review
				if e = json.Unmarshal(b, &r); e != nil {
					return e
				}
				if r.Action != "rollback" {
					return usageError(fmt.Errorf("该预览不是回滚"))
				}
			}
			raw, err = argoRequest("POST", "/api/skills/install", map[string]string{"review": *review})
		} else {
			if *scope == "builtin" || *cli == "" || *name == "" {
				return usageError(fmt.Errorf("请选择 --scope global|workspace、--cli 和 --name；先预览，再用 --review ID 写入"))
			}
			endpoint := "/api/skills/preview"
			if action == "rollback" {
				endpoint = "/api/skills/rollback"
			}
			raw, err = argoRequest("POST", endpoint, map[string]any{"target": skills.Target{Scope: *scope, CLI: *cli, WS: *ws, Root: *root, Profile: *profile}, "name": *name, "source": skills.Source{Kind: *kind, Path: *source, Subdir: *subdir}})
		}
	case "uninstall":
		if *scope == "builtin" || *cli == "" || *name == "" {
			return usageError(fmt.Errorf("请选择 --scope global|workspace、--cli 和 --name"))
		}
		if !*confirm {
			return usageError(fmt.Errorf("卸载会删除技能目录 %s 及其版本备份与未应用的预览；向用户说明并取得确认后，加 --confirm 执行", *name))
		}
		raw, err = argoRequest("POST", "/api/skills/uninstall", map[string]any{"target": skills.Target{Scope: *scope, CLI: *cli, WS: *ws, Root: *root, Profile: *profile}, "name": *name})
	default:
		return usageError(fmt.Errorf("未知 skills 操作 %q", action))
	}
	if err != nil {
		return err
	}
	return uiPrintJSON(stdout, raw)
}
