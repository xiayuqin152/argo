// Package herdrcore manages the herdr-core (hc) terminal runtime: socket
// resolution, JSON-RPC 2.0 and multiplexed binary framed connections, Herdr App
// layout placement, embedded seed extraction, binary resolution, and zero-drop
// hot-restart updates.
package herdrcore

import "fmt"

// PinnedVersion is the verified herdr-core release bundled with Argo.
const PinnedVersion = "0.1.22"

// RequiredGeneration is the herdr-core wire protocol generation this package speaks.
const RequiredGeneration = 1

// ReleasesBaseURL is the upstream release origin; tests may point it at a local server.
var ReleasesBaseURL = "https://releases.herdr.dev"

// TargetAsset is one platform archive in a herdr-core release manifest.
type TargetAsset struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// PinnedTargets holds the verified URLs and SHA-256 digests for herdr-core 0.1.22.
var PinnedTargets = map[string]TargetAsset{
	"linux-x86_64": {
		URL:    "https://releases.herdr.dev/core/0.1.22/herdr-core-linux-x86_64.tar.gz",
		SHA256: "3054ec3992ce80c5715d721caa9dcefa6056721d15dc113f4750afce763ba5df",
	},
	"linux-aarch64": {
		URL:    "https://releases.herdr.dev/core/0.1.22/herdr-core-linux-aarch64.tar.gz",
		SHA256: "98757985245d45f8d73dd85e68b139b7f167c28488bb89edd9834c3f5a5cf4cf",
	},
	"macos-aarch64": {
		URL:    "https://releases.herdr.dev/core/0.1.22/herdr-core-macos-aarch64.tar.gz",
		SHA256: "90798daadefa8d126b90ef0bcdbe9c7dda9c6cfbf011a247065ab5da348f350e",
	},
	"macos-x86_64": {
		URL:    "https://releases.herdr.dev/core/0.1.22/herdr-core-macos-x86_64.tar.gz",
		SHA256: "35144041969e870ddb4edcd2fd08fd26dfe5cee7d18e6b48adb276f90a48aa19",
	},
}

// TargetTriple maps Go's GOOS/GOARCH to herdr-core's release target name.
func TargetTriple(goos, goarch string) (string, error) {
	var osPart string
	switch goos {
	case "linux":
		osPart = "linux"
	case "darwin":
		osPart = "macos"
	default:
		return "", fmt.Errorf("unsupported herdr-core OS %q", goos)
	}
	var archPart string
	switch goarch {
	case "amd64":
		archPart = "x86_64"
	case "arm64":
		archPart = "aarch64"
	default:
		return "", fmt.Errorf("unsupported herdr-core architecture %q", goarch)
	}
	return osPart + "-" + archPart, nil
}

// PinnedFor returns the pinned 0.1.22 archive metadata and target triple for goos/goarch.
func PinnedFor(goos, goarch string) (TargetAsset, string, error) {
	triple, err := TargetTriple(goos, goarch)
	if err != nil {
		return TargetAsset{}, "", err
	}
	asset, ok := PinnedTargets[triple]
	if !ok {
		return TargetAsset{}, "", fmt.Errorf("no pinned herdr-core %s asset for %s", PinnedVersion, triple)
	}
	return asset, triple, nil
}
