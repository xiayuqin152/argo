package ios

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestMarshalAndParsePlistRoundTrip(t *testing.T) {
	in := PlistDict{
		"MessageType": "QueryType",
		"Number":      int64(0),
		"Enabled":     true,
		"Nested":      PlistDict{"Port": int64(49152)},
	}
	raw, err := marshalPlist(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := parsePlist(raw)
	if err != nil {
		t.Fatalf("parse: %v\nraw=%s", err, raw)
	}
	if plistString(out, "MessageType") != "QueryType" {
		t.Fatalf("MessageType wrong: %v", out)
	}
	if plistInt(out, "Number") != 0 || out["Enabled"] != true {
		t.Fatalf("scalar fields wrong: %v", out)
	}
	nested, ok := out["Nested"].(map[string]any)
	if !ok || plistInt(nested, "Port") != 49152 {
		t.Fatalf("nested dict wrong: %v", out["Nested"])
	}
}

func TestFrameUsbmuxHeader(t *testing.T) {
	payload := []byte("<plist/>")
	frame := frameUsbmux(payload, 7)
	if len(frame) != 16+len(payload) {
		t.Fatalf("frame size %d", len(frame))
	}
	if binary.LittleEndian.Uint32(frame[0:4]) != uint32(len(frame)) {
		t.Fatal("total size field wrong")
	}
	if binary.LittleEndian.Uint32(frame[4:8]) != 1 || binary.LittleEndian.Uint32(frame[8:12]) != 8 {
		t.Fatal("version/message fields wrong")
	}
	if binary.LittleEndian.Uint32(frame[12:16]) != 7 {
		t.Fatal("tag not echoed")
	}
	if !bytes.Equal(frame[16:], payload) {
		t.Fatal("payload mismatch")
	}
}

// fakeReader returns one frame's bytes across several small reads to prove
// readUsbmuxFrame accumulates partial reads.
type fakeReader struct{ data []byte }

func (f *fakeReader) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, nil
	}
	n := 1
	if len(f.data) < n {
		n = len(f.data)
	}
	copy(p, f.data[:n])
	f.data = f.data[n:]
	return n, nil
}

func TestReadUsbmuxFrameAccumulatesPartialReads(t *testing.T) {
	payload, err := marshalPlist(PlistDict{"MessageType": "Result"})
	if err != nil {
		t.Fatal(err)
	}
	frame := frameUsbmux(payload, 1)
	got, err := readUsbmuxFrame(&fakeReader{data: frame})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload not reassembled: %q vs %q", got, payload)
	}
}

func TestReadUsbmuxRejectsBadFrame(t *testing.T) {
	bad := make([]byte, 16)
	binary.LittleEndian.PutUint32(bad[0:4], 8) // size smaller than header
	if _, err := readUsbmuxFrame(&fakeReader{data: bad}); err == nil {
		t.Fatal("accepted undersized frame")
	}
}
