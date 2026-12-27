package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"syscall"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
)

// kitView is what an Agent carries (GET /api/agents/{run}?kit=1): the Argo
// tools and permission source of its current launch (FT68-02) and the rule
// files it read (FT77-01). Read only when the session view asks for it: the
// rule files are stat'ed against the disk on every read.
type kitView struct {
	// Tools and Permission are absent when the launch wrote no record (an
	// older loomd started it); Error says the record could not be read.
	Tools      []kitToolView        `json:"tools,omitempty"`
	Permission *model.KitPermission `json:"permission,omitempty"`
	Lead       *model.KitLead       `json:"lead,omitempty"` // a Leader's lead prompt (FT77-02)
	Error      string               `json:"error,omitempty"`
	Rules      []ruleView           `json:"rules"`
}

type kitToolView struct {
	Name string `json:"name"` // the MCP server name: argo_browser, argo_phone
	// State: connected (its server answered initialize), registered (not yet
	// connected) or off (the setting was off when the CLI started).
	State string     `json:"state"`
	At    *time.Time `json:"at,omitempty"`
	// SettingOn: an off tool whose setting is on now; only Agents started
	// from now on get it.
	SettingOn bool `json:"settingOn,omitempty"`
}

type ruleView struct {
	Path  string    `json:"path"`
	Kind  string    `json:"kind"`
	Bytes int       `json:"bytes"`
	Read  time.Time `json:"read"`
	// Changed: the file on disk was modified after the session read it, so
	// the Agent still works with the old text. Memory indexes (AutoMem) are
	// rewritten by the Agent itself and re-read by Claude Code at the next
	// start or compaction; they are never marked. Missing: no longer on disk.
	Changed bool `json:"changed,omitempty"`
	Missing bool `json:"missing,omitempty"`
}

// kit reads the run's kit. The snapshot's rule list is copied under the run
// lock; the disk is read after it is released.
func (h *agentHub) kit(ctx context.Context, run string) (kitView, error) {
	e, err := h.loadContext(ctx, run)
	if err != nil {
		return kitView{}, err
	}
	m := e.manifest
	rules := append([]model.RuleFile(nil), e.snap.Rules...)
	var codex *model.CodexRules
	if e.snap.CodexRules != nil {
		c := *e.snap.CodexRules
		codex = &c
	}
	e.mu.Unlock()
	return buildKit(m, rules, codex), nil
}

func buildKit(m model.Manifest, rules []model.RuleFile, codex *model.CodexRules) kitView {
	v := kitView{Rules: []ruleView{}}
	if k, ok, err := store.ReadKit(m); err != nil {
		v.Error = err.Error()
	} else if ok {
		p := k.Permission
		v.Permission, v.Lead = &p, k.Lead
		on, err := providers.ToolSwitches()
		if err != nil {
			v.Error = err.Error()
		}
		for _, t := range k.Tools {
			tv := kitToolView{Name: t.Name, State: "off", SettingOn: !t.Registered && on[t.Name]}
			if t.Registered {
				tv.State = "registered"
				if at, ok := k.Connected[t.Name]; ok {
					tv.State, tv.At = "connected", &at
				}
			}
			v.Tools = append(v.Tools, tv)
		}
	}
	if codex != nil {
		for _, c := range providers.CodexRuleFiles(providers.CodexHome(m), codex.Dir) {
			rules = append(rules, model.RuleFile{Path: c.Path, Kind: c.Kind, Read: codex.Read})
		}
	}
	for _, r := range rules {
		rv := ruleView{Path: r.Path, Kind: r.Kind, Bytes: r.Bytes, Read: r.Read}
		st, err := os.Stat(r.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			rv.Missing = true
		case err == nil:
			rv.Changed = r.Kind != "AutoMem" && st.ModTime().After(r.Read)
			if codex != nil && !rv.Changed {
				// Codex records one block, not per-file sizes; an unchanged
				// file is what it read.
				rv.Bytes = int(st.Size())
			}
		}
		v.Rules = append(v.Rules, rv)
	}
	return v
}

// ruleFileMax bounds the read-only preview of a rule file.
const ruleFileMax = 1 << 20

type ruleFileView struct {
	Path      string `json:"path"`
	Text      string `json:"text"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated,omitempty"`
}

// agentRuleFile is GET /api/agents/{run}/rules/file?path= (BG140-01): the
// read-only text of one rule file the run read, for files outside the
// workspace roots, which the editor cannot open. Only a path in the run's own
// rule list, exactly as listed, is served; only a regular text file; the first
// ruleFileMax bytes, cut at a whole UTF-8 character.
func (s *Server) agentRuleFile(w http.ResponseWriter, r *http.Request) {
	run, path := r.PathValue("run"), r.URL.Query().Get("path")
	if _, err := s.agentViewTerminalContext(r.Context(), run); err != nil {
		agentFail(w, err)
		return
	}
	k, err := s.agents.kit(r.Context(), run)
	if err != nil {
		agentFail(w, err)
		return
	}
	if !slices.ContainsFunc(k.Rules, func(v ruleView) bool { return v.Path == path }) {
		writeError(w, http.StatusForbidden, errors.New("这个文件不在这个 Agent 读入的规则文件里"))
		return
	}
	// O_NONBLOCK: a FIFO put in the file's place cannot hang the read.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusNotFound, errors.New("文件已不在磁盘上"))
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, err)
		return
	}
	if !st.Mode().IsRegular() {
		writeError(w, http.StatusForbidden, errors.New("不是普通文件"))
		return
	}
	b, err := io.ReadAll(io.LimitReader(f, ruleFileMax))
	if err != nil {
		fail(w, err)
		return
	}
	truncated := st.Size() > int64(len(b))
	if truncated {
		for cut := 0; cut < utf8.UTFMax && len(b) > 0 && !utf8.Valid(b); cut++ {
			b = b[:len(b)-1] // a character split by the limit
		}
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		writeError(w, http.StatusUnsupportedMediaType, errors.New("这个文件不是文本"))
		return
	}
	writeJSON(w, http.StatusOK, ruleFileView{Path: path, Text: string(b), Size: st.Size(), Truncated: truncated})
}

// codexRules is GET /api/agents/codex-rules?ws=&dir= (FT77-03): the CLAUDE.md
// files a Codex started in workspace root dir would not read, because the
// project has no AGENTS file Codex looks for. dir must be one of the
// workspace's roots.
func (s *Server) codexRules(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	dir := r.URL.Query().Get("dir")
	if !slices.ContainsFunc(ws.Roots, func(root workspace.Root) bool { return root.Path == dir }) {
		writeError(w, http.StatusForbidden, errors.New("不是这个工作区的根目录"))
		return
	}
	files := providers.ClaudeOnlyRules(dir)
	if files == nil {
		files = []string{}
	}
	writeJSON(w, http.StatusOK, map[string][]string{"files": files})
}
