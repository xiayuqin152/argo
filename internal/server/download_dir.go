package server

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"loom/internal/artifact"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// FT131-03 「打包下载到 Mac」: a directory as one zip, streamed while it is
// written (nothing is staged on disk). The directory is authorized like a
// file of /api/download; every file inside is then judged on its own: its
// resolved path must stay inside the directory and open like a download
// (regular file, no extra hard links outside the workspace). Everything else
// is skipped and counted. Above the ask limits the page confirms the plan's
// numbers first; above the hard limits nothing is zipped.
var (
	dirAskFiles, dirAskBytes = 2000, int64(200 << 20)
	dirMaxFiles, dirMaxBytes = 20000, int64(2 << 30)
)

// dirMaxEntries bounds the walk itself (directories and skipped entries count).
const dirMaxEntries = 100000

// dirZipBeforeFile is a test hook run before each file is copied.
var dirZipBeforeFile atomic.Pointer[func(real string)]

type dirFile struct {
	real, name string
	size       int64
	mod        time.Time
	mode       fs.FileMode
}

type dirPlan struct {
	Name    string `json:"name"`
	Files   int    `json:"files"`
	Bytes   int64  `json:"bytes"`
	Skipped int    `json:"skipped"`
	Confirm bool   `json:"confirm"` // above the ask limits: the page confirms first
	files   []dirFile
	owned   bool
}

type dirTooBig struct{ msg string }

func (e *dirTooBig) Error() string { return e.msg }

func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func (s *Server) planDir(r *http.Request) (dirPlan, error) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		return dirPlan{}, err
	}
	path := q.Get("path")
	if !filepath.IsAbs(path) || len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n") {
		return dirPlan{}, workspace.ErrForbidden
	}
	real, owned, err := s.downloadPathFor(ws, path, q.Get("terminal"), true)
	if err != nil {
		return dirPlan{}, err
	}
	if !owned && artifact.IsTempRoot(real) {
		return dirPlan{}, workspace.ErrForbidden
	}
	if st, err := os.Stat(real); err != nil {
		return dirPlan{}, err
	} else if !st.IsDir() {
		return dirPlan{}, invalid("不是目录：%s", path)
	}
	base := paths.FileName(filepath.Base(path))
	p := dirPlan{Name: base + ".zip", owned: owned}
	entries := 0
	err = filepath.WalkDir(real, func(at string, d fs.DirEntry, err error) error {
		if at == real {
			return err
		}
		if entries++; entries > dirMaxEntries {
			return &dirTooBig{fmt.Sprintf("目录太大：超过 %d 项，无法打包下载", dirMaxEntries)}
		}
		if err != nil {
			p.Skipped++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		target := at
		if d.Type()&fs.ModeSymlink != 0 {
			if target, err = filepath.EvalSymlinks(at); err != nil || !inside(target, real) {
				p.Skipped++
				return nil
			}
		}
		f, err := openDownload(target, owned)
		if err != nil {
			p.Skipped++
			return nil
		}
		st, err := f.Stat()
		f.Close()
		if err != nil {
			p.Skipped++
			return nil
		}
		rel, _ := filepath.Rel(real, at)
		p.files = append(p.files, dirFile{target, base + "/" + filepath.ToSlash(rel), st.Size(), st.ModTime(), st.Mode()})
		p.Files++
		p.Bytes += st.Size()
		if p.Files > dirMaxFiles || p.Bytes > dirMaxBytes {
			return &dirTooBig{fmt.Sprintf("目录太大：超过 %d 个文件或 %s，无法打包下载", dirMaxFiles, sizeText(dirMaxBytes))}
		}
		return nil
	})
	p.Confirm = p.Files > dirAskFiles || p.Bytes > dirAskBytes
	return p, err
}

func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../")
}

func failDir(w http.ResponseWriter, err error) {
	var big *dirTooBig
	if errors.As(err, &big) {
		writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	fail(w, err)
}

// GET /api/download/dir/plan?ws=&path=&terminal= → {name, files, bytes, skipped, confirm}.
func (s *Server) downloadDirPlan(w http.ResponseWriter, r *http.Request) {
	p, err := s.planDir(r)
	if err != nil {
		failDir(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// GET /api/download/dir?ws=&path=&terminal=&files=&bytes= streams the zip.
// files/bytes are the numbers the user confirmed; a directory above the ask
// limits that is also above them is refused (409), so a confirmation never
// covers more than it showed. X-Loom-Skipped is the number of skipped
// entries. A file that changes while streaming aborts the response.
func (s *Server) downloadDir(w http.ResponseWriter, r *http.Request) {
	p, err := s.planDir(r)
	if err != nil {
		failDir(w, err)
		return
	}
	files, _ := strconv.Atoi(r.URL.Query().Get("files"))
	bytes, _ := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
	if p.Confirm && (p.Files > files || p.Bytes > bytes) {
		writeError(w, http.StatusConflict, fmt.Errorf("目录比确认时大：现在 %d 个文件、%s，请重新确认", p.Files, sizeText(p.Bytes)))
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": p.Name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Loom-Skipped", strconv.Itoa(p.Skipped))
	zw := zip.NewWriter(w)
	for _, f := range p.files {
		if hook := dirZipBeforeFile.Load(); hook != nil && *hook != nil {
			(*hook)(f.real)
		}
		if err := zipFile(zw, f, p.owned); err != nil {
			// The status line is out: only a broken stream tells the client.
			panic(http.ErrAbortHandler)
		}
	}
	if zw.Close() != nil {
		panic(http.ErrAbortHandler)
	}
}

func zipFile(zw *zip.Writer, f dirFile, owned bool) error {
	src, err := openDownload(f.real, owned)
	if err != nil {
		return err
	}
	defer src.Close()
	h := &zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: f.mod}
	h.SetMode(f.mode.Perm())
	dst, err := zw.CreateHeader(h)
	if err != nil {
		return err
	}
	// The planned size is the entry's size: a file that grew is cut at it,
	// one that shrank fails the copy.
	_, err = io.CopyN(dst, src, f.size)
	return err
}
