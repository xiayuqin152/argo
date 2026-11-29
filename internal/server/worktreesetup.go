package server

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"loom/internal/worktreesetup"
)

// Worktree initialisation and port segments (docs/api.md v1.43).

func (s *Server) worktreeSetupGet(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" || !filepath.IsAbs(repo) {
		fail(w, invalid("repo 必须是绝对路径"))
		return
	}
	cfg, c, err := worktreesetup.LoadConfig(repo)
	if err != nil {
		if errors.Is(err, worktreesetup.ErrNotRepository) {
			writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "supported": false,
				"reason": "not_git_repository", "message": "这个目录不是 Git 仓库，无需工作树初始化设置。"})
			return
		}
		fail(w, err)
		return
	}
	base, err := worktreesetup.PortBase()
	if err != nil {
		fail(w, err)
		return
	}
	out := map[string]any{"repo": c.Repo, "portBase": base, "config": cfg, "supported": true}
	if c.Worktree {
		out["worktree"] = c.Path
		st, _ := worktreesetup.StatusForDir(c.Path)
		out["status"] = st
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) worktreeSetupPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo            string                            `json:"repo"`
		Copy            []string                          `json:"copy"`
		CopyModes       map[string]worktreesetup.CopyMode `json:"copyModes"`
		SharedConfirmed []string                          `json:"sharedConfirmed"`
		Init            string                            `json:"init"`
		Archive         string                            `json:"archive"`
		TimeoutSeconds  int                               `json:"timeoutSeconds"`
		Check           string                            `json:"check"`
		PortBase        *int                              `json:"portBase"`
		SparsePresets   []worktreesetup.SparsePreset      `json:"sparsePresets"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if !filepath.IsAbs(body.Repo) {
		fail(w, invalid("repo 必须是绝对路径"))
		return
	}
	if body.PortBase != nil {
		if err := worktreesetup.SetPortBase(*body.PortBase); err != nil {
			fail(w, invalid("%v", err))
			return
		}
	}
	view, err := worktreesetup.SaveConfig(body.Repo, worktreesetup.Config{
		Copy: body.Copy, CopyModes: body.CopyModes, SharedConfirmed: body.SharedConfirmed,
		Init: body.Init, Archive: body.Archive, TimeoutSeconds: body.TimeoutSeconds, Check: body.Check,
		SparsePresets: body.SparsePresets,
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": view.Repo, "portBase": view.PortBase, "config": view.Config, "supported": true})
}

func (s *Server) worktreeSetupStatus(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" || !filepath.IsAbs(path) {
		fail(w, invalid("path 必须是绝对路径"))
		return
	}
	st, ok := worktreesetup.StatusForPath(path)
	if !ok && st.State == worktreesetup.StateNone {
		// Not an Argo worktree is a normal answer, not an error.
		writeJSON(w, http.StatusOK, st)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) worktreeSetupRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if !filepath.IsAbs(body.Path) {
		fail(w, invalid("path 必须是绝对路径"))
		return
	}
	st, err := worktreesetup.Retry(body.Path)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, st)
}

// worktreeSetupHint reports what a new worktree of an unconfigured
// repository lacks (FT128-03); read-only.
func (s *Server) worktreeSetupHint(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" || !filepath.IsAbs(path) {
		fail(w, invalid("path 必须是绝对路径"))
		return
	}
	h, err := worktreesetup.HintFor(path)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// worktreeSetupHintOff remembers 「不再提示」 for the path's repository.
func (s *Server) worktreeSetupHintOff(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if !filepath.IsAbs(body.Path) {
		fail(w, invalid("path 必须是绝对路径"))
		return
	}
	if err := worktreesetup.DismissHint(body.Path); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// setupBlock reports whether an Agent launch in cwd must wait for its
// worktree's initialisation, with the message the API returns. skip is
// honoured only for a failed or unreadable setup state (the user decides),
// never for a run still in progress.
func setupBlock(cwd string, skip bool) (worktreesetup.Status, string, bool) {
	st, ok := worktreesetup.StatusForDir(cwd)
	if !ok || st.State == worktreesetup.StateNone || st.State == worktreesetup.StateSucceeded {
		return st, "", false
	}
	if st.State != worktreesetup.StateFailed && st.State != worktreesetup.StateUnknown {
		return st, "工作树正在初始化，完成后才能启动 Agent", true
	}
	if skip {
		return st, "", false
	}
	if st.State == worktreesetup.StateUnknown {
		return st, st.Error + "；Agent 没有启动", true
	}
	msg := "工作树初始化失败"
	if st.Error != "" {
		msg += "：" + st.Error
	}
	if st.Command != "" {
		msg += fmt.Sprintf("（命令：%s", st.Command)
		if st.ExitCode != nil {
			msg += fmt.Sprintf("，退出码 %d", *st.ExitCode)
		}
		msg += "）"
	}
	return st, msg, true
}
