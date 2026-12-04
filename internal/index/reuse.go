package index

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// stagedPath accepts only the unambiguous stage-0 regular-file records.
// Untracked names (including names containing tabs) are returned unchanged.
func stagedPath(record string) (path, blob string) {
	header, path, ok := strings.Cut(record, "\t")
	fields := strings.Fields(header)
	if !ok || len(fields) != 3 || len(fields[1]) != 40 && len(fields[1]) != 64 {
		return record, ""
	}
	if (fields[0] == "100644" || fields[0] == "100755") && fields[2] == "0" {
		return path, fields[1]
	}
	return path, ""
}

// The index oid describes the staged file. Verify the actual bytes before
// sharing symbols, so unstaged edits, filters and a dirty main stay correct.
func matchesBlob(content []byte, oid string) bool {
	var h hash.Hash
	switch len(oid) {
	case 40:
		h = sha1.New()
	case 64:
		h = sha256.New()
	default:
		return false
	}
	h.Write([]byte("blob " + strconv.Itoa(len(content)) + "\x00"))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil)) == oid
}

func needsSymbolReuse(jobs []syncJob) bool {
	for i := range jobs {
		j := &jobs[i]
		if j.blob != "" && (j.old == nil || j.old.blob != j.blob) {
			return true
		}
	}
	return false
}

func shareSymbols(jobs []syncJob, main *snapshot) {
	if main == nil {
		return
	}
	byBlob := main.ensureBlobIndex()
	if len(byBlob) == 0 {
		return
	}
	for i := range jobs {
		j := &jobs[i]
		if j.blob != "" && (j.old == nil || j.old.blob != j.blob) {
			j.base = byBlob[blobKey{blob: j.blob, lang: LangOf(j.path)}]
		}
	}
}

// mainSnapshot borrows a resident main snapshot, or loads its existing disk
// cache for this refresh only. It never starts or keeps the main index alive.
func (m *Manager) mainSnapshot(root string) *snapshot {
	gitDir := filepath.Join(root, ".git")
	b, err := os.ReadFile(gitDir)
	if err != nil { // a normal checkout's .git is a directory
		return nil
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return nil
	}
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	b, err = os.ReadFile(filepath.Join(dir, "commondir"))
	if err != nil {
		return nil
	}
	common := strings.TrimSpace(string(b))
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil || filepath.Base(common) != ".git" {
		return nil // no primary checkout (e.g. a bare repository)
	}
	main := filepath.Dir(common)
	m.mu.Lock()
	r := m.roots[main]
	m.mu.Unlock()
	if r != nil {
		return r.idx.snap.Load()
	}
	x := newRootIndex(main, m.cfg)
	if loaded, _ := x.load(); loaded {
		return x.snap.Load()
	}
	return nil
}
