package review

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

// Files an Agent at a workspace root left at the root itself (FT174-02):
// build outputs, the empty files of a mistyped redirect. They are in no
// repository, so no review lists them. When the Agent's cwd is in no git
// repository, the regular files of the cwd's first level (no directories,
// no symlinks) created in its busy time are listed, unless another Agent
// whose directory overlaps the cwd was busy then too or names the file in
// its edit records. Created is the birth time; on a filesystem without one,
// the modification time. Nothing is cleaned up automatically: the user
// deletes one listed file at a time, and a file that is no longer listed
// (changed since, or not the Agent's) is refused.

// birthOf is providers.FileBirth; tests replace it.
var birthOf = providers.FileBirth

// LooseFile is one file of LooseFiles.
type LooseFile struct {
	Name string    `json:"name"`
	Size int64     `json:"size"`
	At   time.Time `json:"at"` // created (or modified, see above)
}

// LooseFiles is GET /api/review/agent-loose: Dir is the Agent's cwd, ""
// when it is in a repository (then Files is empty).
type LooseFiles struct {
	Dir   string      `json:"dir"`
	Files []LooseFile `json:"files"`
}

var errNotListed = errors.New("这个文件已不在列表里（之后改动过，或不是这个 Agent 留下的），没有删除")

// git can report "not a repository" for an unreadable .git. Deletion needs
// stronger evidence: walk the resolved ancestors, protecting pointer files
// and inaccessible metadata. An empty stray .git directory is harmless.
func outsideWorkTree(ctx context.Context, dir string) bool {
	for d := dir; ; d = filepath.Dir(d) {
		f, err := os.OpenFile(filepath.Join(d, ".git"), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err == nil {
			_, err = f.Readdirnames(1)
			f.Close()
			if err != io.EOF {
				return false
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	// Git can also select a work tree through its environment.
	_, err := gitx.TopLevel(ctx, dir)
	return ctx.Err() == nil && (errors.Is(err, gitx.ErrNotWorkTree) || errors.Is(err, exec.ErrNotFound))
}

func looseFiles(ctx context.Context, ws workspace.Workspace, run string) (LooseFiles, error) {
	out := LooseFiles{Files: []LooseFile{}}
	m, err := store.Manifest(run) // validates the id
	if err != nil {
		return out, invalid("找不到 Agent %s", run)
	}
	if m.CWD == "" {
		return out, nil
	}
	r, err := ws.Resolve(m.CWD)
	if err != nil {
		return out, err
	}
	dir := r.Real
	if !outsideWorkTree(ctx, dir) {
		return out, nil
	}
	out.Dir = dir
	snap, ok := snapshotOf(m, 0)
	if !ok {
		return out, invalid("读不到 Agent %s 的记录", run)
	}
	now := time.Now()
	mine := runSpans(m, snap, true, now)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, err
	}
	var cands []LooseFile
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // gone meanwhile
		}
		at, ok := birthOf(filepath.Join(dir, e.Name()))
		if !ok {
			at = info.ModTime()
		}
		if coversMerged(mine, at) {
			cands = append(cands, LooseFile{Name: e.Name(), Size: info.Size(), At: at.UTC()})
		}
	}
	if len(cands) == 0 {
		return out, nil
	}
	var earliest time.Time
	for _, f := range cands {
		if earliest.IsZero() || f.At.Before(earliest) {
			earliest = f.At
		}
	}
	others, edited := othersAround(m, dir, earliest, now)
	for _, f := range cands {
		if !coversMerged(others, f.At) && !edited[f.Name] {
			out.Files = append(out.Files, f)
		}
	}
	sort.Slice(out.Files, func(i, j int) bool { return out.Files[i].Name < out.Files[j].Name })
	return out, nil
}

// othersAround are the busy spans of the other runs whose directory overlaps
// dir or whose edit records name dir (plus unreadable runs whose wrapper may
// have been running), and the names of dir's first level their edit records
// name. A run without native records gives no evidence of when it worked and
// is left out (cli_more 缺口 6, as in command changes).
func othersAround(m model.Manifest, dir string, earliest, now time.Time) ([]span, map[string]bool) {
	edited := map[string]bool{}
	runs, broken, err := store.ListChecked()
	if err != nil {
		return []span{{time.Time{}, now.Add(busySlack)}}, edited // unknown: all time
	}
	var out []span
	for _, b := range broken {
		if s, ok := unreadableSpan(b.Run, now); ok {
			out = append(out, s)
		}
	}
	deadline := now.Add(othersWait)
	for _, o := range runs {
		if o.ID == m.ID || o.Demo || o.Created.After(now) || !nativeRecords(o) {
			continue
		}
		ort, ortErr := store.ReadWrapperProcess(o.ID)
		hasORT := ortErr == nil
		endedBefore := hasORT && ort.Exited != nil && ort.Exited.Add(busySlack).Before(earliest)
		snap, ok := snapshotOf(o, max(time.Until(deadline), time.Millisecond))
		paths, _ := agentPaths(dir, o.CWD, snap)
		for _, p := range paths {
			if !strings.Contains(p, "/") {
				edited[p] = true
			}
		}
		if !endedBefore && (overlaps(o.CWD, dir) || len(paths) > 0) {
			out = append(out, runSpansWithRuntime(o, ort, hasORT, snap, ok, now)...)
		}
	}
	return mergeSpans(out), edited
}

func (s *Service) httpLoose(w http.ResponseWriter, r *http.Request) {
	ws, err := s.ws(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	run := r.URL.Query().Get("run")
	if !sentToID.MatchString(run) {
		fail(w, invalid("run 不合法"))
		return
	}
	list, err := looseFiles(r.Context(), ws, run)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// httpLooseDelete is POST /api/review/agent-loose/delete {ws, run, name}:
// removes one file the list shows now.
func (s *Service) httpLooseDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS   string `json:"ws"`
		Run  string `json:"run"`
		Name string `json:"name"`
	}
	if err := decode(r, 4<<10, &req); err != nil {
		fail(w, err)
		return
	}
	if !sentToID.MatchString(req.Run) {
		fail(w, invalid("run 不合法"))
		return
	}
	if req.Name == "" || req.Name == "." || req.Name == ".." || strings.ContainsAny(req.Name, "/\x00") {
		fail(w, invalid("文件名不合法"))
		return
	}
	ws, err := s.ws(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	list, err := looseFiles(r.Context(), ws, req.Run)
	if err != nil {
		fail(w, err)
		return
	}
	for _, f := range list.Files {
		if f.Name == req.Name {
			// Attribution can take time after the repository check.
			if err := r.Context().Err(); err != nil {
				fail(w, err)
				return
			}
			if err := os.Remove(filepath.Join(list.Dir, f.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"removed": f.Name})
			return
		}
	}
	fail(w, errNotListed)
}
