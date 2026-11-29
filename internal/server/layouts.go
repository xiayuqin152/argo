package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// 沿用另一台 Mac 的布局 (FT28-03). The page of each Mac sends the synced part
// of a workspace's layout (tabs, splits, terminal and Agent references; see
// web/js/layout-sync-model.js) and loomd keeps the latest one per device in
// <state>/layouts/<ws>.json. Another Mac reads them when it opens the
// workspace and offers a newer one; nothing is applied here. The device is
// the shell's host id, which each Mac draws itself for this remote.
//
// The file is a cache (D68): losing it costs only the offer. Deleting a
// workspace removes its file; serve sweeps files of workspaces that no
// longer exist at start (BG281-01). loomd does not
// interpret the layout beyond "a JSON object of bounded size"; the page
// rebuilds it through its own whitelist on the way in.

const (
	layoutMaxBytes   = 256 << 10
	layoutMaxDevices = 8
)

var (
	layoutDeviceID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	layoutWSID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)
)

var layoutsKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText, // ids and split ratios only
	Name: "workspace-layouts", Label: "各设备的布局快照缓存", Current: 1, Cache: true,
	Root: statefile.StateRoot, Glob: "layouts/*.json",
})

type deviceLayout struct {
	Device  string          `json:"device"`
	SavedAt int64           `json:"savedAt"`
	Layout  json.RawMessage `json:"layout"`
}

type layoutFile struct {
	Version int            `json:"version"`
	Devices []deviceLayout `json:"devices"`
}

func layoutPath(ws string) (string, error) {
	if !layoutWSID.MatchString(ws) {
		return "", invalid("工作区 id 无效")
	}
	dir, err := layoutsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ws+".json"), nil
}

// loadLayouts reads a workspace's snapshots. A file that cannot be read as a
// list is set aside by the framework (or here) and counts as empty: the
// cache only feeds an offer.
func loadLayouts(path string) (layoutFile, error) {
	f := layoutFile{Version: layoutsKind.Current, Devices: []deviceLayout{}}
	doc, err := layoutsKind.Load(path)
	if err != nil || doc.Data == nil {
		return f, err
	}
	if err := json.Unmarshal(doc.Data, &f); err != nil {
		if _, err := layoutsKind.Reject(path, doc, err); err != nil {
			return f, err
		}
		return layoutFile{Version: layoutsKind.Current, Devices: []deviceLayout{}}, nil
	}
	if f.Devices == nil {
		f.Devices = []deviceLayout{}
	}
	return f, nil
}

// GET /api/workspaces/{id}/layouts: every device's latest snapshot, newest
// first.
func (s *Server) workspaceLayouts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.workspaceOf(id); err != nil {
		fail(w, err)
		return
	}
	path, err := layoutPath(id)
	if err != nil {
		fail(w, err)
		return
	}
	s.layoutMu.Lock()
	f, err := loadLayouts(path)
	s.layoutMu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": f.Devices})
}

// PUT /api/workspaces/{id}/layouts/{device}: {savedAt, layout}. An older or
// equal savedAt than the one stored for the device is kept out (a delayed
// request must not replace a later save); the answer says which one is
// stored. A failed write leaves the previous file as it was.
func (s *Server) saveWorkspaceLayout(w http.ResponseWriter, r *http.Request) {
	id, device := r.PathValue("id"), r.PathValue("device")
	var body struct {
		SavedAt int64           `json:"savedAt"`
		Layout  json.RawMessage `json:"layout"`
	}
	if err := decodeStrict(r, layoutMaxBytes+4096, &body); err != nil {
		fail(w, err)
		return
	}
	switch {
	case !layoutDeviceID.MatchString(device):
		fail(w, invalid("设备 id 无效"))
		return
	case body.SavedAt <= 0:
		fail(w, invalid("savedAt 必须是正数（毫秒）"))
		return
	case len(body.Layout) > layoutMaxBytes:
		fail(w, invalid("布局超过 %d KB", layoutMaxBytes>>10))
		return
	case !bytes.HasPrefix(bytes.TrimSpace(body.Layout), []byte("{")):
		fail(w, invalid("layout 必须是 JSON 对象"))
		return
	}
	path, err := layoutPath(id)
	if err != nil {
		fail(w, err)
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body.Layout); err != nil {
		fail(w, invalid("layout 不是有效 JSON：%v", err))
		return
	}
	// The workspace is checked under the lock its deletion's removal takes,
	// so a file is never written after that removal (BG281-01).
	s.layoutMu.Lock()
	defer s.layoutMu.Unlock()
	if _, err := s.workspaceOf(id); err != nil {
		fail(w, err)
		return
	}
	f, err := loadLayouts(path)
	if err != nil {
		fail(w, err)
		return
	}
	others := []deviceLayout{}
	for _, d := range f.Devices {
		if d.Device != device {
			others = append(others, d)
		} else if d.SavedAt >= body.SavedAt {
			writeJSON(w, http.StatusOK, map[string]any{"stored": false, "savedAt": d.SavedAt})
			return
		}
	}
	// The device that saves is always kept; the least recent others go.
	sort.SliceStable(others, func(i, j int) bool { return others[i].SavedAt > others[j].SavedAt })
	if len(others) > layoutMaxDevices-1 {
		others = others[:layoutMaxDevices-1]
	}
	devices := append(others, deviceLayout{Device: device, SavedAt: body.SavedAt, Layout: compact.Bytes()})
	if layoutBeforeWrite != nil {
		layoutBeforeWrite()
	}
	sort.SliceStable(devices, func(i, j int) bool { return devices[i].SavedAt > devices[j].SavedAt })
	if err := layoutsKind.Write(path, layoutFile{Version: layoutsKind.Current, Devices: devices}); err != nil {
		var ro *statefile.ReadOnlyError
		if !errors.As(err, &ro) {
			err = errors.New("布局快照写入失败：" + err.Error())
		}
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stored": true, "savedAt": body.SavedAt})
}

// layoutBeforeWrite runs (tests only) after a save's checks, before its write.
var layoutBeforeWrite func()

// layoutsDir is <state>/layouts.
func layoutsDir() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "layouts"), nil
}

// layoutFileWS is the workspace a name in <state>/layouts belongs to:
// <ws>.json, a copy set aside beside it (<ws>.json.<suffix>) or the temp
// file of a cut write (.<ws>.json.tmp-*); "" for any other name. Names are
// compared literally, never as patterns.
func layoutFileWS(name string) string {
	ws, rest, ok := strings.Cut(strings.TrimPrefix(name, "."), ".json")
	switch {
	case !ok || !layoutWSID.MatchString(ws):
		return ""
	case strings.HasPrefix(name, "."):
		if !strings.HasPrefix(rest, ".tmp-") {
			return ""
		}
	case rest != "" && !strings.HasPrefix(rest, "."):
		return ""
	}
	return ws
}

// removeLayouts removes the files of every workspace for which gone is
// true, under layoutMu so a save that passed its workspace check finishes
// first (BG281-01). A symlink is removed, never its target.
func (s *Server) removeLayouts(gone func(ws string) bool) error {
	dir, err := layoutsDir()
	if err != nil {
		return err
	}
	s.layoutMu.Lock()
	defer s.layoutMu.Unlock()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if ws := layoutFileWS(e.Name()); ws != "" && gone(ws) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// SweepLayouts removes the snapshots of workspaces that no longer exist: a
// deletion whose removal failed, or one made by a build without it. serve
// runs it once at start. Nothing is removed when the workspace list cannot
// be read.
func (s *Server) SweepLayouts() error {
	list, err := s.WS.List()
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, w := range list {
		live[w.ID] = true
	}
	return s.removeLayouts(func(ws string) bool { return !live[ws] })
}
