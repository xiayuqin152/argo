package testisolate

// A test process must not be able to start a real agent CLI or reach a real
// model gateway: a fake a test forgot to write would otherwise fall through
// PATH to the developer's own claude and spend their quota (an earlier test
// that removed its fake claude did exactly that, through /usr/bin).
//
// Main therefore gives the process
//   - a PATH made of one directory of symlinks to the system tools (the
//     necessary tools from /usr/bin and friends, excluding agent CLIs and
//     anything that resolves into the invoking user's home), and
//   - none of the credential or gateway variables those CLIs read.
//
// Tests build the PATH of a subprocess with Path(dirs...): their own fakes
// first, then the same system tools.

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// rgEnv hands the ripgrep the developer has installed to the tests that run
// it for real (internal/rgdist/rgtest). It is not on the test PATH: a test that
// expects no ripgrep must not find one.
const rgEnv = "LOOM_TEST_RG"

// herdrCoreEnv hands the resolved host herdr-core binary across nested isolated
// test processes after Main replaces HOME and PATH.
const herdrCoreEnv = "LOOM_TEST_HERDR_CORE"

// toolDirEnv hands the tool directory to fixture helpers. Main always builds
// its own: an inherited directory is not evidence of isolation.
const toolDirEnv = "LOOM_TEST_TOOLS"

var isolatedTools string

// AgentCLIs are the commands of every public agent CLI. They are the
// commands of providers' agentCatalog; TestAgentCLIsCoverCatalog keeps the
// two lists equal.
var AgentCLIs = []string{
	"claude", "codex", "gemini", "opencode", "cursor-agent", "amp", "qwen",
	"copilot", "kimi", "crush", "goose", "aider", "droid", "kiro-cli", "agy",
}

// systemDirs are where a test may find the tools it shells out to, in
// lookup order.
var systemDirs = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// Only tools actually needed by tests are handed over. Copying every command
// from system directories also copies unknown agent launchers and wrappers.
// Keep the JS fixture list equal (safe-path.test.mjs).
var SystemTools = strings.Fields(`
Xvfb ar as awk base64 basename bash bzip2 c++ cat cc chmod cmp cp curl cut
date dd df diff dirname du echo env false file find fish flock free g++ gcc getconf git
go gofmt grep gzip head hostname id jq kill ld ln locale ls make mkdir mkfifo mktemp
mv netstat node nodejs nproc od perl pgrep pkill printf ps pwd python python3
ranlib readlink realpath rm rmdir sed seq setsid sh sha256sum shasum sleep sort ss ssh stat stty tar
tee test timeout top touch tr true tty uname uniq unshare unzip wc which who xargs xz yes zip zsh
`)

// agentEnvPrefixes start the names of the variables an agent CLI or terminal
// multiplexer takes its account, gateway, socket, or configuration from.
var agentEnvPrefixes = []string{"ANTHROPIC_", "OPENAI_", "CLAUDE", "CODEX_", "GEMINI_", "KIMI_", "HC_", "HERDR_"}

// RipgrepPath is the ripgrep the developer has installed, found the way the
// product finds it before Main cut the PATH: "" when there is none.
func RipgrepPath() string { return os.Getenv(rgEnv) }

// HerdrCorePath is the private seed copy of herdr-core prepared for this test
// process, or "" when unavailable.
func HerdrCorePath() string { return os.Getenv("ARGO_HERDR_CORE_SEED") }

// Path is the PATH for a subprocess a test starts: dirs (the test's own
// fakes) first, then the system tools, and never an agent CLI the developer
// has installed.
func Path(dirs ...string) string {
	tools := isolatedTools
	if tools == "" {
		panic("testisolate.Path: TestMain did not call testisolate.Main")
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			panic("testisolate.Path requires a fixture directory: " + dir)
		}
		real, _ := filepath.EvalSymlinks(dir)
		for _, system := range systemDirs {
			systemReal, _ := filepath.EvalSymlinks(system)
			if filepath.Clean(dir) == system || real != "" && real == systemReal {
				panic("testisolate.Path requires a fixture directory: " + dir)
			}
		}
	}
	return strings.Join(append(append([]string(nil), dirs...), tools), string(os.PathListSeparator))
}

// isolateAgentCLIs makes agent CLIs and their credentials unreachable from
// this process and everything it starts. root is the process's private
// directory; invokingHome is the home the process was started with, whose
// contents are never system tools.
func isolateAgentCLIs(root, invokingHome string) error {
	// Locate host ripgrep and herdr-core BEFORE scrubbing env or wiping PATH.
	_, rgSet := os.LookupEnv(rgEnv)
	var foundRG string
	if !rgSet {
		foundRG = ripgrepPath(invokingHome)
	}
	hcExplicit, hcSet := os.LookupEnv(herdrCoreEnv)
	argoBuildHome := os.Getenv("ARGO_BUILD_HOME")
	var foundHC string
	var foundHCTarball string
	if hcSet {
		foundHC = strings.TrimSpace(hcExplicit)
	} else {
		foundHC, foundHCTarball = locateHostHerdrCore(invokingHome, argoBuildHome)
	}

	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(key)
		// Other public CLIs use Google/OpenRouter/provider-specific keys.
		// Gateway URLs and credentials must not depend on a catalog prefix.
		for _, suffix := range []string{"_API_KEY", "_TOKEN", "_SECRET", "_PASSWORD", "_CREDENTIALS", "_BASE_URL"} {
			if strings.HasSuffix(upper, suffix) || upper == "API_KEY" {
				os.Unsetenv(key)
			}
		}
		for _, prefix := range agentEnvPrefixes {
			if strings.HasPrefix(upper, prefix) {
				os.Unsetenv(key)
			}
		}
		switch upper {
		case "BROWSER", "HISTFILE", "TERM_PROGRAM", "TERM_PROGRAM_VERSION":
			os.Unsetenv(key)
		}
	}
	if !rgSet {
		if err := os.Setenv(rgEnv, foundRG); err != nil {
			return err
		}
	}
	if err := stagePrivateHerdrCoreSeed(root, hcSet, foundHC, foundHCTarball); err != nil {
		return err
	}
	if err := os.Setenv("HC_LAUNCHD_DIRECT", "1"); err != nil {
		return err
	}
	tools := filepath.Join(root, "tools")
	if err := buildToolDir(tools, systemDirs, goToolchainDir(), invokingHome); err != nil {
		return err
	}
	if err := os.Setenv(toolDirEnv, tools); err != nil {
		return err
	}
	isolatedTools = tools
	return os.Setenv("PATH", tools)
}

func locateHostHerdrCore(invokingHome, argoBuildHome string) (binPath, tarballPath string) {
	if p, err := exec.LookPath("herdr-core"); err == nil && isExecutableRegular(p) {
		return p, ""
	}
	if invokingHome != "" {
		cand := filepath.Join(invokingHome, ".local", "bin", "herdr-core")
		if isExecutableRegular(cand) {
			return cand, ""
		}
		if runtime.GOOS == "darwin" {
			appBin := filepath.Join(invokingHome, ".local", "share", "herdr-core", "active", "Herdr Core.app", "Contents", "MacOS", "herdr-core")
			if isExecutableRegular(appBin) {
				return appBin, ""
			}
		}
	}
	if argoBuildHome == "" && invokingHome != "" {
		argoBuildHome = filepath.Join(invokingHome, ".local", "share", "argo-build")
	}
	if argoBuildHome != "" {
		if target := herdrCoreTargetName(runtime.GOOS, runtime.GOARCH); target != "" {
			tb := filepath.Join(argoBuildHome, "downloads", "herdr-core-0.1.22-"+target+".tar.gz")
			if info, err := os.Stat(tb); err == nil && !info.IsDir() {
				return "", tb
			}
		}
	}
	return "", ""
}

func herdrCoreTargetName(goos, goarch string) string {
	var o, a string
	switch goos {
	case "linux":
		o = "linux"
	case "darwin":
		o = "macos"
	}
	switch goarch {
	case "amd64":
		a = "x86_64"
	case "arm64":
		a = "aarch64"
	}
	if o == "" || a == "" {
		return ""
	}
	return o + "-" + a
}

func isExecutableRegular(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir() && info.Mode()&0111 != 0
}

func stagePrivateHerdrCoreSeed(root string, hcExplicitSet bool, foundBin, foundTarball string) error {
	seedDst := filepath.Join(root, "seed", "herdr-core")
	switch {
	case foundBin != "" && isExecutableRegular(foundBin):
		if err := os.MkdirAll(filepath.Dir(seedDst), 0700); err != nil {
			return err
		}
		if filepath.Clean(foundBin) != filepath.Clean(seedDst) {
			if err := copyExecutable(foundBin, seedDst); err != nil {
				return err
			}
		}
	case foundTarball != "":
		if err := os.MkdirAll(filepath.Dir(seedDst), 0700); err != nil {
			return err
		}
		if err := extractHerdrCoreFromTarball(foundTarball, seedDst); err != nil {
			return err
		}
	default:
		os.Unsetenv("ARGO_HERDR_CORE_SEED")
		if !hcExplicitSet {
			_ = os.Setenv(herdrCoreEnv, "")
		}
		return nil
	}
	if err := os.Setenv("ARGO_HERDR_CORE_SEED", seedDst); err != nil {
		return err
	}
	return os.Setenv(herdrCoreEnv, seedDst)
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Chmod(0755); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func extractHerdrCoreFromTarball(tarball, dst string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("herdr-core binary not found in %s", tarball)
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if (hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA) &&
			(name == "herdr-core" || name == "Herdr Core.app/Contents/MacOS/herdr-core") {
			tmp := dst + ".tmp"
			out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, io.LimitReader(tr, 128<<20))
			closeErr := out.Close()
			if copyErr != nil {
				_ = os.Remove(tmp)
				return copyErr
			}
			if closeErr != nil {
				_ = os.Remove(tmp)
				return closeErr
			}
			if err := os.Chmod(tmp, 0755); err != nil {
				_ = os.Remove(tmp)
				return err
			}
			return os.Rename(tmp, dst)
		}
	}
}

// goToolchainDir is the directory of the go command on the PATH the process
// started with, falling back to runtime.GOROOT()/bin when the test binary was
// invoked through an explicit toolchain path not on PATH.
func goToolchainDir() string {
	if path, err := exec.LookPath("go"); err == nil {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real
		}
		return filepath.Dir(path)
	}
	if goroot := runtime.GOROOT(); goroot != "" {
		cand := filepath.Join(goroot, "bin", "go")
		if isExecutableRegular(cand) {
			if real, err := filepath.EvalSymlinks(cand); err == nil {
				return filepath.Dir(real)
			}
			return filepath.Dir(cand)
		}
	}
	return ""
}

// ripgrepPath is the ripgrep the product would use, found the way it finds
// it: on the PATH the process started with, then at ~/.local/bin/rg. It is ""
// when there is none.
func ripgrepPath(invokingHome string) string {
	if path, err := exec.LookPath("rg"); err == nil {
		return path
	}
	path := filepath.Join(invokingHome, ".local", "bin", "rg")
	if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
		return path
	}
	return ""
}

// buildToolDir fills dst with a symlink for each executable in dirs (the
// first directory that has a name wins) except agent CLIs and anything that
// resolves into invokingHome, then adds go and gofmt from goDir.
func buildToolDir(dst string, dirs []string, goDir, invokingHome string) error {
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	skip := map[string]bool{}
	for _, name := range AgentCLIs {
		skip[name] = true
	}
	home := invokingHome
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	gorootBin := ""
	if gr := runtime.GOROOT(); gr != "" {
		gorootBin = filepath.Join(gr, "bin")
		if real, err := filepath.EvalSymlinks(gorootBin); err == nil {
			gorootBin = real
		}
	}
	link := func(dir, name string, allowCompilerGOROOT bool) error {
		if skip[name] || !slices.Contains(SystemTools, name) {
			return nil
		}
		src := filepath.Join(dir, name)
		real, err := filepath.EvalSymlinks(src)
		if err != nil || skip[filepath.Base(real)] {
			return nil
		}
		if inside(home, real) && !(allowCompilerGOROOT && gorootBin != "" && filepath.Dir(real) == gorootBin) {
			return nil
		}
		err = os.Symlink(real, filepath.Join(dst, name))
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if err := link(dir, e.Name(), false); err != nil {
				return fmt.Errorf("system tool directory: %w", err)
			}
		}
	}
	if goDir != "" {
		for _, name := range []string{"go", "gofmt"} {
			if _, err := os.Stat(filepath.Join(goDir, name)); err != nil {
				continue
			}
			if err := link(goDir, name, true); err != nil {
				return fmt.Errorf("system tool directory: %w", err)
			}
		}
	}
	return nil
}

// inside reports whether path is dir or lies under it.
func inside(dir, path string) bool {
	if dir == "" || dir == string(filepath.Separator) {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
