package vscode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"loom/internal/worktrees"
)

type editorCandidate struct {
	win   *extWindow
	paths []string
}

// WorktreeProtection asks only already connected editor windows for their
// current read-only status. It starts no editor, scans no directory and keeps
// no background poller.
func (m *Manager) WorktreeProtection(_ context.Context, paths []string) map[string]worktrees.Protection {
	out := make(map[string]worktrees.Protection, len(paths))
	for _, path := range paths {
		out[path] = worktrees.Protection{}
	}
	var candidates []editorCandidate
	m.hub.mu.Lock()
	for win := range m.hub.windows {
		if !win.hello || win.key == "" {
			continue
		}
		candidate := editorCandidate{win: win}
		for _, path := range paths {
			for _, folder := range win.folders {
				if within(path, folder) {
					candidate.paths = append(candidate.paths, path)
					break
				}
			}
		}
		if len(candidate.paths) > 0 {
			candidates = append(candidates, candidate)
		}
	}
	m.hub.mu.Unlock()

	for _, candidate := range candidates {
		res, err := m.hub.callTimeout(candidate.win, extMsg{Type: "editor_status"}, extReplyTimeout)
		var status editorWindowResult
		if err == nil && res.Error != "" {
			err = errors.New(res.Error)
		}
		if err == nil {
			err = json.Unmarshal(res.Result, &status)
		}
		if err == nil && (status.Dirty == nil || *status.Dirty < 0 || !validEditorFiles(status.DirtyFiles) || !validEditorFiles(status.RecentFiles) || !m.hub.editorFilesInWindow(candidate.win, status.DirtyFiles, status.RecentFiles)) {
			err = errors.New("编辑器状态无效")
		}
		m.hub.mu.Lock()
		_, connected := m.hub.windows[candidate.win]
		m.hub.mu.Unlock()
		if err == nil && !connected {
			err = errors.New("编辑器连接已变化")
		}
		if err != nil {
			for _, path := range candidate.paths {
				protection := out[path]
				protection.Error = "读取 VS Code 未保存状态失败：" + err.Error()
				out[path] = protection
			}
			continue
		}
		addEditorStatus(out, candidate, status)
	}
	return out
}

func addEditorStatus(out map[string]worktrees.Protection, candidate editorCandidate, status editorWindowResult) {
	unknownDirty := *status.Dirty - len(status.DirtyFiles)
	if unknownDirty < 0 {
		unknownDirty = 0
	}
	for _, path := range candidate.paths {
		protection := out[path]
		dirty := worktrees.KeepReason{Kind: "editor"}
		for _, file := range status.DirtyFiles {
			if !within(file.Path, path) {
				continue
			}
			label := file.Label
			if file.Active {
				label += " · 当前标签"
			}
			dirty.Items = append(dirty.Items, worktrees.KeepItem{Label: label, Stamp: fileStamp(candidate.win.id, file)})
		}
		if unknownDirty > 0 {
			dirty.Items = append(dirty.Items, worktrees.KeepItem{Label: fmt.Sprintf("%d 个未命名或自定义未保存标签", unknownDirty), Stamp: fmt.Sprintf("%s|unknown|%d", candidate.win.id, unknownDirty)})
		}
		if len(dirty.Items) > 0 {
			dirty.Label = fmt.Sprintf("%d 个未保存的编辑器修改", len(dirty.Items))
			sortKeepItems(dirty.Items)
			protection.Reasons = append(protection.Reasons, dirty)
		}
		recent := worktrees.KeepReason{Kind: "context"}
		for _, file := range status.RecentFiles {
			if !within(file.Path, path) {
				continue
			}
			label := file.Label
			if file.Active {
				label += " · 当前文件标签"
			} else {
				label += " · 打开的文件标签"
			}
			recent.Items = append(recent.Items, worktrees.KeepItem{Label: label, Stamp: fileStamp(candidate.win.id, file)})
		}
		if len(recent.Items) > 0 {
			recent.Label = fmt.Sprintf("最近打开的 %d 个文件标签", len(recent.Items))
			sortKeepItems(recent.Items)
			protection.Reasons = append(protection.Reasons, recent)
		}
		out[path] = protection
	}
}

func fileStamp(window string, file EditorFile) string {
	return strings.Join([]string{window, file.Path, file.Label, fmt.Sprint(file.Active), fmt.Sprint(file.Dirty)}, "|")
}

func sortKeepItems(items []worktrees.KeepItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Label != items[j].Label {
			return items[i].Label < items[j].Label
		}
		return items[i].Stamp < items[j].Stamp
	})
}
