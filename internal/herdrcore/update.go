package herdrcore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"loom/internal/fetch"
	"loom/internal/paths"
)

// ReleaseManifest is the JSON schema of /core/latest.json and /core/<version>/manifest.json.
type ReleaseManifest struct {
	Version    string                 `json:"version"`
	Generation int                    `json:"generation"`
	Notes      string                 `json:"notes,omitempty"`
	Targets    map[string]TargetAsset `json:"targets"`
}

// UpdateOptions configures Update.
type UpdateOptions struct {
	// Version selects /core/<Version>/manifest.json; empty fetches /core/latest.json.
	Version string
	// FromFile installs from a local binary, .tar.gz archive, or macOS .app bundle
	// without contacting the network.
	FromFile string
	// Force permits installing an older SemVer or a protocol generation != 1.
	Force bool
	// ProxyURL overrides Argo's configured network proxy when non-empty.
	ProxyURL string
	// Progress receives optional download byte progress.
	Progress fetch.Progress
}

// UpdateResult reports what Update installed and whether an active core restarted.
type UpdateResult struct {
	PreviousVersion string `json:"previous_version,omitempty"`
	Version         string `json:"version"`
	Generation      int    `json:"generation"`
	Path            string `json:"path"`
	Restarted       bool   `json:"restarted"`
}

// Update installs a verified herdr-core release (from opts.FromFile or
// ReleasesBaseURL) into ~/.local/bin/herdr-core (falling back to
// <DataDir()>/herdr-core/current/herdr-core when ~/.local/bin is unwritable)
// and hot-restarts any running core on the active socket so live terminals
// continue with zero interruption.
func Update(ctx context.Context, opts UpdateOptions) (*UpdateResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var prevInfo *BinaryInfo
	if cur, err := ResolveInfo(); err == nil {
		prevInfo = &cur
	}

	stageDir, err := createUpdateStageDir()
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)

	var (
		stagedBin    string
		stagedBundle string
	)

	if from := strings.TrimSpace(opts.FromFile); from != "" {
		stagedBin, stagedBundle, err = stageLocalSource(from, stageDir)
		if err != nil {
			return nil, err
		}
	} else {
		httpClient, err := buildUpdateHTTPClient(opts.ProxyURL)
		if err != nil {
			return nil, err
		}
		defer httpClient.CloseIdleConnections()
		manifestURL, err := resolveManifestURL(opts.Version)
		if err != nil {
			return nil, err
		}
		manifest, err := fetchReleaseManifest(ctx, httpClient, manifestURL)
		if err != nil {
			return nil, err
		}
		if manifest.Version == "" {
			return nil, fmt.Errorf("herdr-core manifest %s missing version", manifestURL)
		}
		if !opts.Force && manifest.Generation != RequiredGeneration {
			return nil, fmt.Errorf("herdr-core %s speaks protocol generation %d, want %d (use Force to override)", manifest.Version, manifest.Generation, RequiredGeneration)
		}
		manifestSV, err := parseSemVer(manifest.Version)
		if err != nil {
			return nil, fmt.Errorf("herdr-core manifest version %q: %w", manifest.Version, err)
		}
		if !opts.Force && prevInfo != nil && compareSemVer(manifestSV, prevInfo.semver) < 0 {
			return nil, fmt.Errorf("herdr-core %s is older than current %s (use Force to downgrade)", manifest.Version, prevInfo.Version)
		}
		triple, err := TargetTriple(runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return nil, err
		}
		asset, ok := manifest.Targets[triple]
		if !ok || strings.TrimSpace(asset.URL) == "" || len(strings.TrimSpace(asset.SHA256)) != 64 {
			return nil, fmt.Errorf("herdr-core %s manifest has no valid %s asset", manifest.Version, triple)
		}
		archivePath := filepath.Join(stageDir, "release.tar.gz")
		if err := downloadVerified(ctx, httpClient, asset.URL, strings.ToLower(strings.TrimSpace(asset.SHA256)), archivePath, opts.Progress); err != nil {
			return nil, err
		}
		extractDir := filepath.Join(stageDir, "extracted")
		if err := os.MkdirAll(extractDir, 0700); err != nil {
			return nil, err
		}
		f, err := os.Open(archivePath)
		if err != nil {
			return nil, err
		}
		extractErr := extractTarGzToDir(f, extractDir)
		_ = f.Close()
		if extractErr != nil {
			return nil, extractErr
		}
		stagedBin, stagedBundle, err = findExtractedBinary(extractDir, runtime.GOOS)
		if err != nil {
			return nil, err
		}
	}

	candInfo, err := execProbeBinary(stagedBin)
	if err != nil {
		return nil, fmt.Errorf("verify candidate herdr-core binary: %w", err)
	}
	if !opts.Force && candInfo.Generation != RequiredGeneration {
		return nil, fmt.Errorf("candidate herdr-core %s speaks protocol generation %d, want %d (use Force to override)", candInfo.Version, candInfo.Generation, RequiredGeneration)
	}
	if !opts.Force && prevInfo != nil && compareSemVer(candInfo.semver, prevInfo.semver) < 0 {
		return nil, fmt.Errorf("candidate herdr-core %s is older than current %s (use Force to downgrade)", candInfo.Version, prevInfo.Version)
	}

	installedPath, err := installStagedBinary(ctx, stagedBin, stagedBundle)
	if err != nil {
		return nil, err
	}
	invalidateProbeCache()

	client, err := NewClient(ClientOptions{
		AutoStart: false,
		Bin:       installedPath,
	})
	if err != nil {
		return nil, err
	}
	restarted, err := client.HotRestart(ctx, installedPath)
	if err != nil {
		return nil, fmt.Errorf("installed herdr-core %s to %s, failed to hot-restart active server: %w", candInfo.Version, installedPath, err)
	}

	res := &UpdateResult{
		Version:    candInfo.Version,
		Generation: candInfo.Generation,
		Path:       installedPath,
		Restarted:  restarted,
	}
	if prevInfo != nil {
		res.PreviousVersion = prevInfo.Version
	}
	return res, nil
}

// createUpdateStageDir prefers staging inside the executable private XDG data
// directory (<DataDir()>/herdr-core/.update-*) so execProbeBinary works on
// Linux hosts where /tmp is mounted noexec, falling back to os.TempDir() only
// when DataDir() is unavailable or unwritable.
func createUpdateStageDir() (string, error) {
	if dataDir, err := paths.DataDir(); err == nil && dataDir != "" {
		hcRoot := filepath.Join(dataDir, "herdr-core")
		if err := paths.PrivateDir(hcRoot); err == nil {
			if dir, err := os.MkdirTemp(hcRoot, ".update-*"); err == nil {
				return dir, nil
			}
		}
	}
	return os.MkdirTemp("", "argo-hc-update-")
}

func stageLocalSource(from, stageDir string) (binPath, appBundle string, err error) {
	clean := filepath.Clean(from)
	if strings.HasSuffix(clean, ".tar.gz") || strings.HasSuffix(clean, ".tgz") {
		extractDir := filepath.Join(stageDir, "extracted")
		if err := os.MkdirAll(extractDir, 0700); err != nil {
			return "", "", err
		}
		f, err := os.Open(clean)
		if err != nil {
			return "", "", err
		}
		defer f.Close()
		if err := extractTarGzToDir(f, extractDir); err != nil {
			return "", "", err
		}
		return findExtractedBinary(extractDir, runtime.GOOS)
	}

	st, err := os.Stat(clean)
	if err != nil {
		return "", "", err
	}
	if st.IsDir() {
		return findExtractedBinary(clean, runtime.GOOS)
	}

	// Detect .../Herdr Core.app/Contents/MacOS/herdr-core on Darwin.
	if runtime.GOOS == "darwin" {
		slash := filepath.ToSlash(clean)
		if idx := strings.Index(slash, ".app/Contents/MacOS/"); idx >= 0 {
			bundle := filepath.FromSlash(slash[:idx+4])
			return clean, bundle, nil
		}
	}

	dst := filepath.Join(stageDir, "herdr-core")
	if err := copyFileAtomic(clean, dst, 0755); err != nil {
		return "", "", err
	}
	return dst, "", nil
}

func buildUpdateHTTPClient(proxyURL string) (*http.Client, error) {
	raw := strings.TrimSpace(proxyURL)
	if raw == "" {
		proxy, _, err := fetch.ProxyFunc()
		if err != nil {
			return nil, err
		}
		return fetch.Client(proxy), nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL %q", raw)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q in %q", u.Scheme, raw)
	}
	return fetch.Client(http.ProxyURL(u)), nil
}

func resolveManifestURL(version string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(ReleasesBaseURL), "/")
	if base == "" {
		return "", errors.New("empty ReleasesBaseURL")
	}
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if v == "" {
		return base + "/core/latest.json", nil
	}
	if strings.ContainsAny(v, `/\?#%`) || v == "." || v == ".." || strings.Contains(v, "..") {
		return "", fmt.Errorf("invalid herdr-core version %q", version)
	}
	if _, err := parseSemVer(v); err != nil {
		return "", err
	}
	return base + "/core/" + v + "/manifest.json", nil
}

func fetchReleaseManifest(ctx context.Context, client *http.Client, manifestURL string) (*ReleaseManifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch herdr-core manifest %s: %w", manifestURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch herdr-core manifest %s: HTTP %d", manifestURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read herdr-core manifest %s: %w", manifestURL, err)
	}
	var m ReleaseManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("decode herdr-core manifest %s: %w", manifestURL, err)
	}
	return &m, nil
}

func downloadVerified(ctx context.Context, client *http.Client, srcURL, wantSHA256, dest string, progress fetch.Progress) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srcURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", srcURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", srcURL, resp.StatusCode)
	}
	if resp.ContentLength > maxArchiveBytes {
		return fmt.Errorf("download %s: content length %d exceeds %d", srcURL, resp.ContentLength, maxArchiveBytes)
	}
	tmp := dest + ".part." + randHex(6)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = out.Close()
			_ = os.Remove(tmp)
		}
	}()
	h := sha256.New()
	total := max(resp.ContentLength, 0)
	var written int64
	var lastReport time.Time
	buf := make([]byte, 64<<10)
	lr := io.LimitReader(resp.Body, maxArchiveBytes+1)
	for {
		n, rerr := lr.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			_, _ = h.Write(buf[:n])
			written += int64(n)
			if written > maxArchiveBytes {
				return fmt.Errorf("download %s exceeds %d bytes", srcURL, maxArchiveBytes)
			}
			if progress != nil && (time.Since(lastReport) >= 200*time.Millisecond || (total > 0 && written == total)) {
				lastReport = time.Now()
				progress(written, total)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if progress != nil {
		progress(written, written)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != wantSHA256 {
		return fmt.Errorf("%s %w: got %s, want %s", filepath.Base(srcURL), fetch.ErrChecksum, got, wantSHA256)
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	ok = true
	return nil
}

func installStagedBinary(ctx context.Context, stagedBin, stagedBundle string) (string, error) {
	home, _ := os.UserHomeDir()
	if home != "" {
		userBinDir := filepath.Join(home, ".local", "bin")
		if dirWritable(userBinDir) {
			dest := filepath.Join(userBinDir, "herdr-core")
			if runtime.GOOS == "darwin" && stagedBundle != "" && dirWritable(filepath.Join(home, ".local", "share")) {
				if err := runDarwinInstallBundle(ctx, home, userBinDir, stagedBin, dest); err == nil {
					return dest, nil
				}
			}
			if err := copyFileAtomic(stagedBin, dest, 0755); err == nil {
				ensureHCSymlink(userBinDir)
				return dest, nil
			}
		}
	}

	// Fallback when ~/.local/bin is isolated or unwritable: <DataDir()>/herdr-core/current/...
	dataDir, err := paths.DataDir()
	if err != nil {
		return "", err
	}
	hcRoot := filepath.Join(dataDir, "herdr-core")
	if err := paths.PrivateDir(hcRoot); err != nil {
		return "", err
	}
	currentDir := filepath.Join(hcRoot, "current")
	if err := paths.PrivateDir(currentDir); err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" && stagedBundle != "" {
		dstBundle, err := installBundleIntoDir(stagedBundle, currentDir)
		if err != nil {
			return "", err
		}
		return filepath.Join(dstBundle, "Contents", "MacOS", "herdr-core"), nil
	}
	dest := filepath.Join(currentDir, "herdr-core")
	if err := copyFileAtomic(stagedBin, dest, 0755); err != nil {
		return "", err
	}
	return dest, nil
}

func runDarwinInstallBundle(ctx context.Context, home, binDir, bundleBin, dest string) error {
	ictx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ictx, bundleBin, "--hc-install-bundle", bundleBin, dest)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + home,
		"HC_INSTALL_DIR=" + binDir,
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("--hc-install-bundle: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func installBundleIntoDir(srcBundle, parentDir string) (string, error) {
	tmpBundle := filepath.Join(parentDir, ".Herdr Core.app.new."+randHex(6))
	if err := copyDirTree(srcBundle, tmpBundle); err != nil {
		_ = os.RemoveAll(tmpBundle)
		return "", err
	}
	dstBundle := filepath.Join(parentDir, "Herdr Core.app")
	oldBundle := filepath.Join(parentDir, ".Herdr Core.app.old."+randHex(6))
	_ = os.RemoveAll(oldBundle)
	hadOld := false
	if _, err := os.Stat(dstBundle); err == nil {
		if err := os.Rename(dstBundle, oldBundle); err != nil {
			_ = os.RemoveAll(tmpBundle)
			return "", err
		}
		hadOld = true
	}
	if err := os.Rename(tmpBundle, dstBundle); err != nil {
		if hadOld {
			_ = os.Rename(oldBundle, dstBundle)
		}
		_ = os.RemoveAll(tmpBundle)
		return "", err
	}
	if hadOld {
		_ = os.RemoveAll(oldBundle)
	}
	return dstBundle, nil
}

func copyDirTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0700)
		}
		return copyFileAtomic(p, target, info.Mode().Perm())
	})
}

func dirWritable(dir string) bool {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".argo-hc-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".new."+randHex(6))
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = out.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Chmod(mode); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

func ensureHCSymlink(binDir string) {
	hcLink := filepath.Join(binDir, "hc")
	if _, err := os.Lstat(hcLink); errors.Is(err, os.ErrNotExist) {
		_ = os.Symlink("herdr-core", hcLink)
	}
}
