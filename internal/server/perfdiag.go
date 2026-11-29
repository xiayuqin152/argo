package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"loom/internal/paths"
)

// 性能诊断 (command palette): the page samples itself for 20 s and posts the
// result; loomd stores it next to its other private state so it can be
// attached to a bug report. Only the user's own page can reach this (same
// token as every API); the body is kept verbatim under "client" and loomd adds
// what only it can see.
const (
	perfDiagMaxBody = 2 << 20 // a 20 s report is ~10 KiB; this is generous, not a feature
	perfDiagKeep    = 30      // newest reports kept; older ones are removed on save
)

func (s *Server) registerPerfDiag(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/diag/perf", s.perfDiag)
}

type perfDiagFile struct {
	SavedAt string          `json:"savedAt"`
	Server  perfDiagServer  `json:"server"`
	Client  json.RawMessage `json:"client"`
}

type perfDiagServer struct {
	PID        int    `json:"pid"`
	GOOS       string `json:"goos"`
	NumCPU     int    `json:"numCPU"`
	Goroutines int    `json:"goroutines"`
	HeapAlloc  uint64 `json:"heapAlloc"`
	Sys        uint64 `json:"sys"`
}

func (s *Server) perfDiag(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, perfDiagMaxBody)
	var client json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&client); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, errors.New("诊断数据过大"))
			return
		}
		fail(w, invalid("诊断数据不是有效的 JSON：%v", err))
		return
	}
	if t := bytes.TrimSpace(client); len(t) == 0 || t[0] != '{' {
		fail(w, invalid("诊断数据必须是 JSON 对象"))
		return
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	now := time.Now()
	body, err := json.MarshalIndent(perfDiagFile{
		SavedAt: now.Format(time.RFC3339),
		Server:  perfDiagServer{PID: os.Getpid(), GOOS: runtime.GOOS, NumCPU: runtime.NumCPU(), Goroutines: runtime.NumGoroutine(), HeapAlloc: m.HeapAlloc, Sys: m.Sys},
		Client:  client,
	}, "", "  ")
	if err != nil {
		fail(w, err)
		return
	}
	path, err := savePerfDiag(now, body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("无法保存诊断文件：%w", err))
		return
	}
	// text is the stored file itself, so the page can copy or save exactly
	// that (FT155-01): on a remote project the path is on the dev machine.
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "bytes": len(body), "text": string(body)})
}

// savePerfDiag writes <state>/diag/perf-<time>.json (directory 0700, file
// 0600, never overwriting) and drops the oldest beyond perfDiagKeep.
func savePerfDiag(now time.Time, body []byte) (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(state, "diag")
	for _, d := range []string{state, dir} {
		if err := paths.PrivateDir(d); err != nil {
			return "", err
		}
	}
	stamp := now.Format("20060102-150405")
	var f *os.File
	var path string
	for i := 0; ; i++ {
		name := "perf-" + stamp + ".json"
		if i > 0 {
			name = fmt.Sprintf("perf-%s-%d.json", stamp, i+1)
		}
		path = filepath.Join(dir, name)
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || i >= 20 {
			return "", err
		}
	}
	if _, err := f.Write(body); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	prunePerfDiag(dir, perfDiagKeep)
	return path, nil
}

func prunePerfDiag(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); e.Type().IsRegular() && strings.HasPrefix(n, "perf-") && strings.HasSuffix(n, ".json") {
			names = append(names, n)
		}
	}
	sort.Strings(names) // the timestamp sorts oldest first
	for len(names) > keep {
		os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}
