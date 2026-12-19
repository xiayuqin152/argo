// Package adbtools installs a pinned Android platform-tools on the dev
// machine (`loomd adb install`) and finds and versions adb. The generic
// versioned-install mechanism lives in internal/devicetools; this package
// holds the adb-specific pin, version parser and the historical exported API
// the rest of loomd already uses.
package adbtools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"loom/internal/devicetools"
)

// Pinned platform-tools (linux; Google ships no linux-arm64 build).
const (
	Version      = "37.0.1"
	URL          = "https://dl.google.com/android/repository/platform-tools_r37.0.1-linux.zip"
	SHA256       = "d230f13842f60f782a8645f9c813f8f845bf36089ea7289f28c48f17979313f1"
	SHA1         = "477254aa5f903c15cf51001717bdf347fb6b53e0"
	Size         = 9054187
	DarwinURL    = "https://dl.google.com/android/repository/platform-tools_r37.0.1-darwin.zip"
	DarwinSHA256 = "ee39ad5967e95c2a07f04dbcbde96b1a0c916ba376096db5d2f498b7727a5d1d"
	DarwinSize   = 16110554
	// ProtocolVersion is what this adb reports ("version 1.0.41") and
	// what host:version returns from its server.
	ProtocolVersion = 41
)

// spec is the adb registration in the generic device-tools registry.
var spec = devicetools.Spec{
	ID:          "platform-tools",
	PublicID:    "adb", // stable API/UI id; on-disk dir keeps the platform-tools-<v> name
	Version:     Version,
	ArchiveRoot: "platform-tools",
	BinRelPaths: []string{"adb"},
	Platforms: map[devicetools.Platform]devicetools.Artifact{
		{GOOS: "linux", GOARCH: "amd64"}:  {URL: URL, SHA256: SHA256, Size: Size},
		{GOOS: "darwin", GOARCH: "arm64"}: {URL: DarwinURL, SHA256: DarwinSHA256, Size: DarwinSize},
		{GOOS: "darwin", GOARCH: "amd64"}: {URL: DarwinURL, SHA256: DarwinSHA256, Size: DarwinSize},
	},
}

func init() {
	// R13: surface adb through the shared plugin catalog so the device-tools
	// API/UI enumerate it generically alongside built-in protocols.
	devicetools.DefaultRegistry.Register(spec)
}

// DataDir is $XDG_DATA_HOME/loom (default ~/.local/share/loom).
func DataDir() (string, error) { return devicetools.DataDir() }

// InstallDir is where the pinned version lives: <data>/platform-tools-<v>.
func InstallDir() (string, error) { return spec.InstallDir() }

// Installed returns the installed adb of the pinned version, or "".
func Installed() string {
	s, cfg, err := spec.Active()
	if err != nil || cfg.Disabled {
		return ""
	}
	return s.InstalledBinary("adb")
}

// Find prefers Loom's pinned adb, then adb on PATH. "" when none.
func Find() string {
	_, cfg, err := spec.Active()
	if err != nil || cfg.Disabled {
		return ""
	}
	if cfg.Path != "" {
		return cfg.Path
	}
	if p := Installed(); p != "" {
		return p
	}
	if cfg.Version != "" {
		return ""
	} // an explicitly activated version needs repair, never a silent fallback
	if p := os.Getenv("LOOM_BUNDLED_ADB"); p != "" {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}
	return ""
}

var versionLine = regexp.MustCompile(`Android Debug Bridge version 1\.0\.([0-9]+)`)

// ParseVersion reads the protocol version from `adb version` output.
func ParseVersion(out string) (int, error) {
	m := versionLine.FindStringSubmatch(out)
	if m == nil {
		return 0, fmt.Errorf("无法识别 adb version 的输出：%q", strings.TrimSpace(out))
	}
	return strconv.Atoi(m[1])
}

// LocalVersion runs `<adb> version` (it does not touch any server).
func LocalVersion() (int, error) {
	adb := Find()
	if adb == "" {
		return 0, errors.New("没有找到 adb")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, "version")
	// Never let this probe reach whatever server the environment names.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ADB_SERVER_SOCKET=") && !strings.HasPrefix(kv, "ANDROID_ADB_SERVER_PORT=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("%s version: %w", adb, err)
	}
	return ParseVersion(string(out))
}

// Verify checks a downloaded or given archive against the pin.
func Verify(path string) error {
	art, err := spec.ArtifactFor(devicetools.CurrentPlatform())
	if err != nil {
		return err
	}
	return art.Verify(path)
}

// Install verifies archive and unpacks it into InstallDir via the generic
// registry. It returns the adb path.
func Install(archive string) (string, error) {
	art, err := spec.ArtifactFor(devicetools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
	if err != nil {
		return "", err
	}
	lock, err := devicetools.AcquireLock(context.Background(), spec.PublicIDString())
	if err != nil {
		return "", err
	}
	defer lock.Release()
	if _, err := lock.InstallArtifact(spec, archive, art); err != nil {
		return "", err
	}
	if err := spec.Activate(); err != nil {
		return "", err
	}
	p := Installed()
	if p == "" {
		return "", errors.New("安装后找不到 platform-tools/adb")
	}
	return p, nil
}

// Spec exposes the registry spec so the settings/update layer can read the
// pinned version and download descriptor without reaching into this package's
// constants.
func Spec() devicetools.Spec { return spec }
