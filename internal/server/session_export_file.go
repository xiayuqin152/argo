package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/paths"
	"loom/internal/redact"
)

// POST /api/exports {ws, name, text} writes the previewed export (FT17-02)
// as one file that 「下载到 Mac」 fetches through /api/download (the
// workspace's exports directory is in its download scope); DELETE
// /api/exports?ws=&path= removes it once the Mac has its copy. The file is
// written under a temporary name and linked into place, so a failed write
// leaves nothing and an existing file is never replaced; files older than
// exportKeep are swept on each write.

const (
	exportMaxBody = 24 << 20
	exportKeep    = 24 * time.Hour
)

// exportSync is the write's last step before the file appears; tests fail it.
var exportSync = func(f *os.File) error { return f.Sync() }

func (s *Server) writeExportFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS   string `json:"ws"`
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if err := decode(r, exportMaxBody, &req); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.workspaceOf(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	if req.Text == "" {
		writeError(w, http.StatusBadRequest, invalid("没有可导出的内容"))
		return
	}
	dir, err := paths.SessionExports(ws.ID)
	if err != nil {
		fail(w, err)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(w, err)
		return
	}
	sweepExports(dir, time.Now())
	// Masked again: the page sends what it previewed, which came masked,
	// but a file that leaves the host gets the rule whatever the client did.
	path, err := createExport(dir, exportName(redact.Text(req.Name)), redact.Text(req.Text))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path})
}

func (s *Server) deleteExportFile(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	dir, err := paths.SessionExports(ws.ID)
	if err != nil {
		fail(w, err)
		return
	}
	path := filepath.Clean(r.URL.Query().Get("path"))
	if filepath.Dir(path) != dir || strings.HasPrefix(filepath.Base(path), ".") {
		writeError(w, http.StatusForbidden, errors.New("只能删除导出目录里的文件"))
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// exportName is a safe Markdown file name from the page's suggestion.
func exportName(raw string) string {
	name := paths.FileName(redact.Text(raw))
	if m := redact.Text(name); m != name {
		name = paths.FileName(m)
	}
	name = strings.TrimSuffix(name, ".md")
	name = strings.TrimLeft(name, ".")
	if name == "" || name == "file" {
		name = "会话"
	}
	return name + ".md"
}

// createExport writes text to a hidden temporary file, syncs it and links
// it under the first free name (「x.md」, 「x 2.md」…); the temporary name is
// removed whatever happens.
func createExport(dir, name, text string) (string, error) {
	tmp, err := os.CreateTemp(dir, ".export-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(text)
	if err == nil {
		err = exportSync(tmp)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("写导出文件失败：%w", err)
	}
	stem := strings.TrimSuffix(name, ".md")
	for i := 1; i <= 100; i++ {
		path := filepath.Join(dir, name)
		if i > 1 {
			path = filepath.Join(dir, fmt.Sprintf("%s %d.md", stem, i))
		}
		err := os.Link(tmp.Name(), path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("写导出文件失败：%w", err)
		}
	}
	return "", errors.New("导出目录里同名文件太多，请稍后再试")
}

// sweepExports removes the files a page never deleted (it closed before the
// Mac finished) once they are older than exportKeep. A symlinked directory
// is not followed.
func sweepExports(dir string, now time.Time) {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return
	}
	list, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range list {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < exportKeep {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			log.Printf("export sweep: %v", err)
		}
	}
}

// removeExportsDir removes one workspace's exports directory (a symlink
// itself, never its target); tests fail it.
var removeExportsDir = os.RemoveAll

// removeExports removes workspace id's export files once its deletion
// holds (BG485-01): they are copies a download to the Mac left behind, not
// backed up, so a restore starts without them. A failed removal is left to
// the start-up sweep.
func removeExports(id string) error {
	dir, err := paths.SessionExports(id)
	if err != nil {
		return err
	}
	return removeExportsDir(dir)
}

// SweepExports removes the exports directories of workspaces that no
// longer exist (a deletion whose removal failed, one made by a build
// without it, a write racing the deletion) and the expired files in the
// others'. serve runs it once at start. Nothing is removed when the
// workspace list cannot be read; a gone id is looked up again right before
// its removal, so one restored meanwhile keeps its directory.
func (s *Server) SweepExports() error {
	root, err := paths.SessionExportsRoot()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	list, err := s.WS.List()
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, w := range list {
		live[w.ID] = true
	}
	now := time.Now()
	var errs []error
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		switch {
		case !live[e.Name()]:
			if _, err := s.WS.Get(e.Name()); err == nil {
				continue
			}
			if err := removeExportsDir(dir); err != nil {
				errs = append(errs, err)
			}
		default:
			sweepExports(dir, now)
		}
	}
	return errors.Join(errs...)
}
