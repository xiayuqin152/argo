package main

import (
	"strconv"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/agent/usage"
)

// doctorStatusLine reports Claude-family profiles whose CLI owns --settings
// without referencing LOOM_STATUSLINE_SETTINGS (docs/api.md 「包装器的
// statusLine 约定」). It reuses usage.InspectStatusLine so detection matches
// LaunchArgs. Only executable scripts are read: the CLI is never run, user
// settings are never read or modified, and no file content is printed. A
// missing reference is a static hint, not a confirmed fault, because a wrapper
// may merge the file another way.
func doctorStatusLine(profiles []providers.ProfileInfo) doctorCheck {
	c := doctorCheck{ID: "statusline", Label: "Claude 包装器的 statusLine 接入", Status: "ok"}
	var unmerged, merged, unread []string
	profileArgs := false
	seen := map[string]bool{}
	for _, p := range profiles {
		if p.Hidden || p.Alias || p.Engine != "claude" || seen[p.Name] {
			continue
		}
		path := p.Path
		if path == "" {
			path, _ = doctorFind(p.Command)
		}
		if path == "" {
			continue // a missing CLI is reported by profile.<name>
		}
		seen[p.Name] = true
		s := usage.InspectStatusLine(path, p.Args)
		if !s.Readable {
			unread = append(unread, p.Name)
			continue
		}
		if !s.Wrapper && !s.ProfileSettings {
			continue // Argo passes its own --settings directly
		}
		if s.MergesStatusLine {
			merged = append(merged, p.Name)
			continue
		}
		unmerged = append(unmerged, p.Name)
		profileArgs = profileArgs || (s.ProfileSettings && !s.Wrapper)
	}
	switch {
	case len(unmerged) > 0:
		c.Status = "warn"
		c.Detail = doctorNames(unmerged) + " 自己传 --settings（包装器脚本或 profile 参数），按静态内容未发现 " + usage.SettingsEnv +
			" 引用；Argo 不会追加 --settings，窗口、缓存、额度和模型名可能显示不全（只读静态判断，未运行 CLI）"
		c.Remedy = "按 docs/api.md「包装器的 statusLine 约定」在包装器渲染 settings 时合入 " + usage.SettingsEnv +
			" 指向的文件（只合 statusLine 与 skipDangerousModePermissionPrompt）；只改包装器，不要改 ~/.claude/settings.json"
		if profileArgs {
			c.Remedy += "；若是 profile 参数里的 --settings，也可移除该参数让 Argo 传入"
		}
	case len(unread) > 0:
		c.Status = "unknown"
		c.Detail = "无法读取 " + doctorNames(unread) + " 的 CLI 文件，未判断是否接入 " + usage.SettingsEnv
		c.Remedy = "检查这些 CLI 的读取权限后重新体检"
	case len(merged) > 0:
		c.Detail = doctorNames(merged) + " 引用了 " + usage.SettingsEnv + "（按脚本内容静态判断，未运行 CLI）"
	default:
		c.Detail = "没有发现自己传 --settings 的 Claude 包装器"
	}
	return c
}

func doctorNames(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, "、")
	}
	return strings.Join(names[:3], "、") + " 等 " + strconv.Itoa(len(names)) + " 个"
}
