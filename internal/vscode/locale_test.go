package vscode

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/fetch"
)

func zipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fakeLanguagePack(t *testing.T) []byte {
	t.Helper()
	return zipBytes(t, map[string]string{
		"extension/package.json":                `{"name":"vscode-language-pack-zh-hans","publisher":"MS-CEINTL","version":"` + languagePackVersion + `","engines":{"vscode":"^1.108.0"},"contributes":{"localizations":[{"languageId":"zh-cn","translations":[{"id":"vscode","path":"./translations/main.i18n.json"}]}]}}`,
		"extension/translations/main.i18n.json": `{"contents":{"module":{"a":"甲"}}}`,
	})
}

func fakeServerInstall(t *testing.T, l Layout) {
	t.Helper()
	for _, d := range []string{"bin", "out"} {
		if err := os.MkdirAll(filepath.Join(l.Install, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"bin/openvscode-server", "node"} {
		if err := os.WriteFile(filepath.Join(l.Install, f), []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(l.Install, "out", "server-main.js"), []byte("//"), 0644)
	os.MkdirAll(filepath.Join(l.Install, "extensions"), 0755)
	os.WriteFile(filepath.Join(l.Install, "product.json"), []byte(`{"commit":"abc123","version":"1.109.5","builtInExtensions":[{"name":"old","version":"1"}]}`), 0644)
	os.WriteFile(filepath.Join(l.Install, "out", "nls.keys.json"), []byte(`[["module",["a","b"]]]`), 0644)
	os.WriteFile(filepath.Join(l.Install, "out", "nls.messages.json"), []byte(`["A","B"]`), 0644)
}

func TestLanguagePackEngineCompatibility(t *testing.T) {
	for _, tc := range []struct {
		engine, version string
		want            bool
	}{
		{"^1.108.0", "1.109.5", true},
		{"^1.109.0", "1.109.5", true},
		{"^1.110.0", "1.109.5", false},
		{"~1.108.0", "1.109.5", false},
		{"1.109.5", "1.109.5", true},
		{"", "1.109.5", false},
	} {
		if got := engineAllows(tc.engine, tc.version); got != tc.want {
			t.Errorf("engineAllows(%q,%q)=%v want %v", tc.engine, tc.version, got, tc.want)
		}
	}
	if languagePackVersion != "1.108.2026021109" || len(languagePackSHA256) != 64 || !strings.Contains(languagePackURL, "MS-CEINTL") {
		t.Fatalf("official pack pin changed: %s %s %s", languagePackVersion, languagePackURL, languagePackSHA256)
	}
}

func TestExtractVSIXRefusesTraversal(t *testing.T) {
	bad := zipBytes(t, map[string]string{
		"extension/package.json":     `{}`,
		"extension/../../../outside": "x",
	})
	dest := t.TempDir()
	_ = extractVSIX(badPath(t, bad), dest) // a cleaned escape may be skipped rather than copied
	if _, err := os.Stat(filepath.Join(dest, "outside")); err == nil {
		t.Fatal("wrote outside the extraction directory")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "outside")); err == nil {
		t.Fatal("wrote outside the extraction directory")
	}
}

func badPath(t *testing.T, data []byte) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "pack.vsix")
	if err := os.WriteFile(f, data, 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestEnsureLocaleInstallsOfficialShapeAndWorksOffline(t *testing.T) {
	l := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	fakeServerInstall(t, l)
	extFile := filepath.Join(l.Extensions, "extensions.json")
	if err := os.MkdirAll(l.Extensions, 0700); err != nil {
		t.Fatal(err)
	}
	other := `[{"identifier":{"id":"golang.go"},"version":"0.40.0","location":{"path":"/x/golang.go-0.40.0"}}]`
	if err := os.WriteFile(extFile, []byte(other), 0600); err != nil {
		t.Fatal(err)
	}
	machine := filepath.Join(l.UserData, "User", "settings.json")
	os.MkdirAll(filepath.Dir(machine), 0700)
	settings := `{"editor.fontSize":13}`
	os.WriteFile(machine, []byte(settings), 0600)

	pack := fakeLanguagePack(t)
	sum := sha256.Sum256(pack)
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Write(pack)
	}))
	old := languagePackRelease
	languagePackRelease = fetch.File{URL: s.URL + "/vspackage", SHA256: hex.EncodeToString(sum[:]), Max: 1 << 20}
	t.Cleanup(func() { languagePackRelease = old })
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")

	changed, err := EnsureLocale(context.Background(), l, nil)
	if err != nil || !changed {
		t.Fatalf("first ensure: changed=%v err=%v", changed, err)
	}
	if requests != 1 {
		t.Fatalf("download requests %d, want 1", requests)
	}
	packDir := languagePackDir(l)
	if _, err := os.Stat(filepath.Join(packDir, "translations", "main.i18n.json")); err != nil {
		t.Fatal(err)
	}
	commit, version, _ := productInfo(l)
	nlsFile := nlsCachePath(l, commit, version)
	b, err := os.ReadFile(nlsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"甲"`)) || !bytes.Contains(b, []byte(`"B"`)) || !bytes.Contains(b, []byte(`_VSCODE_NLS_LANGUAGE="zh-cn"`)) {
		t.Fatalf("generated NLS %s", b)
	}
	var product map[string]any
	raw, _ := os.ReadFile(filepath.Join(l.Install, "product.json"))
	json.Unmarshal(raw, &product)
	if product["nlsCoreBaseUrl"] != languagePackNLSBase {
		t.Fatalf("product nlsCoreBaseUrl %v", product["nlsCoreBaseUrl"])
	}
	bi, _ := product["builtInExtensions"].([]any)
	if len(bi) != 1 || stringValue(bi[0].(map[string]any)["name"]) != "old" {
		t.Fatalf("builtInExtensions changed: %v", bi)
	}
	var ext []map[string]any
	raw, _ = os.ReadFile(extFile)
	json.Unmarshal(raw, &ext)
	ids := map[string]string{}
	for _, e := range ext {
		ids[e["identifier"].(map[string]any)["id"].(string)] = e["version"].(string)
	}
	if len(ext) != 2 || ids["golang.go"] != "0.40.0" || ids[languagePackID] != languagePackVersion {
		t.Fatalf("extensions preserved/installed: %v", ext)
	}
	if b, _ := os.ReadFile(machine); string(b) != settings {
		t.Fatalf("user settings changed: %s", b)
	}

	// Offline restart: the cached pack and generated NLS are enough, so no
	// request is made even though the server is gone.
	s.Close()
	changed, err = EnsureLocale(context.Background(), l, nil)
	if err != nil || changed || requests != 1 {
		t.Fatalf("offline ensure: changed=%v err=%v requests=%d", changed, err, requests)
	}
}

func TestEnsureLocaleRejectsWrongChecksum(t *testing.T) {
	l := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	fakeServerInstall(t, l)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("wrong")) }))
	defer s.Close()
	old := languagePackRelease
	languagePackRelease = fetch.File{URL: s.URL + "/vspackage", SHA256: strings.Repeat("0", 64), Max: 1 << 20}
	t.Cleanup(func() { languagePackRelease = old })
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	_, err := EnsureLocale(context.Background(), l, nil)
	if !errors.Is(err, fetch.ErrChecksum) {
		t.Fatalf("want checksum error, got %v", err)
	}
	if languagePackReady(l) {
		t.Fatal("bad pack installed")
	}
}

func TestLocaleNLSRouteAndCookie(t *testing.T) {
	l := testEnv(t)
	fakeServerInstall(t, l)
	fakeBackend(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	commit, version, _ := productInfo(l)
	nls := nlsCachePath(l, commit, version)
	os.MkdirAll(filepath.Dir(nls), 0700)
	os.WriteFile(nls, []byte(`globalThis._VSCODE_NLS_LANGUAGE="zh-cn";`), 0600)
	status, body, _ := ts.get("/vscode/nls/" + commit + "/" + version + "/zh-cn/nls.messages.js")
	if status != 200 || !strings.Contains(string(body), "zh-cn") {
		t.Fatalf("nls route: %d %s", status, body)
	}
	if status, _, _ := ts.get("/vscode/nls/" + commit + "/" + version + "/en/nls.messages.js"); status != 404 {
		t.Fatalf("wrong locale: %d", status)
	}
	// The HTML request gets the default native locale via Accept-Language, so
	// VS Code does not treat it as an explicit cookie choice. An explicit user
	// cookie disables the default and accepts the browser's own header.
	for _, tc := range []struct {
		cookies        []*http.Cookie
		acceptLanguage string
		want           string
	}{
		{nil, "", "zh-CN,zh;q=0.9"},
		{[]*http.Cookie{{Name: "vscode.nls.locale", Value: "en"}}, "fr-FR", "fr-FR"},
	} {
		req, _ := http.NewRequest("GET", ts.srv.URL+"/vscode/", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		if tc.acceptLanguage != "" {
			req.Header.Set("Accept-Language", tc.acceptLanguage)
		}
		for _, c := range tc.cookies {
			req.AddCookie(c)
		}
		resp, err := ts.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if got["acceptLanguage"] != tc.want {
			t.Fatalf("Accept-Language %q, want %q", got["acceptLanguage"], tc.want)
		}
		if len(tc.cookies) == 0 && strings.Contains(got["cookie"], "vscode.nls.locale") {
			t.Fatalf("synthetic locale cookie leaked: %q", got["cookie"])
		}
	}
}

func TestSuperviseRequiresLocaleMetadata(t *testing.T) {
	l := testEnv(t)
	for _, d := range []string{"bin", "out"} {
		if err := os.MkdirAll(filepath.Join(l.Install, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"bin/openvscode-server", "node", "out/server-main.js"} {
		if err := os.WriteFile(filepath.Join(l.Install, f), []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := Supervise(l); err == nil || !strings.Contains(err.Error(), "简体中文语言包") {
		t.Fatalf("missing locale metadata must fail explicitly, got %v", err)
	}
}

func TestPinExtensionRepairsPinnedIncompleteLocation(t *testing.T) {
	l := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	fakeServerInstall(t, l)
	extFile := filepath.Join(l.Extensions, "extensions.json")
	if err := os.MkdirAll(l.Extensions, 0700); err != nil {
		t.Fatal(err)
	}
	other := `[{"identifier":{"id":"golang.go"},"version":"0.40.0","location":{"path":"/x/golang.go-0.40.0"}}]`
	if err := os.WriteFile(extFile, []byte(other), 0600); err != nil {
		t.Fatal(err)
	}
	pack := fakeLanguagePack(t)
	sum := sha256.Sum256(pack)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(pack) }))
	defer s.Close()
	old := languagePackRelease
	languagePackRelease = fetch.File{URL: s.URL + "/vspackage", SHA256: hex.EncodeToString(sum[:]), Max: 1 << 20}
	t.Cleanup(func() { languagePackRelease = old })
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")

	if _, err := EnsureLocale(context.Background(), l, nil); err != nil {
		t.Fatal(err)
	}
	dest := languagePackDir(l)
	var ext []map[string]any
	raw, _ := os.ReadFile(extFile)
	if err := json.Unmarshal(raw, &ext); err != nil {
		t.Fatal(err)
	}
	for _, e := range ext {
		if ident, _ := e["identifier"].(map[string]any); strings.EqualFold(stringValue(ident["id"]), languagePackID) {
			// Simulate a record written by an older Loom: already pinned, but
			// location has only path/scheme and therefore never triggers the
			// old metadata-only changed flag.
			e["location"] = map[string]any{"$mid": 1, "path": dest, "scheme": "file"}
		}
	}
	raw, _ = json.Marshal(ext)
	if err := os.WriteFile(extFile, raw, 0600); err != nil {
		t.Fatal(err)
	}

	changed, err := EnsureLocale(context.Background(), l, nil)
	if err != nil || !changed {
		t.Fatalf("repair ensure: changed=%v err=%v", changed, err)
	}
	var repaired []map[string]any
	if err := readJSON(extFile, &repaired); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range repaired {
		ident, _ := e["identifier"].(map[string]any)
		if strings.EqualFold(stringValue(ident["id"]), languagePackID) {
			found = true
			loc, _ := e["location"].(map[string]any)
			if loc["fsPath"] != dest || loc["external"] != fileURL(dest) || loc["path"] != dest || loc["scheme"] != "file" || !locationComplete(loc, dest) {
				t.Fatalf("location not repaired: %v", loc)
			}
			meta, _ := e["metadata"].(map[string]any)
			if meta["pinned"] != true || meta["isApplicationScoped"] != true || meta["source"] != "vsix" {
				t.Fatalf("metadata changed: %v", meta)
			}
		}
	}
	if !found || len(repaired) != 2 {
		t.Fatalf("other extension lost: %v", repaired)
	}
	before, _ := os.ReadFile(extFile)
	changed, err = EnsureLocale(context.Background(), l, nil)
	after, _ := os.ReadFile(extFile)
	if err != nil || changed || !bytes.Equal(before, after) {
		t.Fatalf("second ensure not idempotent: changed=%v err=%v", changed, err)
	}
}

// E-13: the server's languagepacks.json ends up naming the pinned pack
// (openvscode rebuilds neither a stale nor a missing one); a correct entry is
// left byte-for-byte. Unregistered older zh-hans pack directories go;
// registered and unrelated extensions stay.
func TestEnsureLocaleRepairsLanguagePackIndex(t *testing.T) {
	pinnedEntry := func(l Layout) string {
		return filepath.Join(languagePackDir(l), "translations", "main.i18n.json")
	}
	for _, tc := range []struct {
		name    string
		index   func(l Layout) string // "" = no file
		rewrite bool
	}{
		{"older pack", func(l Layout) string {
			return `{"zh-cn":{"hash":"old","translations":{"vscode":"` + filepath.Join(l.Extensions, "ms-ceintl.vscode-language-pack-zh-hans-1.108.0-universal", "translations", "main.i18n.json") + `"}}}`
		}, true},
		{"missing", func(Layout) string { return "" }, true},
		{"server wrote {}", func(Layout) string { return `{}` }, true},
		{"already pinned", func(l Layout) string {
			return `{"zh-cn":{"hash":"keep","translations":{"vscode":"` + pinnedEntry(l) + `"}}}`
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testEnv(t)
			seedFakeLocale(t, l)
			old := filepath.Join(l.Extensions, "ms-ceintl.vscode-language-pack-zh-hans-1.108.0-universal")
			kept := filepath.Join(l.Extensions, "ms-ceintl.vscode-language-pack-zh-hans-1.107.0-universal") // still registered
			other := filepath.Join(l.Extensions, "golang.go-0.40.0")
			for _, d := range []string{old, kept, other} {
				os.MkdirAll(filepath.Join(d, "translations"), 0700)
			}
			os.WriteFile(filepath.Join(l.Extensions, "extensions.json"),
				[]byte(`[{"identifier":{"id":"x"},"relativeLocation":"ms-ceintl.vscode-language-pack-zh-hans-1.107.0-universal","location":{"path":"`+kept+`"}}]`), 0600)
			index := filepath.Join(l.UserData, "languagepacks.json")
			os.MkdirAll(l.UserData, 0700)
			before := tc.index(l)
			if before != "" {
				os.WriteFile(index, []byte(before), 0600)
			}
			if _, err := EnsureLocale(context.Background(), l, nil); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.rewrite {
				if string(b) != before {
					t.Fatalf("a correct index was rewritten: %s", b)
				}
			} else {
				var got map[string]struct{ Translations map[string]string }
				if json.Unmarshal(b, &got) != nil || got["zh-cn"].Translations["vscode"] != pinnedEntry(l) {
					t.Fatalf("index %s; want vscode -> %s", b, pinnedEntry(l))
				}
			}
			for d, want := range map[string]bool{old: false, kept: true, other: true, languagePackDir(l): true} {
				if _, err := os.Stat(d); (err == nil) != want {
					t.Errorf("%s exists=%v, want %v", filepath.Base(d), err == nil, want)
				}
			}
		})
	}
}
