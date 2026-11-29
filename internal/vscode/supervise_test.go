package vscode

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func bridgeFS(version, js string) fstest.MapFS {
	return fstest.MapFS{
		"loom-bridge/package.json": {Data: []byte(`{"name":"loom-bridge","publisher":"loom","version":"` + version + `"}`)},
		"loom-bridge/extension.js": {Data: []byte(js)},
	}
}

func readExtensionsJSON(t *testing.T, dir string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "extensions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	return list
}

func TestInstallExtensionRegistersAndUpgrades(t *testing.T) {
	dir := t.TempDir()
	other := `[{"identifier":{"id":"golang.go"},"version":"0.40.0","location":{"$mid":1,"path":"/x/golang.go-0.40.0","scheme":"file"},"relativeLocation":"golang.go-0.40.0"}]`
	os.WriteFile(filepath.Join(dir, "extensions.json"), []byte(other), 0600)

	if err := installExtensionFS(dir, bridgeFS("0.1.0", "v1"), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "loom.loom-bridge-0.1.0", "extension.js")); string(b) != "v1" {
		t.Fatalf("extension.js %q", b)
	}
	if err := installExtensionFS(dir, bridgeFS("0.2.0", "v2"), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "loom.loom-bridge-0.1.0")); err == nil {
		t.Fatal("old version left installed")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "loom.loom-bridge-0.2.0", "extension.js")); string(b) != "v2" {
		t.Fatalf("upgraded extension.js %q", b)
	}
	list := readExtensionsJSON(t, dir)
	ids := map[string]string{}
	for _, e := range list {
		ids[e["identifier"].(map[string]any)["id"].(string)] = e["version"].(string)
	}
	if len(list) != 2 || ids["golang.go"] != "0.40.0" || ids["loom.loom-bridge"] != "0.2.0" {
		t.Fatalf("extensions.json %v", list)
	}
	// Same version again leaves extensions.json untouched.
	before, _ := os.ReadFile(filepath.Join(dir, "extensions.json"))
	if err := installExtensionFS(dir, bridgeFS("0.2.0", "v2"), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "extensions.json"))
	if string(before) != string(after) {
		t.Fatal("extensions.json rewritten without a change")
	}
	// Same version, changed content is rewritten.
	if err := installExtensionFS(dir, bridgeFS("0.2.0", "v2b"), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "loom.loom-bridge-0.2.0", "extension.js")); string(b) != "v2b" {
		t.Fatalf("changed extension.js %q", b)
	}
}

func TestInstallExtensionCopiesNestedModules(t *testing.T) {
	dir := t.TempDir()
	src := fstest.MapFS{
		"loom-bridge/package.json":         {Data: []byte(`{"name":"loom-bridge","publisher":"loom","version":"0.3.0"}`)},
		"loom-bridge/extension.js":         {Data: []byte("main")},
		"loom-bridge/ext/command.js":     {Data: []byte("ext")},
		"loom-bridge/test/ignored.test.js": {Data: []byte("not shipped")},
	}
	if err := installExtensionFS(dir, src, "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "loom.loom-bridge-0.3.0", "ext", "command.js")); err != nil || string(b) != "ext" {
		t.Fatalf("nested module = %q %v", b, err)
	}
}

func TestEmbeddedExtensionManifest(t *testing.T) {
	dir := t.TempDir()
	if err := installExtensionFS(dir, embeddedBridge(), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Engines          map[string]string `json:"engines"`
		ActivationEvents []string          `json:"activationEvents"`
		ExtensionKind    []string          `json:"extensionKind"`
		Main             string            `json:"main"`
		Contributes      struct {
			Keybindings []map[string]string `json:"keybindings"`
		} `json:"contributes"`
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "loom.loom-bridge-*", "package.json"))
	if len(matches) != 1 {
		t.Fatalf("installed %v", matches)
	}
	b, _ := os.ReadFile(matches[0])
	if err := json.Unmarshal(b, &pkg); err != nil {
		t.Fatal(err)
	}
	if pkg.Engines["vscode"] != "^1.90.0" || len(pkg.ActivationEvents) != 1 || pkg.ActivationEvents[0] != "onStartupFinished" || pkg.Main != "./extension.js" {
		t.Fatalf("manifest %s", b)
	}
	keys := map[string]string{}
	for _, k := range pkg.Contributes.Keybindings {
		keys[k["command"]] = k["mac"] + "|" + k["key"] + "|" + k["when"]
	}
	if keys["loom.sendToAgent"] != "cmd+l|ctrl+l|editorTextFocus" || !strings.HasPrefix(keys["loom.switchContext"], "ctrl+cmd+k|") ||
		!strings.HasPrefix(keys["loom.newTerminal"], "ctrl+cmd+t|") || !strings.HasPrefix(keys["loom.focusTerminal"], "ctrl+cmd+`|") ||
		keys["loom.reviewAgent"] != "cmd+shift+r|ctrl+shift+r|isMac && !inSearchEditor" {
		t.Fatalf("keybindings %v", keys)
	}
}

// TestBridgeConfigurationDefaults: the default settings (api.md v1.9,
// v1.10) are the extension's configurationDefaults, not a settings file.
func TestBridgeConfigurationDefaults(t *testing.T) {
	raw, err := fs.ReadFile(embeddedBridge(), "loom-bridge/package.json")
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Contributes struct {
			ConfigurationDefaults map[string]any `json:"configurationDefaults"`
		} `json:"contributes"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatal(err)
	}
	d := pkg.Contributes.ConfigurationDefaults
	if d["workbench.colorTheme"] != "Default Dark+" || d["git.blame.editorDecoration.enabled"] != true ||
		d["git.blame.editorDecoration.template"] != "${authorName} · ${authorDate} · ${hashShort} · ${subject}" ||
		d["git.blame.statusBarItem.enabled"] != true {
		t.Fatalf("configurationDefaults %v", d)
	}
	// No English Welcome page in Loom's editor (visual_audit #1). Walkthroughs
	// stay off through startupEditor; walkthroughs.openOnInstall is an
	// application-scope setting VS Code ignores in an extension's defaults
	// (measured in openvscode 1.109.5: inspect() keeps it true), so it must
	// not be listed as if it worked (TST-RF).
	if d["workbench.startupEditor"] != "none" {
		t.Fatalf("welcome defaults %v", d)
	}
	if _, ok := d["workbench.welcomePage.walkthroughs.openOnInstall"]; ok {
		t.Fatal("walkthroughs.openOnInstall has no effect as an extension default")
	}
	for _, f := range []string{"extension.js", "review.js", "review-client.js", "review-model.js"} {
		if _, err := fs.Stat(embeddedBridge(), "loom-bridge/"+f); err != nil {
			t.Fatalf("%s not embedded: %v", f, err)
		}
	}
}

func TestServerEnv(t *testing.T) {
	l := testEnv(t)
	t.Setenv("VSCODE_IPC_HOOK_CLI", "/tmp/x")
	t.Setenv("ELECTRON_RUN_AS_NODE", "1")
	t.Setenv("LOOM_BRIDGE_SOCKET", "/elsewhere")
	// What launched loomd (C1/C4): an Orca pane and the Claude in it.
	t.Setenv("ORCA_PANE_KEY", "pane")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", "/run/x.sock")
	env := strings.Join(serverEnv(l), "\n")
	for _, leak := range []string{"VSCODE_IPC_HOOK_CLI", "ELECTRON_RUN_AS_NODE", "/elsewhere", "ORCA_PANE_KEY", "CLAUDECODE", "CLAUDE_CODE_MESSAGING_SOCKET"} {
		if strings.Contains(env, leak) {
			t.Fatalf("env leaks %s: %s", leak, env)
		}
	}
	if !strings.Contains(env, "LOOM_BRIDGE_SOCKET="+l.BridgeSocket) {
		t.Fatal("no LOOM_BRIDGE_SOCKET")
	}
}

// Modules in subdirectories (loom-bridge/ext, api.md v1.16) are installed
// next to extension.js, so its require('./ext') resolves.
func TestInstallExtensionCopiesSubdirectories(t *testing.T) {
	dir := t.TempDir()
	src := bridgeFS("0.1.0", "v1")
	src["loom-bridge/ext/index.js"] = &fstest.MapFile{Data: []byte("idx")}
	src["loom-bridge/ext/model.js"] = &fstest.MapFile{Data: []byte("model")}
	if err := installExtensionFS(dir, src, "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"extension.js": "v1", "ext/index.js": "idx", "ext/model.js": "model"} {
		if b, _ := os.ReadFile(filepath.Join(dir, "loom.loom-bridge-0.1.0", filepath.FromSlash(name))); string(b) != want {
			t.Fatalf("%s = %q", name, b)
		}
	}
	if err := installExtensionFS(dir, embeddedBridge(), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "loom.loom-bridge-*", "extension.js"))
	if len(matches) != 1 {
		t.Fatalf("embedded extension.js not installed: %v", matches)
	}
}
