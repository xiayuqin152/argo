package gateway

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

// Pairing rules (docs/api.md v1.14).
const (
	PairTTL         = 10 * time.Minute
	PairMaxFailures = 5  // wrong secrets one source address may try per code
	PairMaxTotal    = 50 // wrong secrets from all addresses that void a code
	codePrefix      = "argo1:"
	// legacyCodePrefix is what a remote still running Argo 1.0.9 prints. A
	// new Mac pairs with such a remote before it can push the upgrade (the
	// pairing is what lets it connect at all), so parsing must read both;
	// this is the only place that does.
	legacyCodePrefix = "loom1:"
)

// Code is a parsed pairing code
// argo1:<host>:<port>:<fingerprint base64url>:<secret base64url, 128 bits>.
// An IPv6 host is written in brackets.
type Code struct {
	Host        string
	Port        int
	Fingerprint string
	Secret      string
}

func (c Code) String() string {
	host := c.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s%s:%d:%s:%s", codePrefix, host, c.Port, c.Fingerprint, c.Secret)
}

// normalizePairingHost keeps the address shared by PairInfo and the printed
// code as a raw host (including a literal IPv6 zone, never URI-unescaped).
// ASCII names retain their spelling. Unicode DNS uses the same pipeline as
// Swift: NFC, Unicode lowercase, then UTS #46 non-transitional lookup to A-labels.
func normalizePairingHost(host string) (string, error) {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	// IP literals keep their original spelling, including a Unicode zone.
	if _, err := netip.ParseAddr(host); err == nil {
		return host, nil
	}
	if strings.IndexFunc(host, func(r rune) bool { return r > 127 }) < 0 {
		return host, nil
	}
	host = cases.Lower(language.Und).String(norm.NFC.String(host))
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", fmt.Errorf("配对主机名无效: %w", err)
	}
	return ascii, nil
}

// ParseCode parses a pairing code. The last three fields have no colons, so
// the host is everything between the prefix and them.
func ParseCode(s string) (Code, error) {
	s = strings.TrimSpace(s)
	rest, ok := strings.CutPrefix(s, codePrefix)
	if !ok {
		rest, ok = strings.CutPrefix(s, legacyCodePrefix)
	}
	if !ok {
		return Code{}, errors.New("配对码应以 argo1: 开头")
	}
	parts := strings.Split(rest, ":")
	if len(parts) < 4 {
		return Code{}, errors.New("配对码字段不全")
	}
	n := len(parts)
	host := strings.Join(parts[:n-3], ":")
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	port, err := strconv.Atoi(parts[n-3])
	if err != nil || port < 1 || port > 65535 {
		return Code{}, errors.New("配对码端口无效")
	}
	fp, secret := parts[n-2], parts[n-1]
	if b, err := base64.RawURLEncoding.DecodeString(fp); err != nil || len(b) != 32 {
		return Code{}, errors.New("配对码证书指纹无效")
	}
	if b, err := base64.RawURLEncoding.DecodeString(secret); err != nil || len(b) != 16 {
		return Code{}, errors.New("配对码密钥无效")
	}
	if host == "" {
		return Code{}, errors.New("配对码缺少主机")
	}
	return Code{Host: host, Port: port, Fingerprint: fp, Secret: secret}, nil
}

// pairing holds the one active pairing secret; a new `loomd pair`
// replaces the previous one.
type pairing struct {
	mu       sync.Mutex
	secret   string
	expires  time.Time
	failures int            // all addresses
	perIP    map[string]int // by ipKey
}

func (p *pairing) issue(now time.Time) (string, time.Time, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.secret = base64.RawURLEncoding.EncodeToString(raw)
	p.expires = now.Add(PairTTL)
	p.failures = 0
	p.perIP = map[string]int{}
	return p.secret, p.expires, nil
}

var (
	errPairNone    = errors.New("没有有效的配对码：在远程上执行 argo pair 取得新码")
	errPairExpired = errors.New("配对码已过期：在远程上执行 argo pair 取得新码")
	errPairWrong   = errors.New("配对码不对")
	errPairTooMany = errors.New("这个地址对当前配对码的尝试次数过多")
)

// consume checks a presented secret from ip. A match uses the code up. A
// mismatch counts against the sender's address: its fifth stops that address
// (right or wrong, it gets nothing more from this code), so a stranger cannot
// void the code the user holds. Only PairMaxTotal mismatches from many
// addresses void it.
func (p *pairing) consume(secret, ip string, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.secret == "" {
		return errPairNone
	}
	if !now.Before(p.expires) {
		p.secret = ""
		return errPairExpired
	}
	key := ipKey(ip)
	if p.perIP[key] >= PairMaxFailures {
		return errPairTooMany
	}
	if subtle.ConstantTimeCompare([]byte(secret), []byte(p.secret)) != 1 {
		p.perIP[key]++
		p.failures++
		if p.failures >= PairMaxTotal {
			p.secret = ""
		}
		return errPairWrong
	}
	p.secret = ""
	return nil
}

func pairingIPHost(ip net.IP, zone string) string {
	host := ip.String()
	if zone != "" {
		host += "%" + zone
	}
	return host
}

// advertisedHost picks the address to put in a pairing code: the listen
// host when it names one, else this machine's address on its default route
// (a UDP "connect" sends nothing), else the hostname.
func advertisedHost(listen net.Addr) string {
	if tcp, ok := listen.(*net.TCPAddr); ok && tcp.IP != nil && !tcp.IP.IsUnspecified() {
		return pairingIPHost(tcp.IP, tcp.Zone)
	}
	for _, probe := range []string{"192.0.2.1:9", "[fd00::1]:9"} {
		if c, err := net.Dial("udp", probe); err == nil {
			addr := c.LocalAddr().(*net.UDPAddr)
			c.Close()
			if !addr.IP.IsLoopback() && !addr.IP.IsUnspecified() {
				return pairingIPHost(addr.IP, addr.Zone)
			}
		}
	}
	host, _ := osHostname()
	return host
}
