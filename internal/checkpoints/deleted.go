package checkpoints

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/paths"
	"loom/internal/statefile"
	"loom/internal/wsdata"
)

// ErrBackupPending asks the caller to keep the backup for a restore retry
// when a failed BackupData could not completely undo its own work.
var ErrBackupPending = errors.New("备份尚未完全撤回")

// A deleted workspace's checkpoints are backed up, not deleted (FT15-01,
// D68): its refs move from refs/argo/checkpoints/<ws>/ to
// refs/argo/deleted/<backup>/ in the same repository (one ref transaction
// per repository, so the objects stay where they are and nothing is
// copied), and its metadata file moves into the backup directory. Restoring
// moves both back; purging an old backup deletes the moved refs.

const (
	backupManifestName  = "checkpoints.json"
	purgeManifestName   = "checkpoints-purging.json"
	backupStateName     = "checkpoint-state.json"
	workspaceRecordName = "workspace.json"
)

func backupRefPrefix(name string) string { return "refs/argo/deleted/" + name + "/" }

type backupManifest struct {
	Version   int        `json:"version"`
	Workspace string     `json:"workspace"`
	Name      string     `json:"name"`
	Refs      []movedRef `json:"refs"`
	// State is set when the workspace had a metadata file (moved to
	// checkpoint-state.json in the backup directory).
	State   bool   `json:"state"`
	StateID string `json:"stateId,omitempty"`
}

type movedRef struct {
	Dir    string `json:"dir"` // where the refs are changed (refDir)
	Store  string `json:"store,omitempty"`
	Ref    string `json:"ref"`
	Backup string `json:"backup"`
	Commit string `json:"commit"`
}

func (s *Service) Kind() string { return "checkpoints" }

// Summary counts ws's checkpoint records; Bytes is what their refs alone
// keep alive (the Usage measure), -1 when ctx ends first or a repository
// could not be measured.
func (s *Service) Summary(ctx context.Context, wsID string) (wsdata.Summary, error) {
	unlock := s.lock(wsID)
	st, err := s.readState(wsID)
	unlock()
	if err != nil {
		return wsdata.Summary{}, err
	}
	sum := wsdata.Summary{Count: len(st.Checkpoints), Keys: []string{}}
	for _, cp := range st.Checkpoints {
		sum.Keys = append(sum.Keys, cp.ID)
	}
	if sum.Count == 0 {
		return sum, nil
	}
	u, err := s.usage(ctx, wsID)
	if err != nil {
		if ctx.Err() != nil {
			sum.Bytes = -1
			return sum, nil
		}
		return wsdata.Summary{}, err
	}
	sum.Bytes = u.Bytes
	for _, r := range u.Repos {
		if r.Error != "" {
			sum.Bytes = -1
		}
	}
	if ctx.Err() != nil {
		sum.Bytes = -1
	}
	return sum, nil
}

// A move is atomic within one store. Compensate only stores changed by
// this attempt, including a transaction whose commit reply was lost.
func (s *Service) moveRefs(moves []movedRef, back bool) (func() error, error) {
	byDir := map[string][]movedRef{}
	var dirs []string
	for _, m := range moves {
		if _, ok := byDir[m.Dir]; !ok {
			dirs = append(dirs, m.Dir)
		}
		byDir[m.Dir] = append(byDir[m.Dir], m)
	}
	apply := func(dir string, reverse bool) error {
		id, err := paths.StatID(dir)
		if err != nil || id.String() != byDir[dir][0].Store {
			return fmt.Errorf("%w：仓库目录已改变：%s", ErrUnsafe, dir)
		}
		var in strings.Builder
		for _, m := range byDir[dir] {
			from, to := m.Ref, m.Backup
			if reverse {
				from, to = to, from
			}
			// On purge the live side is empty.
			if to != "" {
				fmt.Fprintf(&in, "create %s\x00%s\x00", to, m.Commit)
			}
			if from != "" {
				fmt.Fprintf(&in, "delete %s\x00%s\x00", from, m.Commit)
			}
		}
		_, err = s.git(context.Background(), dir, nil, []byte(in.String()), "--git-dir="+dir, "update-ref", "--no-deref", "--stdin", "-z")
		return err
	}
	done := 0
	var uncertain error
	undo := func() error {
		err := uncertain
		for _, dir := range dirs[:done] {
			err = errors.Join(err, apply(dir, !back))
		}
		return err
	}
	for _, dir := range dirs {
		if err := apply(dir, back); err != nil {
			source := byDir[dir][0].Ref
			if back {
				source = byDir[dir][0].Backup
			}
			refs, checkErr := s.directRefs(context.Background(), dir, source)
			if checkErr != nil {
				uncertain = checkErr
			} else if refs[source] == "" {
				done++
			}
			return undo, fmt.Errorf("%s：%w", dir, err)
		}
		done++
	}
	return undo, nil
}

// backupRecord observes the enclosing backup directory and workspace.json (if
// present) so a checkpoint operation never crosses into a replacement backup.
type backupRecord struct {
	Version   int `json:"version"`
	Workspace struct {
		ID string `json:"id"`
	} `json:"workspace"`
	dir  os.FileInfo
	file os.FileInfo
}

func readBackupRecord(dir string) (backupRecord, error) {
	var r backupRecord
	var err error
	r.dir, err = os.Lstat(dir)
	if err != nil {
		return r, err
	}
	if !r.dir.IsDir() {
		return r, fmt.Errorf("%w：备份目录无效", ErrInvalid)
	}
	path := filepath.Join(dir, workspaceRecordName)
	r.file, err = os.Lstat(path)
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
		return r, fmt.Errorf("%w：备份版本 %d 不受支持", ErrInvalid, r.Version)
	}
	if _, id, ok := strings.Cut(filepath.Base(dir), "Z-"); !ok || id == "" || id != r.Workspace.ID {
		return r, fmt.Errorf("%w：备份名与工作区 ID 不符", ErrInvalid)
	}
	return r, r.checkCurrent(dir)
}

func (r backupRecord) checkCurrent(dir string) error {
	now, err := os.Lstat(dir)
	if err != nil || !os.SameFile(r.dir, now) || !paths.FileUnchanged(filepath.Join(dir, workspaceRecordName), r.file) {
		return fmt.Errorf("%w：工作区备份已改变", ErrUnsafe)
	}
	return nil
}

// The record and files are observations for one attempt. No owner may
// publish into or clean up a different deletion after talking to Git.
type backupFiles struct {
	dir, live, saved, manifest, purging string
	record                              backupRecord
	files                               map[string]os.FileInfo
}

func (s *Service) backupFiles(wsID, dir string) (backupFiles, error) {
	b := backupFiles{
		dir:      dir,
		saved:    filepath.Join(dir, backupStateName),
		manifest: filepath.Join(dir, backupManifestName),
		purging:  filepath.Join(dir, purgeManifestName),
		files:    map[string]os.FileInfo{},
	}
	var err error
	b.live, err = s.statePath(wsID)
	if err != nil {
		return b, err
	}
	b.record, err = readBackupRecord(dir)
	if err != nil && (b.record.dir == nil || !errors.Is(err, os.ErrNotExist)) {
		return b, err
	}
	if err == nil && b.record.Workspace.ID != wsID {
		return b, fmt.Errorf("%w：备份不属于这个工作区", ErrInvalid)
	}
	for _, p := range []string{b.live, b.saved, b.manifest, b.purging} {
		info, err := os.Lstat(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return b, err
		}
		if info != nil && !info.Mode().IsRegular() {
			return b, fmt.Errorf("%w：检查点记录不是普通文件", ErrInvalid)
		}
		b.files[p] = info
	}
	return b, b.check()
}

func (b backupFiles) check() error {
	if err := b.record.checkCurrent(b.dir); err != nil {
		return err
	}
	for path, before := range b.files {
		if !paths.FileUnchanged(path, before) {
			return fmt.Errorf("%w：检查点记录 %s 已改变", ErrUnsafe, filepath.Base(path))
		}
	}
	return nil
}

func (b backupFiles) move(from, to string) error {
	if err := b.check(); err != nil {
		return err
	}
	if err := paths.RenameNoReplace(from, to); err != nil {
		return err
	}
	b.files[to], b.files[from] = b.files[from], nil
	return nil
}

func readOnlyIndex(path string) (stateFile, error) {
	doc, err := indexKind.LoadReadOnlyRegular(path)
	if err != nil {
		return stateFile{}, err
	}
	var st stateFile
	err = json.Unmarshal(doc.Data, &st)
	return st, err
}

// Collect all stores in the index, including earlier repositories at a
// reused path. Before v2 a crash could move some refs before the manifest
// was written. In that case recover only those already on the backup side.
func (s *Service) collectRefs(m *backupManifest, path string, interrupted bool) error {
	st, err := readOnlyIndex(path)
	if err != nil {
		return err
	}
	live, saved := refPrefix(m.Workspace), backupRefPrefix(m.Name)
	stores, err := s.checkpointStores(m.Workspace, st, saved)
	if err != nil {
		return err
	}
	prefix := live
	if interrupted {
		prefix = saved
	}
	for _, b := range stores {
		for ref, commit := range b.recorded {
			oid := b.refs[ref]
			if interrupted && oid == "" {
				oid = b.refs[saved+strings.TrimPrefix(ref, live)]
			}
			if oid != commit {
				return fmt.Errorf("%w：检查点引用 %s 已改变", ErrUnsafe, ref)
			}
		}
		for name, oid := range b.refs {
			if suffix, ok := strings.CutPrefix(name, prefix); ok {
				m.Refs = append(m.Refs, movedRef{Dir: b.dir, Store: b.id.String(), Ref: live + suffix, Backup: saved + suffix, Commit: oid})
			}
		}
	}
	return nil
}

// Stage the complete plan and metadata before moving any refs. A failed
// compensation leaves the plan available for RestoreData.
func (s *Service) BackupData(wsID, dir, name string) error {
	unlock := s.lock(wsID)
	defer unlock()
	b, err := s.backupFiles(wsID, dir)
	if err != nil {
		return err
	}
	if !validID(name) || b.record.Version != 0 && name != filepath.Base(dir) ||
		b.files[b.manifest] != nil || b.files[b.purging] != nil || b.files[b.saved] != nil {
		return fmt.Errorf("%w：检查点备份已存在或名称无效", ErrInvalid)
	}
	m := backupManifest{Version: 2, Workspace: wsID, Name: name, Refs: []movedRef{}, State: b.files[b.live] != nil}
	if m.State {
		id, err := paths.StatID(b.live)
		if err != nil {
			return err
		}
		m.StateID = id.String()
		if err := s.collectRefs(&m, b.live, false); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.manifest + "." + rand.Text()
	if err := statefile.WriteAtomic(tmp, append(data, '\n')); err != nil {
		return err
	}
	b.files[tmp], err = os.Lstat(tmp)
	if err != nil {
		return err
	}
	if err := b.move(tmp, b.manifest); err != nil {
		if paths.FileUnchanged(tmp, b.files[tmp]) {
			err = errors.Join(err, os.Remove(tmp))
		}
		return err
	}
	if m.State {
		if err := b.move(b.live, b.saved); err != nil {
			if changed := b.check(); changed != nil {
				return errors.Join(ErrBackupPending, err, changed)
			}
			return errors.Join(err, os.Remove(b.manifest))
		}
	}
	undo, err := s.moveRefs(m.Refs, false)
	if err == nil {
		err = b.check()
	}
	if err != nil {
		if uerr := errors.Join(undo(), b.check()); uerr != nil {
			return errors.Join(ErrBackupPending, err, uerr)
		}
		if m.State {
			if uerr := b.move(b.saved, b.live); uerr != nil {
				return errors.Join(ErrBackupPending, err, uerr)
			}
		}
		return errors.Join(err, os.Remove(b.manifest))
	}
	s.forgetRuntime(wsID)
	return nil
}

// Validate both sides across all stores before any transaction. Only a
// marked purge may resume with refs already missing.
func (s *Service) backupMoves(m backupManifest, purge, resuming bool) ([]movedRef, error) {
	live, saved := refPrefix(m.Workspace), backupRefPrefix(m.Name)
	stores := map[string]map[string]string{}
	var pending []movedRef
	for _, move := range m.Refs {
		suffix, ok := strings.CutPrefix(move.Ref, live)
		if !ok || suffix == "" || strings.ContainsRune(suffix, 0) || move.Backup != saved+suffix || !isHexOID(move.Commit) {
			return nil, fmt.Errorf("%w：检查点备份引用无效", ErrInvalid)
		}
		if m.Version == 1 && !isGitDir(move.Dir) {
			move.Dir = refDir(Repo{Path: move.Dir}) // legacy worktree path
		}
		id, err := paths.StatID(move.Dir)
		if err != nil || !filepath.IsAbs(move.Dir) || m.Version != 1 && move.Store != id.String() {
			return nil, fmt.Errorf("%w：仓库目录不可用：%s", ErrUnsafe, move.Dir)
		}
		move.Store = id.String()
		refs, ok := stores[move.Dir]
		if !ok {
			refs, err = s.directRefs(context.Background(), move.Dir, live, saved)
			if err != nil {
				return nil, err
			}
			stores[move.Dir] = refs
		}
		if refs[move.Ref] != "" {
			if !purge && refs[move.Ref] == move.Commit && refs[move.Backup] == "" {
				continue // already restored
			}
			return nil, fmt.Errorf("%w：工作区已有引用 %s", ErrInvalid, move.Ref)
		}
		if purge && resuming && refs[move.Backup] == "" {
			continue
		}
		if refs[move.Backup] != move.Commit {
			return nil, fmt.Errorf("%w：备份引用 %s 已被清理或改变", ErrUnsafe, move.Backup)
		}
		if purge {
			move.Ref = ""
		}
		pending = append(pending, move)
	}
	return pending, nil
}

func (s *Service) RestoreData(wsID, dir string) error {
	return s.applyBackup(wsID, dir, false)
}

func (s *Service) PurgeData(wsID, dir string) error {
	unlockGC := s.rlockGC() // compensation needs the just-unreferenced objects
	defer unlockGC()
	return s.applyBackup(wsID, dir, true)
}

func (s *Service) applyBackup(wsID, dir string, purge bool) error {
	unlock := s.lock(wsID)
	defer unlock()
	b, err := s.backupFiles(wsID, dir)
	if err != nil {
		return err
	}
	var m backupManifest
	manifest := b.manifest
	resuming := b.files[b.purging] != nil
	if resuming {
		manifest = b.purging
	}
	live, saved := b.files[b.live] != nil, b.files[b.saved] != nil
	if b.files[manifest] == nil {
		if saved {
			return fmt.Errorf("%w：缺少检查点备份清单", ErrInvalid)
		}
		if !live || b.record.Version == 0 {
			return nil // deletion stopped before reaching this owner
		}
		if purge {
			return fmt.Errorf("%w：检查点迁移中断，已保留备份", ErrInvalid)
		}
		m.Workspace, m.Name = wsID, filepath.Base(dir)
		if err := s.collectRefs(&m, b.live, true); err != nil {
			return err
		}
	} else {
		data, err := paths.ReadIdentity(manifest)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
		if m.Version == 1 {
			m.Workspace, m.Name = b.record.Workspace.ID, filepath.Base(dir)
		}
		if m.Version != 1 && m.Version != 2 || m.Refs == nil || m.Workspace != wsID || !validID(m.Name) ||
			b.record.Version != 0 && m.Name != filepath.Base(dir) || resuming && b.files[b.manifest] != nil {
			return fmt.Errorf("%w：检查点备份清单无效", ErrInvalid)
		}
		if live && (purge || saved) || m.State != (live || saved) || m.Version == 2 && m.State != (m.StateID != "") {
			return fmt.Errorf("%w：检查点记录与备份清单不符", ErrInvalid)
		}
		if m.StateID != "" {
			path := b.saved
			if live {
				path = b.live // interrupted immediately before or after the metadata move
			}
			if id, err := paths.StatID(path); err != nil || m.StateID != id.String() {
				return fmt.Errorf("%w：检查点记录已改变", ErrUnsafe)
			}
		}
	}
	moves, err := s.backupMoves(m, purge, resuming)
	if err != nil {
		return err
	}
	if err := b.check(); err != nil {
		return err
	}
	if purge != resuming {
		to := b.purging
		if !purge {
			to = b.manifest
		}
		if err := b.move(manifest, to); err != nil {
			return err
		}
	}
	undo, err := s.moveRefs(moves, true)
	if err == nil {
		err = b.check()
	}
	if err == nil && !purge && saved {
		if err = os.MkdirAll(filepath.Dir(b.live), 0700); err == nil {
			err = b.move(b.saved, b.live)
		}
	}
	if err != nil {
		return errors.Join(err, undo())
	}
	if purge || b.files[b.manifest] == nil {
		return nil
	}
	if err := b.check(); err != nil {
		return err
	}
	return os.Remove(b.manifest)
}

// forgetRuntime drops a gone workspace's automatic-checkpoint throttles,
// pending marks and last error.
func (s *Service) forgetRuntime(wsID string) {
	s.autoMu.Lock()
	for key := range s.lastAuto {
		if strings.HasPrefix(key, wsID+"\x00") {
			delete(s.lastAuto, key)
		}
	}
	for key := range s.pending {
		if strings.HasPrefix(key, wsID+"\x00") {
			delete(s.pending, key)
		}
	}
	s.autoMu.Unlock()
	s.mu.Lock()
	if _, ok := s.settings.AutoErrors[wsID]; ok {
		delete(s.settings.AutoErrors, wsID)
		_ = s.saveSettingsLocked()
	}
	s.mu.Unlock()
	s.healthChanged()
}
