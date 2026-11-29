package extmgr

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// WebStyle is a stylesheet contributed by an extension for injection into index.html.
type WebStyle struct {
	Href string `json:"href"`
	Cap  string `json:"cap,omitempty"`
}

// WebBootEntry is serialized into #loom-boot under "extensions" so web/js/main.js
// can dynamically import each installed extension's frontend entrypoint.
type WebBootEntry struct {
	ID    string `json:"id"`
	Entry string `json:"entry"`
}

type webFile struct {
	data []byte
	etag string
	hash string
	kind string
}

type webBundle struct {
	id     string
	prefix string // "/ext/<id>/"
	files  map[string]webFile
	entry  string // "/ext/<id>/<entry>?v=<hash>"
	styles []WebStyle
}

var webContentTypes = map[string]string{
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".webp":  "image/webp",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".txt":   "text/plain; charset=utf-8",
}

func loadWebBundle(id, extDir string, spec WebSpec) (*webBundle, error) {
	root, err := safeSubpath(extDir, spec.Dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("web dir missing: %s", root)
	}
	prefix := "/ext/" + id + "/"
	wb := &webBundle{
		id:     id,
		prefix: prefix,
		files:  map[string]webFile{},
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:12])
		kind := webContentTypes[strings.ToLower(path.Ext(rel))]
		if kind == "" {
			kind = "application/octet-stream"
		}
		urlPath := prefix + filepath.ToSlash(rel)
		wb.files[urlPath] = webFile{
			data: data,
			etag: `"` + hash + `"`,
			hash: hash,
			kind: kind,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if spec.Entry != "" {
		entryPath := prefix + strings.TrimPrefix(filepath.ToSlash(spec.Entry), "/")
		f, ok := wb.files[entryPath]
		if !ok {
			return nil, fmt.Errorf("web entry %q not found under %s", spec.Entry, root)
		}
		wb.entry = entryPath + "?v=" + f.hash
	}
	for _, st := range spec.Styles {
		stPath := prefix + strings.TrimPrefix(filepath.ToSlash(st.Path), "/")
		if f, ok := wb.files[stPath]; ok {
			wb.styles = append(wb.styles, WebStyle{Href: stPath + "?v=" + f.hash, Cap: st.Cap})
		}
	}
	return wb, nil
}

func (wb *webBundle) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	clean := path.Clean("/" + r.URL.Path)
	f, ok := wb.files[clean]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", f.kind)
	w.Header().Set("ETag", f.etag)
	if r.URL.RawQuery == "v="+f.hash {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.data))
}

// ImportMapEntries returns "/ext/<id>/<file>" -> "/ext/<id>/<file>?v=<hash>"
// mappings to merge into index.html's importmap.
func (m *Manager) ImportMapEntries() map[string]string {
	out := map[string]string{}
	for _, ext := range m.Extensions() {
		if ext.web == nil {
			continue
		}
		for p, f := range ext.web.files {
			out[p] = p + "?v=" + f.hash
		}
	}
	return out
}

// WebStyles returns extension stylesheets for index.html injection.
func (m *Manager) WebStyles() []WebStyle {
	var out []WebStyle
	for _, ext := range m.Extensions() {
		if ext.web == nil {
			continue
		}
		out = append(out, ext.web.styles...)
	}
	return out
}

// WebBootEntries returns extension frontend entrypoints for #loom-boot.
func (m *Manager) WebBootEntries() []WebBootEntry {
	var out []WebBootEntry
	for _, ext := range m.Extensions() {
		if ext.web == nil || ext.web.entry == "" {
			continue
		}
		out = append(out, WebBootEntry{ID: ext.Manifest.ID, Entry: ext.web.entry})
	}
	return out
}
