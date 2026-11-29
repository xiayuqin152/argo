package devicetools

import "testing"

func TestRegistryBuiltinAndDownloadable(t *testing.T) {
	r := NewRegistry()
	r.MarkBuiltin("usbmux")
	r.Register(Spec{
		ID: "platform-tools", PublicID: "adb", Version: "37.0.1", ArchiveRoot: "platform-tools",
		BinRelPaths: []string{"adb"},
		Platforms:   map[Platform]Artifact{CurrentPlatform(): {URL: "u", SHA256: "h"}},
	})

	list := r.List()
	if len(list) != 2 {
		t.Fatalf("want 2 plugins, got %d: %+v", len(list), list)
	}
	// Sorted by public ID: adb before usbmux.
	if list[0].ID != "adb" || list[1].ID != "usbmux" {
		t.Fatalf("wrong order: %s, %s", list[0].ID, list[1].ID)
	}

	ios := r.Plugin("usbmux")
	if !ios.Builtin || ios.Source != "builtin" || ios.Platform != "ios" {
		t.Fatalf("usbmux not builtin/ios: %+v", ios)
	}

	adb := r.Plugin("platform-tools") // lookup by on-disk ID still works
	if adb.ID != "adb" || adb.Builtin || adb.Platform != "android" || !adb.Supported {
		t.Fatalf("adb wrong metadata: %+v", adb)
	}
	// No install in the test env: resolves to missing or PATH, never builtin.
	if adb.Source == "builtin" {
		t.Fatalf("downloadable tool reported builtin: %+v", adb)
	}

	if got := r.Plugin("nope"); got.Supported || got.Source != "missing" {
		t.Fatalf("unknown plugin wrong: %+v", got)
	}
}

func TestRegistrySpecLookup(t *testing.T) {
	r := NewRegistry()
	s := Spec{ID: "x", Version: "1", Platforms: map[Platform]Artifact{CurrentPlatform(): {}}}
	r.Register(s)
	got, ok := r.Spec("x")
	if !ok || got.ID != "x" {
		t.Fatal("spec lookup failed")
	}
	if _, ok := r.Spec("usbmux"); ok {
		t.Fatal("builtin should not expose a downloadable spec")
	}
}
