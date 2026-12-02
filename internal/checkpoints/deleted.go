package checkpoints

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/statefile"
	"loom/internal/wsdata"
)

// A deleted workspace's checkpoints are backed up, not deleted (FT15-01,
// D68): its refs move from refs/argo/checkpoints/<ws>/ to
// refs/argo/deleted/<backup>/ in the same repository (one ref transaction
// per repository, so the objects stay where they are and nothing is
// copied), and its metadata file moves into the backup directory. Restoring
// moves both back; purging an old backup deletes the moved refs.

const backupManifestName = "checkpoints.json"

func backupRefPrefix(name string) string { return "refs/argo/deleted/" + name + "/" }

type backupManifest struct {
	Version int        `json:"version"`
	Refs    []movedRef `json:"refs"`
	// State is set when the workspace had a metadata file (moved to
	// checkpoint-state.json in the backup directory).
	State bool `json:"state"`
}

type movedRef struct {
	Dir    string `json:"dir"` // where the refs are changed (refDir)
	Ref    string `json:"ref"`
	Backup string `json:"backup"`
	Commit string `json:"commit"`
}

const backupStateName = "checkpoint-state.json"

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

// moveRefs applies one ref transaction per repository; on a failure the
// repositories already moved are moved back.
func (s *Service) moveRefs(moves []movedRef, back bool) error {
	byDir := map[string][]movedRef{}
	var dirs []string
	for _, m := range moves {
		if _, ok := byDir[m.Dir]; !ok {
			dirs = append(dirs, m.Dir)
		}
		byDir[m.Dir] = append(byDir[m.Dir], m)
	}
	for i, dir := range dirs {
		var in strings.Builder
		for _, m := range byDir[dir] {
			from, to := m.Ref, m.Backup
			if back {
				from, to = to, from
			}
			fmt.Fprintf(&in, "create %s %s\ndelete %s %s\n", to, m.Commit, from, m.Commit)
		}
		if _, err := s.gitAt(context.Background(), dir, nil, []byte(in.String()), "update-ref", "--stdin"); err != nil {
			var undo []movedRef
			for _, d := range dirs[:i] {
				undo = append(undo, byDir[d]...)
			}
			if uerr := s.moveRefs(undo, !back); uerr != nil {
				return fmt.Errorf("%s：%v；撤回已移动的引用也失败：%v", dir, err, uerr)
			}
			return fmt.Errorf("%s：%v", dir, err)
		}
	}
	return nil
}

// BackupData moves ws's checkpoint refs and metadata into backup name /
// directory dir. Repositories that are gone are skipped (their refs went
// with them). On an error nothing has moved.
func (s *Service) BackupData(wsID, dir, name string) error {
	unlock := s.lock(wsID)
	defer unlock()
	st, err := s.readState(wsID)
	if err != nil {
		return err
	}
	man := backupManifest{Version: 1, Refs: []movedRef{}}
	seen := map[string]bool{}
	for _, r := range latestRepos(st, nil) {
		rd := refDir(r)
		if rd == "" || seen[rd] {
			continue
		}
		seen[rd] = true
		out, err := s.refGit(context.Background(), rd, "for-each-ref", "--format=%(objectname) %(refname)", refPrefix(wsID))
		if err != nil {
			return fmt.Errorf("%s：%v", r.Name, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			commit, ref, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			man.Refs = append(man.Refs, movedRef{Dir: rd, Ref: ref, Backup: backupRefPrefix(name) + strings.TrimPrefix(ref, refPrefix(wsID)), Commit: commit})
		}
	}
	path, err := s.statePath(wsID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		man.State = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.moveRefs(man.Refs, false); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(man, "", "  ")
	err = statefile.WriteAtomic(filepath.Join(dir, backupManifestName), append(b, '\n'))
	if err == nil && man.State {
		err = os.Rename(path, filepath.Join(dir, backupStateName))
	}
	if err != nil {
		os.Remove(filepath.Join(dir, backupManifestName))
		if uerr := s.moveRefs(man.Refs, true); uerr != nil {
			return fmt.Errorf("%v；撤回已移动的引用也失败：%v", err, uerr)
		}
		return err
	}
	s.forgetRuntime(wsID)
	return nil
}

func readBackupManifest(dir string) (backupManifest, error) {
	var man backupManifest
	b, err := os.ReadFile(filepath.Join(dir, backupManifestName))
	if errors.Is(err, os.ErrNotExist) {
		return backupManifest{Version: 1}, nil // nothing was backed up
	}
	if err != nil {
		return man, err
	}
	if err := json.Unmarshal(b, &man); err != nil {
		return man, err
	}
	if man.Version != 1 {
		return man, fmt.Errorf("检查点备份版本 %d 不受支持", man.Version)
	}
	return man, nil
}

// present drops the moves of repositories that no longer exist.
func present(moves []movedRef) []movedRef {
	seen := map[string]bool{}
	var out []movedRef
	for _, m := range moves {
		ok, cached := seen[m.Dir]
		if !cached {
			_, err := os.Stat(m.Dir)
			ok = err == nil
			seen[m.Dir] = ok
		}
		if ok {
			out = append(out, m)
		}
	}
	return out
}

// RestoreData moves a backup's refs and metadata back to ws. It refuses
// when ws already has checkpoint metadata; on an error nothing has moved.
// A backup without a manifest moved nothing (no checkpoints, or a deletion
// stopped before reaching them): what ws has is still in place.
func (s *Service) RestoreData(wsID, dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, backupManifestName)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	man, err := readBackupManifest(dir)
	if err != nil {
		return err
	}
	unlock := s.lock(wsID)
	defer unlock()
	path, err := s.statePath(wsID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w：工作区已有检查点记录", ErrInvalid)
	}
	moves := present(man.Refs)
	if err := s.moveRefs(moves, true); err != nil {
		return err
	}
	if man.State {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err == nil {
			err = os.Rename(filepath.Join(dir, backupStateName), path)
		}
		if err != nil {
			if uerr := s.moveRefs(moves, false); uerr != nil {
				return fmt.Errorf("%v；撤回已恢复的引用也失败：%v", err, uerr)
			}
			return err
		}
	}
	return os.Remove(filepath.Join(dir, backupManifestName))
}

// PurgeData deletes the refs a backup moved; repositories that are gone are
// skipped.
func (s *Service) PurgeData(_ string, dir string) error {
	man, err := readBackupManifest(dir)
	if err != nil {
		return err
	}
	byDir := map[string][]string{}
	var dirs []string
	for _, m := range present(man.Refs) {
		if _, ok := byDir[m.Dir]; !ok {
			dirs = append(dirs, m.Dir)
		}
		byDir[m.Dir] = append(byDir[m.Dir], m.Backup)
	}
	var errs []error
	for _, d := range dirs {
		for _, de := range s.deleteRefs(context.Background(), d, byDir[d]) {
			errs = append(errs, de.err)
		}
	}
	return errors.Join(errs...)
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
