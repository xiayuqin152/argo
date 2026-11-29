package ports

import "testing"

func TestParseRange(t *testing.T) {
	for _, c := range []struct {
		in        string
		low, high int
		ok        bool
	}{
		{"32768\t60999\n", 32768, 60999, true},
		{"10000 65535", 10000, 65535, true},
		{"", 0, 0, false},
		{"32768", 0, 0, false},
		{"a b", 0, 0, false},
		{"1 2 3", 0, 0, false},
	} {
		low, high, ok := parseRange(c.in)
		if ok != c.ok || (ok && (low != c.low || high != c.high)) {
			t.Errorf("parseRange(%q) = %d %d %v", c.in, low, high, ok)
		}
	}
}
