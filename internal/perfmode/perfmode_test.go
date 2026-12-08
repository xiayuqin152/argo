package perfmode

import "testing"

func TestParseAndRefresh(t *testing.T) {
	t.Cleanup(func() { Refresh() })

	for _, tc := range []struct {
		raw  string
		want Mode
	}{
		{"", High},
		{"high", High},
		{"HIGH", High},
		{"eco", Eco},
		{"  ECO \n", Eco},
		{"unknown", High},
	} {
		if got := Parse(tc.raw); got != tc.want {
			t.Errorf("Parse(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	t.Setenv(EnvVar, "")
	if got := Refresh(); got != High || IsEco() {
		t.Fatalf("default mode = %q isEco=%v, want high/false", got, IsEco())
	}
	if got := Pick(128, 40); got != 128 {
		t.Fatalf("Pick high = %d, want 128", got)
	}

	t.Setenv(EnvVar, "eco")
	if got := Refresh(); got != Eco || !IsEco() {
		t.Fatalf("eco mode = %q isEco=%v, want eco/true", got, IsEco())
	}
	if got := Pick(128, 40); got != 40 {
		t.Fatalf("Pick eco = %d, want 40", got)
	}

	t.Setenv(EnvVar, "bogus")
	if got := Refresh(); got != High || IsEco() {
		t.Fatalf("invalid env fallback = %q isEco=%v, want high/false", got, IsEco())
	}
}
