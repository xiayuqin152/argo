package channel

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This driver compiles against the previous release's unmodified Manager.
// It neither declares a substitute old schema nor simulates passthrough.
func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	v2 := os.Getenv("ARGO_DOWNGRADE_PREV_CHANNEL_V2") == "1"
	if root == "" || release == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	m, err := New(Options{Dir: filepath.Join(root, "channels")})
	if err != nil {
		t.Fatal(err)
	}
	list, err := m.loadSaved()
	if err != nil {
		t.Fatal(err)
	}
	// The release's own entry-kind support decides the split: 1.0.11 knows the
	// *-v2 kinds, 1.0.10 keeps those entries foreign and writes them verbatim.
	kept, foreign := 2, 9
	if v2 {
		kept, foreign = 11, 0
	}
	if len(list) != kept || list[0].Name != "plain-forward" || list[1].Name != "plain-reverse" {
		t.Fatalf("%s must restore %d entries starting with the legacy pair: %+v", release, kept, list)
	}
	if len(m.foreign) != foreign {
		t.Fatalf("%s must preserve %d newer entries: %d", release, foreign, len(m.foreign))
	}
	// An ordinary old-version save closes one legacy channel and adds another.
	list = append(list[1:], Info{Spec: Spec{Name: "legacy-added", Kind: ToMac, Port: 4901}, Created: time.Now().UTC()})
	if err := m.write(keepSpecs(list)); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s read and wrote channels.json natively (%d restored, %d newer entries preserved)", release, kept, foreign)
}
