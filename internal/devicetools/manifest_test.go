package devicetools

import "testing"

func TestParseManifest(t *testing.T) {
	raw := []byte(`{
		"schemaVersion": 1,
		"tools": {
			"platform-tools": {
				"version": "38.0.0",
				"platforms": {"linux-amd64": {"url": "https://x/p.zip", "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "size": 123}}
			}
		}
	}`)
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion != 1 || m.Tools["platform-tools"].Version != "38.0.0" {
		t.Fatalf("parsed wrong: %+v", m)
	}

	for _, bad := range []string{
		`{"schemaVersion":2,"tools":{}}`,       // unsupported schema
		`{"schemaVersion":1,"tools":{}}`,       // empty
		`{"schemaVersion":1,"tools":{"x":{}}}`, // missing version
		`not json`,
	} {
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Fatalf("accepted bad manifest: %s", bad)
		}
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		cand, cur string
		want      int // sign
	}{
		{"38.0.0", "37.0.1", 1},
		{"37.0.1", "38.0.0", -1},
		{"37.0.1", "37.0.1", 0},
		{"37.1.0", "37.0.9", 1},
		{"37.0", "37.0.0", 0},
	}
	for _, c := range cases {
		got := CompareVersion(c.cand, c.cur)
		if (got > 0) != (c.want > 0) || (got < 0) != (c.want < 0) || (got == 0) != (c.want == 0) {
			t.Fatalf("CompareVersion(%s,%s)=%d want sign %d", c.cand, c.cur, got, c.want)
		}
	}
}

func TestCheckUpdate(t *testing.T) {
	spec := Spec{ID: "platform-tools", Version: "37.0.1",
		Platforms: map[Platform]Artifact{{GOOS: "linux", GOARCH: "amd64"}: {}}}
	m := Manifest{SchemaVersion: 1, Tools: map[string]ManifestTool{
		"platform-tools": {Version: "38.0.0", Platforms: map[string]ManifestArc{
			"linux-amd64": {URL: "u", SHA256: "h", Size: 1},
		}},
	}}
	up, err := m.CheckUpdate(spec)
	if err != nil {
		t.Fatal(err)
	}
	if up == nil || up.Version != "38.0.0" || up.Arc.URL != "u" {
		t.Fatalf("update not detected: %+v", up)
	}

	// Same version → no update.
	same := Manifest{SchemaVersion: 1, Tools: map[string]ManifestTool{
		"platform-tools": {Version: "37.0.1", Platforms: m.Tools["platform-tools"].Platforms}}}
	if u, _ := same.CheckUpdate(spec); u != nil {
		t.Fatal("same version reported as update")
	}

	// Unknown tool → nil, not error.
	other := Spec{ID: "nope", Version: "1.0.0"}
	if u, _ := m.CheckUpdate(other); u != nil {
		t.Fatal("unknown tool should have no update")
	}

	// Newer version but no archive for this platform → error.
	noArc := Manifest{SchemaVersion: 1, Tools: map[string]ManifestTool{
		"platform-tools": {Version: "39.0.0", Platforms: map[string]ManifestArc{
			"darwin-arm64": {URL: "u", SHA256: "h"},
		}}}}
	if _, err := noArc.CheckUpdate(spec); err == nil {
		t.Fatal("expected error when platform archive missing")
	}
}

func TestManifestRejectsUnsafeArtifactsAndNewerAppRequirements(t *testing.T) {
	for _, raw := range []string{
		`{"schemaVersion":1,"tools":{"platform-tools":{"version":"../escape"}}}`,
		`{"schemaVersion":1,"tools":{"platform-tools":{"version":"38.0.0","platforms":{"darwin-arm64":{"url":"http://x/a.zip","sha256":"abc","size":1}}}}}`,
	} {
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Fatal("unsafe manifest accepted")
		}
	}
	manifest := Manifest{SchemaVersion: 1, Tools: map[string]ManifestTool{"adb": {Version: "38.0.0", MinAppVersion: "1.0.0"}}}
	if _, err := manifest.CheckUpdate(Spec{ID: "adb", Version: "37.0.1"}, "0.1.0"); err == nil {
		t.Fatal("minimum app version was ignored")
	}
}
