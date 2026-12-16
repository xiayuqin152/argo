package statefile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/paths"
)

// Root names the directory a kind's files live under.
type Root string

const (
	ConfigRoot Root = "config" // paths.ConfigDir()
	StateRoot  Root = "state"  // paths.StateDir()
)

// Step upgrades one document from version From to From+1. It is a pure
// function of the bytes: no I/O, no clock. Load sets the version field of the
// result itself, so a step only changes the shape.
type Step struct {
	From int
	Up   func(doc []byte) ([]byte, error)
}

// SameShape advances the version without transforming the document: either
// its first version field or additive fields that need older readers to
// open it read-only. The owner supplies defaults for absent fields.
func SameShape(doc []byte) ([]byte, error) { return doc, nil }

// Kind is one class of persisted user state (D68): where its files are, which
// version this build writes, and the numbered steps that bring an older file
// up to it. Runtime code reads only the current format; older files are
// upgraded once, after a byte-for-byte backup, and written back atomically.
type Kind struct {
	Name  string // unique, e.g. "digest-schedule"
	Class string // restore unit of `loomd state restore <class>`
	Label string // user-facing noun, e.g. 「每日回顾调度状态」
	Root  Root
	Glob  string // relative to Root, e.g. "sessions/*/manifest.json"
	// Current is the version this build writes. Files without a version
	// field (and non-object legacy shapes) are version 0.
	Current int
	Steps   []Step
	// Legacy is the highest version a build without a compatibility
	// declaration (A2 and earlier) reads correctly; the upgrade preflight
	// uses it for such a target.
	Legacy int
	// Cache marks rebuildable data: it is listed in the inventory but never
	// backed up, restored or upgraded (a mismatch is rebuilt by its owner).
	Cache bool
	// InPlace leaves an unreadable file where it is: Load returns an
	// *UnreadableError and the owner shows that one item as broken (an
	// Agent run card), so it comes back as soon as the file is restored.
	InPlace bool
	// Lazy upgrades in memory only, for records another process may be
	// rewriting right now (a running background task): Load never writes,
	// and the owner's next Write (under its own lock) replaces the older
	// file after copying it to <path>.pre-v<current>-<time>.
	Lazy bool
	// EmptyOK makes an empty file a valid document with nothing in it (a
	// config.json the user created empty by hand). Without it an empty file
	// is a lost write. Reading and restoring use the same rule.
	EmptyOK bool
	// Passthrough lets this build write back a newer build's document as
	// that version: the owner keeps every member it does not know (a
	// rollback must not cost the newer build its data). Without it a newer
	// document is read-only.
	Passthrough bool
	// Text declares whether the files hold message text (required).
	Text Text
	// Purge drops a Cache kind that holds UserText: its files and any copy
	// kept in memory; it is rebuilt from its source.
	Purge func() error
}

// UnreadableError is an unreadable file of an InPlace kind.
type UnreadableError struct {
	Kind *Kind
	Path string
	Err  error
	// ReadOnly keeps diagnostic rendering from pinning recovery backups.
	ReadOnly bool
}

func (e *UnreadableError) Error() string {
	rest := ""
	if strings.ContainsAny(e.Kind.Glob, "*?[") {
		rest = "其余记录照常使用，"
	}
	return fmt.Sprintf("%s无法读取：%s（%v）；%s%s", e.Kind.Label, e.Path, e.Err, rest, e.Kind.restoreHintMode(e.Path, e.ReadOnly))
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// Min is the oldest version this build can upgrade.
func (k *Kind) Min() int {
	if len(k.Steps) == 0 {
		return k.Current
	}
	return k.Steps[0].From
}

func (k *Kind) check() error {
	if k.Name == "" || k.Label == "" || k.Current < 0 {
		return fmt.Errorf("statefile: kind %q is incomplete", k.Name)
	}
	if k.Text == textUnset {
		return fmt.Errorf("statefile: kind %s must declare whether it holds message text (Text)", k.Name)
	}
	if k.Cache && k.Text == UserText && k.Purge == nil {
		return fmt.Errorf("statefile: cache kind %s holds message text and needs Purge", k.Name)
	}
	for i, s := range k.Steps {
		if s.Up == nil || (i > 0 && s.From != k.Steps[i-1].From+1) {
			return fmt.Errorf("statefile: kind %s steps are not contiguous", k.Name)
		}
	}
	if n := len(k.Steps); n > 0 && k.Steps[n-1].From != k.Current-1 {
		return fmt.Errorf("statefile: kind %s steps end at %d, current is %d", k.Name, k.Steps[n-1].From+1, k.Current)
	}
	return nil
}

var registry struct {
	mu    sync.Mutex
	kinds map[string]*Kind
}

// Register adds k to the build's inventory (backups, restore, preflight) and
// returns it. It panics on an invalid or duplicate kind: both are build bugs.
func Register(k Kind) *Kind {
	if err := k.check(); err != nil {
		panic(err)
	}
	if !k.Cache && (k.Class == "" || k.Glob == "" || (k.Root != ConfigRoot && k.Root != StateRoot)) {
		panic(fmt.Sprintf("statefile: kind %s needs class, root and glob", k.Name))
	}
	sort.Slice(k.Steps, func(i, j int) bool { return k.Steps[i].From < k.Steps[j].From })
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.kinds == nil {
		registry.kinds = map[string]*Kind{}
	}
	if _, dup := registry.kinds[k.Name]; dup {
		panic("statefile: duplicate kind " + k.Name)
	}
	p := &k
	registry.kinds[k.Name] = p
	return p
}

// Kinds returns the registered kinds sorted by class and name.
func Kinds() []*Kind {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	out := make([]*Kind, 0, len(registry.kinds))
	for _, k := range registry.kinds {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Class != out[j].Class {
			return out[i].Class < out[j].Class
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Doc is a loaded state file at the current version.
type Doc struct {
	// Data is the document at k.Current, or the newer document as found when
	// ReadOnly. nil means there is nothing to load: no file, or a file that
	// was quarantined or cannot be interpreted (see Warning).
	Data []byte
	// From is the version found on disk (0 for an absent file).
	From int
	// ReadOnly is set when the file must not be replaced: it was written by
	// a newer build, is older than this build can upgrade, or its upgrade
	// could not be backed up or written back. Write refuses it as well.
	ReadOnly bool
	Warning  *Warning
}

// ReadOnlyError is a write refused because the file on disk is not at the
// version this build writes.
type ReadOnlyError struct {
	Kind    *Kind
	Path    string
	Version int
}

func (e *ReadOnlyError) Error() string {
	if e.Version > e.Kind.Current {
		return fmt.Sprintf("%s由更新版本的 Argo 写入（%s 的数据版本 %d，本版本是 %d），只读：不会改写它；请升级这台机器上的 Argo", e.Kind.Label, e.Path, e.Version, e.Kind.Current)
	}
	return fmt.Sprintf("%s还没有升级到本版本的格式（%s 的数据版本 %d，本版本是 %d），只读：不会改写它；重启 Argo 会重试升级", e.Kind.Label, e.Path, e.Version, e.Kind.Current)
}

// errCorrupt marks bytes that are not a state document at all.
type errCorrupt struct{ error }

var (
	versionKey = []byte("version")
	nullLit    = []byte("null")
)

// versionOf reads the version field of an object document. A legacy array
// is version 0, as is an object without the field; any other JSON value is
// not a state document.
func versionOf(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, errCorrupt{fmt.Errorf("不是有效的 JSON：unexpected end of JSON input")}
	}
	if !json.Valid(b) {
		var v any
		err := json.Unmarshal(b, &v)
		return 0, errCorrupt{fmt.Errorf("不是有效的 JSON：%v", err)}
	}
	return versionOfValid(b)
}

// versionOfValid reads the version field from already-validated, trimmed JSON
// bytes without allocating an intermediate decode struct or map.
func versionOfValid(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, errCorrupt{fmt.Errorf("不是有效的 JSON：unexpected end of JSON input")}
	}
	switch b[0] {
	case '[':
		return 0, nil // a legacy list
	case '{':
	default:
		return 0, errCorrupt{fmt.Errorf("不是 JSON 对象")}
	}
	raw, ok := scanTopLevelVersion(b)
	if !ok || len(raw) == 0 || bytes.Equal(raw, nullLit) {
		return 0, nil
	}
	v, err := strconv.Atoi(string(raw))
	if err != nil || v < 0 {
		return 0, errCorrupt{fmt.Errorf("version 不是非负整数：%s", raw)}
	}
	return v, nil
}

// scanTopLevelVersion scans a valid JSON object's top-level members and
// returns the raw value slice of the last key folding to "version".
func scanTopLevelVersion(b []byte) ([]byte, bool) {
	i := skipJSONWS(b, 1) // skip opening '{'
	if i >= len(b) || b[i] == '}' {
		return nil, false
	}
	var (
		raw   []byte
		found bool
	)
	for i < len(b) {
		if b[i] != '"' {
			return raw, found
		}
		keyStart := i
		keyEnd, hasEscape := scanJSONString(b, i)
		i = skipJSONWS(b, keyEnd)
		if i >= len(b) || b[i] != ':' {
			return raw, found
		}
		valStart := skipJSONWS(b, i+1)
		valEnd := skipJSONValue(b, valStart)
		if matchVersionKey(b[keyStart:keyEnd], hasEscape) {
			raw = b[valStart:valEnd]
			found = true
		}
		i = skipJSONWS(b, valEnd)
		if i >= len(b) || b[i] == '}' {
			break
		}
		if b[i] != ',' {
			break
		}
		i = skipJSONWS(b, i+1)
	}
	return raw, found
}

func matchVersionKey(quoted []byte, hasEscape bool) bool {
	if len(quoted) < 2 {
		return false
	}
	if !hasEscape {
		return bytes.EqualFold(quoted[1:len(quoted)-1], versionKey)
	}
	var key string
	if err := json.Unmarshal(quoted, &key); err != nil {
		return false
	}
	return strings.EqualFold(key, "version")
}

func skipJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONString(b []byte, i int) (int, bool) {
	hasEscape := false
	i++ // skip opening '"'
	for i < len(b) {
		switch b[i] {
		case '\\':
			hasEscape = true
			i += 2
		case '"':
			return i + 1, hasEscape
		default:
			i++
		}
	}
	return len(b), hasEscape
}

func skipJSONValue(b []byte, i int) int {
	if i >= len(b) {
		return len(b)
	}
	switch b[i] {
	case '"':
		end, _ := scanJSONString(b, i)
		return end
	case '{', '[':
		depth := 1
		i++
		for i < len(b) && depth > 0 {
			switch b[i] {
			case '"':
				i, _ = scanJSONString(b, i)
			case '{', '[':
				depth++
				i++
			case '}', ']':
				depth--
				i++
			default:
				i++
			}
		}
		return i
	default:
		for i < len(b) {
			switch b[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				return i
			}
			i++
		}
		return i
	}
}

// readable reports trimmed bytes that Load accepts as a document of k: the
// rule restore uses to name a copy broken.
func (k *Kind) readable(b []byte) bool {
	if len(b) == 0 {
		return k.EmptyOK
	}
	_, err := versionOf(b)
	return err == nil
}

// withVersion sets the top-level version field of an object document.
func withVersion(b []byte, v int) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return nil, fmt.Errorf("升级结果不是 JSON 对象")
	}
	m["version"] = json.RawMessage(strconv.Itoa(v))
	return json.Marshal(m)
}

// Load reads path, upgrading an older document in place: the original is
// first copied byte for byte to <path>.pre-v<current>-<time>, then the steps
// run in order and the result replaces the file atomically. Unreadable bytes
// are quarantined (renamed, never deleted) and reported; a newer document is
// returned read-only. The only errors are I/O failures that leave nothing
// safe to do, such as an unreadable file or a failed quarantine.
func (k *Kind) Load(path string) (Doc, error) {
	return k.load(path, false)
}

// LoadReadOnly decodes with the same migrations, in memory only. It preserves
// damaged files and returns warnings to the caller without publishing/logging
// them, so scoped observations can decide which diagnostics they may expose.
func (k *Kind) LoadReadOnly(path string) (Doc, error) {
	read := *k
	read.Lazy, read.InPlace = true, true
	return read.load(path, true)
}

func (k *Kind) load(path string, quiet bool) (Doc, error) {
	if err := k.check(); err != nil {
		return Doc{}, err
	}
	b, err := os.ReadFile(path)
	return k.loaded(path, b, err, quiet)
}

// LoadLimit uses the same version/upgrade rules as Load, with a hard byte
// limit for interactive queries. Oversized records remain untouched.
func (k *Kind) LoadLimit(path string, limit int64) (Doc, int64, error) {
	return k.loadLimit(path, limit, false)
}

// LoadReadOnlyLimit combines quiet, in-memory decoding with bounded regular
// file reads. An observation cannot migrate, quarantine or publish warnings.
func (k *Kind) LoadReadOnlyLimit(path string, limit int64) (Doc, int64, error) {
	read := *k
	read.Lazy, read.InPlace = true, true
	return read.loadLimit(path, limit, true)
}

// LoadReadOnlyRegular is a quiet metadata read that rejects links and
// special files without imposing a new size limit on existing records.
func (k *Kind) LoadReadOnlyRegular(path string) (Doc, error) {
	read := *k
	read.Lazy, read.InPlace = true, true
	doc, _, err := read.loadRegular(path, 0, true)
	return doc, err
}

// LoadReadOnlyFile applies LoadReadOnlyLimit to a file already opened and
// checked by the caller. The caller owns f.
func (k *Kind) LoadReadOnlyFile(f *os.File, limit int64) (Doc, error) {
	if limit <= 0 {
		return Doc{}, fmt.Errorf("invalid state read limit")
	}
	read := *k
	read.Lazy, read.InPlace = true, true
	if err := read.check(); err != nil {
		return Doc{}, err
	}
	b, err := readLimited(f, limit)
	return read.loaded(f.Name(), b, err, true)
}

func readLimited(f *os.File, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("记录超过读取上限（%d 字节）", limit)
	}
	return b, err
}

func (k *Kind) loadLimit(path string, limit int64, quiet bool) (Doc, int64, error) {
	if limit <= 0 {
		return Doc{}, 0, fmt.Errorf("invalid state read limit")
	}
	return k.loadRegular(path, limit, quiet)
}

func (k *Kind) loadRegular(path string, limit int64, quiet bool) (Doc, int64, error) {
	if err := k.check(); err != nil {
		return Doc{}, 0, err
	}
	var b []byte
	f, err := paths.OpenRegular(path, os.O_RDONLY, 0)
	if err == nil {
		if limit > 0 {
			b, err = readLimited(f, limit)
		} else {
			b, err = io.ReadAll(f)
		}
		f.Close()
	}
	doc, err := k.loaded(path, b, err, quiet)
	return doc, int64(len(b)), err
}

func (k *Kind) loaded(path string, b []byte, err error, quiet bool) (Doc, error) {
	if errors.Is(err, os.ErrNotExist) {
		return Doc{}, nil
	}
	if err != nil {
		// A file that exists but cannot be read (permissions, I/O) is not
		// moved aside, for any kind; the error names the backup to restore.
		return Doc{}, &UnreadableError{Kind: k, Path: path, Err: err, ReadOnly: quiet}
	}
	orig := b
	b = bytes.TrimSpace(b)
	var v int
	if len(b) == 0 {
		if k.Cache || k.EmptyOK {
			return Doc{}, nil
		}
		// A state file is never written empty: this is a lost write (power
		// loss before the data reached the disk), not "nothing saved".
		err = errCorrupt{fmt.Errorf("文件是空的（%d 字节）", len(orig))}
	} else {
		v, err = versionOf(b)
	}
	if err != nil {
		if k.InPlace {
			return Doc{}, &UnreadableError{Kind: k, Path: path, Err: err, ReadOnly: quiet}
		}
		w, qerr := k.Quarantine(path, err)
		if qerr != nil {
			return Doc{}, qerr
		}
		return Doc{Warning: w}, nil
	}
	doc := Doc{Data: b, From: v}
	switch {
	case v == k.Current:
		return doc, nil
	case v > k.Current && k.Passthrough:
		return doc, nil
	case v > k.Current:
		doc.ReadOnly = true
		doc.Warning = &Warning{Component: k.Name, Reason: "newer-version", Message: fmt.Sprintf("%s由更新版本的 Argo 写入（%s 的数据版本 %d，本版本最高只认 %d），已只读打开、不会改写；请升级这台机器上的 Argo", k.Label, path, v, k.Current)}
		if !quiet {
			doc.Warning = k.report(doc.Warning.Reason, "", doc.Warning.Message)
		}
		return doc, nil
	case v < k.Min():
		warning := &Warning{Component: k.Name, Reason: "too-old", Message: fmt.Sprintf("%s的数据版本 %d 太旧，本版本只能从版本 %d 升级（%s），已只读、原文件未改动；%s", k.Label, v, k.Min(), path, k.restoreHintMode(path, quiet))}
		if !quiet {
			warning = k.report(warning.Reason, "", warning.Message)
		}
		return Doc{From: v, ReadOnly: true, Warning: warning}, nil
	}
	up := b
	for _, s := range k.Steps[v-k.Min():] {
		next, err := s.Up(up)
		if err == nil {
			next, err = withVersion(next, s.From+1)
		}
		if err != nil {
			if k.InPlace {
				return Doc{}, &UnreadableError{Kind: k, Path: path, Err: fmt.Errorf("按版本 %d 的格式升级失败：%v", s.From, err), ReadOnly: quiet}
			}
			// The bytes do not fit the version they claim: set them aside
			// like any unreadable file, so the owner can go on.
			w, qerr := k.Quarantine(path, fmt.Errorf("按版本 %d 的格式升级失败：%v", s.From, err))
			if qerr != nil {
				return Doc{}, qerr
			}
			return Doc{From: v, Warning: w}, nil
		}
		up = next
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, up, "", "  "); err != nil {
		return Doc{}, err
	}
	up = pretty.Bytes()
	if k.Lazy {
		return Doc{Data: up, From: v}, nil
	}
	backup, err := backupCopy(path, orig, fmt.Sprintf(".pre-v%d-", k.Current))
	if err != nil {
		return Doc{Data: up, From: v, ReadOnly: true, Warning: k.report("backup-failed", "", fmt.Sprintf("%s需要从版本 %d 升级到 %d，但升级前备份失败（%v），本次只读运行、原文件未改动（%s）", k.Label, v, k.Current, err, path))}, nil
	}
	if err := WriteAtomic(path, append(up, '\n')); err != nil {
		return Doc{Data: up, From: v, ReadOnly: true, Warning: k.report("write-back-failed", backup, fmt.Sprintf("%s已升级到版本 %d，但写回失败（%v），本次只读运行；原文件未改动，另有备份 %s", k.Label, k.Current, err, backup))}, nil
	}
	log.Printf("statefile: %s 从版本 %d 升级到 %d（%s），原件备份为 %s", k.Label, v, k.Current, path, backup)
	return Doc{Data: up, From: v}, nil
}

// Write replaces path with v at k.Current. It refuses (ReadOnlyError) when
// the file on disk is at another version, so a newer build's data or a
// document whose upgrade did not complete is never overwritten.
func (k *Kind) Write(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return k.writeRaw(path, b, true)
}

// WriteRaw is Write for an already encoded document.
func (k *Kind) WriteRaw(path string, b []byte) error {
	return k.writeRaw(path, b, false)
}

func (k *Kind) writeRaw(path string, b []byte, alreadyValid bool) error {
	trimmed := bytes.TrimSpace(b)
	var (
		got int
		err error
	)
	if alreadyValid {
		got, err = versionOfValid(trimmed)
	} else {
		got, err = versionOf(trimmed)
	}
	list := k.Current == 0 && len(trimmed) > 0 && trimmed[0] == '[' // a version-0 kind may stay a bare list
	if err != nil || (got != k.Current && !(k.Passthrough && got > k.Current)) || (len(trimmed) == 0 || trimmed[0] != '{') && !list {
		return fmt.Errorf("statefile: %s 写入的文档版本是 %d，应为 %d", k.Name, got, k.Current)
	}
	mode, err := k.writableWithMode(path, got)
	if err != nil {
		return err
	}
	return writeAtomicMode(path, append(bytes.TrimRight(b, "\n"), '\n'), mode)
}

// Writable reports whether path may be replaced by this build. Bytes that
// are not a document at all are quarantined first, so nothing is lost.
func (k *Kind) Writable(path string) error {
	_, err := k.writableWithMode(path, k.Current)
	return err
}

// writableWithMode is Writable for a document of version want, returning the
// file mode to preserve on atomic replacement. A Passthrough kind writes a
// newer version only over that same version.
func (k *Kind) writableWithMode(path string, want int) (os.FileMode, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0600, nil
	}
	if err != nil {
		return 0, err
	}
	mode := os.FileMode(0600)
	var cur []byte
	if info, statErr := f.Stat(); statErr == nil {
		mode = info.Mode().Perm()
		cur, err = readFileSized(f, info.Size())
	} else {
		cur, err = io.ReadAll(f)
	}
	f.Close()
	if err != nil {
		return 0, err
	}
	orig := cur
	cur = bytes.TrimSpace(cur)
	if len(cur) == 0 {
		return mode, nil
	}
	v, err := versionOf(cur)
	if err != nil {
		if k.InPlace {
			// The owner replaces a broken item explicitly; keep a copy.
			_, err = backupCopy(path, orig, ".invalid-")
			return mode, err
		}
		_, err = k.Quarantine(path, err)
		return 0600, err
	}
	if k.Lazy && v < k.Current && v >= k.Min() {
		_, err := backupCopy(path, orig, fmt.Sprintf(".pre-v%d-", k.Current))
		return mode, err
	}
	if v != want || want != k.Current && !k.Passthrough {
		return 0, &ReadOnlyError{Kind: k, Path: path, Version: v}
	}
	return mode, nil
}

func readFileSized(f *os.File, size int64) ([]byte, error) {
	var n int
	if size > 0 && size+1 == int64(int(size+1)) {
		n = int(size) + 1
	}
	if n < 512 {
		n = 512
	}
	buf := make([]byte, 0, n)
	for {
		readN, err := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+readN]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return buf, err
		}
		if len(buf) >= cap(buf) {
			d := append(buf[:cap(buf)], 0)
			buf = d[:len(buf)]
		}
	}
}

// SetAside reports whether an unreadable copy of path was quarantined and
// nothing has replaced it since: the owner of a switch that grants or guards
// something keeps its safe value instead of the default for an absent file.
func SetAside(path string) bool {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return !errors.Is(err, os.ErrNotExist) // cannot tell: assume it was
	}
	prefix := filepath.Base(path) + ".invalid-"
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && !strings.HasPrefix(e.Name(), filepath.Base(path)+".invalid-items-") {
			return true
		}
	}
	return false
}

// Quarantine moves an unreadable file aside (bytes unchanged) and reports it.
// The owner then starts that item empty; nothing else is affected.
func (k *Kind) Quarantine(path string, reason error) (*Warning, error) {
	backup, err := Quarantine(path)
	if err != nil {
		return nil, fmt.Errorf("%s无法读取（%v），隔离失败：%w", k.Label, reason, err)
	}
	return k.report(reason.Error(), backup, fmt.Sprintf("%s无法读取（%v），原文件已隔离为 %s，其余数据照常使用；%s", k.Label, reason, backup, k.restoreHint(path))), nil
}

// Reject handles a document the owner cannot accept after Load (failed
// decoding or validation). A read-only document is left untouched (its
// warning already explains why); any other is quarantined.
func (k *Kind) Reject(path string, doc Doc, reason error) (*Warning, error) {
	if doc.ReadOnly {
		return doc.Warning, nil
	}
	return k.Quarantine(path, reason)
}

// QuarantineItems keeps the entries an owner dropped from a list next to the
// file (<path>.invalid-items-<time>-*), so one bad entry never takes the
// others with it and its bytes stay recoverable.
func (k *Kind) QuarantineItems(path string, items []json.RawMessage, reason string) (*Warning, error) {
	b, err := json.MarshalIndent(map[string]any{"kind": k.Name, "reason": reason, "items": items}, "", "  ")
	if err != nil {
		return nil, err
	}
	backup, err := backupCopy(path, b, ".invalid-items-")
	if err != nil {
		return nil, fmt.Errorf("%s中有 %d 项无法读取（%s），隔离失败：%w", k.Label, len(items), reason, err)
	}
	return k.report(reason, backup, fmt.Sprintf("%s中有 %d 项无法读取（%s），已隔离到 %s，其余项照常使用；%s", k.Label, len(items), reason, backup, k.restoreHint(path))), nil
}

// report records a warning. reason is the cause the message embeds (an
// error text) or a short code for the read-only cases.
func (k *Kind) report(reason, backup, msg string) *Warning {
	w := Warning{Component: k.Name, Reason: reason, Backup: backup, Message: msg}
	if Report(w) {
		log.Print(msg)
	}
	return &w
}

// backupCopy writes b to a new, uniquely named 0600 sibling of path.
func backupCopy(path string, b []byte, infix string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+infix+time.Now().UTC().Format("20060102T150405Z")+"-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// WriteAtomic replaces path with b: a private temp file in the same
// directory, fsync, rename, directory fsync. An existing file keeps its
// permission bits; a new one is 0600.
func WriteAtomic(path string, b []byte) error {
	mode := os.FileMode(0600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return writeAtomicMode(path, b, mode)
}

func writeAtomicMode(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := paths.PrivateDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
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
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync() //nolint:errcheck // the rename is done; a directory fsync failure is not a write failure
		d.Close()
	}
	return nil
}

var reported struct {
	mu   sync.Mutex
	list []Warning
}

// Report records a recovery for GET /api/health → warnings[] (the status
// bar's ⚠ entry). Identical reports are kept once; it reports whether w is
// new.
func Report(w Warning) bool {
	reported.mu.Lock()
	defer reported.mu.Unlock()
	for _, x := range reported.list {
		if x == w {
			return false
		}
	}
	reported.list = append(reported.list, w)
	return true
}

// Warnings returns every recovery reported in this process.
func Warnings() []Warning {
	reported.mu.Lock()
	defer reported.mu.Unlock()
	return append([]Warning{}, reported.list...)
}
