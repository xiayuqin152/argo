package ports

import "testing"

func TestParseLsofName(t *testing.T) {
	cases := []struct {
		in       string
		port     int
		address  string
		loopback bool
		ok       bool
	}{
		{"*:8080", 8080, "0.0.0.0", false, true},
		{"127.0.0.1:3000", 3000, "127.0.0.1", true, true},
		{"[::1]:8080", 8080, "::1", true, true},
		{"[::]:8080", 8080, "::", false, true},
		{"127.0.0.1:8080->1.2.3.4:5555", 8080, "127.0.0.1", true, true},
		{"*:0", 0, "", false, false},
		{"nonsense", 0, "", false, false},
		{"example.com:8080", 0, "", false, false},
	}
	for _, c := range cases {
		port, address, loopback, ok := parseLsofName(c.in)
		if ok != c.ok || port != c.port || address != c.address || loopback != c.loopback {
			t.Errorf("%q: got (%d,%q,%v,%v), want (%d,%q,%v,%v)", c.in, port, address, loopback, ok, c.port, c.address, c.loopback, c.ok)
		}
	}
}
