package devicetools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVerifiedInstallBecomesTheActiveVersion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	archive := makeZip(t, map[string]string{"platform-tools/adb": "#!/bin/sh\n"})
	artifact := artifactFor(t, archive)
	spec := Spec{ID: "platform-tools", PublicID: "adb", Version: "1.0.0", ArchiveRoot: "platform-tools", BinRelPaths: []string{"adb"}, Platforms: map[Platform]Artifact{CurrentPlatform(): artifact}}
	if _, err := spec.Install(archive); err != nil {
		t.Fatal(err)
	}
	if err := spec.Activate(); err != nil {
		t.Fatal(err)
	}
	next := spec
	next.Version = "2.0.0"
	if err := next.Activate(); err == nil {
		t.Fatal("activated missing version")
	}
	if _, err := next.Install(archive); err != nil {
		t.Fatal(err)
	}
	if err := next.Activate(); err != nil {
		t.Fatal(err)
	}
	active, cfg, err := spec.Active()
	if err != nil || active.Version != "2.0.0" || cfg.Disabled || active.InstalledBinary("adb") == "" {
		t.Fatalf("active: %+v %+v %v", active, cfg, err)
	}
	path := filepath.Join(t.TempDir(), "custom-adb")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := Configure("adb", false, path); err != nil {
		t.Fatal(err)
	}
	_, cfg, err = spec.Active()
	if err != nil || !cfg.Disabled || cfg.Path != path {
		t.Fatalf("config: %+v %v", cfg, err)
	}
}

func TestToolVersionCannotEscapeTheDataDirectory(t *testing.T) {
	for _, version := range []string{"../escape", "x/../../escape", "..", "/tmp/tool"} {
		if _, err := (Spec{ID: "platform-tools", Version: version}).InstallDir(); err == nil {
			t.Fatalf("accepted %q", version)
		}
	}
}
