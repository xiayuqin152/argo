package index

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// On-disk format (all integers are varints):
//
//	"LOOMIDX\n" version root device inode
//	nStrings  { len bytes }...          string table, index 0 is ""
//	nFiles    { path lang device inode mtime size ctime staged blob readState nSyms { name container kind line col }... }...
//	crc32(IEEE) of everything before, 4 bytes little endian
//
// Strings are referenced by table index. Bump formatVersion on any encoding
// or extractor change so stale caches are rebuilt.
const (
	storeMagic    = "LOOMIDX\n"
	formatVersion = 7
	storeFile     = "index.bin"
)

// cachePath returns <cacheDir>/<sha256(root)[:16]>/index.bin.
func cachePath(cacheDir, root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(cacheDir, hex.EncodeToString(sum[:])[:16], storeFile)
}

// Paths can be reused while an index is idle. Keep the root's physical
// identity with its files, including across a final save and reload.
type directoryID struct{ dev, ino uint64 }

func directoryOf(root string) (directoryID, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(root, &st); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return directoryID{}, nil // a missing root has an empty listing
		}
		return directoryID{}, err
	}
	return directoryID{uint64(st.Dev), uint64(st.Ino)}, nil
}

type strTable struct {
	idx  map[string]uint64
	list []string
}

func (t *strTable) id(s string) uint64 {
	if s == "" {
		return 0
	}
	if i, ok := t.idx[s]; ok {
		return i
	}
	i := uint64(len(t.list))
	t.list = append(t.list, s)
	t.idx[s] = i
	return i
}

func encodeIndexParts(files []*fileData) ([]string, []byte) {
	totalSyms := 0
	for _, f := range files {
		totalSyms += len(f.syms)
	}
	estStrs := max(16, len(files)*2+totalSyms/2)
	list := make([]string, 1, estStrs)
	idx := make(map[string]uint64, estStrs)
	idx[""] = 0
	t := strTable{idx: idx, list: list}
	body := make([]byte, 0, 16+len(files)*40+totalSyms*12)
	body = binary.AppendUvarint(body, uint64(len(files)))
	for _, f := range files {
		body = binary.AppendUvarint(body, t.id(f.path))
		body = binary.AppendUvarint(body, t.id(string(f.lang)))
		body = binary.AppendUvarint(body, f.dev)
		body = binary.AppendUvarint(body, f.ino)
		body = binary.AppendVarint(body, f.mtime)
		body = binary.AppendVarint(body, f.size)
		body = binary.AppendVarint(body, f.ctime)
		body = binary.AppendUvarint(body, t.id(f.staged))
		body = binary.AppendUvarint(body, t.id(f.blob))
		body = append(body, byte(f.read.Load()))
		body = binary.AppendUvarint(body, uint64(len(f.syms)))
		for _, s := range f.syms {
			body = binary.AppendUvarint(body, t.id(s.name))
			body = binary.AppendUvarint(body, t.id(s.container))
			body = append(body, byte(s.kind))
			body = binary.AppendUvarint(body, uint64(s.line))
			body = binary.AppendUvarint(body, uint64(s.col))
		}
	}
	return t.list, body
}

func writeIndexStream(w io.Writer, root string, dir directoryID, files []*fileData) error {
	list, body := encodeIndexParts(files)
	crc := crc32.NewIEEE()
	mw := io.MultiWriter(w, crc)
	var scratch [binary.MaxVarintLen64]byte
	writeUvarint := func(v uint64) error {
		n := binary.PutUvarint(scratch[:], v)
		_, err := mw.Write(scratch[:n])
		return err
	}
	if _, err := mw.Write([]byte(storeMagic)); err != nil {
		return err
	}
	if err := writeUvarint(formatVersion); err != nil {
		return err
	}
	if err := writeUvarint(uint64(len(root))); err != nil {
		return err
	}
	if _, err := io.WriteString(mw, root); err != nil {
		return err
	}
	if err := writeUvarint(dir.dev); err != nil {
		return err
	}
	if err := writeUvarint(dir.ino); err != nil {
		return err
	}
	if err := writeUvarint(uint64(len(list))); err != nil {
		return err
	}
	for _, s := range list {
		if err := writeUvarint(uint64(len(s))); err != nil {
			return err
		}
		if _, err := io.WriteString(mw, s); err != nil {
			return err
		}
	}
	if _, err := mw.Write(body); err != nil {
		return err
	}
	var sumBuf [4]byte
	binary.LittleEndian.PutUint32(sumBuf[:], crc.Sum32())
	_, err := w.Write(sumBuf[:])
	return err
}

var errIncompatible = errors.New("index cache is incompatible")

type decoder struct {
	b   []byte
	err error
}

func (d *decoder) uvarint() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.err = errIncompatible
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) varint() int64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Varint(d.b)
	if n <= 0 {
		d.err = errIncompatible
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) bytes(n uint64) []byte {
	if d.err != nil {
		return nil
	}
	if n > uint64(len(d.b)) {
		d.err = errIncompatible
		return nil
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}

func (d *decoder) byte1() byte {
	v := d.bytes(1)
	if len(v) == 0 {
		return 0
	}
	return v[0]
}

// decodeIndex parses data written by writeIndexStream for root. Any mismatch
// (magic, version, root, checksum, truncation) returns errIncompatible.
func decodeIndex(root string, dir directoryID, maxFileSize int64, data []byte) (map[string]*fileData, error) {
	if len(data) < len(storeMagic)+4 || string(data[:len(storeMagic)]) != storeMagic {
		return nil, errIncompatible
	}
	payload, sum := data[:len(data)-4], binary.LittleEndian.Uint32(data[len(data)-4:])
	if crc32.ChecksumIEEE(payload) != sum {
		return nil, errIncompatible
	}
	d := decoder{b: payload[len(storeMagic):]}
	if d.uvarint() != formatVersion {
		return nil, errIncompatible
	}
	if string(d.bytes(d.uvarint())) != root || d.uvarint() != dir.dev || d.uvarint() != dir.ino || d.err != nil {
		return nil, errIncompatible
	}
	nStr := d.uvarint()
	if d.err != nil || nStr == 0 || nStr > uint64(len(d.b)) {
		return nil, errIncompatible
	}
	// Chunk string storage into bounded slabs instead of one giant 50 MiB string
	// so worktrees sharing a subset of file symbol slices never pin an evicted
	// root's entire string table in memory.
	const strSlabBytes = 256 << 10
	strs := make([]string, nStr)
	var slab strings.Builder
	type pendingSpan struct {
		idx int
		off int
		len int
	}
	var slabSpans []pendingSpan
	flushSlab := func() {
		if len(slabSpans) == 0 {
			return
		}
		s := slab.String()
		for _, sp := range slabSpans {
			strs[sp.idx] = s[sp.off : sp.off+sp.len]
		}
		slab = strings.Builder{}
		slabSpans = slabSpans[:0]
	}
	for i := uint64(0); i < nStr; i++ {
		b := d.bytes(d.uvarint())
		if len(b) == 0 {
			strs[i] = ""
			continue
		}
		if len(b) >= strSlabBytes {
			strs[i] = string(b)
			continue
		}
		if slab.Len()+len(b) > strSlabBytes && slab.Len() > 0 {
			flushSlab()
		}
		if slab.Cap() == 0 {
			slab.Grow(strSlabBytes)
		}
		off := slab.Len()
		slab.Write(b)
		slabSpans = append(slabSpans, pendingSpan{idx: int(i), off: off, len: len(b)})
	}
	if d.err != nil {
		return nil, d.err
	}
	flushSlab()
	str := func() string {
		i := d.uvarint()
		if i >= nStr {
			d.err = errIncompatible
			return ""
		}
		return strs[i]
	}
	nFiles := d.uvarint()
	if nFiles > uint64(len(d.b)) {
		return nil, errIncompatible
	}
	files := make(map[string]*fileData, nFiles)
	for i := uint64(0); i < nFiles && d.err == nil; i++ {
		f := &fileData{path: str(), lang: Lang(str())}
		f.dev, f.ino = d.uvarint(), d.uvarint()
		f.mtime, f.size, f.ctime = d.varint(), d.varint(), d.varint()
		f.staged, f.blob = str(), str()
		state := d.byte1()
		if state > readRecent {
			return nil, errIncompatible
		}
		f.read.Store(uint32(state))
		n := d.uvarint()
		if n > uint64(len(d.b)) {
			return nil, errIncompatible
		}
		if n > 0 {
			f.syms = make([]entry, n)
		}
		for k := range f.syms {
			name, cont := str(), str()
			kind := Kind(d.byte1())
			line, col := d.uvarint(), d.uvarint()
			if kind >= kindCount {
				d.err = errIncompatible
			}
			f.syms[k] = newEntry(name, cont, kind, int(line), int(col))
			f.symBytes += uint64(len(name)+len(cont)) + symbolEstimateBytes
		}
		if (state == readTooLarge) == (f.size > maxFileSize) {
			files[f.path] = f
		}
	}
	if d.err != nil {
		return nil, d.err
	}
	if len(d.b) != 0 {
		return nil, errIncompatible
	}
	return files, nil
}

// load reads the cached index of the root. A missing or incompatible cache
// leaves the index empty and returns false; the caller then builds it.
func (x *rootIndex) load() (bool, error) {
	x.opMu.Lock()
	defer x.opMu.Unlock()
	data, err := os.ReadFile(cachePath(x.cfg.cacheDir, x.root))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dir, err := directoryOf(x.root)
	if err != nil {
		return false, err
	}
	files, err := decodeIndex(x.root, dir, x.cfg.maxFileSize, data)
	if err != nil {
		return false, nil
	}
	x.dir = dir
	x.files = files
	x.dirty, x.promoted = false, false
	x.publish()
	x.mu.Lock()
	if x.state == StateIdle {
		x.state = StateReady
	}
	if info, err := os.Stat(cachePath(x.cfg.cacheDir, x.root)); err == nil {
		x.updated = info.ModTime()
	}
	x.mu.Unlock()
	return true, nil
}

// save writes the index atomically (temp file, fsync, rename) when it has
// unsaved changes. Encoding and disk sync run outside opMu so incremental
// file updates never stall behind index persistence.
func (x *rootIndex) save(final bool) error {
	x.saveMu.Lock()
	defer x.saveMu.Unlock()
	x.opMu.Lock()
	// A same-tick recheck alone needn't rewrite the cache on open. Fold
	// it into the next save, or persist it once when releasing this root.
	if !x.dirty && !(final && x.promoted) {
		x.opMu.Unlock()
		return nil
	}
	snap := x.snap.Load()
	gen := x.dirtyGen
	path := cachePath(x.cfg.cacheDir, x.root)
	root, dir := x.root, x.dir
	x.opMu.Unlock()

	x.recheckRecent(snap)
	if err := writeAtomicStream(path, func(w io.Writer) error {
		return writeIndexStream(w, root, dir, snap.files)
	}); err != nil {
		return fmt.Errorf("save index of %s: %w", root, err)
	}
	x.opMu.Lock()
	if x.dirtyGen == gen {
		x.dirty, x.promoted = false, false
	}
	x.opMu.Unlock()
	return nil
}

func writeAtomicStream(path string, writeFn func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".index-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	bw := bufio.NewWriterSize(f, 128<<10)
	if err := writeFn(bw); err != nil {
		f.Close()
		return err
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".index-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
