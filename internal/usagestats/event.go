// Package usagestats aggregates the token accounting already present in the
// native Claude Code and Codex transcripts on this machine. It reads only the
// user's own transcript files, keeps an incremental aggregate index in Argo's
// private state directory, and never calls a model or a remote service.
package usagestats

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"strconv"
	"time"
	"unicode/utf8"

	"loom/internal/agent/providers"
)

const (
	// cacheVersion invalidates an index written by an incompatible scanner.
	// Codex aggregates through v11 can miss calls and lose corrections
	// after a replay, and v12 stored only a 4 KiB head hash instead of a
	// tail-anchored checkpoint. The Claude entries in v7 and later remain valid.
	cacheVersion = 13
	// headBytes bounds the prefix hash used to detect a replaced transcript
	// without hashing a growing file on every scan.
	headBytes = 4096
	// historyDays is both the API maximum and the cache retention window:
	// today plus the previous 30 local calendar days.
	historyDays = 31
	// HistoryDays is historyDays for Settings › 数据与隐私.
	HistoryDays = historyDays
	// cacheWriteInterval bounds how often a dirty cache is serialized.
	cacheWriteInterval = 5 * time.Minute
	// idRecordSize is one (day uint32, hash uint64) message identity.
	idRecordSize = 12
)

// aggregate is one file's contribution for a local day, model and cwd. CWD is
// kept unresolved so a later Project change does not require rereading the
// transcript; the API resolves it to a Project (or 其他) when it aggregates.
type aggregate struct {
	Day        uint32
	Model      string
	CWD        string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	Requests   int64
}

// MarshalJSON uses a fixed array instead of field names: the cache can hold
// tens of thousands of buckets and a per-bucket object key would multiply its
// size.
func (a aggregate) MarshalJSON() ([]byte, error) {
	return appendAggregate(make([]byte, 0, 64+len(a.Model)+len(a.CWD)), a), nil
}

func (a *aggregate) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	fields := [...]any{&a.Day, &a.Model, &a.CWD, &a.Input, &a.Output, &a.CacheRead, &a.CacheWrite, &a.Requests}
	if len(raw) != len(fields) {
		return errInvalidAggregate
	}
	for i, field := range fields {
		if string(raw[i]) == "null" || json.Unmarshal(raw[i], field) != nil {
			return errInvalidAggregate
		}
	}
	return nil
}

type aggregateError string

func (e aggregateError) Error() string { return string(e) }

const errInvalidAggregate = aggregateError("invalid usage aggregate")

// fileID is a message or upstream error in the retention window. Day is
// the local calendar day so ids can be dropped with the same window as the
// aggregates.
type fileID struct {
	Day  uint32
	Hash uint64
}

// UpstreamError is one cached upstream failure. The native error text is never
// stored; session identity comes from the containing file, not from this event.
type UpstreamError struct {
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`
	Model string    `json:"model,omitempty"`
}

// fileState is one transcript's incremental read position and aggregated
// contribution. Buckets and ids are replaced as a unit when a file is
// truncated or rotated.
type fileState struct {
	Path     string // map key, not persisted
	Engine   string
	Home     string // set from the current scan, not persisted
	Label    string
	Identity fileIdentity
	Offset   int64
	Size     int64
	MTime    time.Time
	CTime    int64
	Head     string
	Model    string
	CWD      string
	Buckets  []aggregate
	IDs      []fileID
	// Duplicates are messages skipped because another transcript owns them.
	Duplicates []fileID
	Errors     []UpstreamError
	// Codex carries the last charge even while the next split is pending.
	Codex *providers.CodexTotal
	// Claude is the last keyed message read from this transcript. It carries
	// the counters needed to process split lines after an incremental read.
	Claude *providers.ClaudeMessage
}

type fileStateWire struct {
	Engine     string                   `json:"e"`
	Label      string                   `json:"l,omitempty"`
	Identity   fileIdentity             `json:"fs,omitzero"`
	Offset     int64                    `json:"o,omitempty"`
	Size       int64                    `json:"s,omitempty"`
	MTimeNS    int64                    `json:"t,omitempty"`
	CTimeNS    int64                    `json:"ctm,omitempty"`
	Head       string                   `json:"h,omitempty"`
	Model      string                   `json:"md,omitempty"`
	CWD        string                   `json:"cw,omitempty"`
	Buckets    []aggregate              `json:"b,omitempty"`
	IDs        string                   `json:"ids,omitempty"`
	Duplicates string                   `json:"dup,omitempty"`
	Errors     []UpstreamError          `json:"up,omitempty"`
	Codex      *providers.CodexTotal    `json:"ct,omitempty"`
	Claude     *providers.ClaudeMessage `json:"cl,omitempty"`
}

func (f *fileState) MarshalJSON() ([]byte, error) {
	if f == nil {
		return []byte("null"), nil
	}
	buf, _, err := appendFileState(make([]byte, 0, 256), f, nil)
	return buf, err
}

func (f *fileState) UnmarshalJSON(b []byte) error {
	var w fileStateWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	f.Engine, f.Label, f.Offset, f.Size = w.Engine, w.Label, w.Offset, w.Size
	f.Identity, f.CTime = w.Identity, w.CTimeNS
	if w.MTimeNS != 0 {
		f.MTime = time.Unix(0, w.MTimeNS)
	}
	f.Head, f.Model, f.CWD, f.Buckets = w.Head, w.Model, w.CWD, w.Buckets
	var err error
	if f.IDs, err = decodeIDs(w.IDs); err != nil {
		return err
	}
	if f.Duplicates, err = decodeIDs(w.Duplicates); err != nil {
		return err
	}
	f.Errors = w.Errors
	f.Codex, f.Claude = w.Codex, w.Claude
	return nil
}

type cacheFile struct {
	Version int `json:"version"`
	// TZ is the zone that cut the buckets' days; empty means the host zone.
	TZ    string                `json:"tz,omitempty"`
	Files map[string]*fileState `json:"files"`
}

const hexDigits = "0123456789abcdef"

// invalidUTF8Replacement matches the active Go toolchain's encoding/json
// replacement for invalid UTF-8 bytes ("�" prior to Go 1.26, raw UTF-8
// U+FFFD on newer toolchains).
var invalidUTF8Replacement = func() []byte {
	b, _ := json.Marshal("\xff")
	if len(b) >= 2 {
		return b[1 : len(b)-1]
	}
	return []byte(`�`)
}()

// appendJSONString appends s as a JSON string matching encoding/json escaping.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, invalidUTF8Replacement...)
			i += size
			start = i
			continue
		}
		if r == 0x2028 || r == 0x2029 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[r&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	dst = append(dst, '"')
	return dst
}

func appendJSONTime(dst []byte, t time.Time) ([]byte, error) {
	if y := t.Year(); y < 0 || y >= 10000 {
		b, err := t.MarshalJSON()
		if err != nil {
			return dst, err
		}
		return append(dst, b...), nil
	}
	dst = append(dst, '"')
	dst = t.AppendFormat(dst, time.RFC3339Nano)
	dst = append(dst, '"')
	return dst, nil
}

func appendAggregate(dst []byte, a aggregate) []byte {
	dst = append(dst, '[')
	dst = strconv.AppendUint(dst, uint64(a.Day), 10)
	dst = append(dst, ',')
	dst = appendJSONString(dst, a.Model)
	dst = append(dst, ',')
	dst = appendJSONString(dst, a.CWD)
	dst = append(dst, ',')
	dst = strconv.AppendInt(dst, a.Input, 10)
	dst = append(dst, ',')
	dst = strconv.AppendInt(dst, a.Output, 10)
	dst = append(dst, ',')
	dst = strconv.AppendInt(dst, a.CacheRead, 10)
	dst = append(dst, ',')
	dst = strconv.AppendInt(dst, a.CacheWrite, 10)
	dst = append(dst, ',')
	dst = strconv.AppendInt(dst, a.Requests, 10)
	dst = append(dst, ']')
	return dst
}

func appendFileState(dst []byte, f *fileState, rawIDs []byte) ([]byte, []byte, error) {
	if f == nil {
		return append(dst, "null"...), rawIDs, nil
	}
	dst = append(dst, `{"e":`...)
	dst = appendJSONString(dst, f.Engine)
	if f.Label != "" {
		dst = append(dst, `,"l":`...)
		dst = appendJSONString(dst, f.Label)
	}
	if f.Identity != (fileIdentity{}) {
		dst = append(dst, `,"fs":[`...)
		dst = strconv.AppendUint(dst, f.Identity[0], 10)
		dst = append(dst, ',')
		dst = strconv.AppendUint(dst, f.Identity[1], 10)
		dst = append(dst, ']')
	}
	if f.Offset != 0 {
		dst = append(dst, `,"o":`...)
		dst = strconv.AppendInt(dst, f.Offset, 10)
	}
	if f.Size != 0 {
		dst = append(dst, `,"s":`...)
		dst = strconv.AppendInt(dst, f.Size, 10)
	}
	if ns := f.MTime.UnixNano(); ns != 0 {
		dst = append(dst, `,"t":`...)
		dst = strconv.AppendInt(dst, ns, 10)
	}
	dst = appendCounter(dst, `,"ctm":`, f.CTime)
	if f.Head != "" {
		dst = append(dst, `,"h":`...)
		dst = appendJSONString(dst, f.Head)
	}
	if f.Model != "" {
		dst = append(dst, `,"md":`...)
		dst = appendJSONString(dst, f.Model)
	}
	if f.CWD != "" {
		dst = append(dst, `,"cw":`...)
		dst = appendJSONString(dst, f.CWD)
	}
	if len(f.Buckets) > 0 {
		dst = append(dst, `,"b":[`...)
		for i, b := range f.Buckets {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendAggregate(dst, b)
		}
		dst = append(dst, ']')
	}
	if len(f.IDs) > 0 {
		dst = append(dst, `,"ids":"`...)
		dst, rawIDs = appendFileIDs(dst, rawIDs, f.IDs)
	}
	if len(f.Duplicates) > 0 {
		dst = append(dst, `,"dup":"`...)
		dst, rawIDs = appendFileIDs(dst, rawIDs, f.Duplicates)
	}
	if len(f.Errors) > 0 {
		dst = append(dst, `,"up":[`...)
		var err error
		for i, e := range f.Errors {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, `{"at":`...)
			dst, err = appendJSONTime(dst, e.At)
			if err != nil {
				return dst, rawIDs, err
			}
			dst = append(dst, `,"kind":`...)
			dst = appendJSONString(dst, e.Kind)
			if e.Model != "" {
				dst = append(dst, `,"model":`...)
				dst = appendJSONString(dst, e.Model)
			}
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	if c := f.Codex; c != nil {
		dst = append(dst, `,"ct":{"last":`...)
		var err error
		dst, err = appendCodexCall(dst, &c.CodexCall)
		if err != nil {
			return dst, rawIDs, err
		}
		if c.Charged != nil {
			dst = append(dst, `,"b":`...)
			dst, err = appendCodexCall(dst, c.Charged)
			if err != nil {
				return dst, rawIDs, err
			}
		}
		if c.Pending != nil {
			dst = append(dst, `,"p":`...)
			dst, err = appendCodexCall(dst, c.Pending)
			if err != nil {
				return dst, rawIDs, err
			}
		}
		dst = appendCounter(dst, `,"ord":`, c.LastOrdinal)
		dst = append(dst, '}')
	}
	if c := f.Claude; c != nil {
		dst = append(dst, `,"cl":{"k":`...)
		dst = strconv.AppendUint(dst, c.Hash, 10)
		var err error
		dst, err = appendCharge(dst, c.At, c.Model, c.CWD, c.Input, c.Output, c.CacheRead, c.CacheWrite)
		if err != nil {
			return dst, rawIDs, err
		}
		dst = append(dst, '}')
	}
	dst = append(dst, '}')
	return dst, rawIDs, nil
}

func appendCounter(dst []byte, key string, value int64) []byte {
	if value == 0 {
		return dst
	}
	return strconv.AppendInt(append(dst, key...), value, 10)
}

func appendCodexCall(dst []byte, c *providers.CodexCall) ([]byte, error) {
	dst = append(dst, `{"t":`...)
	dst = strconv.AppendInt(dst, c.Total, 10)
	var err error
	dst, err = appendCharge(dst, c.At, c.Model, c.CWD, c.Input, c.Output, c.CacheRead, c.CacheWrite)
	if err != nil {
		return dst, err
	}
	dst = append(dst, `,"q":`...)
	dst = strconv.AppendUint(dst, uint64(c.Quality), 10)
	dst = appendCounter(dst, `,"pr":`, c.PendingRead)
	dst = appendCounter(dst, `,"pw":`, c.PendingWrite)
	if c.Inferred {
		dst = append(dst, `,"inferred":true`...)
	}
	dst = appendCounter(dst, `,"bt":`, c.BaseTotal)
	dst = appendCounter(dst, `,"bi":`, c.BaseInput)
	dst = appendCounter(dst, `,"br":`, c.BaseRead)
	dst = appendCounter(dst, `,"bw":`, c.BaseWrite)
	dst = appendCounter(dst, `,"ord":`, c.Ordinal)
	if c.ResponseHash != 0 {
		dst = strconv.AppendUint(append(dst, `,"k":`...), c.ResponseHash, 10)
	}
	dst = appendCounter(dst, `,"cr":`, int64(c.ReadSource))
	dst = appendCounter(dst, `,"cw":`, int64(c.WriteSource))
	dst = appendCounter(dst, `,"tr":`, c.ThreadRead)
	dst = appendCounter(dst, `,"tw":`, c.ThreadWrite)
	if c.Gap {
		dst = append(dst, `,"gap":true`...)
	}
	return append(dst, '}'), nil
}

func appendCharge(dst []byte, at time.Time, model, cwd string, input, output, read, write int64) ([]byte, error) {
	dst = append(dst, `,"at":`...)
	dst, err := appendJSONTime(dst, at)
	if err != nil {
		return dst, err
	}
	if model != "" {
		dst = append(dst, `,"m":`...)
		dst = appendJSONString(dst, model)
	}
	if cwd != "" {
		dst = append(dst, `,"c":`...)
		dst = appendJSONString(dst, cwd)
	}
	dst = appendCounter(dst, `,"i":`, input)
	dst = appendCounter(dst, `,"o":`, output)
	dst = appendCounter(dst, `,"r":`, read)
	dst = appendCounter(dst, `,"w":`, write)
	return dst, nil
}

// writeCacheFile streams the usage cache JSON directly through a bufio.Writer
// and reusable byte scratch buffers instead of allocating nested json.Marshal
// buffers for every file and aggregate bucket.
func writeCacheFile(w io.Writer, tz string, files map[string]*fileState) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	buf := make([]byte, 0, 32<<10)
	var rawIDs []byte

	buf = append(buf, `{"version":`...)
	buf = strconv.AppendInt(buf, cacheVersion, 10)
	if tz != "" {
		buf = append(buf, `,"tz":`...)
		buf = appendJSONString(buf, tz)
	}
	buf = append(buf, `,"files":{`...)
	first := true
	var err error
	for path, st := range files {
		if st == nil {
			continue
		}
		if !first {
			buf = append(buf, ',')
		} else {
			first = false
		}
		buf = appendJSONString(buf, path)
		buf = append(buf, ':')
		buf, rawIDs, err = appendFileState(buf, st, rawIDs)
		if err != nil {
			return err
		}
		if len(buf) >= 32<<10 {
			if _, err := bw.Write(buf); err != nil {
				return err
			}
			buf = buf[:0]
		}
	}
	buf = append(buf, '}', '}', '\n')
	if _, err := bw.Write(buf); err != nil {
		return err
	}
	return bw.Flush()
}

func appendFileIDs(dst, raw []byte, ids []fileID) ([]byte, []byte) {
	n := len(ids) * idRecordSize
	if cap(raw) < n {
		raw = make([]byte, n)
	} else {
		raw = raw[:n]
	}
	for i, id := range ids {
		off := i * idRecordSize
		binary.LittleEndian.PutUint32(raw[off:], id.Day)
		binary.LittleEndian.PutUint64(raw[off+4:], id.Hash)
	}
	dst = base64.RawStdEncoding.AppendEncode(dst, raw)
	return append(dst, '"'), raw
}

func decodeIDs(s string) ([]fileID, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil || len(b)%idRecordSize != 0 {
		return nil, aggregateError("invalid usage identities")
	}
	out := make([]fileID, len(b)/idRecordSize)
	for i := range out {
		off := i * idRecordSize
		out[i] = fileID{Day: binary.LittleEndian.Uint32(b[off:]), Hash: binary.LittleEndian.Uint64(b[off+4:])}
	}
	return out, nil
}

// dayNumber maps an instant to its local calendar day as days since the Unix
// epoch. Building the date from local components in UTC avoids DST arithmetic.
func dayNumber(t time.Time, loc *time.Location) uint32 {
	y, m, d := t.In(loc).Date()
	return uint32(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

func dayString(day uint32) string {
	return time.Unix(int64(day)*86400, 0).UTC().Format("2006-01-02")
}
