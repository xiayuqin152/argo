package browser

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
	"loom/internal/wsdata"
)

// Agent downloads (api.md v1.42). A download in a tab the Agent controls
// (the Mac decides with the dialog routing rule: workspace granted, tab not
// taken over, and the Agent caused it — BG5-01) is
// written by the Mac to a private temp file and then streamed to
// POST /api/browser/downloads. It lands in paths.BrowserDownloads(ws)/<tab>/
// under its own name ("name (1).ext" on a clash), where the Agent reads it;
// artifact.NewScope lists that directory among the workspace roots, so
// `upload` and /api/download accept it like any workspace file. Files older
// than DownloadKeep are swept whenever a download arrives or the list is
// read, and a workspace's files go with the workspace.
//
// Records (seq, tab, run, name, size, state, path, error, at) are persisted in
// downloads.json, the newest maxDownloadRecords per workspace, so a completed
// file stays listed across a restart. Startup reconciles them with the disk:
// a record still downloading becomes failed with the reason below, and a
// completed record whose file is gone (or past DownloadKeep, so the next
// sweep will remove it) is dropped; no file is deleted by that reconciliation.
const (
	MaxDownloadFileBytes  = 200 << 20
	MaxDownloadTotalBytes = 1 << 30 // per workspace, on disk plus in flight
	DownloadKeep          = 7 * 24 * time.Hour
	MaxDownloadWait       = 300 // seconds of `downloads --wait`
	maxDownloadRecords    = 200
	maxDownloadNameBytes  = 4096
	downloadRestartReason = "Argo 重启时下载未完成"
	// downloadPageRecords is how many of a workspace's newest records the
	// page snapshot carries; the page keeps at most 30 per host.
	downloadPageRecords = 30
)

var downloadID = regexp.MustCompile(`^d[0-9]{1,12}$`)

// Download is one Agent download as `downloads` lists it.
type Download struct {
	Seq       int64  `json:"seq"`
	Tab       string `json:"tab"`
	Run       string `json:"run,omitempty"`
	Name      string `json:"name"`
	State     string `json:"state"` // downloading | completed | failed
	Size      int64  `json:"size,omitempty"`
	Received  int64  `json:"receivedBytes,omitempty"`
	Total     int64  `json:"totalBytes,omitempty"`
	Path      string `json:"path,omitempty"`
	Error     string `json:"error,omitempty"`
	At        string `json:"at"`
	ws, key   string
	uploading bool
}

// downloadsKind is downloads.json, the persisted download records (D68).
var downloadsKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "browser-downloads", Class: "browser", Label: "浏览器下载记录",
	Root: statefile.StateRoot, Glob: "browser/downloads.json", Current: 1, Legacy: 1,
})

// downloadState is the downloads.json document. loadDownloadsLocked decodes
// each record on its own so one bad record cannot take the list with it.
type downloadState struct {
	Version    int                           `json:"version"`
	Workspaces map[string]*downloadWorkspace `json:"workspaces,omitempty"`
}

// downloadWorkspace is one workspace's records, oldest first. Seq is the
// newest sequence ever handed out, also when its records were dropped.
type downloadWorkspace struct {
	Seq     int64       `json:"seq"`
	Records []*Download `json:"records,omitempty"`
}

// downloadBook is guarded by Hub.mu.
type downloadBook struct {
	seq          map[string]int64
	list         map[string][]*Download
	byKey        map[string]*Download // epoch + "/" + Mac download id
	reserved     map[string]int64     // bytes being written, per workspace
	inFlight     map[string]int       // active uploads, per workspace (including 0-byte)
	changed      chan struct{}        // closed on every change
	dirtySeq     uint64
	completedGen map[string]uint64
}

func newDownloadBook() downloadBook {
	return downloadBook{
		seq:          map[string]int64{},
		list:         map[string][]*Download{},
		byKey:        map[string]*Download{},
		reserved:     map[string]int64{},
		inFlight:     map[string]int{},
		changed:      make(chan struct{}),
		completedGen: map[string]uint64{},
	}
}

func (h *Hub) bumpDownloadGenLocked(ws string) {
	if h.dl.completedGen == nil {
		h.dl.completedGen = map[string]uint64{}
	}
	h.dl.completedGen[ws]++
}

func (h *Hub) changedDownloadsLocked() {
	if h.dl.changed != nil {
		close(h.dl.changed)
	}
	h.dl.changed = make(chan struct{})
}

// noteDownloadLocked finds the record of one Mac download or starts one.
func (h *Hub) noteDownloadLocked(ws, tab, key, run, name string) *Download {
	if d := h.dl.byKey[key]; d != nil {
		return d
	}
	h.dl.seq[ws]++
	d := &Download{Seq: h.dl.seq[ws], Tab: tab, Run: run, Name: name, State: "downloading", At: h.now().UTC().Format(time.RFC3339Nano), ws: ws, key: key}
	list := append(h.dl.list[ws], d)
	if len(list) > maxDownloadRecords {
		for _, old := range list[:len(list)-maxDownloadRecords] {
			delete(h.dl.byKey, old.key)
		}
		list = append([]*Download(nil), list[len(list)-maxDownloadRecords:]...)
	}
	h.dl.list[ws] = list
	h.dl.byKey[key] = d
	h.dl.dirtySeq++
	return d
}

func (h *Hub) finishDownloadLocked(d *Download, state, path, reason string, size int64) {
	d.State, d.Path, d.Error = state, path, reason
	if path != "" {
		d.Name = filepath.Base(path)
	}
	if size > 0 {
		d.Size = size
	}
	h.dl.dirtySeq++
	h.changedDownloadsLocked()
}

func (h *Hub) markFailedDownloadsLocked(ws, reason string) bool {
	changed := false
	for _, d := range h.dl.list[ws] {
		if d.State == "downloading" {
			d.State, d.Error = "failed", reason
			changed = true
		}
	}
	return changed
}

// failDownloadsLocked ends the downloads still running in ws when its grant
// ends: the Mac cancels them and the server accepts none of their files.
func (h *Hub) failDownloadsLocked(ws, reason string) bool {
	if !h.markFailedDownloadsLocked(ws, reason) {
		return false
	}
	h.dl.dirtySeq++
	h.changedDownloadsLocked()
	return true
}

// tabRunLocked is the Agent run a tab belongs to, if any: its group's session
// when it is in one, else its owner. A page the user handed to a run has no
// single run here; its downloads keep only the tab.
func (h *Hub) tabRunLocked(t *Tab) string {
	owner := t.Owner
	if t.Group != "" {
		for i := range h.state.Groups {
			if g := &h.state.Groups[i]; g.ID == t.Group && g.WS == t.WS {
				owner = h.groupOwnerLocked(g)
				break
			}
		}
	}
	if run, ok := strings.CutPrefix(owner, "agent:"); ok {
		return run
	}
	return ""
}

// snapshotDownloadsLocked copies every workspace's records into a detached
// downloadState while h.mu is held.
func (h *Hub) snapshotDownloadsLocked() downloadState {
	st := downloadState{Version: downloadsKind.Current, Workspaces: map[string]*downloadWorkspace{}}
	for ws, list := range h.dl.list {
		if len(list) == 0 && h.dl.seq[ws] == 0 {
			continue
		}
		w := &downloadWorkspace{Seq: h.dl.seq[ws]}
		for _, d := range list {
			c := *d
			c.ws, c.key, c.uploading = "", "", false
			w.Records = append(w.Records, &c)
		}
		st.Workspaces[ws] = w
	}
	return st
}

// flushDownloads writes every workspace's records to downloads.json outside
// h.mu, serialized by dlSaveMu. Lock order is strictly dlSaveMu -> h.mu.
// A failure keeps the in-memory records (their files already landed) and is
// reported as a health warning; the next flush writes the full list again.
func (h *Hub) flushDownloads() {
	h.dlSaveMu.Lock()
	defer h.dlSaveMu.Unlock()

	h.mu.Lock()
	seq := h.dl.dirtySeq
	if seq <= h.dlSavedSeq {
		h.mu.Unlock()
		return
	}
	st := h.snapshotDownloadsLocked()
	stateDir := h.layout.State
	h.mu.Unlock()

	if stateDir == "" {
		return
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err == nil {
		err = downloadsKind.WriteRaw(filepath.Join(stateDir, "downloads.json"), b)
	}
	if err != nil {
		if statefile.Report(statefile.Warning{Component: downloadsKind.Name, Reason: "persist-failed", Message: err.Error()}) {
			log.Printf("browser: 保存 Agent 下载记录失败：%v", err)
		}
		return
	}
	h.dlSavedSeq = seq
}

// loadDownloadsLocked loads downloads.json and reconciles it with the disk:
// a download still running when the process stopped becomes failed, a
// completed one is kept only while its file is inside the workspace's
// download directory and not yet past DownloadKeep (the next sweep would
// remove it), and each workspace keeps its newest maxDownloadRecords. It
// never deletes a file and never fails the browser: an unreadable file is
// reported and the list starts empty, while one bad record is quarantined
// next to the file and skipped.
func (h *Hub) loadDownloadsLocked() {
	path := filepath.Join(h.layout.State, "downloads.json")
	doc, err := downloadsKind.Load(path)
	if err != nil {
		statefile.Report(statefile.Warning{Component: downloadsKind.Name, Reason: "unreadable", Message: err.Error()})
		return
	}
	if doc.Data == nil {
		if doc.Warning != nil {
			statefile.Report(*doc.Warning)
		}
		return
	}
	var head struct {
		Version    int                        `json:"version"`
		Workspaces map[string]json.RawMessage `json:"workspaces"`
	}
	if err := json.Unmarshal(doc.Data, &head); err != nil || head.Version != downloadsKind.Current {
		if w, qerr := downloadsKind.Reject(path, doc, fmt.Errorf("下载记录格式无效：%v", err)); qerr != nil {
			statefile.Report(statefile.Warning{Component: downloadsKind.Name, Reason: "unreadable", Message: qerr.Error()})
		} else if w != nil {
			statefile.Report(*w)
		}
		return
	}
	changed := false
	var bad []json.RawMessage
	for ws, raw := range head.Workspaces {
		dir, err := paths.BrowserDownloads(ws)
		if err != nil {
			changed = true
			continue
		}
		var w struct {
			Seq     int64             `json:"seq"`
			Records []json.RawMessage `json:"records"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			bad = append(bad, raw)
			changed = true
			continue
		}
		var kept []*Download
		seen := map[int64]bool{}
		for _, rawRecord := range w.Records {
			var d Download
			if err := json.Unmarshal(rawRecord, &d); err != nil || invalidDownloadRecord(&d) != "" || seen[d.Seq] {
				bad = append(bad, rawRecord)
				changed = true
				continue
			}
			seen[d.Seq] = true
			d.ws = ws
			kept = append(kept, &d)
		}
		sort.Slice(kept, func(i, j int) bool { return kept[i].Seq < kept[j].Seq })
		out := kept[:0]
		for _, d := range kept {
			keep, modified := h.reconcileDownloadLocked(dir, d)
			if !keep {
				changed = true
				continue
			}
			if modified {
				changed = true
			}
			out = append(out, d)
		}
		kept = out
		if len(kept) > maxDownloadRecords {
			kept = kept[len(kept)-maxDownloadRecords:]
			changed = true
		}
		seq := w.Seq
		for _, d := range kept {
			seq = max(seq, d.Seq)
		}
		h.dl.list[ws] = kept
		h.dl.seq[ws] = seq
	}
	if len(bad) > 0 {
		if w, err := downloadsKind.QuarantineItems(path, bad, "记录格式无效"); err != nil {
			statefile.Report(statefile.Warning{Component: downloadsKind.Name, Reason: "unreadable", Message: err.Error()})
		} else if w != nil {
			statefile.Report(*w)
		}
	}
	if changed && !doc.ReadOnly {
		h.dl.dirtySeq++
	}
}

// invalidDownloadRecord names why a persisted record cannot be used.
func invalidDownloadRecord(d *Download) string {
	if d.Seq <= 0 {
		return "序号无效"
	}
	if d.Name == "" || len(d.Name) > maxDownloadNameBytes {
		return "名称无效"
	}
	switch d.State {
	case "downloading", "completed", "failed":
	default:
		return "状态无效"
	}
	if d.Tab != "" {
		if _, ok := NormalizeTab(d.Tab); !ok {
			return "标签无效"
		}
	}
	if len(d.Run) > 200 {
		return "run 无效"
	}
	if len(d.Path) > 64<<10 || len(d.Error) > 64<<10 || len(d.At) > 64 {
		return "字段过长"
	}
	if _, err := time.Parse(time.RFC3339Nano, d.At); err != nil {
		return "时间无效"
	}
	if d.State == "completed" && d.Path == "" {
		return "路径缺失"
	}
	if d.Size < 0 || d.Received < 0 || d.Total < 0 {
		return "大小无效"
	}
	return ""
}

// reconcileDownloadLocked decides one persisted record at startup and returns
// whether to keep it and whether it changed.
func (h *Hub) reconcileDownloadLocked(dir string, d *Download) (keep, modified bool) {
	switch d.State {
	case "downloading":
		d.State, d.Error = "failed", downloadRestartReason
		d.Received, d.Total = 0, 0
		return true, true
	case "completed":
		if !downloadPathIn(dir, d.Path) {
			return false, false
		}
		info, err := os.Lstat(d.Path)
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().After(h.now().Add(-DownloadKeep)) {
			return false, false
		}
		if d.Name != filepath.Base(d.Path) {
			d.Name = filepath.Base(d.Path)
			modified = true
		}
		if d.Size != info.Size() {
			d.Size = info.Size()
			modified = true
		}
		return true, modified
	}
	return true, false
}

// downloadPathIn reports whether p is a normalized absolute path below dir:
// a persisted record may only name a file the server itself stored there.
func downloadPathIn(dir, p string) bool {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return false
	}
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// downloadPageID is the page's row key for a record: the Mac download id
// while this process has it, else a stable id from the persisted sequence.
func downloadPageID(d *Download) string {
	if i := strings.LastIndexByte(d.key, '/'); i >= 0 && i+1 < len(d.key) {
		return d.key[i+1:]
	}
	return "seq:" + strconv.FormatInt(d.Seq, 10)
}

// downloadPageRowsLocked is the page snapshot of ws's newest records. The
// live download event calls the running state inProgress, so the snapshot
// uses the same name; the page then treats a restarted list exactly like the
// live one.
func (h *Hub) downloadPageRowsLocked(ws string) []map[string]any {
	list := h.dl.list[ws]
	if len(list) > downloadPageRecords {
		list = list[len(list)-downloadPageRecords:]
	}
	out := make([]map[string]any, 0, len(list))
	for _, d := range list {
		state := d.State
		if state == "downloading" {
			state = "inProgress"
		}
		row := map[string]any{"id": downloadPageID(d), "tab": d.Tab, "name": d.Name, "state": state, "agent": true, "at": d.At}
		if d.Run != "" {
			row["run"] = d.Run
		}
		if d.Size > 0 {
			row["size"] = d.Size
		}
		if d.Received > 0 {
			row["receivedBytes"] = d.Received
		}
		if d.Total > 0 {
			row["totalBytes"] = d.Total
		}
		if d.Path != "" {
			row["path"] = d.Path
		}
		if d.Error != "" {
			row["error"] = d.Error
		}
		out = append(out, row)
	}
	return out
}

// grantEndingLocked runs before a host's grant is cleared or replaced.
// Returns true if any download record changed and needs flushing outside h.mu.
func (h *Hub) grantEndingLocked(hs *host) bool {
	if hs.grant == nil {
		return false
	}
	h.auditLocked(hs, Caller{WS: hs.grant.workspace}, "", "revoke", "")
	if hs.grant.workspace != AllWorkspaces {
		return h.failDownloadsLocked(hs.grant.workspace, "授权已撤销或已切换 workspace，下载已取消")
	}
	changed := false
	for ws := range h.dl.list {
		if h.markFailedDownloadsLocked(ws, "授权已撤销，下载已取消") {
			changed = true
		}
	}
	if changed {
		h.dl.dirtySeq++
		h.changedDownloadsLocked()
	}
	return changed
}

// downloadEventLocked records the progress or failure the Mac reports for
// an Agent download (`download` with agent:true; a download refused before
// it started, say over the size limit, reports only its failure). A new
// record needs the grant for the tab's workspace; an existing one is always
// updated. Returns true if downloads.json needs flushing outside h.mu.
func (h *Hub) downloadEventLocked(hs *host, ws, tab string, t *Tab, m hostMessage) bool {
	id := stringID(m.ID)
	if !downloadID.MatchString(id) || len(m.Name) > maxDownloadNameBytes {
		return false
	}
	key := hs.epoch + "/" + id
	d := h.dl.byKey[key]
	dirty := false
	if d == nil {
		if t == nil || !hs.grant.covers(ws) || !h.now().Before(hs.grant.expiresAt) ||
			m.State != "inProgress" && m.State != "failed" && m.State != "canceled" {
			return false
		}
		d = h.noteDownloadLocked(ws, tab, key, h.tabRunLocked(t), paths.FileName(m.Name))
		dirty = true
	}
	if d.State != "downloading" {
		return dirty
	}
	switch m.State {
	case "inProgress":
		d.Received, d.Total = max(0, m.Received), max(0, m.Total)
		h.changedDownloadsLocked()
	case "failed", "canceled":
		reason := truncateText(m.Error, 500)
		if reason == "" {
			reason = "下载已取消"
		}
		h.finishDownloadLocked(d, "failed", "", reason, 0)
		dirty = true
	}
	return dirty
}

// receiveDownload is POST /api/browser/downloads?ws=&tab=&id=&epoch=&name=:
// the body is the file. Only the current host connection (Bearer token, its
// epoch) may send, only while its grant covers ws and the tab is in ws.
func (h *Hub) receiveDownload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token := h.opts.hostToken()
	if !ok || q.Get("t") != "" || token == "" || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(v)), []byte(token)) != 1 {
		writeFault(w, fault(403, "forbidden", "Agent 下载只接受本地 Argo 客户端的 Bearer token"))
		return
	}
	ws, epoch, id, raw := q.Get("ws"), q.Get("epoch"), q.Get("id"), q.Get("name")
	tab, tabOK := NormalizeTab(q.Get("tab"))
	if !validWorkspaceID(ws) || !tabOK || !downloadID.MatchString(id) || epoch == "" || raw == "" || len(raw) > maxDownloadNameBytes {
		writeFault(w, usage("Agent 下载参数无效"))
		return
	}
	dir, err := paths.BrowserDownloads(ws)
	if err != nil {
		writeFault(w, usage("%v", err))
		return
	}
	name := paths.FileName(raw)
	size := r.ContentLength
	if size < 0 {
		writeFault(w, &Fault{Message: "Agent 下载需要 Content-Length", Code: "usage", Status: http.StatusLengthRequired, Exit: 2})
		return
	}

	h.mu.Lock()
	gen := h.dl.completedGen[ws]
	h.mu.Unlock()
	if h.opts.Workspace != nil {
		if err := h.opts.Workspace(ws); err != nil {
			writeFault(w, fault(404, "workspace_not_found", err.Error()))
			return
		}
	}
	used, sizeErr := h.sweepDownloadsAndSize(dir)

	var (
		hs         *host
		grantToken string
		d          *Download
	)
	for {
		h.mu.Lock()
		hs = h.host
		if hs == nil || hs.epoch != epoch {
			h.mu.Unlock()
			writeFault(w, fault(409, "control_revoked", "本地浏览器连接已变化，不再接收这个下载"))
			return
		}
		_, grantToken, err = h.requireGrantLocked(ws)
		if err != nil {
			dirty := h.failDownloadsLocked(ws, "授权已撤销或已切换 workspace，下载已取消")
			h.mu.Unlock()
			if dirty {
				h.flushDownloads()
			}
			writeFault(w, fault(403, "control_required", "授权已撤销或已切换 workspace，不再接收 Agent 下载"))
			return
		}
		existing := h.dl.byKey[epoch+"/"+id]
		if existing != nil {
			if existing.ws != ws || existing.Tab != tab {
				h.mu.Unlock()
				writeFault(w, fault(409, "cancelled", "这个下载标识已用于其他标签或 workspace"))
				return
			}
			if existing.State != "downloading" {
				h.mu.Unlock()
				writeFault(w, fault(409, "cancelled", "这个下载已经结束："+existing.Error))
				return
			}
			if existing.uploading {
				h.mu.Unlock()
				writeFault(w, fault(409, "cancelled", "这个下载正在上传中"))
				return
			}
		}
		t := h.findLocked(tab)
		var run string
		if t != nil {
			if t.WS != ws {
				h.mu.Unlock()
				writeFault(w, fault(404, "tab_not_found", "找不到本 workspace 的标签 "+tab))
				return
			}
			run = h.tabRunLocked(t)
		} else if existing != nil {
			run = existing.Run
		} else {
			h.mu.Unlock()
			writeFault(w, fault(404, "tab_not_found", "找不到本 workspace 的标签 "+tab))
			return
		}
		if curGen := h.dl.completedGen[ws]; curGen != gen {
			gen = curGen
			h.mu.Unlock()
			if h.opts.Workspace != nil {
				if err := h.opts.Workspace(ws); err != nil {
					writeFault(w, fault(404, "workspace_not_found", err.Error()))
					return
				}
			}
			used, sizeErr = treeSize(dir)
			continue
		}
		d = h.noteDownloadLocked(ws, tab, epoch+"/"+id, run, name)
		if size > MaxDownloadFileBytes {
			h.finishDownloadLocked(d, "failed", "", "超过 200 MiB", 0)
			h.mu.Unlock()
			h.flushDownloads()
			writeFault(w, &Fault{Message: name + " 超过 200 MiB", Code: "too_large", Status: http.StatusRequestEntityTooLarge, Exit: 1})
			return
		}
		if sizeErr == nil && used+h.dl.reserved[ws]+size > MaxDownloadTotalBytes {
			qerr := fmt.Errorf("Agent 下载目录已满（每个 workspace 上限 1 GiB，%d 天后自动清理）", int(DownloadKeep.Hours()/24))
			h.finishDownloadLocked(d, "failed", "", qerr.Error(), 0)
			h.mu.Unlock()
			h.flushDownloads()
			writeFault(w, &Fault{Message: qerr.Error(), Code: "too_large", Status: http.StatusInsufficientStorage, Exit: 1})
			return
		}
		if sizeErr != nil {
			h.finishDownloadLocked(d, "failed", "", "读取下载目录失败", 0)
			h.mu.Unlock()
			h.flushDownloads()
			writeFault(w, failed("读取 Agent 下载目录失败：%v", sizeErr))
			return
		}
		h.dl.reserved[ws] += size
		if h.dl.inFlight == nil {
			h.dl.inFlight = map[string]int{}
		}
		h.dl.inFlight[ws]++
		d.uploading = true
		d.Received, d.Total = size, size
		h.mu.Unlock()
		break
	}
	h.flushDownloads()

	path, err := storeDownload(filepath.Join(dir, tab), name, r.Body, size, func() error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.host != hs {
			return fault(409, "control_revoked", "本地浏览器连接已变化，下载已丢弃")
		}
		if !h.grantStillValidLocked(hs, grantToken, ws) {
			return fault(403, "control_required", "授权已撤销或已切换 workspace，下载已丢弃")
		}
		if d.State != "downloading" {
			return fault(409, "cancelled", "这个下载已经结束："+d.Error)
		}
		return nil
	})
	var orphanPath string
	h.mu.Lock()
	h.dl.reserved[ws] -= size
	if h.dl.inFlight != nil {
		h.dl.inFlight[ws]--
		if h.dl.inFlight[ws] <= 0 {
			delete(h.dl.inFlight, ws)
		}
	}
	d.uploading = false
	h.bumpDownloadGenLocked(ws)
	if err == nil {
		switch {
		case h.host != hs:
			err = fault(409, "control_revoked", "本地浏览器连接已变化，下载已丢弃")
		case !h.grantStillValidLocked(hs, grantToken, ws):
			err = fault(403, "control_required", "授权已撤销或已切换 workspace，下载已丢弃")
		case d.State != "downloading":
			err = fault(409, "cancelled", "这个下载已经结束："+d.Error)
		}
		if err != nil {
			orphanPath = path
		}
	}
	if d.State == "downloading" {
		if err != nil {
			h.finishDownloadLocked(d, "failed", "", downloadReason(err), 0)
		} else {
			h.finishDownloadLocked(d, "completed", path, "", size)
		}
	}
	out := *d
	h.mu.Unlock()
	if orphanPath != "" {
		_ = os.Remove(orphanPath)
	}
	h.flushDownloads()
	if err != nil {
		writeFault(w, err)
		return
	}
	h.publishEvent(ws, map[string]any{"type": "download", "tab": tab, "id": id, "name": out.Name, "state": "completed",
		"receivedBytes": size, "totalBytes": size, "agent": true, "path": path})
	jsonResponse(w, 200, map[string]any{"seq": out.Seq, "name": out.Name, "path": path, "size": size})
}

func downloadReason(err error) string {
	var f *Fault
	if errors.As(err, &f) {
		return f.Message
	}
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return "远程磁盘空间不足"
	}
	return "保存失败：" + err.Error()
}

// storeDownload streams exactly size bytes into a private temp file in dir,
// asks keep whether the file is still wanted, then links it under name
// ("name (1).ext"… on a clash, never replacing a file).
func storeDownload(dir, name string, body io.Reader, size int64, keep func() error) (string, error) {
	parent := filepath.Dir(dir)
	for _, d := range []string{filepath.Dir(filepath.Dir(parent)), filepath.Dir(parent), parent, dir} {
		if err := paths.PrivateDir(d); err != nil {
			return "", err
		}
	}
	var f *os.File
	var tmp string
	for i := 0; ; i++ {
		tmp = filepath.Join(dir, ".part-"+opaque())
		var err error
		f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) || i == 3 {
			return "", err
		}
	}
	defer os.Remove(tmp)
	n, err := io.Copy(f, io.LimitReader(body, size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fault(400, "usage", fmt.Sprintf("下载内容长度不符（声明 %d 字节，收到 %d 字节）", size, n))
	}
	if err := keep(); err != nil {
		return "", err
	}
	stem, ext := name, filepath.Ext(name)
	if ext == name || len(ext) > 16 {
		ext = ""
	}
	stem = strings.TrimSuffix(name, ext)
	for i := 0; i < 1000; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		path := filepath.Join(dir, candidate)
		err := os.Link(tmp, path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fault(409, "failed", "同名下载太多："+name)
}

// treeSize sums the regular files below dir (0 when it does not exist).
func treeSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.Type().IsRegular() {
			info, err := e.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// sweepDownloadsAndSize removes expired Agent downloads across all workspaces
// and sums the remaining regular file sizes under targetDir in a single walk.
// If walking the shared root aborts (for instance due to another workspace's
// permission error), it falls back to treeSize(targetDir).
func (h *Hub) sweepDownloadsAndSize(targetDir string) (int64, error) {
	targetDir = filepath.Clean(targetDir)
	targetPrefix := targetDir + string(filepath.Separator)
	root, err := paths.BrowserDownloadsRoot()
	if err != nil {
		log.Printf("browser: 清理 Agent 下载失败：%v", err)
		return treeSize(targetDir)
	}
	cutoff := h.now().Add(-DownloadKeep)
	var total int64
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.ModTime().Before(cutoff) {
			if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				return rerr
			}
			return nil
		}
		if strings.HasPrefix(p, targetPrefix) {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		log.Printf("browser: 清理 Agent 下载失败：%v", err)
		return treeSize(targetDir)
	}
	return total, nil
}

// SweepDownloads removes Agent downloads older than DownloadKeep (by
// modification time). Directories stay: a download being stored may have
// just created its own. Settings › 数据与隐私 runs it on request.
func (h *Hub) SweepDownloads() error {
	root, err := paths.BrowserDownloadsRoot()
	if err != nil {
		return err
	}
	cutoff := h.now().Add(-DownloadKeep)
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !e.Type().IsRegular() {
			return nil
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				return rerr
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("browser: 清理 Agent 下载失败：%v", err)
	}
	return err
}

// A deleted workspace's Agent downloads move into its backup directory
// (FT15-01, D68) and back on restore; the records stay in memory only, as
// across a restart.
const backupDownloads = "downloads"

func (h *Hub) Kind() string { return "downloads" }

// Summary counts ws's downloaded files and their size.
func (h *Hub) Summary(_ context.Context, ws string) (wsdata.Summary, error) {
	dir, err := paths.BrowserDownloads(ws)
	if err != nil {
		return wsdata.Summary{}, err
	}
	sum := wsdata.Summary{Keys: []string{}}
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.Type().IsRegular() {
			info, err := e.Info()
			if err != nil {
				return err
			}
			sum.Count++
			sum.Bytes += info.Size()
			sum.Keys = append(sum.Keys, strings.TrimPrefix(p, dir))
		}
		return nil
	})
	return sum, err
}

// BackupData moves ws's download directory to dir/downloads and drops its
// records. A download still being written refuses: its file would land in
// a directory that no longer exists.
func (h *Hub) BackupData(ws, dir, _ string) error {
	src, err := paths.BrowserDownloads(ws)
	if err != nil {
		return err
	}
	h.mu.Lock()
	if h.dl.reserved[ws] > 0 || h.dl.inFlight[ws] > 0 {
		h.mu.Unlock()
		return errors.New("还有 Agent 下载没有完成，等它完成后再删除")
	}
	if err := os.Rename(src, filepath.Join(dir, backupDownloads)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		h.mu.Unlock()
		return err
	}
	for _, d := range h.dl.list[ws] {
		delete(h.dl.byKey, d.key)
	}
	delete(h.dl.list, ws)
	h.bumpDownloadGenLocked(ws)
	h.dl.dirtySeq++
	h.changedDownloadsLocked()
	h.mu.Unlock()
	h.flushDownloads()
	return nil
}

// RestoreData moves a backup's downloads back; it refuses when ws already
// has a download directory.
func (h *Hub) RestoreData(ws, dir string) error {
	dst, err := paths.BrowserDownloads(ws)
	if err != nil {
		return err
	}
	src := filepath.Join(dir, backupDownloads)
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("工作区已有 Agent 下载目录：%s", dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	h.mu.Lock()
	h.bumpDownloadGenLocked(ws)
	h.mu.Unlock()
	return nil
}

// PurgeData has nothing outside the backup directory to delete.
func (h *Hub) PurgeData(string, string) error { return nil }

// downloadMark is the newest record of ws before a write command.
func (h *Hub) downloadMark(ws string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dl.seq[ws]
}

// downloadsAfter lists the downloads tab started after mark (the write
// result's hint).
func (h *Hub) downloadsAfter(ws, tab string, mark int64) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, d := range h.dl.list[ws] {
		if d.Seq > mark && d.Tab == tab {
			out = append(out, map[string]any{"seq": d.Seq, "name": d.Name, "state": d.State})
		}
	}
	return out
}

// listDownloads is `downloads [--wait s] [--since N]` (server-local, no host
// or grant needed: the files are already on this machine). --wait returns
// once a download newer than --since exists and none of those is still
// downloading, or after s seconds.
func (h *Hub) listDownloads(ctx context.Context, ws, tab string, a map[string]any) (any, error) {
	h.SweepDownloads()
	since, _ := a["since"].(float64)
	wait, _ := a["wait"].(float64)
	var timer <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(time.Duration(wait * float64(time.Second)))
		defer t.Stop()
		timer = t.C
	}
	timedOut := false
	for {
		h.mu.Lock()
		list := []Download{}
		pending := 0
		for _, d := range h.dl.list[ws] {
			if d.Seq > int64(since) && (tab == "" || d.Tab == tab) {
				list = append(list, *d)
				if d.State == "downloading" {
					pending++
				}
			}
		}
		last := h.dl.seq[ws]
		changed := h.dl.changed
		h.mu.Unlock()
		settled := len(list) > 0 && pending == 0
		if wait <= 0 || settled || timedOut {
			out := map[string]any{"downloads": list, "last": last, "pending": pending}
			if wait > 0 && !settled {
				out["timedOut"] = true
				out["waited"] = wait
			}
			return out, nil
		}
		select {
		case <-changed:
		case <-timer:
			timedOut = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
