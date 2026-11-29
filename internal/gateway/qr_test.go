package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func matrixHash(q *QR) string {
	var b strings.Builder
	for y := 0; y < q.Size; y++ {
		for x := 0; x < q.Size; x++ {
			if q.Dark(x, y) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// The golden hashes were cross-checked module for module against
// rsc.io/qr's encoder (same text, level M and mask) for 360 codes from
// version 1 to 20; that check ran outside the repo to avoid the dependency.
func TestQRGolden(t *testing.T) {
	// the payload predates the prefix change; the hash is for exactly this text
	code := "loom1:198.51.100.2:6779:" + strings.Repeat("A", 43) + ":" + strings.Repeat("b", 22)
	for _, c := range []struct {
		text    string
		mask    int
		version int
		hash    string
	}{
		{"hi", 0, 1, "e89f4f948b7906c78640cf61ca931cde1ae2ac8f9b27ab2700b5c48a3f297ba3"},
		{code, 3, 6, "020d5ba8aec34b94d3114e041058928bba568b96baaee3ff6e7901abc5a9a986"},
		{strings.Repeat("x:y", 120), 6, 14, "a63c7ccfdb11fa425012a9f44a2be3b3b0e48615423999c0fbe8cf37044921f7"},
	} {
		q, err := EncodeQR(c.text, c.mask)
		if err != nil {
			t.Fatal(err)
		}
		if got := matrixHash(q); got != c.hash || (c.version != 0 && q.Version != c.version) {
			t.Errorf("%.20q mask %d: version %d hash %s", c.text, c.mask, q.Version, got)
		}
	}
}

func TestQRAutoMaskAndTerminal(t *testing.T) {
	q, err := EncodeQR("argo1:devbox:6779:"+strings.Repeat("A", 43)+":"+strings.Repeat("b", 22), -1)
	if err != nil {
		t.Fatal(err)
	}
	if q.Size != q.Version*4+17 || q.Mask < 0 || q.Mask > 7 {
		t.Fatalf("version %d size %d mask %d", q.Version, q.Size, q.Mask)
	}
	out := q.Terminal()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != (q.Size+8+1)/2 {
		t.Fatalf("%d lines for size %d", len(lines), q.Size)
	}
	if _, err := EncodeQR(strings.Repeat("x", 3000), -1); err == nil {
		t.Fatal("over-capacity text encoded")
	}
}
