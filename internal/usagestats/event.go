// Package usagestats aggregates the token accounting already present in the
// native Claude Code and Codex transcripts on this machine. It reads only the
// user's own transcript files, keeps an incremental aggregate index in Argo's
// private state directory, and never calls a model or a remote service.
package usagestats

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"time"

	"loom/internal/agent/providers"
)

const (
	// cacheVersion invalidates an index written by an incompatible scanner.
	// Version 5 rebuilds v4's upstream categories with the shared user-error
	// and quota classifier. Native offsets must be discarded too: unchanged
	// and appended files otherwise retain misclassified historical events.
	cacheVersion = 5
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

// Event is one model call's native token accounting. It is used while a line
// is parsed; the cache stores aggregates, not events.
type Event struct {
	At         time.Time
	Model      string
	CWD        string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	Key        string
}

// Total is the sum of the four token counters.
func (e Event) Total() int64 { return e.Input + e.Output + e.CacheRead + e.CacheWrite }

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
	return json.Marshal([]any{a.Day, a.Model, a.CWD, a.Input, a.Output, a.CacheRead, a.CacheWrite, a.Requests})
}

func (a *aggregate) UnmarshalJSON(b []byte) error {
	var v []any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if len(v) != 8 {
		return errInvalidAggregate
	}
	a.Day = uint32(number(v[0]))
	a.Model, _ = v[1].(string)
	a.CWD, _ = v[2].(string)
	a.Input = int64(number(v[3]))
	a.Output = int64(number(v[4]))
	a.CacheRead = int64(number(v[5]))
	a.CacheWrite = int64(number(v[6]))
	a.Requests = int64(number(v[7]))
	return nil
}

type aggregateError string

func (e aggregateError) Error() string { return string(e) }

const errInvalidAggregate = aggregateError("invalid usage aggregate")

func number(v any) float64 {
	f, _ := v.(float64)
	return f
}

// fileID is one Claude message identity inside the retention window. Day is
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
	Key   string    `json:"key,omitempty"`
}

// fileState is one transcript's incremental read position and aggregated
// contribution. Buckets and ids are replaced as a unit when a file is
// truncated or rotated.
type fileState struct {
	Path    string // map key, not persisted
	Engine  string
	Home    string // set from the current scan, not persisted
	Label   string
	Offset  int64
	Size    int64
	MTime   time.Time
	Head    string
	Model   string
	CWD     string
	Buckets []aggregate
	IDs     []fileID
	Errors  []UpstreamError
	// Codex is the last cumulative token_count snapshot, so a repeated event
	// appended after an incremental read is still recognised as a duplicate.
	// Nil means this transcript carries no total_token_usage.
	Codex *providers.CodexTotal
	// Claude is the last message counted from this transcript, so its later
	// split lines appended after an incremental read add their increase.
	Claude *providers.ClaudeMessage
}

type fileStateWire struct {
	Engine  string                   `json:"e"`
	Label   string                   `json:"l,omitempty"`
	Offset  int64                    `json:"o,omitempty"`
	Size    int64                    `json:"s,omitempty"`
	MTimeNS int64                    `json:"t,omitempty"`
	Head    string                   `json:"h,omitempty"`
	Model   string                   `json:"md,omitempty"`
	CWD     string                   `json:"cw,omitempty"`
	Buckets []aggregate              `json:"b,omitempty"`
	IDs     string                   `json:"ids,omitempty"`
	Errors  []UpstreamError          `json:"up,omitempty"`
	Codex   *providers.CodexTotal    `json:"ct,omitempty"`
	Claude  *providers.ClaudeMessage `json:"cl,omitempty"`
}

func (f *fileState) MarshalJSON() ([]byte, error) {
	return json.Marshal(fileStateWire{
		Engine: f.Engine, Label: f.Label, Offset: f.Offset, Size: f.Size,
		MTimeNS: f.MTime.UnixNano(), Head: f.Head, Model: f.Model, CWD: f.CWD,
		Buckets: f.Buckets, IDs: encodeIDs(f.IDs), Errors: f.Errors, Codex: f.Codex, Claude: f.Claude,
	})
}

func (f *fileState) UnmarshalJSON(b []byte) error {
	var w fileStateWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	f.Engine, f.Label, f.Offset, f.Size = w.Engine, w.Label, w.Offset, w.Size
	if w.MTimeNS != 0 {
		f.MTime = time.Unix(0, w.MTimeNS)
	}
	f.Head, f.Model, f.CWD, f.Buckets = w.Head, w.Model, w.CWD, w.Buckets
	f.IDs = decodeIDs(w.IDs)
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

func encodeIDs(ids []fileID) string {
	if len(ids) == 0 {
		return ""
	}
	b := make([]byte, len(ids)*idRecordSize)
	for i, id := range ids {
		off := i * idRecordSize
		binary.LittleEndian.PutUint32(b[off:], id.Day)
		binary.LittleEndian.PutUint64(b[off+4:], id.Hash)
	}
	return base64.RawStdEncoding.EncodeToString(b)
}

func decodeIDs(s string) []fileID {
	if s == "" {
		return nil
	}
	b, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil || len(b)%idRecordSize != 0 {
		return nil
	}
	out := make([]fileID, len(b)/idRecordSize)
	for i := range out {
		off := i * idRecordSize
		out[i] = fileID{Day: binary.LittleEndian.Uint32(b[off:]), Hash: binary.LittleEndian.Uint64(b[off+4:])}
	}
	return out
}

// dayNumber maps an instant to its local calendar day as days since the Unix
// epoch. Building the date from local components in UTC avoids DST arithmetic.
func dayNumber(t time.Time, loc *time.Location) uint32 {
	local := t.In(loc)
	d := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	return uint32(d.Unix() / 86400)
}

func dayString(day uint32) string {
	return time.Unix(int64(day)*86400, 0).UTC().Format("2006-01-02")
}

// messageHash is FNV-1a (64-bit) over the native message id. Cross-file
// dedupe only needs equality, not a cryptographic digest.
func messageHash(key string) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := uint64(offset64)
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	return h
}
