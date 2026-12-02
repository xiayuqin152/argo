package review

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"loom/internal/paths"
	"loom/internal/worktrees"
)

const maxCleanupItems = 20

// WorktreeProtection reads the notes files directly. In particular it does not
// call listNotes: relocation and touched-marking are review-view writes, not a
// cleanup precondition, and have no place in this read-only snapshot.
func (s *Service) WorktreeProtection(_ context.Context, repos []string) map[string]worktrees.Protection {
	out := make(map[string]worktrees.Protection, len(repos))
	for _, repo := range repos {
		var protection worktrees.Protection
		// Notes are persisted under RepoKey(realPath) via repoIn -> workspace.Resolve,
		// while worktree callers may pass raw/symlinked spellings. Query every
		// distinct spelling (clean + canonical) and deduplicate by note ID, keeping
		// the returned map keyed by the exact caller-provided string repo.
		var notes []Note
		var readErr error
		seen := map[string]bool{}
		for _, spelling := range paths.Spellings(repo) {
			list, err := s.Notes.List(spelling, "", false)
			if err != nil {
				readErr = err
				break
			}
			for _, n := range list {
				if seen[n.ID] {
					continue
				}
				seen[n.ID] = true
				notes = append(notes, n)
			}
		}
		if readErr != nil {
			protection.Error = "读取审阅评论失败：" + readErr.Error()
			out[repo] = protection
			continue
		}
		if len(notes) > 1 {
			sort.SliceStable(notes, func(i, j int) bool {
				if notes[i].Path != notes[j].Path {
					return notes[i].Path < notes[j].Path
				}
				if notes[i].StartLine != notes[j].StartLine {
					return notes[i].StartLine < notes[j].StartLine
				}
				return notes[i].ID < notes[j].ID
			})
		}
		var open, unsent int
		var items []worktrees.KeepItem
		var stamps strings.Builder
		mrs := map[string]string{}
		for _, n := range notes {
			if n.MR != nil && n.MR.URL != "" {
				mrs[n.MR.URL] = fmt.Sprintf("%s|%s|%t|%t|%s", n.MR.Head, n.MR.DraftID, n.MR.Draft, n.MR.Published, n.ID)
			}
			isUnsent := !n.SentToAgent && n.From == "" && (n.MR == nil || !n.MR.Published)
			if n.Status == StatusResolved && !isUnsent {
				continue
			}
			if n.Status != StatusResolved {
				open++
			}
			if isUnsent {
				unsent++
			}
			state := n.Status
			if state == "" {
				state = StatusPending
			}
			label := fmt.Sprintf("%s:%d · %s", n.Path, n.StartLine, state)
			if isUnsent {
				label += " · 未发送"
			}
			stamp := strings.Join([]string{n.ID, state, fmt.Sprint(n.SentToAgent), n.Updated.UTC().Format(time.RFC3339Nano)}, "|")
			fmt.Fprintf(&stamps, "%s|%s\n", label, stamp)
			if len(items) < maxCleanupItems {
				items = append(items, worktrees.KeepItem{Label: label, Stamp: stamp})
			}
		}
		if open > 0 || unsent > 0 {
			label := fmt.Sprintf("%d 条未解决审阅评论", open)
			if open == 0 {
				label = fmt.Sprintf("%d 条未发送审阅评论", unsent)
			} else if unsent > 0 {
				label += fmt.Sprintf("（%d 条未发送）", unsent)
			}
			protection.Reasons = append(protection.Reasons, worktrees.KeepReason{Kind: "review", Label: label, Items: items, Stamp: stamps.String()})
		}
		if len(mrs) > 0 {
			reason := worktrees.KeepReason{Kind: "link", Label: fmt.Sprintf("关联 %d 个 MR", len(mrs))}
			urls := make([]string, 0, len(mrs))
			for url := range mrs {
				urls = append(urls, url)
			}
			sort.Strings(urls)
			for _, url := range urls {
				stamp := mrs[url]
				fmt.Fprintf(&stamps, "mr|%s|%s\n", url, stamp)
				if len(reason.Items) < maxCleanupItems {
					reason.Items = append(reason.Items, worktrees.KeepItem{Label: url, Stamp: stamp})
				}
			}
			reason.Stamp = stamps.String()
			protection.Reasons = append(protection.Reasons, reason)
		}
		out[repo] = protection
	}
	return out
}
