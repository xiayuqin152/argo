package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/statefile"
)

// Device is one paired Mac. Only the SHA-256 of its token is stored.
type Device struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Hash     string    `json:"hash"` // hex SHA-256 of the device token
	Created  time.Time `json:"created"`
	LastSeen time.Time `json:"lastSeen,omitzero"`
	// Addrs are the source addresses (ipKey) the device authenticated from,
	// most recent first, at most MaxDeviceAddrs. The gateway treats them as
	// known device addresses from its next start on (knownAddrs), before the
	// device has authenticated again.
	Addrs []DeviceAddr `json:"addrs,omitempty"`
}

// DeviceAddr is one address a device authenticated from and when it last
// did.
type DeviceAddr struct {
	Addr string    `json:"addr"`
	Last time.Time `json:"last"`
}

// MaxDeviceAddrs is how many recent addresses a device keeps: enough for
// office, home, phone tethering and a VPN or two.
const MaxDeviceAddrs = 8

// noteAddr moves ip to the front of the device's addresses with time now.
func (dev *Device) noteAddr(ip string, now time.Time) {
	if ip == "" {
		return
	}
	key := ipKey(ip)
	out := []DeviceAddr{{Addr: key, Last: now.UTC()}}
	for _, a := range dev.Addrs {
		if a.Addr != key && len(out) < MaxDeviceAddrs {
			out = append(out, a)
		}
	}
	dev.Addrs = out
}

type deviceFile struct {
	Version int      `json:"version"`
	Devices []Device `json:"devices"`
}

// devicesKind is devices.json (D68); A2 wrote it without a version. An
// unreadable table stays in place and every connection fails as a server
// error (never as an auth failure, which would make the Mac drop its
// pairing), until the file is restored (loomd state restore gateway).
var devicesKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "gateway-devices", Class: "gateway", Label: "已配对设备表",
	Root: statefile.ConfigRoot, Glob: "gateway/devices.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}}, InPlace: true,
})

type deviceStamp struct {
	dev   uint64
	ino   uint64
	size  int64
	mtime int64
	mode  os.FileMode
}

type cachedDeviceHash struct {
	raw [sha256.Size]byte
	ok  bool
}

// Devices is devices.json (0600) in the gateway directory. Every call checks
// file permissions and stat metadata so `loomd devices revoke` run while serve
// is down (or up) is seen immediately, while steady-state reads reuse the
// cached parsed table without re-reading or unmarshaling on every stream.
type Devices struct {
	path string

	mu     sync.Mutex
	cached bool
	stamp  deviceStamp
	file   deviceFile
	hashes []cachedDeviceHash
}

// ErrNoDevice is returned for an unknown device id.
var ErrNoDevice = errors.New("没有这个设备")

func newDevices(dir string) *Devices { return &Devices{path: filepath.Join(dir, "devices.json")} }

// OpenDevices opens the device table in the gateway directory dir (see
// Dir), for the CLI.
func OpenDevices(dir string) *Devices { return newDevices(dir) }

func (d *Devices) lock() (func(), error) {
	f, err := os.OpenFile(d.path+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func statAndCheckDeviceFile(path string) (deviceStamp, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return deviceStamp{}, false, nil
	}
	if err != nil {
		return deviceStamp{}, false, err
	}
	checkInfo := info
	if info.Mode()&os.ModeSymlink != 0 {
		targetInfo, serr := os.Stat(path)
		if errors.Is(serr, os.ErrNotExist) {
			return deviceStamp{}, false, nil
		}
		if serr != nil {
			return deviceStamp{}, false, serr
		}
		checkInfo = targetInfo
	}
	if err := checkPrivateFileInfo(path, checkInfo); err != nil {
		return deviceStamp{}, true, err
	}
	var dev, ino uint64
	if st, ok := checkInfo.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(st.Dev), uint64(st.Ino)
	}
	if info != checkInfo {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			ino ^= uint64(st.Ino)
		}
	}
	return deviceStamp{
		dev:   dev,
		ino:   ino,
		size:  checkInfo.Size(),
		mtime: checkInfo.ModTime().UnixNano(),
		mode:  checkInfo.Mode(),
	}, true, nil
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func decodeDeviceHashes(devs []Device) []cachedDeviceHash {
	out := make([]cachedDeviceHash, len(devs))
	for i, dev := range devs {
		if len(dev.Hash) == sha256.Size*2 && isLowerHex(dev.Hash) {
			if n, err := hex.Decode(out[i].raw[:], []byte(dev.Hash)); err == nil && n == sha256.Size {
				out[i].ok = true
			}
		}
	}
	return out
}

func (d *Devices) loadFile(stamp deviceStamp) (deviceFile, []cachedDeviceHash, error) {
	var df deviceFile
	doc, err := devicesKind.Load(d.path)
	if err != nil || doc.Data == nil {
		d.invalidateCache()
		return df, nil, err
	}
	if err := json.Unmarshal(doc.Data, &df); err != nil {
		d.invalidateCache()
		return deviceFile{}, nil, &statefile.UnreadableError{Kind: devicesKind, Path: d.path, Err: err}
	}
	hashes := decodeDeviceHashes(df.Devices)
	if after, ok, aerr := statAndCheckDeviceFile(d.path); aerr == nil && ok && after == stamp {
		copyDF := df
		copyDF.Devices = append([]Device(nil), df.Devices...)
		d.mu.Lock()
		d.cached, d.stamp, d.file, d.hashes = true, stamp, copyDF, hashes
		d.mu.Unlock()
	}
	return df, hashes, nil
}

func (d *Devices) read() (deviceFile, error) {
	var df deviceFile
	stamp, exists, err := statAndCheckDeviceFile(d.path)
	if err != nil {
		d.invalidateCache()
		return df, err
	}
	if !exists {
		d.invalidateCache()
		return df, nil
	}
	d.mu.Lock()
	if d.cached && d.stamp == stamp {
		cached := d.file
		cached.Devices = append([]Device(nil), cached.Devices...)
		d.mu.Unlock()
		return cached, nil
	}
	d.mu.Unlock()
	df, _, err = d.loadFile(stamp)
	return df, err
}

func (d *Devices) invalidateCache() {
	d.mu.Lock()
	d.cached = false
	d.file = deviceFile{}
	d.hashes = nil
	d.mu.Unlock()
}

func (d *Devices) write(df deviceFile) error {
	df.Version = devicesKind.Current
	err := devicesKind.Write(d.path, df)
	d.invalidateCache()
	return err
}

func (d *Devices) update(fn func(*deviceFile) error) error {
	unlock, err := d.lock()
	if err != nil {
		return err
	}
	defer unlock()
	df, err := d.read()
	if err != nil {
		return err
	}
	if err := fn(&df); err != nil {
		return err
	}
	return d.write(df)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Add issues a new device: a random id and a 256-bit token, returned once.
func (d *Devices) Add(name string, now time.Time) (Device, string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Device{}, "", err
	}
	idRaw := make([]byte, 6)
	if _, err := rand.Read(idRaw); err != nil {
		return Device{}, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	dev := Device{ID: "d" + hex.EncodeToString(idRaw), Name: cleanName(name), Hash: hashToken(token), Created: now.UTC()}
	err := d.update(func(df *deviceFile) error {
		df.Devices = append(df.Devices, dev)
		return nil
	})
	if err != nil {
		return Device{}, "", err
	}
	return dev, token, nil
}

// cleanName keeps a device name printable and short.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	if s == "" {
		s = "Mac"
	}
	return s
}

func hashTokenSum(token string) [sha256.Size]byte {
	var stack [128]byte
	if len(token) <= len(stack) {
		n := copy(stack[:], token)
		return sha256.Sum256(stack[:n])
	}
	return sha256.Sum256([]byte(token))
}

func matchDevice(devs []Device, hashes []cachedDeviceHash, id string, wantSum [sha256.Size]byte) (Device, bool) {
	for i := range devs {
		if devs[i].ID == id {
			var matched bool
			if i < len(hashes) && hashes[i].ok {
				matched = subtle.ConstantTimeCompare(hashes[i].raw[:], wantSum[:]) == 1
			} else {
				var hexBuf [sha256.Size * 2]byte
				hex.Encode(hexBuf[:], wantSum[:])
				matched = subtle.ConstantTimeCompare([]byte(devs[i].Hash), hexBuf[:]) == 1
			}
			if matched {
				return devs[i], true
			}
			return Device{}, false
		}
	}
	return Device{}, false
}

// Verify reports whether token belongs to device id. The comparison of the
// hashes is constant-time. An error means the device table itself could not be
// read (permissions, damaged JSON, I/O): that is a server-side problem, not a
// bad credential, and callers must not tell the Mac its device was revoked.
func (d *Devices) Verify(id, token string) (Device, bool, error) {
	if id == "" || token == "" {
		return Device{}, false, nil
	}
	stamp, exists, err := statAndCheckDeviceFile(d.path)
	if err != nil {
		d.invalidateCache()
		return Device{}, false, err
	}
	if !exists {
		d.invalidateCache()
		return Device{}, false, nil
	}
	wantSum := hashTokenSum(token)
	d.mu.Lock()
	if d.cached && d.stamp == stamp {
		dev, ok := matchDevice(d.file.Devices, d.hashes, id, wantSum)
		d.mu.Unlock()
		return dev, ok, nil
	}
	d.mu.Unlock()
	df, hashes, err := d.loadFile(stamp)
	if err != nil {
		return Device{}, false, err
	}
	dev, ok := matchDevice(df.Devices, hashes, id, wantSum)
	return dev, ok, nil
}

// Touch records when and from which address a device last opened its
// control stream.
func (d *Devices) Touch(id, addr string, now time.Time) error {
	return d.update(func(df *deviceFile) error {
		for i := range df.Devices {
			if df.Devices[i].ID == id {
				df.Devices[i].LastSeen = now.UTC()
				df.Devices[i].noteAddr(addr, now)
			}
		}
		return nil
	})
}

// NoteAddr records that a device authenticated (or paired) from addr.
func (d *Devices) NoteAddr(id, addr string, now time.Time) error {
	return d.update(func(df *deviceFile) error {
		for i := range df.Devices {
			if df.Devices[i].ID == id {
				df.Devices[i].noteAddr(addr, now)
			}
		}
		return nil
	})
}

// List returns the devices by creation time, without their hashes.
func (d *Devices) List() ([]Device, error) {
	df, err := d.read()
	if err != nil {
		return nil, err
	}
	out := make([]Device, len(df.Devices))
	for i, dev := range df.Devices {
		dev.Hash = ""
		out[i] = dev
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out, nil
}

// Revoke removes a device; its token stops working at once.
func (d *Devices) Revoke(id string) error {
	return d.update(func(df *deviceFile) error {
		for i, dev := range df.Devices {
			if dev.ID == id {
				df.Devices = append(df.Devices[:i], df.Devices[i+1:]...)
				return nil
			}
		}
		return ErrNoDevice
	})
}
