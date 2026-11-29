package gateway

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile/statefiletest"
)

// A2's device table has no version: it upgrades to 1 with every pairing
// intact (the token hashes are what lets a Mac in).
func TestA2DeviceTableUpgradesAndReadsBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "devices.json")
	raw := statefiletest.Install(t, "config/gateway/devices.json", path)
	var want deviceFile
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	d := OpenDevices(dir)
	df, err := d.read()
	if err != nil || len(df.Devices) != 1 || df.Devices[0].ID != want.Devices[0].ID || df.Devices[0].Hash != want.Devices[0].Hash || df.Devices[0].Name != "MacBook Pro" {
		t.Fatalf("read back %+v %v", df, err)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 1`) {
		t.Fatalf("not upgraded: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	if _, _, err := d.Add("第二台", time.Now()); err != nil {
		t.Fatal(err)
	}
	if list, _ := d.List(); len(list) != 2 {
		t.Fatalf("after add %+v", list)
	}
}
