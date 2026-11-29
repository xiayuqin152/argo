package vscode

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"loom/internal/fetch"
)

// The official Simplified Chinese language pack for the pin. The VSIX comes
// from Microsoft's Marketplace; its manifest declares engines.vscode
// ^1.108.0, which includes this server's 1.109.5 runtime. The hash is of the
// decompressed .vsix bytes (the Marketplace serves the asset gzip-encoded).
const (
	languagePackID      = "MS-CEINTL.vscode-language-pack-zh-hans"
	languagePackVersion = "1.108.2026021109"
	languagePackLocale  = "zh-cn"
	languagePackURL     = "https://marketplace.visualstudio.com/_apis/public/gallery/publishers/MS-CEINTL/vsextensions/vscode-language-pack-zh-hans/" + languagePackVersion + "/vspackage"
	languagePackSHA256  = "41880cf4f4691ca0784b1002e42f7682452c3573bdb9ae461ea9fb09df48f2d3"
	// The native VS Code server config key. The workbench reads
	// <base><commit>/<version>/<locale>/nls.messages.js from it; the Loom
	// proxy serves the generated official core translations from this base.
	languagePackNLSBase = "/vscode/nls/"
	languagePackMaxVSIX = 64 << 20
)

// languagePackRelease is a variable so tests can route the same verified
// download/cache/install path at a local server. Production always uses the
// fixed official URL and hash above.
var languagePackRelease = fetch.File{URL: languagePackURL, SHA256: languagePackSHA256, Max: languagePackMaxVSIX}

// localePack is the subset of the official package.json needed to verify the
// manifest and locate the core translations.
type localePack struct {
	Name        string            `json:"name"`
	Publisher   string            `json:"publisher"`
	Version     string            `json:"version"`
	Engines     map[string]string `json:"engines"`
	Contributes struct {
		Localizations []struct {
			LanguageID            string `json:"languageId"`
			LocalizedLanguageName string `json:"localizedLanguageName"`
			Translations          []struct {
				ID   string `json:"id"`
				Path string `json:"path"`
			} `json:"translations"`
		} `json:"localizations"`
	} `json:"contributes"`
}

func readLocalePack(dir string) (localePack, error) {
	var p localePack
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, err
	}
	return p, nil
}

func (p localePack) id() string { return p.Publisher + "." + p.Name }

func (p localePack) coreTranslationPath() (string, error) {
	for _, l := range p.Contributes.Localizations {
		if l.LanguageID != languagePackLocale {
			continue
		}
		for _, t := range l.Translations {
			if t.ID != "vscode" {
				continue
			}
			rel := path.Clean(strings.TrimPrefix(t.Path, "./"))
			if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
				return "", fmt.Errorf("语言包核心翻译路径不合法：%q", t.Path)
			}
			return filepath.FromSlash(rel), nil
		}
	}
	return "", errors.New("语言包没有 zh-cn 的 vscode 核心翻译")
}

func (p localePack) validForServer() error {
	if !strings.EqualFold(p.id(), languagePackID) || p.Version != languagePackVersion {
		return fmt.Errorf("语言包 manifest 是 %s@%s，需要 %s@%s", p.id(), p.Version, languagePackID, languagePackVersion)
	}
	if !engineAllows(p.Engines["vscode"], strings.TrimPrefix(Version, "v")) {
		return fmt.Errorf("语言包要求 VS Code %q，与 %s 不兼容", p.Engines["vscode"], Version)
	}
	_, err := p.coreTranslationPath()
	return err
}

func languagePackDir(l Layout) string {
	return filepath.Join(l.Extensions, strings.ToLower(languagePackID)+"-"+languagePackVersion)
}

// languagePackReady checks the installed extension without touching the
// network. A missing or stale copy is reinstalled from the verified VSIX.
func languagePackReady(l Layout) bool {
	dir := languagePackDir(l)
	p, err := readLocalePack(dir)
	if err != nil || p.validForServer() != nil {
		return false
	}
	rel, err := p.coreTranslationPath()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, rel))
	return err == nil
}

// EnsureLocale installs the official language pack (once, from a verified
// cached VSIX) and prepares the native workbench NLS files. It performs no
// network access when the pack and generated NLS cache are already present.
func EnsureLocale(ctx context.Context, l Layout, progress fetch.Progress) (bool, error) {
	changed := false
	if !languagePackReady(l) {
		if err := installLanguagePack(ctx, l, progress); err != nil {
			return changed, err
		}
		changed = true
	}
	dir := languagePackDir(l)
	p, err := readLocalePack(dir)
	if err != nil {
		return changed, err
	}
	if err := p.validForServer(); err != nil {
		return changed, err
	}
	if err := registerExtension(l.Extensions, bridgeManifest{Name: p.Name, Publisher: p.Publisher, Version: p.Version},
		strings.ToLower(languagePackID)+"-"+languagePackVersion, dir); err != nil {
		return changed, err
	}
	pinChanged, err := pinExtension(l.Extensions, languagePackID, dir)
	if err != nil {
		return changed, err
	}
	changed = changed || pinChanged
	nlsChanged, err := ensureCoreNLS(l, p)
	if err != nil {
		return changed, err
	}
	changed = changed || nlsChanged
	productChanged, err := patchProductNLSBase(l)
	if err != nil {
		return changed, err
	}
	staleChanged, err := dropStaleLanguagePacks(l)
	if err != nil {
		return changed, err
	}
	return changed || productChanged || staleChanged, nil
}

// dropStaleLanguagePacks (E-13) points the server's languagepacks.json at
// the pinned pack, and removes the directories of older zh-hans packs that
// extensions.json no longer registers. Built-in extensions' strings come
// from that file. Measured with openvscode 1.109.5: it neither repairs an
// entry naming another directory nor rebuilds a missing file (it writes
// {}), so loomd writes the entry itself; one that already names the pinned
// pack's files is left alone (it keeps the server's cache hash).
func dropStaleLanguagePacks(l Layout) (bool, error) {
	changed := false
	pinned := languagePackDir(l)
	p, err := readLocalePack(pinned)
	if err != nil {
		return false, err
	}
	want := map[string]string{}
	label := "中文(简体)"
	for _, loc := range p.Contributes.Localizations {
		if loc.LanguageID != languagePackLocale {
			continue
		}
		if loc.LocalizedLanguageName != "" {
			label = loc.LocalizedLanguageName
		}
		for _, t := range loc.Translations {
			rel := path.Clean(strings.TrimPrefix(t.Path, "./"))
			if t.ID == "" || rel == "." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
				continue
			}
			want[t.ID] = filepath.Join(pinned, filepath.FromSlash(rel))
		}
	}
	index := filepath.Join(l.UserData, "languagepacks.json")
	var packs map[string]json.RawMessage
	if err := readJSON(index, &packs); err != nil || packs == nil {
		packs = map[string]json.RawMessage{}
	}
	var current struct {
		Translations map[string]string `json:"translations"`
	}
	json.Unmarshal(packs[languagePackLocale], &current)
	if !maps.Equal(current.Translations, want) {
		sum := sha256.Sum256([]byte(p.Version + "\x00" + pinned))
		entry, err := json.Marshal(map[string]any{
			"hash":         hex.EncodeToString(sum[:16]),
			"extensions":   []any{map[string]any{"extensionIdentifier": map[string]string{"id": strings.ToLower(languagePackID)}, "version": p.Version}},
			"translations": want,
			"label":        label,
		})
		if err != nil {
			return false, err
		}
		packs[languagePackLocale] = entry
		b, err := json.Marshal(packs)
		if err != nil {
			return false, err
		}
		if err := os.MkdirAll(l.UserData, 0700); err != nil {
			return false, err
		}
		if err := writeFileAtomic(index, b, 0600); err != nil {
			return false, err
		}
		changed = true
	}
	registered := map[string]bool{}
	var list []map[string]any
	if err := readJSON(filepath.Join(l.Extensions, "extensions.json"), &list); err == nil {
		for _, e := range list {
			if rel, _ := e["relativeLocation"].(string); rel != "" {
				registered[rel] = true
			}
			if loc, _ := e["location"].(map[string]any); loc != nil {
				if p, _ := loc["path"].(string); p != "" {
					registered[filepath.Base(p)] = true
				}
			}
		}
	}
	entries, err := os.ReadDir(l.Extensions)
	if err != nil {
		return changed, nil
	}
	prefix := strings.ToLower(languagePackID) + "-"
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, prefix) || filepath.Join(l.Extensions, name) == pinned || registered[name] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(l.Extensions, name)); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// installLanguagePack downloads the pinned official VSIX and installs it
// into the user extension directory. registerExtension/pinExtension keep the
// fixed version and preserve every other extension; the official translations
// are also used to generate the native workbench NLS table.
func installLanguagePack(ctx context.Context, l Layout, progress fetch.Progress) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	vsix, err := fetch.Download(ctx, languagePackRelease, filepath.Join(cache, "loom", "downloads"), progress)
	if err != nil {
		return fmt.Errorf("下载简体中文语言包：%w", err)
	}
	if err := l.prepareData(); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(l.Extensions, ".langpack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := extractVSIX(vsix, tmp); err != nil {
		return fmt.Errorf("解压简体中文语言包：%w", err)
	}
	p, err := readLocalePack(tmp)
	if err != nil {
		return fmt.Errorf("读取简体中文语言包 manifest：%w", err)
	}
	if err := p.validForServer(); err != nil {
		return err
	}
	folder := strings.ToLower(languagePackID) + "-" + languagePackVersion
	dest := filepath.Join(l.Extensions, folder)
	entries, err := os.ReadDir(l.Extensions)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(strings.ToLower(e.Name()), strings.ToLower(languagePackID)+"-") && e.Name() != folder {
			if err := os.RemoveAll(filepath.Join(l.Extensions, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	if err := registerExtension(l.Extensions, bridgeManifest{Name: p.Name, Publisher: p.Publisher, Version: p.Version}, folder, dest); err != nil {
		return err
	}
	_, err = pinExtension(l.Extensions, languagePackID, dest)
	return err
}

// pinExtension marks an installed extension as pinned and application
// scoped, matching the state left by VS Code's own VSIX installer.
func pinExtension(extDir, id, dest string) (bool, error) {
	file := filepath.Join(extDir, "extensions.json")
	b, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}
	var list []map[string]any
	if err := json.Unmarshal(b, &list); err != nil {
		return false, err
	}
	changed := false
	for _, e := range list {
		ident, _ := e["identifier"].(map[string]any)
		if !strings.EqualFold(stringValue(ident["id"]), id) {
			continue
		}
		// Match the location object VS Code's own VSIX installer writes; some
		// extension-state consumers treat a bare path/scheme as a resource
		// extension and try to install it from the gallery again. Detect each
		// missing/stale field so an already-pinned record is actually repaired.
		loc, _ := e["location"].(map[string]any)
		if loc == nil {
			loc = map[string]any{}
			e["location"] = loc
		}
		if !locationComplete(loc, dest) {
			loc["$mid"] = 1
			loc["fsPath"] = dest
			loc["external"] = fileURL(dest)
			loc["path"] = dest
			loc["scheme"] = "file"
			changed = true
		}
		meta, _ := e["metadata"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
			e["metadata"] = meta
		}
		if meta["pinned"] != true || meta["isApplicationScoped"] != true || meta["source"] != "vsix" {
			meta["pinned"] = true
			meta["isApplicationScoped"] = true
			meta["source"] = "vsix"
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	out, err := json.Marshal(list)
	if err != nil {
		return false, err
	}
	return true, writeFileAtomic(file, out, 0600)
}

func locationComplete(loc map[string]any, dest string) bool {
	for key, want := range map[string]string{"fsPath": dest, "external": fileURL(dest), "path": dest, "scheme": "file"} {
		if got, _ := loc[key].(string); got != want {
			return false
		}
	}
	switch n := loc["$mid"].(type) {
	case float64:
		return n == 1
	case int:
		return n == 1
	default:
		return false
	}
}

func fileURL(p string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(p)}).String()
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

// extractVSIX extracts only extension/ from a VSIX into an empty directory.
// Paths are constrained and archive bombs are bounded.
func extractVSIX(vsix, dest string) error {
	zr, err := zip.OpenReader(vsix)
	if err != nil {
		return err
	}
	defer zr.Close()
	var total int64
	for _, f := range zr.File {
		name := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if name == "extension" || !strings.HasPrefix(name, "extension/") {
			continue
		}
		rel := strings.TrimPrefix(name, "extension/")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) || strings.Contains(rel, "\x00") {
			return fmt.Errorf("语言包内非法路径 %q", f.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0700); err != nil {
				return err
			}
			continue
		}
		if !f.Mode().IsRegular() {
			return fmt.Errorf("语言包内含非普通文件 %q", f.Name)
		}
		if f.UncompressedSize64 > uint64(languagePackMaxVSIX) {
			return fmt.Errorf("语言包条目过大 %q", f.Name)
		}
		total += int64(f.UncompressedSize64)
		if total > languagePackMaxVSIX {
			return errors.New("语言包解压后超过上限")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if len(zr.File) == 0 {
		return errors.New("语言包为空")
	}
	return nil
}

// nlsMessages is the official core translation format: an array parallel to
// out/nls.keys.json, with English fallback for every missing entry.
func nlsMessages(l Layout, p localePack) ([]byte, error) {
	var keys [][]json.RawMessage
	if err := readJSON(filepath.Join(l.Install, "out", "nls.keys.json"), &keys); err != nil {
		return nil, err
	}
	var defaults []string
	if err := readJSON(filepath.Join(l.Install, "out", "nls.messages.json"), &defaults); err != nil {
		return nil, err
	}
	rel, err := p.coreTranslationPath()
	if err != nil {
		return nil, err
	}
	dir := languagePackDir(l)
	var packDoc struct {
		Contents map[string]map[string]json.RawMessage `json:"contents"`
	}
	if err := readJSON(filepath.Join(dir, rel), &packDoc); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(defaults))
	i := 0
	for _, entry := range keys {
		if len(entry) != 2 {
			return nil, errors.New("nls.keys.json 格式不正确")
		}
		var module string
		var fields []string
		if json.Unmarshal(entry[0], &module) != nil || json.Unmarshal(entry[1], &fields) != nil {
			return nil, errors.New("nls.keys.json 格式不正确")
		}
		for _, field := range fields {
			if i >= len(defaults) {
				return nil, errors.New("nls.messages.json 比 nls.keys.json 短")
			}
			msg := defaults[i]
			if raw := packDoc.Contents[module][field]; raw != nil {
				var translated string
				if json.Unmarshal(raw, &translated) == nil && translated != "" {
					msg = translated
				}
			}
			out = append(out, msg)
			i++
		}
	}
	if i != len(defaults) {
		return nil, errors.New("nls.messages.json 比 nls.keys.json 长")
	}
	var buf bytes.Buffer
	buf.WriteString("globalThis._VSCODE_NLS_MESSAGES=")
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	buf.Write(b)
	buf.WriteString(";\nglobalThis._VSCODE_NLS_LANGUAGE=")
	buf.WriteString(strconv.Quote(languagePackLocale))
	buf.WriteString(";\n")
	return buf.Bytes(), nil
}

func readJSON(path string, dst any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func productInfo(l Layout) (commit, version string, err error) {
	var p struct {
		Commit  string `json:"commit"`
		Version string `json:"version"`
	}
	if err := readJSON(filepath.Join(l.Install, "product.json"), &p); err != nil {
		return "", "", err
	}
	if p.Commit == "" || p.Version == "" {
		return "", "", errors.New("product.json 缺少 commit/version")
	}
	if strings.TrimPrefix(Version, "v") != p.Version {
		return "", "", fmt.Errorf("openvscode-server 版本是 %s，代码固定的是 %s", p.Version, Version)
	}
	return p.Commit, p.Version, nil
}

func nlsCachePath(l Layout, commit, version string) string {
	return filepath.Join(l.State, "nls", commit, version, languagePackLocale, "nls.messages.js")
}

func ensureCoreNLS(l Layout, p localePack) (bool, error) {
	commit, version, err := productInfo(l)
	if err != nil {
		return false, err
	}
	data, err := nlsMessages(l, p)
	if err != nil {
		return false, err
	}
	file := nlsCachePath(l, commit, version)
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return false, err
	}
	return true, writeFileAtomic(file, data, 0600)
}

// patchProductNLSBase points the native workbench NLS loader at Loom's
// cached official core translations. Other product fields are preserved.
func patchProductNLSBase(l Layout) (bool, error) {
	file := filepath.Join(l.Install, "product.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, fmt.Errorf("%s 不是合法的 JSON：%w", file, err)
	}
	changed := false
	if doc["nlsCoreBaseUrl"] != languagePackNLSBase {
		doc["nlsCoreBaseUrl"] = languagePackNLSBase
		changed = true
	}
	if !changed {
		return false, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "\t")
	if err := enc.Encode(doc); err != nil {
		return false, err
	}
	return true, writeFileAtomic(file, buf.Bytes(), 0644)
}

// engineAllows implements the caret/exact subset used by language packs.
func engineAllows(engine, version string) bool {
	engine = strings.TrimSpace(engine)
	if engine == "" {
		return false
	}
	op := ""
	switch {
	case strings.HasPrefix(engine, "^"):
		op, engine = "^", strings.TrimPrefix(engine, "^")
	case strings.HasPrefix(engine, "~"):
		op, engine = "~", strings.TrimPrefix(engine, "~")
	}
	want, ok := parseVersion(engine)
	if !ok {
		return false
	}
	got, ok := parseVersion(version)
	if !ok {
		return false
	}
	cmp := compareVersion(got, want)
	switch op {
	case "^":
		return got[0] == want[0] && cmp >= 0
	case "~":
		return got[0] == want[0] && got[1] == want[1] && cmp >= 0
	default:
		return cmp == 0
	}
}

func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	parts := strings.SplitN(strings.TrimSpace(s), "-", 2)
	nums := strings.Split(parts[0], ".")
	if len(nums) == 0 || len(nums) > 3 {
		return v, false
	}
	for i, n := range nums {
		x, err := strconv.Atoi(n)
		if err != nil {
			return v, false
		}
		v[i] = x
	}
	return v, true
}

func compareVersion(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// serveLocaleNLS serves only the exact generated cache path. The product
// base is the native nlsCoreBaseUrl contract; a missing cache is a 404 and
// the workbench keeps its built-in English fallback.
func (m *Manager) serveLocaleNLS(w http.ResponseWriter, r *http.Request) {
	commit, version, err := productInfo(m.layout)
	if err != nil || r.PathValue("commit") != commit || r.PathValue("version") != version || r.PathValue("locale") != languagePackLocale {
		http.NotFound(w, r)
		return
	}
	file := nlsCachePath(m.layout, commit, version)
	if _, err := os.Stat(file); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	http.ServeFile(w, r, file)
}
