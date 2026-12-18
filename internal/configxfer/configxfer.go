// Package configxfer is the model behind 「导出配置…」「导入配置…」 (FT28-01):
// the file format, the per-item comparison the import preview shows, the
// credential filter the export applies, and the pre-import backup (D68).
//
// Each settings owner exports its user configuration as Entries. An import
// compares the file's entries with the host's own by Key: new, same,
// different (same name, other value) or skipped (a path it needs does not
// exist here, or the owner refuses the value). Importing only adds or
// overwrites; it never deletes an entry the host has and the file lacks.
package configxfer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"loom/internal/redact"
)

// Format and Version identify an export file.
const (
	Format  = "argo-config"
	Version = 1
)

// CredentialNote is written into every export.
const CredentialNote = "凭据需重新填写：飞书 secret、通知地址、token、cookie 和代理密码都不在这个文件里"

// Entry is one importable item of a section.
type Entry struct {
	Key   string          `json:"key"`
	Label string          `json:"label"`
	Value json.RawMessage `json:"value"`
	// Paths must all exist on the importing host (project, repository,
	// directory or CLI paths).
	Paths []string `json:"paths,omitempty"`
	// Secret marks a host-side current entry whose value carries a credential
	// and must never be disclosed in preview JSON; SecretDigest hashes its
	// canonical JSON with SHA-256 for Token conflict detection.
	Secret       bool   `json:"-"`
	SecretDigest []byte `json:"-"`
}

// SecretCurrentReason is shown on a preview item whose matching host entry
// carries a credential and therefore has its current value redacted.
const SecretCurrentReason = "本地项包含凭据，内容已隐藏"

// SecretEntry builds a host-side current Entry representing a credential-bearing
// item without retaining raw secret bytes in Value. SecretDigest hashes the
// canonical JSON of raw so Token and PlanWithToken detect edits on disk.
func SecretEntry(key, label string, raw json.RawMessage, paths ...string) Entry {
	sum := sha256.Sum256(Canonical(raw))
	return Entry{
		Key:          key,
		Label:        label,
		Paths:        paths,
		Secret:       true,
		SecretDigest: sum[:],
	}
}

// Omitted is an item the export left out because it carries a credential.
type Omitted struct {
	Section string `json:"section"`
	Label   string `json:"label"`
	Reason  string `json:"reason"`
}

// Machine is one host's part of an export file: GET /api/config/export.
type Machine struct {
	Host     string             `json:"host"`
	Sections map[string][]Entry `json:"sections"`
	Omitted  []Omitted          `json:"omitted,omitempty"`
}

// Item statuses in a preview.
const (
	StatusNew     = "new"
	StatusSame    = "same"
	StatusDiffers = "differs"
	StatusSkipped = "skipped"
)

// Run is one command or script an entry makes this host run (a worktree
// initialisation script, a CLI launch, a quick command, a check). Current
// is the host's text for the same run when the entry differs.
type Run struct {
	Label   string `json:"label"`
	Text    string `json:"text"`
	Current string `json:"current,omitempty"`
}

// Change is one field of a different entry: a dotted path into the value.
type Change struct {
	Path     string          `json:"path"`
	Current  json.RawMessage `json:"current,omitempty"`
	Incoming json.RawMessage `json:"incoming,omitempty"`
}

// Item is one previewed entry. Current is the host's value when it differs.
type Item struct {
	Key      string          `json:"key"`
	Label    string          `json:"label"`
	Status   string          `json:"status"`
	Reason   string          `json:"reason,omitempty"`
	Current  json.RawMessage `json:"current,omitempty"`
	Incoming json.RawMessage `json:"incoming"`
	// Runs lists, in full, what writing this item makes the host run;
	// Changes lists a different item's fields one by one.
	Runs    []Run    `json:"runs,omitempty"`
	Changes []Change `json:"changes,omitempty"`
}

// Limits on an incoming file; an export is a few hundred KiB at most.
const (
	MaxEntries  = 2000
	MaxKeyBytes = 1024
)

// Validate checks the shape of an incoming machine. Section ids are checked
// by the caller against its own list.
func (m Machine) Validate() error {
	n := 0
	for id, list := range m.Sections {
		seen := map[string]bool{}
		for _, e := range list {
			n++
			if n > MaxEntries {
				return fmt.Errorf("文件里的配置项超过 %d 个", MaxEntries)
			}
			if e.Key == "" || len(e.Key) > MaxKeyBytes {
				return fmt.Errorf("%s 里有一项缺少名称", id)
			}
			if seen[e.Key] {
				return fmt.Errorf("%s 里的 %q 重复", id, e.Key)
			}
			seen[e.Key] = true
			if len(e.Value) == 0 || !json.Valid(e.Value) {
				return fmt.Errorf("%s 里的 %q 不是有效的 JSON", id, e.Key)
			}
			for _, p := range e.Paths {
				if !filepath.IsAbs(p) {
					return fmt.Errorf("%s 里的 %q 的路径不是绝对路径", id, e.Key)
				}
			}
		}
	}
	return nil
}

// Canonical re-encodes a JSON value with sorted object keys so two values
// compare by content, not by formatting.
func Canonical(raw json.RawMessage) []byte {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

// Plan compares incoming with current. skip returns why an entry cannot be
// imported on this host ("" when it can); missing paths are checked first.
// runs lists what an entry makes the host run (nil: nothing): a new item
// carries all of them, a different one those whose text changes.
func Plan(incoming, current []Entry, exists func(string) bool, skip func(Entry) string, runs func(Entry) []Run) []Item {
	have := make(map[string]Entry, len(current))
	for _, e := range current {
		have[e.Key] = e
	}
	out := make([]Item, 0, len(incoming))
	for _, e := range incoming {
		it := Item{Key: e.Key, Label: e.Label, Incoming: e.Value}
		for _, p := range e.Paths {
			if !exists(p) {
				it.Status, it.Reason = StatusSkipped, "已跳过：路径不存在："+p
				break
			}
		}
		if it.Status == "" && skip != nil {
			if why := skip(e); why != "" {
				it.Status, it.Reason = StatusSkipped, why
			}
		}
		if it.Status == "" {
			cur, ok := have[e.Key]
			switch {
			case !ok:
				it.Status = StatusNew
				if runs != nil {
					it.Runs = runs(e)
				}
			case cur.Secret:
				it.Status, it.Reason = StatusDiffers, SecretCurrentReason
				if runs != nil {
					it.Runs = runs(e)
				}
			case bytes.Equal(cur.Value, e.Value) || bytes.Equal(Canonical(cur.Value), Canonical(e.Value)):
				it.Status = StatusSame
			default:
				it.Status, it.Current = StatusDiffers, cur.Value
				it.Changes = Changes(cur.Value, e.Value)
				if runs != nil {
					it.Runs = changedRuns(runs(cur), runs(e))
				}
			}
		}
		out = append(out, it)
	}
	return out
}

// PlanWithToken compares incoming with current and computes Token(current) in
// one pass over current's canonical JSON values. When detail is false, Changes
// and Runs are omitted.
func PlanWithToken(incoming, current []Entry, exists func(string) bool, skip func(Entry) string, runs func(Entry) []Run, detail bool) ([]Item, string) {
	type canonEntry struct {
		entry Entry
		canon []byte
	}
	list := make([]canonEntry, len(current))
	have := make(map[string]canonEntry, len(current))
	for i, e := range current {
		var canon []byte
		if !e.Secret || len(e.SecretDigest) == 0 {
			canon = Canonical(e.Value)
		}
		ce := canonEntry{entry: e, canon: canon}
		list[i] = ce
		have[e.Key] = ce
	}
	sort.Slice(list, func(i, j int) bool { return list[i].entry.Key < list[j].entry.Key })
	h := sha256.New()
	for _, ce := range list {
		writeEntryToken(h, ce.entry, ce.canon)
	}
	token := hex.EncodeToString(h.Sum(nil))[:24]

	out := make([]Item, 0, len(incoming))
	for _, e := range incoming {
		it := Item{Key: e.Key, Label: e.Label, Incoming: e.Value}
		for _, p := range e.Paths {
			if !exists(p) {
				it.Status, it.Reason = StatusSkipped, "已跳过：路径不存在："+p
				break
			}
		}
		if it.Status == "" && skip != nil {
			if why := skip(e); why != "" {
				it.Status, it.Reason = StatusSkipped, why
			}
		}
		if it.Status == "" {
			cur, ok := have[e.Key]
			switch {
			case !ok:
				it.Status = StatusNew
				if detail && runs != nil {
					it.Runs = runs(e)
				}
			case cur.entry.Secret:
				it.Status, it.Reason = StatusDiffers, SecretCurrentReason
				if detail && runs != nil {
					it.Runs = runs(e)
				}
			case bytes.Equal(cur.entry.Value, e.Value) || bytes.Equal(cur.canon, Canonical(e.Value)):
				it.Status = StatusSame
			default:
				it.Status, it.Current = StatusDiffers, cur.entry.Value
				if detail {
					it.Changes = Changes(cur.entry.Value, e.Value)
					if runs != nil {
						it.Runs = changedRuns(runs(cur.entry), runs(e))
					}
				}
			}
		}
		out = append(out, it)
	}
	return out, token
}

// changedRuns is every incoming run whose text differs from the host's run
// of the same label, with the host's text as Current.
func changedRuns(current, incoming []Run) []Run {
	have := make(map[string]string, len(current))
	for _, r := range current {
		have[r.Label] = r.Text
	}
	var out []Run
	for _, r := range incoming {
		if cur := have[r.Label]; cur != r.Text {
			r.Current = cur
			out = append(out, r)
		}
	}
	return out
}

// Changes lists the fields two values differ in, by dotted path, sorted.
// Objects are compared key by key; any other value (lists included) as a
// whole.
func Changes(current, incoming json.RawMessage) []Change {
	var out []Change
	var walk func(path string, cur, inc json.RawMessage)
	walk = func(path string, cur, inc json.RawMessage) {
		if bytes.Equal(cur, inc) {
			return
		}
		var co, io map[string]json.RawMessage
		if json.Unmarshal(cur, &co) == nil && json.Unmarshal(inc, &io) == nil && co != nil && io != nil {
			keys := map[string]bool{}
			for k := range co {
				keys[k] = true
			}
			for k := range io {
				keys[k] = true
			}
			names := make([]string, 0, len(keys))
			for k := range keys {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, co[k], io[k])
			}
			return
		}
		if !bytes.Equal(Canonical(cur), Canonical(inc)) {
			out = append(out, Change{Path: path, Current: cur, Incoming: inc})
		}
	}
	walk("", current, incoming)
	return out
}

// Chosen is what an import writes from a plan: every new item, and the
// different ones only when the user chose to overwrite.
func Chosen(items []Item, overwrite bool) map[string]bool {
	out := map[string]bool{}
	for _, it := range items {
		if it.Status == StatusNew || (overwrite && it.Status == StatusDiffers) {
			out[it.Key] = true
		}
	}
	return out
}

func writeEntryToken(h hash.Hash, e Entry, canon []byte) {
	h.Write([]byte(e.Key))
	h.Write([]byte{0})
	if e.Secret {
		h.Write([]byte{2})
		if len(e.SecretDigest) > 0 {
			h.Write(e.SecretDigest)
		} else {
			sum := sha256.Sum256(canon)
			h.Write(sum[:])
		}
	} else {
		h.Write(canon)
	}
	h.Write([]byte{0})
	h.Write([]byte(strings.Join(e.Paths, "\x00")))
	h.Write([]byte{1})
}

// Token identifies a section's current entries. The preview hands it out;
// an import whose token no longer matches the host is refused, so nothing
// changed between the preview the user confirmed and the write.
func Token(current []Entry) string {
	list := append([]Entry(nil), current...)
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	h := sha256.New()
	for _, e := range list {
		var canon []byte
		if !e.Secret || len(e.SecretDigest) == 0 {
			canon = Canonical(e.Value)
		}
		writeEntryToken(h, e, canon)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// ---- credentials ----

var (
	secretAssign = regexp.MustCompile(`(?i)(token|secret|passw(or)?d|passwd|api[-_]?key|access[-_]?key|cookie|authorization)["']?\s*[:=]`)
	secretFlag   = regexp.MustCompile(`(?i)^--?[a-z0-9-]*(token|secret|passw(or)?d|passwd|api-?key|access-?key|cookie|authorization)$`)
	secretShape  = regexp.MustCompile(`(?i)(bearer\s+[a-z0-9._~+/-]{8,}|\bsk-[a-z0-9_-]{16,}|\bgh[pousr]_[a-z0-9]{20,}|\bxox[abpr]-[a-z0-9-]{10,}|://[^/\s:@]+:[^/\s@]+@)`)
)

// SecretText reports text that looks like it carries a credential: an
// assignment to a credential-named variable, a bearer header, a known token
// shape, a URL with a password, or anything redact.Contains flags.
func SecretText(s string) bool {
	return secretAssign.MatchString(s) || secretShape.MatchString(s) || redact.Contains(s)
}

// SecretArgs reports an argv carrying a credential: a credential-named flag
// (`--api-key`, `-token`), any argument SecretText flags, or a multi-argument
// CLI credential form (such as `-u user:pass` or `redis-cli -a secret`) that
// redact.Contains flags.
func SecretArgs(args []string) bool {
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		if secretFlag.MatchString(name) || SecretText(a) {
			return true
		}
	}
	return len(args) > 0 && redact.Contains(" "+strings.Join(args, " "))
}

// secretQueryWords names a query parameter segment that carries a credential
// (access_token, api_key, X-API-Key, password, cookie, authorization …). The
// vocabulary mirrors the credential words of secretAssign; "key" also covers
// the api_key/access_key split forms and hosts that take ?key=… . "signature"
// is the one addition: a presigned URL (X-Amz-Signature) grants its access to
// whoever holds the URL.
var secretQueryWords = map[string]bool{
	"token": true, "secret": true, "password": true, "passwd": true,
	"apikey": true, "accesskey": true, "key": true,
	"cookie": true, "authorization": true, "signature": true,
}

// secretQueryName reports whether a query parameter name carries a
// credential word. The name is split on _ and - and at camelCase boundaries
// (accessToken, clientSecret, APIKey), so "tokenize" or "keychain" do not
// match "token" or "key" while "authToken" does.
func secretQueryName(name string) bool {
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '_' || r == '-' }) {
		for _, word := range camelWords(seg) {
			if secretQueryWords[strings.ToLower(word)] {
				return true
			}
		}
	}
	return false
}

// camelWords splits s before an upper-case letter that follows a lower-case
// letter or digit (accessToken → access, Token) and before the last capital
// of an acronym that a lower-case letter follows (APIKey → API, Key).
func camelWords(s string) []string {
	rs := []rune(s)
	var words []string
	start := 0
	for i := 1; i < len(rs); i++ {
		prev, cur := rs[i-1], rs[i]
		wordStart := unicode.IsUpper(cur) && (unicode.IsLower(prev) || unicode.IsDigit(prev))
		acronymEnd := unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(rs) && unicode.IsLower(rs[i+1])
		if wordStart || acronymEnd {
			words = append(words, string(rs[start:i]))
			start = i
		}
	}
	return append(words, string(rs[start:]))
}

// SecretURL reports a URL that carries a credential: a userinfo block
// (user:pass@host, or any user name on a host that expects none) or a
// credential-named parameter in the query or in a k=v fragment
// (#access_token=… of an implicit-grant redirect). An unparseable, relative
// or hostless URL is not a credential URL; callers that need shape
// validation keep their own Validate.
func SecretURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	if u.User != nil {
		return true
	}
	for _, params := range []url.Values{u.Query(), fragmentParams(u.Fragment)} {
		for name := range params {
			if secretQueryName(name) {
				return true
			}
		}
	}
	return false
}

// fragmentParams reads a fragment shaped like a query string; the parameters
// that parse are kept even when another pair is malformed.
func fragmentParams(fragment string) url.Values {
	v, _ := url.ParseQuery(fragment)
	return v
}

// RedactURL removes credentials from a URL before it is persisted or shown:
// the whole userinfo block and every credential-named query/fragment parameter
// (the same vocabulary SecretURL uses). An unparseable, relative or hostless
// URL is returned unchanged so local paths survive.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Host == "" {
		return raw
	}
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		for name := range q {
			if secretQueryName(name) {
				q.Del(name)
			}
		}
		u.RawQuery = q.Encode()
	}
	if u.Fragment != "" {
		params := fragmentParams(u.Fragment)
		clean := false
		for name := range params {
			if secretQueryName(name) {
				params.Del(name)
				clean = true
			}
		}
		if clean {
			u.Fragment = params.Encode()
		}
	}
	return u.String()
}

// ---- backup (D68: back up before writing) ----

// BackupKeep is how many import backups stay.
const BackupKeep = 5

const backupSuffix = "-import"

// Backup copies the files an import will write into a new directory under
// root, byte for byte, plus extra named blobs (the page's previous values).
// A file that does not exist is recorded as absent in manifest.json. The
// directory appears complete or not at all (written aside, then renamed);
// only the newest BackupKeep backups are kept.
func Backup(root string, files []string, extra map[string][]byte, now time.Time) (string, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, ".partial-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp) // nothing left behind when a copy fails; empty after the rename
	type record struct {
		Path   string `json:"path"`
		Name   string `json:"name,omitempty"`
		Absent bool   `json:"absent,omitempty"`
	}
	manifest := struct {
		At    time.Time `json:"at"`
		Files []record  `json:"files"`
	}{At: now.UTC()}
	used := map[string]bool{"manifest.json": true}
	for _, path := range files {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			manifest.Files = append(manifest.Files, record{Path: path, Absent: true})
			continue
		}
		if err != nil {
			return "", fmt.Errorf("备份 %s 失败：%w", path, err)
		}
		name := filepath.Base(path)
		for i := 2; used[name]; i++ {
			name = fmt.Sprintf("%s.%d", filepath.Base(path), i)
		}
		used[name] = true
		if err := os.WriteFile(filepath.Join(tmp, name), b, 0600); err != nil {
			return "", fmt.Errorf("备份 %s 失败：%w", path, err)
		}
		manifest.Files = append(manifest.Files, record{Path: path, Name: name})
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if used[name] || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
			return "", fmt.Errorf("备份文件名 %q 无效", name)
		}
		used[name] = true
		if err := os.WriteFile(filepath.Join(tmp, name), extra[name], 0600); err != nil {
			return "", err
		}
	}
	mb, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), append(mb, '\n'), 0600); err != nil {
		return "", err
	}
	stamp := now.UTC().Format("20060102T150405.000Z")
	dest := filepath.Join(root, stamp+backupSuffix)
	for i := 2; ; i++ {
		if _, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
			break
		}
		dest = filepath.Join(root, fmt.Sprintf("%s-%d%s", stamp, i, backupSuffix))
	}
	if err := os.Rename(tmp, dest); err != nil {
		return "", err
	}
	prune(root)
	return dest, nil
}

// prune removes the oldest import backups beyond BackupKeep. The names sort
// by time. A failure leaves an extra backup, never a missing one.
func prune(root string) {
	list, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var dirs []string
	for _, d := range list {
		if d.IsDir() && strings.HasSuffix(d.Name(), backupSuffix) {
			dirs = append(dirs, d.Name())
		}
	}
	sort.Strings(dirs)
	for len(dirs) > BackupKeep {
		os.RemoveAll(filepath.Join(root, dirs[0]))
		dirs = dirs[1:]
	}
}
