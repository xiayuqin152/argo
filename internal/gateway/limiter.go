package gateway

import (
	"net/netip"
	"sync"
	"time"
)

// Failure limits per source IP (docs/api.md v1.14): more than 20 failures
// within a minute bans the address for 10 minutes. Failed TLS handshakes are
// counted apart, only for addresses no paired device uses (a Mac's own flaky
// network fails handshakes), against a higher limit: a stranger holding
// silent connections fails 16 handshakes every headerTimeout (96 a minute).
const (
	FailWindow   = time.Minute
	FailLimit    = 20
	TLSFailLimit = 60
	BanTime      = 10 * time.Minute
)

// ipKey is what failures are counted under: an IPv4 address as is, an IPv6
// address by its /64 (one subscriber owns a whole /64 and can rotate within
// it for free).
func ipKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Zone() != "" {
		return ip
	}
	if addr.Is4() {
		return ip
	}
	if addr.Is4In6() {
		return addr.Unmap().String()
	}
	p, _ := addr.Prefix(64)
	return p.String()
}

type ipState struct {
	fails  []time.Time
	tls    []time.Time // failed TLS handshakes of a stranger
	banned time.Time   // banned until
}

// limiter counts failed attempts (bad header, bad credentials, wrong
// pairing secret) per source IP.
type limiter struct {
	mu  sync.Mutex
	ips map[string]*ipState
}

func newLimiter() *limiter { return &limiter{ips: map[string]*ipState{}} }

// banned reports whether ip is banned at now.
func (l *limiter) banned(ip string, now time.Time) bool {
	return l.bannedKey(ipKey(ip), now)
}

func (l *limiter) bannedKey(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.ips[key]
	return s != nil && now.Before(s.banned)
}

// fail records one failure and reports whether it banned ip.
func (l *limiter) fail(ip string, now time.Time) bool {
	return l.count(ip, now, func(s *ipState) *[]time.Time { return &s.fails }, FailLimit)
}

// failTLS records a stranger's failed TLS handshake and reports whether it
// banned ip.
func (l *limiter) failTLS(ip string, now time.Time) bool {
	return l.count(ip, now, func(s *ipState) *[]time.Time { return &s.tls }, TLSFailLimit)
}

const maxLimiterIPs = 4096

func (l *limiter) count(ip string, now time.Time, list func(*ipState) *[]time.Time, limit int) bool {
	ip = ipKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.ips[ip]
	if s == nil {
		if len(l.ips) >= maxLimiterIPs {
			cut := now.Add(-FailWindow)
			for k, st := range l.ips {
				if !now.Before(st.banned) && len(st.fails) == 0 && len(st.tls) == 0 {
					delete(l.ips, k)
				} else if !now.Before(st.banned) && (len(st.fails) == 0 || !st.fails[len(st.fails)-1].After(cut)) && (len(st.tls) == 0 || !st.tls[len(st.tls)-1].After(cut)) {
					delete(l.ips, k)
				}
			}
			if len(l.ips) >= maxLimiterIPs {
				for k, st := range l.ips {
					if !now.Before(st.banned) {
						delete(l.ips, k)
						break
					}
				}
			}
			if len(l.ips) >= maxLimiterIPs {
				for k := range l.ips {
					delete(l.ips, k)
					break
				}
			}
		}
		s = &ipState{}
		l.ips[ip] = s
	}
	times := list(s)
	cut := now.Add(-FailWindow)
	kept := (*times)[:0]
	for _, t := range *times {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	*times = append(kept, now)
	if len(*times) > limit {
		s.banned = now.Add(BanTime)
		s.fails, s.tls = nil, nil
		return true
	}
	return false
}

// bannedUntil is the end of ip's ban, zero when it is not banned at now.
func (l *limiter) bannedUntil(ip string, now time.Time) time.Time {
	ip = ipKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.ips[ip]; s != nil && now.Before(s.banned) {
		return s.banned
	}
	return time.Time{}
}

// unban lifts ip's ban and forgets its failures; it reports whether ip was
// banned at now.
func (l *limiter) unban(ip string, now time.Time) bool {
	ip = ipKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.ips[ip]
	if s == nil || !now.Before(s.banned) {
		return false
	}
	delete(l.ips, ip)
	return true
}

// prune drops addresses with no recent failure and no ban.
func (l *limiter) prune(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-FailWindow)
	for ip, s := range l.ips {
		recent := len(s.fails) > 0 && s.fails[len(s.fails)-1].After(cut) ||
			len(s.tls) > 0 && s.tls[len(s.tls)-1].After(cut)
		if !recent && !now.Before(s.banned) {
			delete(l.ips, ip)
		}
	}
}

// Connections that have not authenticated yet (TLS handshake and header) are
// bounded: nothing about them is trusted, and each costs a goroutine and two
// file descriptors for up to headerTimeout. No address may hold more than
// MaxHandshakesPerIP. Addresses no paired device has authenticated from share
// MaxHandshakes-ReservedHandshakes, so a crowd of strangers cannot take the
// slots a paired Mac needs to reconnect.
const (
	MaxHandshakes      = 256
	MaxHandshakesPerIP = 16
	ReservedHandshakes = 64
)

type handshakeGate struct {
	mu        sync.Mutex
	total     int
	strangers int // slots held by addresses that are not known device addresses
	perIP     map[string]int
}

func newHandshakeGate() *handshakeGate {
	return &handshakeGate{perIP: map[string]int{}}
}

// acquire reserves a slot for ip; known says a paired device has
// authenticated from ip. ok is false when a limit is reached. release is
// idempotent.
func (g *handshakeGate) acquire(ip string, known bool) (release func(), ok bool) {
	return g.acquireKey(ipKey(ip), known)
}

func (g *handshakeGate) acquireKey(key string, known bool) (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total >= MaxHandshakes || g.perIP[key] >= MaxHandshakesPerIP {
		return nil, false
	}
	if !known && g.strangers >= MaxHandshakes-ReservedHandshakes {
		return nil, false
	}
	g.total++
	if !known {
		g.strangers++
	}
	g.perIP[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.total--
			if !known {
				g.strangers--
			}
			if g.perIP[key]--; g.perIP[key] <= 0 {
				delete(g.perIP, key)
			}
		})
	}, true
}

// KnownAddrTTL is how long an address stays known after a device last used
// it: a public exit used once does not give everyone behind it the reserved
// slots for good.
const KnownAddrTTL = 30 * 24 * time.Hour

// knownAddrs are the addresses (ipKey) paired devices have authenticated
// from in the last KnownAddrTTL, by device: each device's recent addresses in
// devices.json (loaded at Start, MaxDeviceAddrs per device) and every address
// a device authenticates or pairs from while the gateway runs (also written
// to devices.json). A known address is never closed at accept for a ban, so a
// Mac behind a shared exit address keeps working while a noisy neighbour is
// banned, and it may use the reserved pre-auth slots. It still has to
// authenticate. Revoking a device drops the addresses only it used.
type knownAddrs struct {
	mu sync.Mutex
	m  map[string]map[string]time.Time // ipKey → device id → last use
}

// add records that device used ip at last (a later time wins).
func (k *knownAddrs) add(ip, device string, last time.Time) {
	if ip == "" {
		return
	}
	k.addKey(ipKey(ip), device, last)
}

func (k *knownAddrs) addKey(key, device string, last time.Time) {
	if key == "" {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]map[string]time.Time{}
	}
	if k.m[key] == nil {
		k.m[key] = map[string]time.Time{}
	}
	if last.After(k.m[key][device]) {
		k.m[key][device] = last
	}
}

func fresh(last, now time.Time) bool { return now.Sub(last) < KnownAddrTTL }

func (k *knownAddrs) has(ip string, now time.Time) bool {
	return k.hasKey(ipKey(ip), now)
}

func (k *knownAddrs) hasKey(key string, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, last := range k.m[key] {
		if fresh(last, now) {
			return true
		}
	}
	return false
}

// hasDevice reports whether device is known at ip at now.
func (k *knownAddrs) hasDevice(ip, device string, now time.Time) bool {
	return k.hasDeviceKey(ipKey(ip), device, now)
}

func (k *knownAddrs) hasDeviceKey(key, device string, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	last, ok := k.m[key][device]
	return ok && fresh(last, now)
}

func (k *knownAddrs) removeDevice(device string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for key, devs := range k.m {
		delete(devs, device)
		if len(devs) == 0 {
			delete(k.m, key)
		}
	}
}

// prune drops the uses older than KnownAddrTTL.
func (k *knownAddrs) prune(now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for key, devs := range k.m {
		for dev, last := range devs {
			if !fresh(last, now) {
				delete(devs, dev)
			}
		}
		if len(devs) == 0 {
			delete(k.m, key)
		}
	}
}
