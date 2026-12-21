package gateway

import (
	"net"
	"strings"
	"testing"
	"time"
)

// NewPairing only needs the address; no socket or network interface is opened.
type pairingHostListener struct {
	net.Listener
	addr *net.TCPAddr
}

func (l pairingHostListener) Addr() net.Addr { return l.addr }

func TestInvalidPairingHostKeepsPreviousCode(t *testing.T) {
	g := &Gateway{
		ln: pairingHostListener{addr: &net.TCPAddr{Port: 6779}},
		fp: strings.Repeat("A", 43), o: Options{Now: time.Now},
	}
	info, err := g.NewPairing("devbox")
	if err != nil {
		t.Fatal(err)
	}
	code, err := ParseCode(info.Code)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"[]", "[::1", "devbox:6779", "https://devbox"} {
		if _, err := g.NewPairing(host); err == nil {
			t.Errorf("issued a code for invalid host %q", host)
		}
	}
	if err := g.pair.consume(code.Secret, "127.0.0.1", time.Now()); err != nil {
		t.Fatalf("previous code after invalid host: %v", err)
	}
}

func TestNewPairingPreservesIPLiteralZones(t *testing.T) {
	for _, zone := range []string{"en0", "EN0", "25en0", "25", "2525en0", "2525", "网卡", "EnÉ", "EnE\u0301"} {
		host := "fe80::1%" + zone
		for _, input := range []struct{ name, host string }{
			{"explicit", host}, {"bracketed", "[" + host + "]"}, {"advertised", ""},
		} {
			t.Run(zone+"/"+input.name, func(t *testing.T) {
				g := &Gateway{
					ln: pairingHostListener{addr: &net.TCPAddr{IP: net.ParseIP("fe80::1"), Zone: zone, Port: 25630}},
					fp: strings.Repeat("A", 43), o: Options{Now: time.Now},
				}
				info, err := g.NewPairing(input.host)
				if err != nil {
					t.Fatalf("NewPairing(%q) for %q: %v", input.host, host, err)
				}
				parsed, err := ParseCode(info.Code)
				if err != nil || info.Host != host || parsed.Host != host {
					t.Fatalf("raw host changed: want=%q info=%q parsed=%q err=%v", host, info.Host, parsed.Host, err)
				}
				again, err := normalizePairingHost(parsed.Host)
				if err != nil || again != host {
					t.Fatalf("normalization changed on repeat: want=%q got=%q err=%v", host, again, err)
				}
			})
		}
	}
}
