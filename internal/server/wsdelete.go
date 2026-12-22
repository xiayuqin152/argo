package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"loom/internal/checkpoints"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/wsdata"
)

// Deleting a workspace (FT15-01). The confirmation shows the plan: the
// terminals still running (deleting ends them, only with close=1) and what
// the features keep under the workspace id. The data is not deleted but
// moved into a backup directory (D68) that 「恢复已删除的工作区」 moves
// back; only the newest keptDeletedWorkspaces backups are kept, older ones
// are purged. A plan token sent with the deletion makes it refuse when the
// plan changed after the user confirmed it.

const keptDeletedWorkspaces = 5

type workspaceChildView struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
}

// planSizeBudget bounds measuring the checkpoints' size for the dialog; a
// slower measurement shows the count without the size.
const planSizeBudget = 1500 * time.Millisecond

type deletePlan struct {
	Terminals []terminalView `json:"terminals"` // still running
	Agents    int            `json:"agents"`    // of them, Agent CLIs
	// Children are detached, never recursively deleted, when the parent goes.
	Children []workspaceChildView `json:"children"`
	// Ended counts the terminals that already exited (BG28-01). Deleting
	// keeps them with their output under the workspace id: a restore shows
	// them again, purging the backup ends them.
	Ended int                       `json:"ended"`
	Data  map[string]wsdata.Summary `json:"data"`
	Keep  int                       `json:"keep"`
	Token string                    `json:"token"`
}

// deletedRecord is workspace.json in a backup directory, pinned to the
// directory and record file observed for one deletion/restore/purge attempt.
type deletedRecord struct {
	Version   int                       `json:"version"`
	Workspace workspace.Workspace       `json:"workspace"`
	Project   string                    `json:"project"`
	Deleted   time.Time                 `json:"deletedAt"`
	Data      map[string]wsdata.Summary `json:"data"`
	dirInfo   os.FileInfo
	fileInfo  os.FileInfo
}

const deletedRecordName = "workspace.json"

func readDeletedRecord(dir string) (deletedRecord, error) {
	var r deletedRecord
	var err error
	r.dirInfo, err = os.Lstat(dir)
	if err != nil {
		return r, err
	}
	if !r.dirInfo.IsDir() {
		return r, errors.New("备份目录无效")
	}
	path := filepath.Join(dir, deletedRecordName)
	r.fileInfo, err = os.Lstat(path)
	if err != nil {
		return r, err
	}
	b, err := paths.ReadIdentity(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	if r.Version != 1 {
		return r, fmt.Errorf("备份版本 %d 不受支持", r.Version)
	}
	if _, id, ok := strings.Cut(filepath.Base(dir), "Z-"); !ok || id == "" || id != r.Workspace.ID {
		return r, errors.New("备份名与工作区 ID 不符")
	}
	return r, r.checkCurrent(dir)
}

func (r deletedRecord) checkCurrent(dir string) error {
	now, err := os.Lstat(dir)
	if err != nil || !os.SameFile(r.dirInfo, now) || !paths.FileUnchanged(filepath.Join(dir, deletedRecordName), r.fileInfo) {
		return fmt.Errorf("%w：工作区备份已改变", workspace.ErrConflict)
	}
	return nil
}

func deletedRoot() (string, error) { return paths.State("deleted-workspaces") }

// wsTerminals lists the Argo-owned terminals of workspace id. External
// terminals started outside Argo are never blocked on or auto-killed when a
// workspace is deleted.
func (s *Server) wsTerminals(id string) ([]ptyd.Info, error) {
	list, err := s.PTY.List()
	if err != nil {
		return nil, err
	}
	var out []ptyd.Info
	for _, info := range list {
		if info.External {
			continue
		}
		if info.WS == id {
			out = append(out, info)
		}
	}
	return out, nil
}

func (s *Server) planDelete(ctx context.Context, id string) (deletePlan, error) {
	terms, err := s.wsTerminals(id)
	if err != nil {
		return deletePlan{}, err
	}
	p := deletePlan{Terminals: []terminalView{}, Children: []workspaceChildView{}, Data: map[string]wsdata.Summary{}, Keep: keptDeletedWorkspaces}
	children, err := s.WS.Children(id)
	if err != nil {
		return deletePlan{}, err
	}
	for _, child := range children {
		p.Children = append(p.Children, workspaceChildView{ID: child.ID, ProjectID: child.ProjectID, Name: child.Name})
	}
	keys := []string{id}
	cache := newSetupSummaryCache()
	wait := time.Now().Add(listLoadWait)
	for _, info := range terms {
		if !info.Alive {
			p.Ended++
			keys = append(keys, "ended:"+info.ID+":"+info.Created.UTC().Format(time.RFC3339Nano))
			continue
		}
		v := s.terminalViewCached(info, cache, wait)
		if v.Agent != nil || v.Unmanaged != nil {
			p.Agents++
		}
		p.Terminals = append(p.Terminals, v)
		keys = append(keys, "terminal:"+info.ID+":"+info.Created.UTC().Format(time.RFC3339Nano))
	}
	ctx, cancel := context.WithTimeout(ctx, planSizeBudget)
	defer cancel()
	for _, o := range s.WorkspaceData {
		sum, err := o.Summary(ctx, id)
		if err != nil {
			return deletePlan{}, fmt.Errorf("读取%s失败：%w", dataLabel(o.Kind()), err)
		}
		p.Data[o.Kind()] = sum
		for _, k := range sum.Keys {
			keys = append(keys, o.Kind()+":"+k)
		}
	}
	for _, child := range p.Children {
		keys = append(keys, "child:"+child.ID+":"+child.ProjectID+":"+child.Name)
	}
	sort.Strings(keys[1:])
	h := sha256.Sum256([]byte(strings.Join(keys, "\x00")))
	p.Token = hex.EncodeToString(h[:12])
	return p, nil
}

func dataLabel(kind string) string {
	switch kind {
	case "checkpoints":
		return "检查点"
	case "downloads":
		return "Agent 下载"
	case "demos":
		return "浏览器演示"
	}
	return kind
}

func (s *Server) deletePlanHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.WS.Get(id); err != nil {
		fail(w, err)
		return
	}
	p, err := s.planDelete(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// closeTerminal kills one terminal the user chose to end and reports a live
// Agent's end the way closing its tab does.
func (s *Server) closeTerminal(info ptyd.Info) error {
	if err := s.PTY.Kill(info.ID); err != nil && !ptyd.NotFound(err) {
		return err
	}
	s.onTerminalRemoved(info.ID)
	s.agentTerminalEnded(info, true)
	if s.OnTerminalClosed != nil {
		s.OnTerminalClosed(info.WS, info.ID)
	}
	return nil
}

// DELETE /api/workspaces/{id}?plan=<token>&close=1
func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	id, q := r.PathValue("id"), r.URL.Query()
	s.wsDeleteMu.Lock()
	defer s.wsDeleteMu.Unlock()
	ws, err := s.WS.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	plan, err := s.planDelete(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	if token := q.Get("plan"); token != "" && token != plan.Token {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "工作区里的内容在确认后有变化，请重新确认", "code": "plan_changed", "plan": plan})
		return
	}
	if len(plan.Terminals) > 0 && q.Get("close") != "1" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("还有 %d 个终端在运行，先关闭它们或选择一并关闭", len(plan.Terminals)), "code": "terminals_running", "plan": plan})
		return
	}
	root, err := deletedRoot()
	if err == nil {
		err = paths.PrivateDir(root)
	}
	if err != nil {
		fail(w, err)
		return
	}
	rec := deletedRecord{Version: 1, Workspace: ws, Deleted: time.Now().UTC(), Data: plan.Data}
	name := rec.Deleted.Format("20060102T150405.000000000Z") + "-" + id
	dir := filepath.Join(root, name)
	if p, err := s.WS.GetProject(ws.ProjectID); err == nil {
		rec.Project = p.Name
	}
	if err := writeDeletedRecord(dir, rec); err != nil {
		fail(w, fmt.Errorf("写备份失败，工作区没有删除：%w", err))
		return
	}
	rec, err = readDeletedRecord(dir)
	if err != nil {
		fail(w, err)
		return
	}
	// The record goes first: a checkpoint waiting for the workspace lock
	// re-reads it and must find it gone, not write into the backed-up state.
	beforeWorkspaceRecordDelete(id)
	if err := rec.checkCurrent(dir); err != nil {
		fail(w, err)
		return
	}
	if err := s.WS.Delete(id); err != nil {
		fail(w, errors.Join(err, removeRestoredRecord(dir, rec)))
		return
	}
	if err := rec.checkCurrent(dir); err != nil {
		fail(w, err)
		return
	}
	for i, o := range s.WorkspaceData {
		err := o.BackupData(id, dir, name)
		if changed := rec.checkCurrent(dir); changed != nil {
			fail(w, errors.Join(err, changed))
			return
		}
		if err != nil {
			if errors.Is(err, checkpoints.ErrBackupPending) {
				i++
			}
			err = fmt.Errorf("备份%s失败：%w", dataLabel(o.Kind()), err)
			if uerr := s.undoBackup(rec, dir, s.WorkspaceData[:i], plan.Children); uerr != nil {
				err = fmt.Errorf("%v；撤回也失败（备份留在 %s）：%v", err, dir, uerr)
			}
			fail(w, err)
			return
		}
	}
	// The layout snapshots are a cache (BG281-01, D68) and the session
	// exports leftover download copies (BG485-01): both are removed rather
	// than backed up once the deletion holds; a failed removal is left to
	// the start-up sweeps (SweepLayouts, SweepExports). A restore starts
	// without them.
	warnings := []string{}
	if err := s.removeLayouts(func(ws string) bool { return ws == id }); err != nil {
		log.Printf("workspace %s: layout snapshots not removed: %v", id, err)
	}
	if err := removeExports(id); err != nil {
		log.Printf("workspace %s: session exports not removed: %v", id, err)
	}
	s.gitCache.forget(ws.Paths()...)
	// The terminals end last, and only those the user confirmed (BG175-03):
	// one started while the deletion ran is not ended but named. Like one
	// that cannot be closed, it keeps the workspace id and a restore shows
	// it again. (After the record is gone no terminal can be created in it.)
	planned := map[string]time.Time{}
	for _, v := range plan.Terminals {
		planned[v.ID] = v.Created
	}
	terms, err := s.wsTerminals(id)
	if err != nil {
		log.Printf("workspace %s: listing its terminals: %v", id, err)
		warnings = append(warnings, "没能列出它的终端（"+err.Error()+"）；恢复这个工作区可以重新看到它们")
	}
	var stuck, unplanned []string
	if err := rec.checkCurrent(dir); err != nil {
		fail(w, err)
		return
	}
	closed := 0
	for _, info := range terms {
		if !info.Alive {
			continue // ended: its output stays for a restore
		}
		if created, ok := planned[info.ID]; !ok || !created.Equal(info.Created) {
			unplanned = append(unplanned, "「"+info.Title+"」")
			continue
		}
		if cerr := s.closeTerminal(info); cerr != nil {
			log.Printf("workspace %s: closing terminal %s: %v", id, info.ID, cerr)
			stuck = append(stuck, "「"+info.Title+"」")
		} else {
			closed++
		}
	}
	if len(stuck) > 0 {
		warnings = append(warnings, "终端 "+strings.Join(stuck, "、")+" 没能关闭；恢复这个工作区可以重新看到它们")
	}
	if len(unplanned) > 0 {
		warnings = append(warnings, "确认之后新开的终端 "+strings.Join(unplanned, "、")+" 没有结束，还在运行；恢复这个工作区可以重新看到它们")
	}
	if err := s.purgeDeleted(root); err != nil {
		log.Printf("deleted workspaces: purge: %v", err)
		warnings = append(warnings, "清理更早的工作区备份失败："+err.Error())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "backup": name, "closed": closed, "warnings": warnings})
}

// HoldDeletedWorkspace guards the checkpoints' startup sweep (C-04) for
// one gone workspace id: a deletion or restore in progress, or a backup
// naming the id (one interrupted before its data moved keeps the
// checkpoints in place), means its checkpoints belong to the backup, so it
// reports false. It never waits: a skipped id is retried at the next start.
// Otherwise deletions and restores wait until release.
func (s *Server) HoldDeletedWorkspace(id string) (release func(), ok bool) {
	if !s.wsDeleteMu.TryLock() {
		return nil, false
	}
	root, err := deletedRoot()
	if err != nil {
		s.wsDeleteMu.Unlock()
		return nil, false
	}
	ents, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.wsDeleteMu.Unlock()
		return nil, false
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), "Z-"+id) {
			s.wsDeleteMu.Unlock()
			return nil, false
		}
	}
	return s.wsDeleteMu.Unlock, true
}

// beforeWorkspaceRecordDelete lets a test open a terminal between the plan
// and the deletion.
var beforeWorkspaceRecordDelete = func(string) {}

// Recheck after the owners finish, using the same list for the decision
// and the cleanup. A new or still-running terminal keeps the whole backup.
func (s *Server) purgeTerminals(dir string, rec deletedRecord, closeEnded bool) error {
	id := rec.Workspace.ID
	if _, err := s.WS.WorkspaceName(id); !errors.Is(err, workspace.ErrNotFound) {
		if err == nil {
			return workspace.ErrConflict
		}
		return err
	}
	terms, err := s.wsTerminals(id)
	if err != nil {
		return err
	}
	for _, info := range terms {
		if info.Alive {
			return errors.New("还有终端在运行，先恢复这个工作区关掉它们")
		}
		if info.Created.After(rec.Deleted) {
			return errors.New("工作区删除后有新终端，已保留备份")
		}
	}
	if err := rec.checkCurrent(dir); err != nil || !closeEnded {
		return err
	}
	for _, info := range terms {
		if err := s.closeTerminal(info); err != nil {
			return err
		}
	}
	return nil
}

// undoBackup restores the owners already backed up and the record. A failed
// deletion also puts back the direct-child links it detached; a user-driven
// restore does not do this, because those children kept their own records.
func (s *Server) undoBackup(rec deletedRecord, dir string, done []wsdata.Owner, children []workspaceChildView) error {
	ws := rec.Workspace
	var errs []error
	for _, o := range done {
		if err := o.RestoreData(ws.ID, dir); err != nil {
			errs = append(errs, err)
		}
		if err := rec.checkCurrent(dir); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	// Do not publish a live workspace with a partially restored backup.
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if _, err := s.WS.Restore(ws); err != nil {
		return err
	}
	for _, child := range children {
		if _, err := s.WS.SetParent(child.ID, ws.ID); err != nil {
			errs = append(errs, fmt.Errorf("恢复子工作区 %s 的父级：%w", child.Name, err))
		}
	}
	return errors.Join(append(errs, removeRestoredRecord(dir, rec))...)
}

func writeDeletedRecord(dir string, rec deletedRecord) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, deletedRecordName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		_ = os.Remove(dir)
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
		_ = os.Remove(dir)
		return err
	}
	return nil
}

// A restored directory should contain only workspace.json. A leftover
// prefix or a live workspace never authorizes discarding other data.
func removeRestoredRecord(dir string, rec deletedRecord) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 1 || entries[0].Name() != deletedRecordName {
		return errors.New("备份中仍有未恢复的数据")
	}
	if err := rec.checkCurrent(dir); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, deletedRecordName)); err != nil {
		return err
	}
	return os.Remove(dir)
}

type deletedView struct {
	Name    string                    `json:"name"`
	ID      string                    `json:"id"`
	WS      string                    `json:"workspace"`
	Project string                    `json:"project"`
	Deleted time.Time                 `json:"deletedAt"`
	Data    map[string]wsdata.Summary `json:"data"`
	// Error is why the backup cannot be read (broken, or written by a newer
	// loomd); such a backup is listed with its Path, never purged and not
	// counted among the kept ones (BG175-01, D68).
	Error string `json:"error,omitempty"`
	Path  string `json:"path,omitempty"`
	// A restored record can also outlive a later deletion of the same ID.
	Restored bool `json:"restored,omitempty"`
	record   deletedRecord
}

// restoredPrefix marks a restored backup's directory before it is removed,
// so a removal that fails leaves nothing listed (BG175-02).
const restoredPrefix = ".restored-"

// listDeleted reads the backups, newest first.
func listDeleted(root string) ([]deletedView, error) {
	ents, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return []deletedView{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []deletedView{}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") || !e.IsDir() && !strings.Contains(e.Name(), "Z-") {
			continue
		}
		v := deletedView{Name: e.Name()}
		rec, err := readDeletedRecord(filepath.Join(root, e.Name()))
		if err != nil {
			v.Error, v.Path = err.Error(), filepath.Join(root, e.Name())
		} else {
			v.record = rec
			v.ID, v.WS, v.Project, v.Deleted, v.Data = rec.Workspace.ID, rec.Workspace.Name, rec.Project, rec.Deleted, rec.Data
		}
		out = append(out, v)
	}
	// Names start with the UTC deletion time.
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

// purgeDeleted deletes the backups beyond the newest keptDeletedWorkspaces.
// A backup that fails to purge stays for the next deletion to retry.
func (s *Server) purgeDeleted(root string) error {
	list, err := s.deletedBackups(root)
	if err != nil {
		return err
	}
	var errs []error
	// Directories of restored backups whose removal failed earlier.
	if ents, err := os.ReadDir(root); err == nil {
		for _, e := range ents {
			if e.IsDir() && strings.HasPrefix(e.Name(), restoredPrefix) {
				dir := filepath.Join(root, e.Name())
				rec, err := readDeletedRecord(dir)
				if err == nil {
					err = removeRestoredRecord(dir, rec)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("%s：%w", e.Name(), err))
				}
			}
		}
	}
	kept := 0
	for _, v := range list {
		dir := filepath.Join(root, v.Name)
		switch {
		case v.Error != "":
			continue // unreadable: never purged, not counted (BG175-01)
		case v.Restored:
			if err := removeRestoredRecord(dir, v.record); err != nil {
				errs = append(errs, fmt.Errorf("%s：%w", v.Name, err))
			}
			continue
		}
		if kept++; kept <= keptDeletedWorkspaces {
			continue
		}
		if err := s.purgeBackup(dir, v); err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", v.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) purgeBackup(dir string, v deletedView) error {
	if err := s.purgeTerminals(dir, v.record, false); err != nil {
		return err
	}
	for _, o := range s.WorkspaceData {
		if err := o.PurgeData(v.ID, dir); err != nil {
			return fmt.Errorf("%s：%w", dataLabel(o.Kind()), err)
		}
		if err := v.record.checkCurrent(dir); err != nil {
			return err
		}
	}
	// Keep the exited terminals' output when owner cleanup failed.
	if err := s.purgeTerminals(dir, v.record, true); err != nil {
		return err
	}
	if err := v.record.checkCurrent(dir); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// Only the newest deletion of a missing workspace can own its terminals
// and data. An unreadable newer record still reserves the ID in its name.
func (s *Server) deletedBackups(root string) ([]deletedView, error) {
	list, err := listDeleted(root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{} // whether the newest record was readable
	for i := range list {
		v := &list[i]
		if v.Error != "" {
			_, id, _ := strings.Cut(v.Name, "Z-")
			seen[id] = false
			continue
		}
		if readable, exists := seen[v.ID]; exists {
			if readable {
				v.Restored = true
			} else {
				v.Error, v.Path = "同一工作区有更新的备份无法读取", filepath.Join(root, v.Name)
			}
			continue
		}
		seen[v.ID] = true
		_, err := s.WS.WorkspaceName(v.ID)
		if err != nil && !errors.Is(err, workspace.ErrNotFound) {
			return nil, err
		}
		v.Restored = err == nil
	}
	return list, nil
}

func (s *Server) listDeletedHandler(w http.ResponseWriter, r *http.Request) {
	root, err := deletedRoot()
	if err != nil {
		fail(w, err)
		return
	}
	list, err := s.deletedBackups(root)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// POST /api/workspaces/deleted/{name}/restore
func (s *Server) restoreDeleted(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	root, err := deletedRoot()
	if err != nil {
		fail(w, err)
		return
	}
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		fail(w, invalid("备份名无效"))
		return
	}
	s.wsDeleteMu.Lock()
	defer s.wsDeleteMu.Unlock()
	list, err := s.deletedBackups(root)
	if err != nil {
		fail(w, err)
		return
	}
	i := slices.IndexFunc(list, func(v deletedView) bool { return v.Name == name })
	if i < 0 {
		writeError(w, http.StatusNotFound, errors.New("备份不存在"))
		return
	}
	v := list[i]
	if v.Error != "" {
		writeError(w, http.StatusConflict, fmt.Errorf("读取备份失败：%s", v.Error))
		return
	}
	if v.Restored {
		writeError(w, http.StatusConflict, errors.New("这份备份已经恢复过"))
		return
	}
	dir, id, rec := filepath.Join(root, name), v.ID, v.record
	redo := func(done []wsdata.Owner) error {
		var errs []error
		for _, o := range done {
			if err := rec.checkCurrent(dir); err != nil {
				return errors.Join(append(errs, err)...)
			}
			if err := o.BackupData(id, dir, name); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	for i, o := range s.WorkspaceData {
		if err := rec.checkCurrent(dir); err != nil {
			fail(w, err)
			return
		}
		if err := o.RestoreData(id, dir); err != nil {
			err = fmt.Errorf("恢复%s失败：%w", dataLabel(o.Kind()), err)
			if uerr := redo(s.WorkspaceData[:i]); uerr != nil {
				err = fmt.Errorf("%v；撤回也失败：%v", err, uerr)
			}
			fail(w, err)
			return
		}
	}
	if err := rec.checkCurrent(dir); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.WS.Restore(rec.Workspace)
	if err != nil {
		if uerr := redo(s.WorkspaceData); uerr != nil {
			err = fmt.Errorf("%v；撤回也失败：%v", err, uerr)
		}
		fail(w, err)
		return
	}
	// Renamed first, so a removal that fails leaves nothing listed; the
	// next purge retries it (BG175-02).
	warnings := []string{}
	gone := filepath.Join(root, restoredPrefix+name)
	if err = rec.checkCurrent(dir); err == nil {
		err = paths.RenameNoReplace(dir, gone)
	}
	if err == nil {
		err = removeRestoredRecord(gone, rec)
	}
	if err != nil {
		log.Printf("deleted workspaces: remove restored backup %s: %v", dir, err)
		warnings = append(warnings, "已恢复，但备份 "+name+" 的目录没能删掉（"+err.Error()+"），之后清理时会再试")
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspace": view(ws), "warnings": warnings})
}
