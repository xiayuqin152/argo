package channel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func downgradeChannels() []Info {
	specs := []Spec{
		{Name: "plain-forward", Kind: ToMac, Port: 4900},
		{Name: "plain-reverse", Kind: FromMac, Target: "127.0.0.1:8080"},
		{Name: "db", Kind: ToMac, Port: 5432, Target: "192.0.2.5:5432", LocalPort: 15432, Label: "测试库"},
		{Name: "web", Kind: ToMac, Port: 3000, LocalPort: 18080},
		{Name: "ipv6", Kind: ToMac, Port: 5432, Target: "[::1]:5432"},
		{Name: "caption", Kind: ToMac, Port: 8080, Label: "控制台"},
		{Name: "api", Kind: FromMac, Target: "127.0.0.1:8080", TCP: 18081, Label: "Mac API"},
		{Name: ADBName, Kind: ADB, Target: ADBTarget, Label: "手机"},
		{Name: HDC, Kind: HDC, Target: "127.0.0.1:8710", Label: "鸿蒙"},
		{Name: USBMux, Kind: USBMux, Target: USBMuxTarget, Label: "iPhone"},
		{Name: "phone-api", Kind: Phone, Port: 8080, Serial: "device", Label: "设备 API"},
	}
	list := make([]Info, 0, len(specs))
	for _, spec := range specs {
		list = append(list, Info{Spec: spec, Created: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)})
	}
	return list
}

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	dir := filepath.Join(root, "channels")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	want := downgradeChannels()
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		for _, info := range want {
			if err := CheckSpec(info.Spec); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.write(want); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := m.loadSaved()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Info{}
	for _, info := range got {
		byName[info.Name] = info
	}
	for _, info := range want[1:] { // previous release closed plain-forward
		if !reflect.DeepEqual(byName[info.Name], info) {
			t.Errorf("%s after previous-release save: %+v, want %+v", info.Name, byName[info.Name], info)
		}
	}
	if len(got) != len(want) || byName["legacy-added"].Port != 4901 || byName["plain-forward"].Name != "" {
		t.Fatalf("previous release's ordinary edit was not retained: %+v", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "channels.json" {
		t.Fatalf("unexpected quarantine/backup: %v, %v", entries, err)
	}
	// The round trip keeps the original bare-list file shape.
	b, err := os.ReadFile(m.stateFile())
	if err != nil {
		t.Fatal(err)
	}
	var disk []json.RawMessage
	if err := json.Unmarshal(b, &disk); err != nil || len(disk) != len(want) {
		t.Fatalf("saved shape: %s, %v", b, err)
	}
	t.Logf("all %d channels retained their targets, ports, labels and creation times", len(got))
}
