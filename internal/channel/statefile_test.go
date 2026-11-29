package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// Storage kinds protect fields an older serve would drop or misinterpret.
// They must never leak into live Specs (including the Mac announcements).
func TestChannelStorageKindsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec Spec
		kind string
	}{
		{"legacy forward", Spec{Name: "web", Kind: ToMac, Port: 3000}, ToMac},
		{"remote host", Spec{Name: "db", Kind: ToMac, Port: 5432, Target: "192.0.2.5:5432"}, "to-mac-v2"},
		{"ipv6 host", Spec{Name: "db", Kind: ToMac, Port: 5432, Target: "[::1]:5432"}, "to-mac-v2"},
		{"local port", Spec{Name: "web", Kind: ToMac, Port: 3000, LocalPort: 18080}, "to-mac-v2"},
		{"automatic port", Spec{Name: "web", Kind: ToMac, Port: 3000, LocalPort: -1}, "to-mac-v2"},
		{"forward label", Spec{Name: "web", Kind: ToMac, Port: 3000, Label: "前端"}, "to-mac-v2"},
		{"legacy reverse", Spec{Name: "api", Kind: FromMac, Target: "127.0.0.1:8080", TCP: 18081}, FromMac},
		{"reverse label", Spec{Name: "api", Kind: FromMac, Target: "127.0.0.1:8080", TCP: 18081, Label: "API"}, "from-mac-v2"},
		{"adb label", Spec{Name: ADBName, Kind: ADB, Target: ADBTarget, Label: "手机"}, "adb-v2"},
		{"hdc label", Spec{Name: HDC, Kind: HDC, Target: "127.0.0.1:8710", Label: "设备"}, "hdc-v2"},
		{"usbmux label", Spec{Name: USBMux, Kind: USBMux, Target: USBMuxTarget, Label: "设备"}, "usbmux-v2"},
		{"phone label", Spec{Name: "phone-web", Kind: Phone, Port: 8080, Serial: "device", Label: "页面"}, "phone-v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(Options{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckSpec(tc.spec); err != nil {
				t.Fatal(err)
			}
			want := []Info{{Spec: tc.spec, Created: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}}
			if err := m.write(want); err != nil {
				t.Fatal(err)
			}
			var disk []Info
			if err := json.Unmarshal(statefiletest.Read(t, m.stateFile()), &disk); err != nil {
				t.Fatal(err) // the file must still be a bare list
			}
			if len(disk) != 1 || disk[0].Kind != tc.kind {
				t.Fatalf("storage kind: %+v, want %q", disk, tc.kind)
			}
			if want[0].Kind != tc.spec.Kind {
				t.Fatal("saving changed the live kind")
			}
			got, err := m.loadSaved()
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("restored %+v, %v; want %+v", got, err, want)
			}
			// Already-written development records with the old kind remain readable;
			// their next save acquires the protective storage kind.
			legacy, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			statefiletest.Write(t, m.stateFile(), legacy)
			got, err = m.loadSaved()
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("legacy kind: %+v, %v", got, err)
			}
			if err := m.write(keepSpecs(got)); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(statefiletest.Read(t, m.stateFile()), &disk); err != nil || disk[0].Kind != tc.kind {
				t.Fatalf("legacy resave: %+v, %v", disk, err)
			}
			if q := statefiletest.Siblings(t, m.stateFile(), ".invalid"); len(q) != 0 {
				t.Fatalf("valid record quarantined: %v", q)
			}
		})
	}
}

func TestChannelStorageKindsValidateAndPreserveUnknownEntries(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	future := `{"name":"future","kind":"to-mac-v3","port":3000,"newField":{"x":1}}`
	statefiletest.Write(t, m.stateFile(), []byte(`[`+future+`,{"name":"bad","kind":"to-mac-v2","port":5432,"target":"bad"}]`))
	got, err := m.loadSaved()
	if err != nil || len(got) != 0 {
		t.Fatalf("restored invalid or unknown entries: %+v, %v", got, err)
	}
	q := statefiletest.Siblings(t, m.stateFile(), ".invalid-items-")
	if len(q) != 1 || !strings.Contains(string(statefiletest.Read(t, q[0])), `"bad"`) {
		t.Fatalf("invalid known v2 entry not isolated: %v", q)
	}
	var disk []json.RawMessage
	if err := json.Unmarshal(statefiletest.Read(t, m.stateFile()), &disk); err != nil || len(disk) != 1 {
		t.Fatalf("future entry lost: %s, %v", disk, err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, disk[0]); err != nil || compact.String() != future {
		t.Fatalf("future entry changed: %s, %v", disk[0], err)
	}
}

// readsLikeNext is how every build before D68 (integrate/argo-next 556439d9,
// channel.go Start) reads channels.json; any error there makes serve exit.
func readsLikeNext(b []byte) error {
	var saved []Info
	if err := json.Unmarshal(b, &saved); err != nil {
		return err
	}
	if len(saved) > maxChannels {
		return fmt.Errorf("over %d", maxChannels)
	}
	names := map[string]bool{}
	for _, info := range saved {
		if names[info.Name] {
			return fmt.Errorf("duplicate %q", info.Name)
		}
		names[info.Name] = true
		if err := CheckSpec(info.Spec); err != nil {
			return err
		}
	}
	return nil
}

// BG53-01: channels.json stays the bare list every earlier build reads — a
// rollback after this build ran must find a file the old serve can start
// with. The A2 sample restores unchanged and is not rewritten; a save writes
// the same shape.
func TestA2ChannelListRestoresAndStaysAList(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.Shutdown()
	p := filepath.Join(e.dir, "channels.json")
	raw := statefiletest.Install(t, "state/channels/channels.json", p)
	e.rev.set("mac-5", echoServer(t))
	m2, err := New(Options{Dir: e.dir, Mac: e.mac, Reverse: e.rev})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Start(); err != nil {
		t.Fatal(err)
	}
	defer m2.Shutdown()
	got := map[string]Info{}
	for _, info := range m2.List() {
		got[info.Name] = info
	}
	if got["mac-5"].Kind != FromMac || got["mac-5"].Target != "127.0.0.1:5" || got["dev-3000"].Kind != ToMac || got["dev-3000"].Port != 3000 || len(got) != 2 {
		t.Fatalf("restored %+v", got)
	}
	if !bytes.Equal(statefiletest.Read(t, p), raw) || len(statefiletest.Siblings(t, p, ".pre-v")) != 0 {
		t.Fatalf("A2 list rewritten on start: %s", statefiletest.Read(t, p))
	}
	if _, err := m2.Open(context.Background(), Spec{Name: "dev-4000", Kind: ToMac, Port: 4000}); err != nil {
		t.Fatal(err)
	}
	if err := readsLikeNext(statefiletest.Read(t, p)); err != nil {
		t.Fatalf("an earlier build cannot read the saved file: %v\n%s", err, statefiletest.Read(t, p))
	}
}

// BG54-02: an entry of a kind (or beyond the limit) a newer build added is
// that build's data: restored by none of this build's code, never set
// aside, and written back unchanged with every save.
func TestNewerChannelEntriesArePassedThrough(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.Shutdown()
	p := filepath.Join(e.dir, "channels.json")
	foreign := `{"name":"lark","kind":"feishu","target":"bot","created":"2026-11-05T14:28:42Z","extra":{"x":1}}`
	body := `[` + foreign + `,{"name":"dev","kind":"to-mac","port":3000,"created":"2026-11-05T14:28:42Z"}]`
	statefiletest.Write(t, p, []byte(body))
	m2, err := New(Options{Dir: e.dir, Mac: e.mac, Reverse: e.rev})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Start(); err != nil {
		t.Fatal(err)
	}
	defer m2.Shutdown()
	if l := m2.List(); len(l) != 1 || l[0].Name != "dev" {
		t.Fatalf("restored %+v", l)
	}
	if string(statefiletest.Read(t, p)) != body || len(statefiletest.Siblings(t, p, ".invalid")) != 0 {
		t.Fatalf("newer entry set aside or file rewritten: %s", statefiletest.Read(t, p))
	}
	found := false
	for _, w := range statefile.Warnings() {
		found = found || w.Component == "channels" && strings.Contains(w.Message, "lark")
	}
	if !found {
		t.Fatalf("skipped entry not reported: %+v", statefile.Warnings())
	}
	if _, err := m2.Open(context.Background(), Spec{Name: "lark", Kind: ToMac, Port: 4000}); err == nil {
		t.Fatal("a name held by a newer build's entry was reused")
	}
	if _, err := m2.Open(context.Background(), Spec{Name: "dev-4000", Kind: ToMac, Port: 4000}); err != nil {
		t.Fatal(err)
	}
	if err := m2.Close(context.Background(), "dev"); err != nil {
		t.Fatal(err)
	}
	var saved []json.RawMessage
	if err := json.Unmarshal(statefiletest.Read(t, p), &saved); err != nil || len(saved) != 2 {
		t.Fatalf("saved %s %v", statefiletest.Read(t, p), err)
	}
	var compact bytes.Buffer
	for _, item := range saved {
		compact.Reset()
		json.Compact(&compact, item)
		if compact.String() == foreign {
			return
		}
	}
	t.Fatalf("newer entry not written back verbatim: %s", statefiletest.Read(t, p))
}
