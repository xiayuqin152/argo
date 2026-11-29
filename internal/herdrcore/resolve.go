package herdrcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/paths"
)

const binOverrideEnv = "ARGO_HERDR_CORE_BIN"

// BinaryInfo describes a probed herdr-core executable.
type BinaryInfo struct {
	Path       string
	Version    string
	Generation int
	semver     semVer
}

type semVer struct {
	major int
	minor int
	patch int
	pre   string
}

type statKey struct {
	clean string
	real  string
	size  int64
	mtime int64
	dev   uint64
	ino   uint64
}

type cachedProbe struct {
	info BinaryInfo
	err  error
}

var (
	probeMu    sync.Mutex
	probeCache = map[statKey]cachedProbe{}

	versionTokenRe   = regexp.MustCompile(`(?i)\b(?:hc|herdr-core)\s+v?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)\b`)
	bareSemverRe     = regexp.MustCompile(`\bv?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)\b`)
	generationTextRe = regexp.MustCompile(`(?i)\b(?:protocol\s+)?generation\s*[=:]?\s*([0-9]+)\b`)
)

func invalidateProbeCache() {
	probeMu.Lock()
	clear(probeCache)
	probeMu.Unlock()
}

// Resolve locates the best compatible (generation == 1) herdr-core binary:
//  1. ARGO_HERDR_CORE_BIN (explicit override; fails explicitly if invalid)
//  2. ~/.local/bin/herdr-core (and on macOS ~/.local/share/herdr-core/active/Herdr Core.app/Contents/MacOS/herdr-core)
//  3. <DataDir()>/herdr-core/current/...
//  4. EnsureSeed()
//
// Among non-override candidates, Resolve selects the highest SemVer and prefers
// earlier (mutable user) paths on a tie.
func Resolve() (string, error) {
	info, err := ResolveInfo()
	if err != nil {
		return "", err
	}
	return info.Path, nil
}

// ResolveInfoReadOnly inspects available herdr-core candidates without
// extracting any seed archive or creating directories on disk (safe for doctor
// and read-only status checks). If only an unextracted seed archive is present,
// bundledSeed is true and info carries PinnedVersion with Path == "".
func ResolveInfoReadOnly() (info BinaryInfo, bundledSeed bool, err error) {
	if override := strings.TrimSpace(os.Getenv(binOverrideEnv)); override != "" {
		probed, perr := ProbeBinary(override)
		if perr != nil {
			return BinaryInfo{}, false, fmt.Errorf("%s=%q: %w", binOverrideEnv, override, perr)
		}
		if probed.Generation != RequiredGeneration {
			return BinaryInfo{}, false, fmt.Errorf("%s=%q speaks protocol generation %d, want %d", binOverrideEnv, override, probed.Generation, RequiredGeneration)
		}
		return probed, false, nil
	}

	var candidates []string
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "herdr-core"))
		if runtime.GOOS == "darwin" {
			candidates = append(candidates, filepath.Join(home, ".local", "share", "herdr-core", "active", "Herdr Core.app", "Contents", "MacOS", "herdr-core"))
		}
	}
	if dataDir, derr := paths.DataDir(); derr == nil && dataDir != "" {
		currentDir := filepath.Join(dataDir, "herdr-core", "current")
		if runtime.GOOS == "darwin" {
			candidates = append(candidates, filepath.Join(currentDir, "Herdr Core.app", "Contents", "MacOS", "herdr-core"))
		}
		candidates = append(candidates, filepath.Join(currentDir, "herdr-core"))
		if matches, _ := filepath.Glob(filepath.Join(dataDir, "herdr-core", "seed-*")); len(matches) > 0 {
			for _, m := range matches {
				if bin, _, ferr := findExtractedBinary(m, runtime.GOOS); ferr == nil {
					candidates = append(candidates, bin)
				}
			}
		}
	}
	if rawSeed := strings.TrimSpace(os.Getenv(seedEnvVar)); rawSeed != "" && !strings.HasSuffix(rawSeed, ".tar.gz") && !strings.HasSuffix(rawSeed, ".tgz") {
		if st, serr := os.Stat(rawSeed); serr == nil {
			if st.IsDir() {
				if bin, _, ferr := findExtractedBinary(rawSeed, runtime.GOOS); ferr == nil {
					candidates = append(candidates, bin)
				}
			} else {
				candidates = append(candidates, filepath.Clean(rawSeed))
			}
		}
	}

	var (
		best    BinaryInfo
		hasBest bool
		errs    []error
	)
	seen := map[string]bool{}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		clean := filepath.Clean(cand)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if _, serr := os.Stat(clean); serr != nil {
			continue
		}
		probed, perr := ProbeBinary(clean)
		if perr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", clean, perr))
			continue
		}
		if probed.Generation != RequiredGeneration {
			errs = append(errs, fmt.Errorf("%s: protocol generation %d != %d", clean, probed.Generation, RequiredGeneration))
			continue
		}
		if !hasBest || compareSemVer(probed.semver, best.semver) > 0 {
			best = probed
			hasBest = true
		}
	}
	if hasBest {
		return best, false, nil
	}
	if hasBundledSeed {
		return BinaryInfo{Version: PinnedVersion, Generation: RequiredGeneration}, true, nil
	}
	if rawSeed := strings.TrimSpace(os.Getenv(seedEnvVar)); strings.HasSuffix(rawSeed, ".tar.gz") || strings.HasSuffix(rawSeed, ".tgz") {
		if _, serr := os.Stat(rawSeed); serr == nil {
			return BinaryInfo{Version: PinnedVersion, Generation: RequiredGeneration}, true, nil
		}
	}
	if len(errs) > 0 {
		return BinaryInfo{}, false, fmt.Errorf("no compatible herdr-core binary found: %w", errors.Join(errs...))
	}
	return BinaryInfo{}, false, errors.New("herdr-core binary not found (install herdr-core or build with -tags herdrcorebundle)")
}

// ResolveInfo is Resolve returning full BinaryInfo.
func ResolveInfo() (BinaryInfo, error) {
	if override := strings.TrimSpace(os.Getenv(binOverrideEnv)); override != "" {
		info, err := ProbeBinary(override)
		if err != nil {
			return BinaryInfo{}, fmt.Errorf("%s=%q: %w", binOverrideEnv, override, err)
		}
		if info.Generation != RequiredGeneration {
			return BinaryInfo{}, fmt.Errorf("%s=%q speaks protocol generation %d, want %d", binOverrideEnv, override, info.Generation, RequiredGeneration)
		}
		return info, nil
	}

	candidates := candidateBinaryPaths(runtime.GOOS)
	var (
		best    BinaryInfo
		hasBest bool
		errs    []error
	)
	seen := map[string]bool{}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		clean := filepath.Clean(cand)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if _, err := os.Stat(clean); err != nil {
			continue
		}
		info, err := ProbeBinary(clean)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", clean, err))
			continue
		}
		if info.Generation != RequiredGeneration {
			errs = append(errs, fmt.Errorf("%s: protocol generation %d != %d", clean, info.Generation, RequiredGeneration))
			continue
		}
		if !hasBest || compareSemVer(info.semver, best.semver) > 0 {
			best = info
			hasBest = true
		}
	}
	if hasBest {
		return best, nil
	}
	if len(errs) > 0 {
		return BinaryInfo{}, fmt.Errorf("no compatible herdr-core binary found: %w", errors.Join(errs...))
	}
	return BinaryInfo{}, errors.New("herdr-core binary not found (install herdr-core or build with -tags herdrcorebundle)")
}

func candidateBinaryPaths(goos string) []string {
	var out []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, filepath.Join(home, ".local", "bin", "herdr-core"))
		if goos == "darwin" {
			out = append(out, filepath.Join(home, ".local", "share", "herdr-core", "active", "Herdr Core.app", "Contents", "MacOS", "herdr-core"))
		}
	}
	if dataDir, err := paths.DataDir(); err == nil && dataDir != "" {
		currentDir := filepath.Join(dataDir, "herdr-core", "current")
		if goos == "darwin" {
			out = append(out, filepath.Join(currentDir, "Herdr Core.app", "Contents", "MacOS", "herdr-core"))
		}
		out = append(out, filepath.Join(currentDir, "herdr-core"))
	}
	if seedBin, err := EnsureSeed(); err == nil && seedBin != "" {
		out = append(out, seedBin)
	}
	return out
}

// ProbeBinary inspects binPath's version and protocol generation, caching the
// result by file stat metadata so repeated Resolve calls do not re-exec.
func ProbeBinary(binPath string) (BinaryInfo, error) {
	clean := filepath.Clean(binPath)
	st, err := os.Stat(clean)
	if err != nil {
		return BinaryInfo{}, err
	}
	if st.IsDir() {
		return BinaryInfo{}, fmt.Errorf("%s is a directory", clean)
	}
	if st.Mode()&0111 == 0 {
		return BinaryInfo{}, fmt.Errorf("%s is not executable", clean)
	}
	real := clean
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		real = resolved
	}
	key := statKey{
		clean: clean,
		real:  real,
		size:  st.Size(),
		mtime: st.ModTime().UnixNano(),
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		key.dev = uint64(sys.Dev)
		key.ino = sys.Ino
	}

	probeMu.Lock()
	if hit, ok := probeCache[key]; ok {
		probeMu.Unlock()
		return hit.info, hit.err
	}
	probeMu.Unlock()

	info, probeErr := execProbeBinary(clean)

	probeMu.Lock()
	probeCache[key] = cachedProbe{info: info, err: probeErr}
	probeMu.Unlock()
	return info, probeErr
}

func execProbeBinary(binPath string) (BinaryInfo, error) {
	probeDir, err := os.MkdirTemp("", "hc-probe-")
	if err != nil {
		return BinaryInfo{}, err
	}
	defer os.RemoveAll(probeDir)

	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + probeDir,
		"XDG_CONFIG_HOME=" + filepath.Join(probeDir, "cfg"),
		"XDG_STATE_HOME=" + filepath.Join(probeDir, "state"),
		"XDG_DATA_HOME=" + filepath.Join(probeDir, "data"),
		"XDG_RUNTIME_DIR=" + filepath.Join(probeDir, "run"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "--version")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return BinaryInfo{}, fmt.Errorf("run %s --version: %w", binPath, err)
	}

	verStr, gen, hasGen, err := parseVersionOutput(strings.TrimSpace(string(out)))
	if err != nil {
		return BinaryInfo{}, fmt.Errorf("%s --version: %w", binPath, err)
	}
	sv, err := parseSemVer(verStr)
	if err != nil {
		return BinaryInfo{}, fmt.Errorf("%s --version semver %q: %w", binPath, verStr, err)
	}

	if !hasGen {
		gen = RequiredGeneration
	}

	return BinaryInfo{
		Path:       binPath,
		Version:    verStr,
		Generation: gen,
		semver:     sv,
	}, nil
}

func parseVersionOutput(text string) (version string, generation int, hasGen bool, err error) {
	if strings.HasPrefix(text, "{") {
		var doc struct {
			Version    string `json:"version"`
			Generation *int   `json:"generation"`
		}
		if jerr := json.Unmarshal([]byte(text), &doc); jerr == nil && doc.Version != "" {
			v := strings.TrimPrefix(strings.TrimSpace(doc.Version), "v")
			if doc.Generation != nil {
				return v, *doc.Generation, true, nil
			}
			return v, 0, false, nil
		}
	}
	if m := generationTextRe.FindStringSubmatch(text); len(m) == 2 {
		if g, gerr := strconv.Atoi(m[1]); gerr == nil {
			generation = g
			hasGen = true
		}
	}
	if m := versionTokenRe.FindStringSubmatch(text); len(m) == 2 {
		return m[1], generation, hasGen, nil
	}
	if m := bareSemverRe.FindStringSubmatch(text); len(m) == 2 {
		return m[1], generation, hasGen, nil
	}
	return "", 0, false, fmt.Errorf("unrecognized version output %q", text)
}

func parseSemVer(raw string) (semVer, error) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semVer{}, fmt.Errorf("invalid semver %q", raw)
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semVer{}, fmt.Errorf("invalid semver %q", raw)
	}
	return semVer{major: maj, minor: min, patch: pat, pre: pre}, nil
}

func compareSemVer(a, b semVer) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	// Release > prerelease (1.0.0 > 1.0.0-rc.1).
	if a.pre == b.pre {
		return 0
	}
	if a.pre == "" {
		return 1
	}
	if b.pre == "" {
		return -1
	}
	if a.pre < b.pre {
		return -1
	}
	return 1
}
