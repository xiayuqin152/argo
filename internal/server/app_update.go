package server

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"

	"loom/internal/appupdate"
)

// GET /api/app/latest?arch=arm64|amd64 returns the published manifest.
// GET /api/app/download?arch=... streams that zip with Range and ETag.
// Both are behind the same token guard as every other /api route; the data
// comes only from loomd's private state directory, never from a workspace or
// a caller-supplied path.
func (s *Server) appLatest(w http.ResponseWriter, r *http.Request) {
	arch := r.URL.Query().Get("arch")
	if !appupdate.ValidArch(arch) {
		failAppUpdate(w, appupdate.ErrInvalidArch)
		return
	}
	m, err := appupdate.Latest(arch)
	if err != nil {
		failAppUpdate(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) appDownload(w http.ResponseWriter, r *http.Request) {
	arch := r.URL.Query().Get("arch")
	if !appupdate.ValidArch(arch) {
		failAppUpdate(w, appupdate.ErrInvalidArch)
		return
	}
	m, f, err := appupdate.Open(arch)
	if err != nil {
		failAppUpdate(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		failAppUpdate(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": m.File}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("ETag", strconv.Quote(m.SHA256))
	// The SectionReader pins the advertised length to the manifest size, so
	// a file that grows underneath cannot run past content-length.
	http.ServeContent(w, r, m.File, st.ModTime(), io.NewSectionReader(f, 0, m.Size))
}

// failAppUpdate keeps the two app-update statuses out of the generic fail()
// switch: no published package is a 404, a bad arch is the caller's mistake.
func failAppUpdate(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, appupdate.ErrNoRelease):
		writeError(w, http.StatusNotFound, errors.New("远程上没有为该架构发布 Argo 更新包"))
	case errors.Is(err, os.ErrNotExist):
		// The manifest exists but the zip it names does not. This is a broken
		// state directory, not "no package published"; the Mac must not treat
		// it as up to date.
		writeError(w, http.StatusInternalServerError, errors.New("更新包文件缺失，manifest 与状态目录不一致"))
	case errors.Is(err, appupdate.ErrInvalidArch):
		writeError(w, http.StatusBadRequest, err)
	default:
		fail(w, err)
	}
}
