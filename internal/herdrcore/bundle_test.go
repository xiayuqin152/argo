//go:build herdrcorebundle

package herdrcore

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBundledSeedOverlayExtractsVerifiedRelease(t *testing.T) {
	invalidateProbeCache()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("ARGO_HERDR_CORE_SEED", "")
	t.Setenv("ARGO_HERDR_CORE_BIN", "")

	bin, err := EnsureSeed()
	if err != nil {
		t.Fatalf("EnsureSeed with herdrcorebundle: %v", err)
	}
	if !strings.Contains(bin, "seed-"+PinnedVersion+"-") {
		t.Fatalf("expected extracted seed path under seed-%s-*, got %q", PinnedVersion, bin)
	}
	info, err := ProbeBinary(bin)
	if err != nil {
		t.Fatalf("ProbeBinary(seed): %v", err)
	}
	if info.Version != PinnedVersion || info.Generation != RequiredGeneration {
		t.Fatalf("unexpected bundled seed info: %+v", info)
	}
}
