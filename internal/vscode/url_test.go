package vscode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestOpenURLAppearanceIsPrivateToEachFrame(t *testing.T) {
	dir := t.TempDir()
	l := Layout{Workspaces: filepath.Join(dir, "workspaces"), UserData: filepath.Join(dir, "user")}
	for _, path := range []string{l.Workspaces, filepath.Join(l.UserData, "User")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	userSettings := filepath.Join(l.UserData, "User", "settings.json")
	user := []byte(`{"window.autoDetectColorScheme":false,"workbench.colorTheme":"My Theme"}`)
	if err := os.WriteFile(userSettings, user, 0600); err != nil {
		t.Fatal(err)
	}
	m := &Manager{layout: l, reg: &registry{file: filepath.Join(l.Workspaces, "index.json")}}
	m.hub = &hub{m: m}
	want := map[string]any{
		"loom.workspaceId":                   "w",
		"workbench.colorTheme":               "Default Dark+",
		"window.autoDetectColorScheme":       true,
		"workbench.preferredDarkColorTheme":  "Default Dark+",
		"workbench.preferredLightColorTheme": "Default Light+",
	}
	var first string
	for _, frame := range []string{"first", "second", "first"} {
		_, scope, _, err := m.openURL("w", "root", []Root{{Path: dir}}, frame)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(scope) != l.Workspaces {
			t.Fatalf("appearance escaped Argo's private workspaces: %s", scope)
		}
		if first == "" {
			first = scope
		} else if (frame == "first") != (scope == first) {
			t.Fatalf("frame scope was shared or changed on reopen: %s %s", frame, scope)
		}
		doc, _ := readWorkspaceFile(t, scope)
		if !reflect.DeepEqual(doc.Settings, want) {
			t.Fatalf("private appearance settings: %#v", doc.Settings)
		}
	}
	if got, err := os.ReadFile(userSettings); err != nil || string(got) != string(user) {
		t.Fatalf("user settings changed: %s %v", got, err)
	}
}

// readWorkspaceFile decodes a .code-workspace file both typed and raw.
func readWorkspaceFile(t *testing.T, file string) (workspaceFile, map[string]any) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc workspaceFile
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	return doc, raw
}
