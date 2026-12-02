package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"loom/internal/statefile"
	"loom/internal/wsdata"
)

// FT127-02: the workspace's demo library. A demo handed to an Agent is kept
// under <browser state>/demos/<ws>/<id>/ (demo.json, demo.md, meta.json),
// outside the upload directory's sweep, until the user deletes it or the
// workspace goes. `loomd browser replay demo:<id>` (or demo:<its name>)
// replays it in the caller's own workspace.

const (
	maxDemos       = 100
	maxDemoName    = 80
	maxDemoRequest = 5 << 20
)

var demoIDPattern = regexp.MustCompile(`^d[0-9a-z]{8,32}$`)

// demoMu serialises the library: saves, prunes, deletes, and the reads
// that upgrade a record or write a guide again.
var demoMu sync.Mutex

// The two records of a demo are user state (D68, BG247-01): the demo itself
// (typed values, URLs) and its library record (name, start URL and the
// guide the Agent reads). demo.md is written from the record's guide, so it
// follows a restore or the purge of internal data; it is not backed up.
var (
	demoKind = statefile.Register(statefile.Kind{
		Text: statefile.UserText,
		Name: "browser-demo", Class: "browser-demos", Label: "浏览器演示",
		Root: statefile.StateRoot, Glob: "browser/demos/*/d*/demo.json", Current: 1, Legacy: 1,
	})
	// Before BG247-01 the record had no version and the guide was only in
	// demo.md.
	demoMetaKind = statefile.Register(statefile.Kind{
		Text: statefile.UserText,
		Name: "browser-demo-meta", Class: "browser-demos", Label: "浏览器演示记录",
		Root: statefile.StateRoot, Glob: "browser/demos/*/d*/meta.json", Current: 1, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
	})
)

// The purge rewrites both records inside demoMu, like every library write
// (BG212-02).
func init() {
	lock := func(_ string, fn func() error) error {
		demoMu.Lock()
		defer demoMu.Unlock()
		return fn()
	}
	statefile.LockText(demoKind.Name, lock)
	statefile.LockText(demoMetaKind.Name, lock)
}

// demoMeta is meta.json.
type demoMeta struct {
	Version int       `json:"version"`
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	URL     string    `json:"url"`
	Steps   int       `json:"steps"`
	Vars    []string  `json:"vars"`
	Created time.Time `json:"created"`
	Guide   string    `json:"guide"`
}

// maxDemoGuide bounds the demo.md a record adopts from an older build.
const maxDemoGuide = 1 << 20

type DemoEntry struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	URL   string `json:"url"`
	Steps int    `json:"steps"`
	// Vars are the {{name}}s a replay needs (--var name=value).
	Vars     []string  `json:"vars"`
	Created  time.Time `json:"created"`
	JSON     string    `json:"json"`
	Markdown string    `json:"markdown"`
}

func demoRoot(l Layout, ws string) (string, error) {
	if !validWorkspaceID(ws) || ws == "." || ws == ".." || strings.ContainsAny(ws, `/\`) {
		return "", usage("workspace id 不能用作目录名：%q", ws)
	}
	return filepath.Join(l.State, "demos", ws), nil
}

// errNoDemo is an entry without a usable record: absent, or set aside and
// reported by the framework.
var errNoDemo = errors.New("演示记录不可用")

// demoEntry reads the record in dir (under demoMu): an older one is
// upgraded, an unreadable one set aside and reported, and demo.md is
// written again when it no longer matches the guide.
func demoEntry(dir string) (DemoEntry, error) {
	path := filepath.Join(dir, "meta.json")
	doc, err := demoMetaKind.Load(path)
	if err != nil {
		var unreadable *statefile.UnreadableError
		if errors.As(err, &unreadable) {
			statefile.Report(statefile.Warning{Component: demoMetaKind.Name, Reason: "unreadable", Message: err.Error()})
		}
		return DemoEntry{}, err
	}
	if doc.Data == nil {
		return DemoEntry{}, errNoDemo
	}
	var m demoMeta
	if err := json.Unmarshal(doc.Data, &m); err != nil || m.ID != filepath.Base(dir) {
		if err == nil {
			err = fmt.Errorf("id %q 与目录 %s 不符", m.ID, filepath.Base(dir))
		}
		if _, qerr := demoMetaKind.Reject(path, doc, err); qerr != nil {
			return DemoEntry{}, qerr
		}
		return DemoEntry{}, errNoDemo
	}
	md := filepath.Join(dir, "demo.md")
	if m.Guide == "" && !doc.ReadOnly {
		// An older build kept the guide only in demo.md.
		if b, err := readRegular(md, maxDemoGuide); err == nil && len(b) > 0 {
			m.Guide = string(b)
			m.Version = demoMetaKind.Current
			if err := demoMetaKind.Write(path, m); err != nil {
				return DemoEntry{}, err
			}
		}
	}
	if m.Guide != "" {
		// A link or a stale file is replaced, never written through; a
		// failed write keeps the entry and is tried again on the next read.
		if b, err := readRegular(md, maxDemoGuide); err != nil || string(b) != m.Guide {
			if err := statefile.WriteAtomic(md, []byte(m.Guide)); err != nil {
				log.Printf("browser: 演示指南 %s 未能重写：%v", md, err)
			}
		}
	}
	return DemoEntry{ID: m.ID, Name: m.Name, URL: m.URL, Steps: m.Steps, Vars: m.Vars, Created: m.Created,
		JSON: filepath.Join(dir, "demo.json"), Markdown: md}, nil
}

// readRegular reads a regular file of at most limit bytes.
func readRegular(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s 不是不超过 %d 字节的普通文件", path, limit)
	}
	return os.ReadFile(path)
}

// ListDemos is ws's library, newest first. An entry without a usable record
// is left out; an unreadable one is set aside and reported (health
// warnings) by demoEntry.
func ListDemos(l Layout, ws string) ([]DemoEntry, error) {
	demoMu.Lock()
	defer demoMu.Unlock()
	return listDemosLocked(l, ws)
}

func listDemosLocked(l Layout, ws string) ([]DemoEntry, error) {
	root, err := demoRoot(l, ws)
	if err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return []DemoEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []DemoEntry{}
	for _, d := range dirs {
		if !d.IsDir() || !demoIDPattern.MatchString(d.Name()) {
			continue
		}
		if e, err := demoEntry(filepath.Join(root, d.Name())); err == nil && e.ID == d.Name() {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// LoadDemoRef reads "demo:<id>" or "demo:<name>" from ws's library. A name
// must be unique; otherwise the error lists the ids to use.
func LoadDemoRef(l Layout, ws, ref string) (Demo, error) {
	key, ok := strings.CutPrefix(ref, "demo:")
	if !ok || key == "" {
		return Demo{}, usage("演示引用应为 demo:<id> 或 demo:<名称>")
	}
	list, err := ListDemos(l, ws)
	if err != nil {
		return Demo{}, err
	}
	var hits []DemoEntry
	for _, e := range list {
		if e.ID == key || e.Name == key {
			hits = append(hits, e)
		}
	}
	if len(hits) > 1 {
		ids := make([]string, len(hits))
		for i, e := range hits {
			ids[i] = "demo:" + e.ID
		}
		return Demo{}, usage("有 %d 个演示叫「%s」，请用 id：%s", len(hits), key, strings.Join(ids, " "))
	}
	if len(hits) == 0 {
		return Demo{}, usage("这个工作区的演示库里没有 %s（argo browser 只回放本工作区的演示）", ref)
	}
	return loadLibraryDemo(hits[0].JSON)
}

// loadLibraryDemo reads a library demo.json through its kind: an
// unreadable one is set aside and reported, and the error says so.
func loadLibraryDemo(path string) (Demo, error) {
	doc, err := demoKind.Load(path)
	if err != nil {
		return Demo{}, usage("%v", err)
	}
	if doc.Data == nil {
		if doc.Warning != nil {
			return Demo{}, usage("%s", doc.Warning.Message)
		}
		return Demo{}, usage("演示文件不存在：%s", path)
	}
	var d Demo
	err = decode(doc.Data, &d)
	if err == nil && d.Version != demoKind.Current {
		err = fmt.Errorf("不支持的演示版本 %d", d.Version)
	}
	if err != nil {
		w, qerr := demoKind.Reject(path, doc, fmt.Errorf("demo.json 格式错误：%v", err))
		if qerr != nil {
			return Demo{}, qerr
		}
		return Demo{}, usage("%s", w.Message)
	}
	return d, nil
}

// resolve replaces a library reference by the demo it names.
func (a *ReplayArgs) resolve(l Layout, ws string) error {
	if a.Ref == "" {
		return nil
	}
	d, err := LoadDemoRef(l, ws, a.Ref)
	if err != nil {
		return err
	}
	a.Demo, a.Ref = d, ""
	return nil
}

func demoName(raw string) string {
	name := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, raw)), " ")
	if name == "" {
		name = "演示"
	}
	if utf8.RuneCountInString(name) > maxDemoName {
		name = string([]rune(name)[:maxDemoName])
	}
	return name
}

func (h *Hub) saveDemo(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	var req struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Demo     json.RawMessage `json:"demo"`
		Markdown string          `json:"markdown"`
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDemoRequest))
	if err != nil {
		writeFault(w, &Fault{Message: "演示超过 5 MiB", Code: "too_large", Status: http.StatusRequestEntityTooLarge, Exit: 2})
		return
	}
	if err := json.Unmarshal(b, &req); err != nil || !demoIDPattern.MatchString(req.ID) || req.Markdown == "" {
		writeFault(w, usage("需要 {id, name, demo, markdown}，id 形如 d + 8..32 位小写字母数字"))
		return
	}
	// The library keeps the {{name}} placeholders: only the demo's shape is
	// checked here, with a stand-in for every variable.
	a := ReplayArgs{Vars: map[string]string{}}
	if err := decode(req.Demo, &a.Demo); err != nil {
		writeFault(w, usage("演示格式错误：%v", err))
		return
	}
	vars := []string{}
	for _, m := range demoVar.FindAllStringSubmatch(string(req.Demo), -1) {
		if _, ok := a.Vars[m[1]]; !ok {
			a.Vars[m[1]] = "x"
			vars = append(vars, m[1])
		}
	}
	if err := a.Validate(); err != nil {
		writeFault(w, err)
		return
	}
	entry := DemoEntry{ID: req.ID, Name: demoName(req.Name), URL: a.Demo.URL, Steps: len(a.Demo.Steps), Vars: vars, Created: h.now().UTC()}
	saved, err := storeDemo(h.layout, ws, entry, req.Demo, req.Markdown, h.scope)
	if err != nil {
		writeFault(w, err)
		return
	}
	jsonResponse(w, 200, saved)
}

// storeDemo writes the entry beside its final name and renames it in, so a
// failure never leaves a half-written demo; past maxDemos the oldest go.
func storeDemo(l Layout, ws string, e DemoEntry, demo []byte, md string, live func(string) error) (DemoEntry, error) {
	root, err := demoRoot(l, ws)
	if err != nil {
		return e, err
	}
	demoMu.Lock()
	defer demoMu.Unlock()
	// Checked again under the lock: a workspace deleted since the request's
	// check has had its library moved to the backup, and a save must not
	// start a new one under the gone id.
	if err := live(ws); err != nil {
		return e, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return e, err
	}
	dir := filepath.Join(root, e.ID)
	if _, err := os.Lstat(dir); err == nil {
		return e, &Fault{Message: "演示 id 已存在", Code: "conflict", Status: http.StatusConflict, Exit: 1}
	}
	tmp, err := os.MkdirTemp(root, ".save-")
	if err != nil {
		return e, err
	}
	meta, _ := json.MarshalIndent(demoMeta{Version: demoMetaKind.Current, ID: e.ID, Name: e.Name, URL: e.URL,
		Steps: e.Steps, Vars: e.Vars, Created: e.Created, Guide: md}, "", "  ")
	write := func() error {
		for name, body := range map[string][]byte{"demo.json": demo, "demo.md": []byte(md), "meta.json": meta} {
			if err := os.WriteFile(filepath.Join(tmp, name), body, 0o600); err != nil {
				return err
			}
		}
		return os.Rename(tmp, dir)
	}
	if err := write(); err != nil {
		_ = os.RemoveAll(tmp)
		return e, fmt.Errorf("保存演示失败：%w", err)
	}
	e.JSON, e.Markdown = filepath.Join(dir, "demo.json"), filepath.Join(dir, "demo.md")
	if dirs, err := os.ReadDir(root); err == nil {
		count := 0
		for _, d := range dirs {
			if d.IsDir() && demoIDPattern.MatchString(d.Name()) {
				count++
				if count > maxDemos {
					break
				}
			}
		}
		if count > maxDemos {
			if list, err := listDemosLocked(l, ws); err == nil {
				for _, old := range list[min(len(list), maxDemos):] {
					_ = os.RemoveAll(filepath.Dir(old.JSON))
				}
			}
		}
	}
	return e, nil
}

func (h *Hub) listDemos(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	list, err := ListDemos(h.layout, ws)
	if err != nil {
		writeFault(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"demos": list})
}

func (h *Hub) deleteDemo(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	root, err := demoRoot(h.layout, ws)
	if err == nil && !demoIDPattern.MatchString(id) {
		err = usage("演示 id 无效")
	}
	if err != nil {
		writeFault(w, err)
		return
	}
	demoMu.Lock()
	err = os.RemoveAll(filepath.Join(root, id))
	demoMu.Unlock()
	if err != nil {
		writeFault(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"ok": true})
}

// A deleted workspace's demo library moves into its backup directory
// (FT15-01, D68) and back on restore, like its Agent downloads.
const backupDemos = "demos"

// DemoLibrary is the demo library as workspace data (wsdata.Owner).
type DemoLibrary struct{ h *Hub }

func (h *Hub) Demos() DemoLibrary { return DemoLibrary{h} }

func (DemoLibrary) Kind() string { return "demos" }

// Summary counts ws's demos and the bytes their files use.
func (d DemoLibrary) Summary(_ context.Context, ws string) (wsdata.Summary, error) {
	root, err := demoRoot(d.h.layout, ws)
	if err != nil {
		return wsdata.Summary{}, err
	}
	demoMu.Lock()
	defer demoMu.Unlock()
	list, err := listDemosLocked(d.h.layout, ws)
	if err != nil {
		return wsdata.Summary{}, err
	}
	sum := wsdata.Summary{Count: len(list), Keys: []string{}}
	for _, e := range list {
		sum.Keys = append(sum.Keys, e.ID)
		files, _ := os.ReadDir(filepath.Join(root, e.ID))
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.Mode().IsRegular() {
				sum.Bytes += info.Size()
			}
		}
	}
	return sum, nil
}

// BackupData moves ws's library to dir/demos.
func (d DemoLibrary) BackupData(ws, dir, _ string) error {
	root, err := demoRoot(d.h.layout, ws)
	if err != nil {
		return err
	}
	demoMu.Lock()
	defer demoMu.Unlock()
	if err := os.Rename(root, filepath.Join(dir, backupDemos)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// RestoreData moves a backup's library back; it refuses when ws already
// has one.
func (d DemoLibrary) RestoreData(ws, dir string) error {
	root, err := demoRoot(d.h.layout, ws)
	if err != nil {
		return err
	}
	src := filepath.Join(dir, backupDemos)
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	demoMu.Lock()
	defer demoMu.Unlock()
	if _, err := os.Lstat(root); err == nil {
		return fmt.Errorf("工作区已有演示库：%s", root)
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return err
	}
	return os.Rename(src, root)
}

// syncDemoGuides lists every workspace's library again after the purge
// rewrote the records' text, so each demo.md follows its guide.
func syncDemoGuides(l Layout) {
	dirs, _ := os.ReadDir(filepath.Join(l.State, "demos"))
	for _, d := range dirs {
		if d.IsDir() {
			_, _ = ListDemos(l, d.Name())
		}
	}
}

// PurgeData has nothing outside the backup directory to delete.
func (DemoLibrary) PurgeData(string, string) error { return nil }
