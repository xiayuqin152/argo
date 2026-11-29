package ptyd

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestTerminalCreatorWireAndManifestRoundTrip(t *testing.T) {
	creator := &TerminalCreator{Execution: "t1116-130936-f3dddacc", Name: "creator worker"}
	agent := json.RawMessage(`{"run":"lead-run"}`)
	spec := CreateSpec{Creator: creator, Agent: agent}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var decodedSpec CreateSpec
	if err := json.Unmarshal(data, &decodedSpec); err != nil {
		t.Fatal(err)
	}
	if decodedSpec.Creator == nil || *decodedSpec.Creator != *creator || string(decodedSpec.Agent) != string(agent) {
		t.Fatalf("creator and agent metadata must stay independent: %+v", decodedSpec)
	}

	path := filepath.Join(t.TempDir(), "ptyd-v1-terminals.json")
	entry := ManifestEntry{ID: "t1", WS: "w1", CWD: "/tmp", Created: time.Now().UTC(), Creator: creator, Agent: agent}
	if err := writeAtomic(path, manifestFile{Version: 1, Saved: time.Now().UTC(), Terminals: []ManifestEntry{entry}}); err != nil {
		t.Fatal(err)
	}
	decoded, err := readManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Terminals) != 1 || decoded.Terminals[0].Creator == nil || *decoded.Terminals[0].Creator != *creator {
		t.Fatalf("manifest lost creator: %+v", decoded.Terminals)
	}
	if compact(decoded.Terminals[0].Agent) != compact(agent) {
		t.Fatalf("manifest changed agent metadata: %s", decoded.Terminals[0].Agent)
	}
}

func TestTerminalCreatorForPeerOverridesWireOnlyForTaskOwner(t *testing.T) {
	supplied := &TerminalCreator{Execution: "forged", Name: "forged"}
	got, err := creatorForPeer(42, supplied, func(int) (providers.TaskMeta, bool, error) {
		return providers.TaskMeta{ID: "actual", Name: "actual worker"}, true, nil
	})
	if err != nil || got == nil || got.Execution != "actual" || got.Name != "actual worker" {
		t.Fatalf("task-owned peer must override wire provenance: %+v %v", got, err)
	}
	got, err = creatorForPeer(42, supplied, func(int) (providers.TaskMeta, bool, error) {
		return providers.TaskMeta{}, false, nil
	})
	if err != nil || got != supplied {
		t.Fatalf("unowned loomd restore provenance was not preserved: %+v %v", got, err)
	}
	if _, err := creatorForPeer(42, supplied, func(int) (providers.TaskMeta, bool, error) {
		return providers.TaskMeta{}, false, errors.New("owner read failed")
	}); err == nil {
		t.Fatal("owner resolution failure was hidden")
	}
}

func TestTerminalCreatorLegacyMetadataStaysUnrecorded(t *testing.T) {
	legacy := ManifestEntry{ID: "t-old", WS: "w1", CWD: "/tmp", Created: time.Now().UTC()}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ManifestEntry
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Creator != nil {
		t.Fatalf("legacy record invented a creator: %+v", decoded.Creator)
	}
	var info Info
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatal(err)
	}
	if info.Creator != nil {
		t.Fatalf("legacy Info invented a creator: %+v", info.Creator)
	}
}
