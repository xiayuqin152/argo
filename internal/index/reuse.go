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
	p, b := stagedPathBytes([]byte(record))
	return string(p), string(b)
}

func stagedPathBytes(record []byte) (path, blob []byte) {
	tab := -1
	for i, c := range record {
		if c == '\t' {
			tab = i
			break
		}
	}
	if tab < 0 {
		return record, nil
	}
	header, p := record[:tab], record[tab+1:]
	// Parse exactly 3 whitespace-separated fields: <mode> <oid> <stage>
	i := 0
	for i < len(header) && (header[i] == ' ' || header[i] == '\t') {
		i++
	}
	f0Start := i
	for i < len(header) && header[i] != ' ' && header[i] != '\t' {
		i++
	}
	f0 := header[f0Start:i]
	for i < len(header) && (header[i] == ' ' || header[i] == '\t') {
		i++
	}
	f1Start := i
	for i < len(header) && header[i] != ' ' && header[i] != '\t' {
		i++
	}
	f1 := header[f1Start:i]
	for i < len(header) && (header[i] == ' ' || header[i] == '\t') {
		i++
	}
	f2Start := i
	for i < len(header) && header[i] != ' ' && header[i] != '\t' {
		i++
	}
	f2 := header[f2Start:i]
	for i < len(header) && (header[i] == ' ' || header[i] == '\t') {
		i++
	}
	if i != len(header) || len(f0) == 0 || len(f2) == 0 || (len(f1) != 40 && len(f1) != 64) {
		return record, nil
	}
	if (string(f0) == "100644" || string(f0) == "100755") && len(f2) == 1 && f2[0] == '0' {
		return p, f1
	}
	return p, nil
}

// The index oid describes the staged file. Verify the actual bytes before
// sharing symbols, so unstaged edits, filters and a dirty main stay correct.
func matchesBlob(content []byte, oid string) bool {
	return matchesBlobWith(content, oid, nil, nil)
}

func matchesBlobWith(content []byte, oid string, h1, h256 hash.Hash) bool {
	var h hash.Hash
	switch len(oid) {
	case 40:
		if h1 != nil {
			h1.Reset()
			h = h1
		} else {
			h = sha1.New()
		}
	case 64:
		if h256 != nil {
			h256.Reset()
			h = h256
		} else {
			h = sha256.New()
		}
	default:
		return false
	}
	var hdr [32]byte
	n := copy(hdr[:], "blob ")
	hdrSlice := strconv.AppendInt(hdr[:n], int64(len(content)), 10)
	hdrSlice = append(hdrSlice, 0)
	_, _ = h.Write(hdrSlice)
	_, _ = h.Write(content)
	var sumBuf [32]byte
	sum := h.Sum(sumBuf[:0])
	var hexBuf [64]byte
	hex.Encode(hexBuf[:len(sum)*2], sum)
	return string(hexBuf[:len(sum)*2]) == oid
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
