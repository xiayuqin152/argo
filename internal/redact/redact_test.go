package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The table is shared with the Mac shell's masker (DiagMasker) so the two
// can never drift: mac/Tests/LoomKitTests/Fixtures/redact.json.
func TestText(t *testing.T) {
	raw, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/redact.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct{ Name, In, Out string }
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Cases) == 0 {
		t.Fatalf("fixture: %d cases, %v", len(doc.Cases), err)
	}
	for _, c := range doc.Cases {
		if got := Text(c.In); got != c.Out {
			t.Errorf("%s: Text(%q)\n got %q\nwant %q", c.Name, c.In, got, c.Out)
		}
		if Contains(c.In) != (c.In != c.Out) {
			t.Errorf("%s: Contains = %v", c.Name, !(c.In != c.Out))
		}
	}
}

// A caller that shortens first cuts the token into a shape no rule knows.
// Masking first keeps the cut-off text free of the credential, also when the
// cut lands inside a multibyte character before it.
func TestMaskBeforeClip(t *testing.T) {
	in := strings.Repeat("测", 290) + " sk-ant-api03-AbCdEfGhIjKlMnOpQr"
	masked := []rune(Text(in))
	if len(masked) > 300 {
		masked = masked[:300]
	}
	if got := string(masked); strings.Contains(got, "AbCd") || !strings.HasSuffix(got, Mask) {
		t.Fatalf("masked then clipped = %q", got[len(got)-20:])
	}
}

func TestPrivateKeyMaskIsIdempotent(t *testing.T) {
	for _, text := range []string{
		"-----BEGIN PRIVATE KEY-----",
		"-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("a", 64) + "\n-----END RSA PRIVATE KEY-----",
		pemMask,
	} {
		masked := Text(text)
		if masked != pemMask || Text(masked) != masked || Text(Text(masked)) != masked {
			t.Errorf("repeated masking changed a private key marker: %q", masked)
		}
	}
}
