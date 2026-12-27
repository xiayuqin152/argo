// Package appupdate publishes built Argo.app archives in loomd's private
// state directory and answers the Mac app's update checks from them.
//
// Recent published versions (up to KeepArchives per architecture) are retained
// for rollback and verification; older archives are pruned under the publish
// lock. The latest manifest is renamed into place only after its complete
// package and version manifest have been archived.
package appupdate

import (
	"archive/zip"
	"bytes"
	"cmp"
	"crypto/sha256"
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/corerelease"
	"loom/internal/paths"
)

const (
	dirName = "app-updates"
	// KeepArchives bounds how many published archive pairs (.zip + .json) stay
	// on disk per architecture, including the currently served release.
	KeepArchives = 5
	// maxZipBytes bounds what a single publish may copy into the state
	// directory. The real Argo zip is far below this.
	maxZipBytes = 1 << 30
	// maxInfoPlistBytes stops a crafted zip from inflating without limit.
	maxInfoPlistBytes = 1 << 20
	// maxExecutableBytes bounds the main Mach-O read used for the arch check.
	maxExecutableBytes = 256 << 20
	// maxSymlinkBytes bounds a zip symlink target.
	maxSymlinkBytes = 4096
)

// ErrNoRelease means no package has been published for the requested arch.
var ErrNoRelease = errors.New("没有为该架构发布更新包")

// ErrNotNewer refuses a package whose build is not greater than the
// published one (without force).
var ErrNotNewer = errors.New("拒绝发布")

var (
	archPattern  = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(arm64|amd64|aarch64|x86_64)(?:[^A-Za-z0-9]|$)`)
	buildPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}$`)
	shaPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitOK     = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
)

// Manifest is the JSON contract of GET /api/app/latest and the file written by
// `loomd app publish`. Build is CFBundleVersion verbatim (dotted numbers), so
// the Mac can compare it component by component.
type Manifest struct {
	Arch        string `json:"arch"`
	Build       string `json:"build"`
	Version     string `json:"version"`
	Commit      string `json:"commit,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	PublishedAt string `json:"publishedAt"`
	File        string `json:"file"`
	// Notes is what changed in this build, in the LD's own words (FT45-01):
	// plain text, at most MaxNotesLines lines of MaxNotesLineRunes
	// characters. Empty when the publisher wrote none; the Mac then shows
	// only the version, never text made up from commits.
	Notes string `json:"notes,omitempty"`
	// Signer is the SHA-256 of the certificate that signed the main
	// executable (BG97-02); empty for an ad-hoc or unsigned package and for
	// a manifest written before the field existed.
	Signer string `json:"signer,omitempty"`
	// LocalLoomd describes the Darwin runtime bundled with the app. It is
	// zero when the package carries none or the manifest predates the field.
	LocalLoomd LoomdInfo `json:"localLoomd,omitzero"`
}

// LoomdInfo is the loomd object in Contents/Resources/local/manifest.json.
// Build is 0 for a package built before build numbers.
type LoomdInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit,omitempty"`
	PTYD    int    `json:"ptyd"`
	Build   int    `json:"build,omitempty"`
}

func (l LoomdInfo) validate() error {
	if l == (LoomdInfo{}) {
		return nil
	}
	switch {
	case l.PTYD < 1:
		return errors.New("包内 local/manifest.json 的 loomd 没有 ptyd 协议号")
	case l.Build < 0, strings.TrimSpace(l.Version) == "", len(l.Version) > 128:
		return errors.New("包内 local/manifest.json 的 loomd 版本或 build 无效")
	case l.Commit != "" && !commitOK.MatchString(l.Commit):
		return fmt.Errorf("包内 local/manifest.json 的 loomd 提交标识无效：%q", l.Commit)
	}
	return nil
}

// Limits of Manifest.Notes, counted in characters (runes). The Mac checks the
// same numbers.
const (
	MaxNotesLines     = 30
	MaxNotesLineRunes = 80
)

// NormalizeNotes turns the publisher's text into Manifest.Notes: CRLF to LF,
// trailing spaces and the blank lines around the text dropped. It refuses
// what a confirmation dialog must not show: more lines or longer lines than
// the limits, invalid UTF-8, control characters (tabs included) and invisible
// format characters such as a right-to-left override.
func NormalizeNotes(text string) (string, error) {
	if !utf8.ValidString(text) {
		return "", errors.New("更新说明不是 UTF-8 文本")
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > MaxNotesLines {
		return "", fmt.Errorf("更新说明有 %d 行，最多 %d 行", len(lines), MaxNotesLines)
	}
	for i, line := range lines {
		if n := utf8.RuneCountInString(line); n > MaxNotesLineRunes {
			return "", fmt.Errorf("更新说明第 %d 行有 %d 个字，每行最多 %d 个字", i+1, n, MaxNotesLineRunes)
		}
		for _, r := range line {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return "", fmt.Errorf("更新说明第 %d 行含控制字符 U+%04X", i+1, r)
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

// ValidArch reports whether arch names a supported Mac CPU.
func ValidArch(arch string) bool { return arch == "arm64" || arch == "amd64" }

// ErrInvalidArch is returned for an arch outside arm64/amd64.
var ErrInvalidArch = errors.New("架构只能是 arm64 或 amd64")

// Validate checks everything the Mac may rely on before it downloads.
func (m Manifest) Validate() error {
	if !ValidArch(m.Arch) {
		return ErrInvalidArch
	}
	if _, ok := parseBuild(m.Build); !ok {
		return fmt.Errorf("build 不是有效的 64 位点分数字：%q", m.Build)
	}
	if strings.TrimSpace(m.Version) == "" || len(m.Version) > 128 {
		return errors.New("版本号为空或过长")
	}
	if m.Commit != "" && !commitOK.MatchString(m.Commit) {
		return fmt.Errorf("提交标识无效：%q", m.Commit)
	}
	if m.Size <= 0 || m.Size > maxZipBytes {
		return fmt.Errorf("包大小无效：%d", m.Size)
	}
	if !shaPattern.MatchString(m.SHA256) {
		return errors.New("sha256 不是 64 位小写十六进制")
	}
	if _, err := time.Parse(time.RFC3339, m.PublishedAt); err != nil {
		return fmt.Errorf("发布时间无效：%q", m.PublishedAt)
	}
	if filepath.Base(m.File) != m.File || !strings.HasSuffix(m.File, ".zip") || len(m.File) > 200 {
		return fmt.Errorf("包文件名无效：%q", m.File)
	}
	if arch := normalizeArch(detectArch(m.File)); arch != "" && arch != m.Arch {
		return fmt.Errorf("包文件名架构 %s 与 manifest %s 不一致", arch, m.Arch)
	}
	if err := m.LocalLoomd.validate(); err != nil {
		return err
	}
	if m.Signer != "" && !shaPattern.MatchString(m.Signer) {
		return errors.New("签名者不是 64 位小写十六进制")
	}
	if notes, err := NormalizeNotes(m.Notes); err != nil {
		return err
	} else if notes != m.Notes {
		return errors.New("更新说明没有规范化")
	}
	return m.checkCommit(m.LocalLoomd.Commit)
}

// An older package may omit the commit or record only its Git abbreviation.
func (m Manifest) checkCommit(embedded string) error {
	if m.Commit != "" && embedded != "" && !corerelease.SameCommit(m.Commit, embedded) {
		return fmt.Errorf("manifest 提交 %s 与包内 loomd.commit %s 不一致", m.Commit, embedded)
	}
	return nil
}

func updateDir() (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, dirName), nil
}

// Dir is the private package directory, created on demand.
func Dir() (string, error) {
	dir, err := updateDir()
	if err != nil {
		return "", err
	}
	if err := paths.PrivateDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func manifestPath(dir, arch string) string {
	return filepath.Join(dir, "Argo-macos-"+arch+".json")
}

// Publish copies zipPath into the private package directory, inspects the
// copy (never the source), and makes it the latest package for its
// architecture. archOverride and commitOverride are optional; empty means
// detect from the filename and the bundle. A build that is not greater than
// the published one is refused unless force is set, so a package from another
// build sequence (for example a CI run number below a local commit count)
// cannot silently make every Mac report "already up to date".
func Publish(zipPath, archOverride, commitOverride, notes string, force bool) (Manifest, error) {
	// Refuse bad notes before copying anything.
	notes, err := NormalizeNotes(notes)
	if err != nil {
		return Manifest{}, err
	}
	info, err := os.Lstat(zipPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("找不到安装包：%w", err)
	}
	if !info.Mode().IsRegular() {
		return Manifest{}, errors.New("安装包不是普通文件")
	}
	if info.Size() <= 0 || info.Size() > maxZipBytes {
		return Manifest{}, fmt.Errorf("安装包大小无效：%d 字节", info.Size())
	}
	arch := normalizeArch(archOverride)
	if arch == "" {
		arch = normalizeArch(detectArch(filepath.Base(zipPath)))
	}
	if !ValidArch(arch) {
		return Manifest{}, errors.New("无法确定架构：文件名里没有 arm64/amd64，请用 --arch 指定")
	}
	in, err := os.Open(zipPath)
	if err != nil {
		return Manifest{}, err
	}
	defer in.Close()

	dir, err := Dir()
	if err != nil {
		return Manifest{}, err
	}
	tmp, sum, size, err := copyForPublish(in, dir)
	if err != nil {
		return Manifest{}, err
	}
	kept := false
	defer func() {
		if !kept {
			os.Remove(tmp)
		}
	}()
	app, err := inspectZip(tmp)
	if err != nil {
		return Manifest{}, err
	}
	if app.arch != arch {
		return Manifest{}, fmt.Errorf("包内主程序架构是 %s，与发布架构 %s 不一致", app.arch, arch)
	}
	// Re-read latest under the publish lock so an older concurrent publisher
	// cannot roll it back.
	lock, err := os.OpenFile(filepath.Join(dir, ".publish-"+arch+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return Manifest{}, fmt.Errorf("打开发布锁失败：%w", err)
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return Manifest{}, fmt.Errorf("获取发布锁失败：%w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if !force {
		old, err := readManifest(dir, arch)
		switch {
		case errors.Is(err, ErrNoRelease):
			// First package for this architecture.
		case err != nil:
			return Manifest{}, err
		case old.Signer != "" && old.Signer != app.signer:
			// A different signer uses a separate build sequence.
		case compareBuilds(app.build, old.Build) <= 0:
			return Manifest{}, fmt.Errorf("%w：新包的 build %s 不大于已发布的 build %s；确认要重发或回退时加 --force", ErrNotNewer, app.build, old.Build)
		}
	}
	name := fmt.Sprintf("Argo-macos-%s-build%s-%s.zip", arch, app.build, sum[:16])
	m := Manifest{
		Arch:        arch,
		Build:       app.build,
		Version:     app.version,
		Commit:      commitOverride,
		Size:        size,
		SHA256:      sum,
		PublishedAt: time.Now().UTC().Format(time.RFC3339),
		File:        name,
		Notes:       notes,
		Signer:      app.signer,
		LocalLoomd:  app.localLoomd,
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	// Keep the full ID when available, leaving the bundled record verbatim.
	if len(m.LocalLoomd.Commit) > len(m.Commit) {
		m.Commit = m.LocalLoomd.Commit
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return Manifest{}, fmt.Errorf("写入安装包失败：%w", err)
	}
	kept = true
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	body = append(body, '\n')
	if err := writeAtomically(filepath.Join(dir, strings.TrimSuffix(name, ".zip")+".json"), body); err != nil {
		return Manifest{}, fmt.Errorf("归档版本信息失败：%w", err)
	}
	if err := writeAtomically(manifestPath(dir, arch), body); err != nil {
		return Manifest{}, fmt.Errorf("写入 manifest 失败：%w", err)
	}
	pruneArchives(dir, arch, m.File)
	return m, nil
}

// pruneArchives retains the active release (keepZip) and the newest remaining
// archived builds up to KeepArchives for arch, removing older managed .zip and
// .json pairs while holding the per-arch publish lock. Symlinks, directories,
// temporary files, and other architectures' files are never touched.
func pruneArchives(dir, arch, keepZip string) {
	if KeepArchives <= 0 || !ValidArch(arch) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := "Argo-macos-" + arch + "-build"
	keepStem := strings.TrimSuffix(keepZip, ".zip")
	type archiveCandidate struct {
		stem   string
		build  string
		hasZip bool
	}
	byStem := map[string]*archiveCandidate{}
	for _, e := range entries {
		name := e.Name()
		var (
			stem  string
			isZip bool
		)
		switch {
		case strings.HasSuffix(name, ".zip"):
			stem = strings.TrimSuffix(name, ".zip")
			isZip = true
		case strings.HasSuffix(name, ".json"):
			stem = strings.TrimSuffix(name, ".json")
		default:
			continue
		}
		if !strings.HasPrefix(stem, prefix) {
			continue
		}
		rest := strings.TrimPrefix(stem, prefix)
		dash := strings.LastIndexByte(rest, '-')
		if dash <= 0 || len(rest[dash+1:]) != 16 {
			continue
		}
		build, shaPrefix := rest[:dash], rest[dash+1:]
		if !buildPattern.MatchString(build) || !isLowerHex(shaPrefix) {
			continue
		}
		info, lerr := os.Lstat(filepath.Join(dir, name))
		if lerr != nil || !info.Mode().IsRegular() {
			continue
		}
		cand := byStem[stem]
		if cand == nil {
			cand = &archiveCandidate{stem: stem, build: build}
			byStem[stem] = cand
		}
		if isZip {
			cand.hasZip = true
		}
	}
	if len(byStem) <= KeepArchives {
		return
	}
	list := make([]archiveCandidate, 0, len(byStem))
	for _, cand := range byStem {
		list = append(list, *cand)
	}
	slices.SortFunc(list, func(a, b archiveCandidate) int {
		if a.hasZip != b.hasZip {
			if a.hasZip {
				return -1
			}
			return 1
		}
		if c := compareBuilds(b.build, a.build); c != 0 {
			return c
		}
		return cmp.Compare(b.stem, a.stem)
	})
	kept := 0
	if kc := byStem[keepStem]; kc != nil && kc.hasZip {
		kept = 1
	}
	for _, c := range list {
		if c.stem == keepStem {
			continue
		}
		if c.hasZip && kept < KeepArchives {
			kept++
			continue
		}
		for _, ext := range []string{".zip", ".json"} {
			p := filepath.Join(dir, c.stem+ext)
			if st, lerr := os.Lstat(p); lerr == nil && st.Mode().IsRegular() {
				_ = os.Remove(p)
			}
		}
	}
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

// NextBuild keeps repeated builds of the same revision ahead of the version
// already offered to Macs. minimum is normally the repository commit count.
func NextBuild(arch string, minimum uint64) (uint64, error) {
	if !ValidArch(arch) {
		return 0, ErrInvalidArch
	}
	if minimum > math.MaxInt64 {
		return 0, fmt.Errorf("minimum build 超出 64 位有符号整数上限：%d", minimum)
	}
	dir, err := Dir()
	if err != nil {
		return 0, err
	}
	m, err := readManifest(dir, arch)
	if errors.Is(err, ErrNoRelease) {
		return minimum, nil
	}
	if err != nil {
		return 0, err
	}
	major, err := strconv.ParseInt(strings.Split(m.Build, ".")[0], 10, 64)
	if err != nil || major < 0 || major >= math.MaxInt64 {
		return 0, fmt.Errorf("无法递增已发布的 build %q", m.Build)
	}
	if uint64(major) >= minimum {
		return uint64(major) + 1, nil
	}
	return minimum, nil
}

// NextVersion advances only the final component of the published app version.
// A new release directory starts at 1.0.1; reading the next version never
// advances the published version, so failed builds do not consume a number.
func NextVersion(arch string) (string, error) {
	m, err := Latest(arch)
	if errors.Is(err, ErrNoRelease) {
		return "1.0.1", nil
	}
	if err != nil {
		return "", err
	}
	parts := strings.Split(m.Version, ".")
	if len(parts) != 3 || !buildPattern.MatchString(m.Version) {
		return "", fmt.Errorf("无法递增已发布的版本 %q：需要三段数字，例如 1.0.1", m.Version)
	}
	patch, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil || patch == ^uint64(0) {
		return "", fmt.Errorf("无法递增已发布的版本 %q", m.Version)
	}
	parts[2] = strconv.FormatUint(patch+1, 10)
	return strings.Join(parts, "."), nil
}

// Latest reads and validates the manifest and package size for one
// architecture without changing the state directory.
func Latest(arch string) (Manifest, error) {
	m, _, err := latest(arch)
	return m, err
}

func latest(arch string) (Manifest, string, error) {
	if !ValidArch(arch) {
		return Manifest{}, "", ErrInvalidArch
	}
	dir, err := updateDir()
	if err != nil {
		return Manifest{}, "", err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return Manifest{}, "", fmt.Errorf("%w：%s", ErrNoRelease, arch)
	}
	if err != nil {
		return Manifest{}, "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return Manifest{}, "", fmt.Errorf("更新包目录不是当前用户的私有目录：%s", dir)
	}
	m, err := readManifest(dir, arch)
	if err != nil {
		return Manifest{}, "", err
	}
	st, err := os.Lstat(filepath.Join(dir, m.File))
	if err != nil {
		return Manifest{}, "", fmt.Errorf("更新包不存在：%w", err)
	}
	if !st.Mode().IsRegular() || st.Size() != m.Size {
		return Manifest{}, "", errors.New("更新包与 manifest 不一致")
	}
	return m, dir, nil
}

// Open opens the package of one architecture for streaming. The caller closes
// the file. O_NOFOLLOW stops a swapped symlink from naming another file.
func Open(arch string) (Manifest, *os.File, error) {
	m, dir, err := latest(arch)
	if err != nil {
		return Manifest{}, nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, m.File), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return Manifest{}, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return Manifest{}, nil, err
	}
	if !st.Mode().IsRegular() || st.Size() != m.Size {
		f.Close()
		return Manifest{}, nil, errors.New("更新包与 manifest 不一致")
	}
	return m, f, nil
}

func readManifest(dir, arch string) (Manifest, error) {
	data, err := os.ReadFile(manifestPath(dir, arch))
	if errors.Is(err, os.ErrNotExist) {
		return Manifest{}, fmt.Errorf("%w：%s", ErrNoRelease, arch)
	}
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("manifest 无法解析：%w", err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, fmt.Errorf("manifest 无效：%w", err)
	}
	if m.Arch != arch {
		return Manifest{}, fmt.Errorf("manifest 架构是 %s，不是 %s", m.Arch, arch)
	}
	return m, nil
}

func writeAtomically(target string, data []byte) error {
	dir := filepath.Dir(target)
	f, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	ok = true
	return nil
}

// copyForPublish copies the source into the package directory and hashes the
// bytes while copying. The manifest therefore describes exactly the file that
// is later renamed into place, even if the builder rewrites the source path.
func copyForPublish(in io.Reader, dir string) (tmp, sum string, size int64, err error) {
	f, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return "", "", 0, err
	}
	tmp = f.Name()
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0600); err != nil {
		return "", "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(in, maxZipBytes+1))
	if err != nil {
		return "", "", 0, err
	}
	if n > maxZipBytes {
		return "", "", 0, fmt.Errorf("安装包超过 %d 字节", maxZipBytes)
	}
	if n == 0 {
		return "", "", 0, errors.New("安装包为空")
	}
	if err := f.Sync(); err != nil {
		return "", "", 0, err
	}
	if err := f.Close(); err != nil {
		return "", "", 0, err
	}
	ok = true
	return tmp, hex.EncodeToString(h.Sum(nil)), n, nil
}

func detectArch(name string) string {
	lower := strings.ToLower(name)
	seen := map[string]bool{}
	for _, m := range archPattern.FindAllStringSubmatch(lower, -1) {
		seen[m[1]] = true
	}
	if len(seen) != 1 {
		return ""
	}
	for a := range seen {
		return a
	}
	return ""
}

func normalizeArch(arch string) string {
	switch arch {
	case "aarch64":
		return "arm64"
	case "x86_64":
		return "amd64"
	}
	return arch
}

// parseBuild parses a dotted numeric build whose components fit signed 64-bit
// integers (matching Swift's Int(part) in AppUpdateVersion.components).
func parseBuild(s string) ([]int64, bool) {
	if !buildPattern.MatchString(s) {
		return nil, false
	}
	parts := strings.Split(s, ".")
	out := make([]int64, len(parts))
	for i, part := range parts {
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil || v < 0 {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

// compareBuilds compares dotted numeric builds component by component, like
// the Mac's CFBundleVersion comparison. Missing trailing components are zero
// ("12" equals "12.0"). Both inputs already match parseBuild.
func compareBuilds(a, b string) int {
	as, _ := parseBuild(a)
	bs, _ := parseBuild(b)
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv int64
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

// bundleInfo is the subset of the app bundle that publish and the Mac need.
type bundleInfo struct {
	build      string
	version    string
	arch       string
	signer     string
	exe        []byte
	localLoomd LoomdInfo
}

// inspectZip validates the bundle layout and reads Info.plist, the embedded
// loomd manifest and the main executable's architecture from the copy.
func inspectZip(name string) (bundleInfo, error) {
	zr, err := zip.OpenReader(name)
	if err != nil {
		return bundleInfo{}, fmt.Errorf("不是有效的 zip：%w", err)
	}
	defer zr.Close()
	if err := rejectZIP64File(name); err != nil {
		return bundleInfo{}, err
	}
	appDir, err := zipAppDir(zr.File)
	if err != nil {
		return bundleInfo{}, err
	}
	if err := validateZipEntries(zr.File, appDir); err != nil {
		return bundleInfo{}, err
	}
	return inspectBundle(&zr.Reader, appDir)
}

func inspectBundle(zr *zip.Reader, appDir string) (bundleInfo, error) {
	var plistEntry *zip.File
	wantPlist := path.Join(appDir, "Contents/Info.plist")
	for _, f := range zr.File {
		if path.Clean(f.Name) == wantPlist {
			plistEntry = f
			break
		}
	}
	if plistEntry == nil {
		return bundleInfo{}, fmt.Errorf("zip 中没有 %s", wantPlist)
	}
	values, err := readPlist(plistEntry)
	if err != nil {
		return bundleInfo{}, err
	}
	build, version := strings.TrimSpace(values["CFBundleVersion"]), strings.TrimSpace(values["CFBundleShortVersionString"])
	if build == "" {
		return bundleInfo{}, errors.New("Info.plist 里没有 CFBundleVersion")
	}
	if _, ok := parseBuild(build); !ok {
		return bundleInfo{}, fmt.Errorf("CFBundleVersion 不是有效的 64 位点分数字：%q", build)
	}
	if version == "" {
		return bundleInfo{}, errors.New("Info.plist 里没有 CFBundleShortVersionString")
	}
	exe := strings.TrimSpace(values["CFBundleExecutable"])
	if exe == "" || exe != filepath.Base(exe) || strings.ContainsAny(exe, "\x00/\\") {
		return bundleInfo{}, errors.New("Info.plist 里的 CFBundleExecutable 无效")
	}
	exePath := path.Join(appDir, "Contents/MacOS", exe)
	var exeEntry *zip.File
	for _, f := range zr.File {
		if path.Clean(f.Name) == exePath {
			exeEntry = f
			break
		}
	}
	if exeEntry == nil {
		return bundleInfo{}, fmt.Errorf("zip 中没有主程序 %s", exePath)
	}
	data, err := readEntry(exeEntry, maxExecutableBytes)
	if err != nil {
		return bundleInfo{}, err
	}
	arch, err := machoArch(data)
	if err != nil {
		return bundleInfo{}, fmt.Errorf("主程序不是有效的 Mach-O：%w", err)
	}
	signer, err := signerOf(data)
	if err != nil {
		return bundleInfo{}, err
	}
	info := bundleInfo{build: build, version: version, arch: arch, signer: signer, exe: data}
	localPath := path.Join(appDir, "Contents/Resources/local/manifest.json")
	for _, f := range zr.File {
		if path.Clean(f.Name) != localPath {
			continue
		}
		data, err := readEntry(f, maxInfoPlistBytes)
		var doc struct {
			Loomd LoomdInfo `json:"loomd"`
		}
		if err == nil {
			err = json.Unmarshal(data, &doc)
		}
		if err != nil {
			return bundleInfo{}, fmt.Errorf("包内 local/manifest.json 无法解析：%w", err)
		}
		doc.Loomd.Commit = strings.TrimSpace(doc.Loomd.Commit)
		info.localLoomd = doc.Loomd
		break
	}
	return info, info.localLoomd.validate()
}

// zipAppDir requires exactly one top-level <name>.app and returns its name.
func zipAppDir(files []*zip.File) (string, error) {
	apps := map[string]bool{}
	for _, f := range files {
		top := strings.SplitN(f.Name, "/", 2)[0]
		if strings.HasSuffix(top, ".app") {
			apps[top] = true
		}
	}
	if len(apps) != 1 {
		return "", fmt.Errorf("zip 顶层必须恰好有一个 .app，实际找到 %d 个", len(apps))
	}
	for app := range apps {
		return app, nil
	}
	return "", errors.New("zip 顶层没有 .app")
}

// validateZipEntries enforces the exact archive safety rules checked by Mac's
// AppUpdateZipInspector.inspect: no traversal, absolute/non-canonical/duplicate
// names, invalid UTF-8, Windows drive prefixes, encrypted entries, symlinks,
// or excessive entry count / uncompressed total (>1 GiB).
func validateZipEntries(files []*zip.File, appDir string) error {
	_ = appDir
	if len(files) > maxVerifyEntries {
		return fmt.Errorf("更新包条目过多：%d > %d", len(files), maxVerifyEntries)
	}
	seen := make(map[string]struct{}, len(files))
	var total uint64
	for _, f := range files {
		name := f.Name
		if name == "" || !utf8.ValidString(name) || strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") || strings.Contains(name, "\\") {
			return fmt.Errorf("zip 条目名无效：%q", name)
		}
		if len(name) >= 2 && ((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) && name[1] == ':' {
			return fmt.Errorf("zip 条目名含驱动器前缀：%q", name)
		}
		clean := path.Clean(name)
		if strings.HasSuffix(name, "/") {
			clean += "/"
		}
		if clean != name {
			return fmt.Errorf("zip 条目名不是规范路径：%q", name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == ".." {
				return fmt.Errorf("zip 条目包含 ..：%q", name)
			}
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("zip 包含重复条目：%q", name)
		}
		seen[name] = struct{}{}
		if f.Flags&0x0001 != 0 {
			return fmt.Errorf("zip 包含加密条目：%q", name)
		}
		if f.Mode()&os.ModeSymlink != 0 || (f.ExternalAttrs>>16)&0xF000 == 0xA000 {
			return fmt.Errorf("zip 不允许包含符号链接：%q", name)
		}
		if f.CompressedSize64 >= 0xFFFFFFFF || f.UncompressedSize64 >= 0xFFFFFFFF {
			return fmt.Errorf("zip 包含不支持的 ZIP64 条目：%q", name)
		}
		if f.UncompressedSize64 > maxVerifyUncompressedBytes-total {
			return fmt.Errorf("更新包解压后总大小超过 %d MiB", maxVerifyUncompressedBytes>>20)
		}
		total += f.UncompressedSize64
	}
	return nil
}

// rejectZIP64 checks the ZIP End of Central Directory record for ZIP64
// sentinels (0xFFFF / 0xFFFFFFFF), matching Mac's AppUpdateZipInspector.
func rejectZIP64File(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	return rejectZIP64Reader(f, st.Size())
}

func rejectZIP64Reader(r io.ReaderAt, size int64) error {
	const (
		eocdMinSize = 22
		eocdMaxTail = 65535 + eocdMinSize
	)
	if size < eocdMinSize {
		return errors.New("zip 文件过小")
	}
	tailLen := min(size, int64(eocdMaxTail))
	buf := make([]byte, tailLen)
	if _, err := r.ReadAt(buf, size-tailLen); err != nil {
		return err
	}
	eocdPos := -1
	for i := len(buf) - eocdMinSize; i >= 0; i-- {
		if buf[i] == 0x50 && buf[i+1] == 0x4b && buf[i+2] == 0x05 && buf[i+3] == 0x06 {
			commentLen := int(binary.LittleEndian.Uint16(buf[i+20 : i+22]))
			if i+eocdMinSize+commentLen == len(buf) {
				eocdPos = i
				break
			}
		}
	}
	if eocdPos < 0 {
		return errors.New("zip 缺少 EOCD 记录")
	}
	disk := binary.LittleEndian.Uint16(buf[eocdPos+4 : eocdPos+6])
	cdDisk := binary.LittleEndian.Uint16(buf[eocdPos+6 : eocdPos+8])
	entriesDisk := binary.LittleEndian.Uint16(buf[eocdPos+8 : eocdPos+10])
	entriesTotal := binary.LittleEndian.Uint16(buf[eocdPos+10 : eocdPos+12])
	cdSize := binary.LittleEndian.Uint32(buf[eocdPos+12 : eocdPos+16])
	cdOffset := binary.LittleEndian.Uint32(buf[eocdPos+16 : eocdPos+20])
	if disk == 0xFFFF || cdDisk == 0xFFFF || entriesDisk == 0xFFFF || entriesTotal == 0xFFFF || cdSize == 0xFFFFFFFF || cdOffset == 0xFFFFFFFF {
		return errors.New("zip 使用了不支持的 ZIP64 格式")
	}
	// Also reject a ZIP64 EOCD locator immediately preceding EOCD.
	if eocdPos >= 20 && buf[eocdPos-20] == 0x50 && buf[eocdPos-19] == 0x4b && buf[eocdPos-18] == 0x06 && buf[eocdPos-17] == 0x07 {
		return errors.New("zip 使用了不支持的 ZIP64 格式")
	}
	return nil
}

// machoArch returns arm64 or amd64 for a thin Mach-O, and rejects a fat file:
// mac/build.sh builds one architecture per zip, and a fat binary would make
// the published arch ambiguous.
func machoArch(data []byte) (string, error) {
	if fat, err := macho.NewFatFile(bytes.NewReader(data)); err == nil {
		defer fat.Close()
		if len(fat.Arches) != 1 {
			return "", fmt.Errorf("包含 %d 个架构，需要单架构包", len(fat.Arches))
		}
		return cpuArch(fat.Arches[0].Cpu)
	}
	f, err := macho.NewFile(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer f.Close()
	return cpuArch(f.Cpu)
}

func cpuArch(cpu macho.Cpu) (string, error) {
	switch cpu {
	case macho.CpuArm64:
		return "arm64", nil
	case macho.CpuAmd64:
		return "amd64", nil
	}
	return "", fmt.Errorf("不支持的 CPU 类型 %v", cpu)
}

func readEntry(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s 超过 %d 字节", f.Name, limit)
	}
	return data, nil
}

// readPlist returns the top-level string values of an XML Info.plist. Only
// scalars are recorded; nested dictionaries and arrays are skipped.
func readPlist(f *zip.File) (map[string]string, error) {
	data, err := readEntry(f, maxInfoPlistBytes)
	if err != nil {
		return nil, err
	}
	values, err := parsePlist(data)
	if err != nil {
		return nil, fmt.Errorf("Info.plist 无法解析：%w", err)
	}
	return values, nil
}
