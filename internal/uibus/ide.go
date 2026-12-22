package uibus

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"unicode/utf8"

	"loom/internal/control"
	"loom/internal/ide"
)

var _ ide.Bridge = (*Bus)(nil)

// A native selection belongs to one workspace. Recheck the current roots
// before the IDE manager filters by session roots and manual adoption.
func (b *Bus) selection(w http.ResponseWriter, r *http.Request) {
	const maxText = 64 << 10
	var v struct {
		WS string `json:"ws"`
		ide.Selection
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 6*maxText+8192))
	if err != nil || json.Unmarshal(body, &v) != nil ||
		v.WS == "" || v.Path == "" || len(v.Text) > maxText || v.StartLine < 1 || v.EndLine < v.StartLine ||
		v.StartChar < 0 || v.EndChar < 0 || (v.StartLine == v.EndLine && v.EndChar < v.StartChar) {
		writeError(w, http.StatusBadRequest, "需要工作区、文件路径和有效选区")
		return
	}
	// Closing a deleted file must still clear Claude's previous selection.
	_, path, err := b.resolvePath(r.Context(), control.Request{}, v.WS, v.Path, v.Text == "")
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if path.Real != "" {
		if info, err := os.Stat(path.Real); err != nil || !info.Mode().IsRegular() {
			writeError(w, http.StatusBadRequest, "选区路径必须是普通文件")
			return
		}
	}
	v.Path, v.Workspaces = path.Path, []string{v.WS}
	b.OnSelection(v.Selection)
	w.WriteHeader(http.StatusNoContent)
}

// IDEOptions is present only on session-scoped editor events. Pointers
// preserve empty snapshots (new or cleared files) without adding them to open.
type IDEOptions struct {
	Context       string  `json:"context,omitempty"`
	Preview       bool    `json:"preview"`
	PreserveFocus bool    `json:"preserveFocus"`
	Before        *string `json:"before,omitempty"`
	After         *string `json:"after,omitempty"`
}

// IDEOpen shares ui.open's validation and 1-based coordinates.
func (b *Bus) IDEOpen(ctx context.Context, ws, contextID, path string, preview, preserveFocus bool, line, column int) error {
	_, err := b.sendFile(ctx, control.Request{}, Event{
		Op: "open", WS: ws, Path: path, Line: line, Column: column,
		IDEOptions: &IDEOptions{Context: contextID, Preview: preview, PreserveFocus: preserveFocus},
	})
	return err
}

// IDEDiff displays the supplied text verbatim, independently of Git or any
// subsequent write to path. JSON encoding must not replace invalid bytes.
func (b *Bus) IDEDiff(ctx context.Context, ws, contextID, path, before, after, title string, preview, preserveFocus bool) error {
	if title == "" {
		return usage("改动预览需要标题")
	}
	if len(before) > ide.MaxDiffContent || len(after) > ide.MaxDiffContent {
		return usage("改动预览的每份快照不能超过 1 MiB")
	}
	if !utf8.ValidString(before) || !utf8.ValidString(after) {
		return usage("改动预览需要 UTF-8 文本")
	}
	_, err := b.sendFile(ctx, control.Request{}, Event{
		Op: "editor.diff", WS: ws, Path: path, Title: title,
		IDEOptions: &IDEOptions{Context: contextID, Preview: preview, PreserveFocus: preserveFocus, Before: &before, After: &after},
	})
	return err
}
