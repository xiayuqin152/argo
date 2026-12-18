package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/agent/store"
	"loom/internal/herdrcore"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

const (
	fgDirPrefix         = ".fg-"
	fgBinSubdir         = "fg-bin"
	fgClaimedFile       = "fg.claimed"
	fgSessionFile       = "fg.sid"
	fgOrigAgyRealBinEnv = "ARGO_FG_AGY_REAL_BIN"
)

// knownFGAgentNames are the public Persona-recognized agent CLI binary names
// eligible for foreground process-group promotion.
var knownFGAgentNames = []string{
	"claude",
	"codex",
	"agy",
	"traex",
	"traecli",
	"trae-cli",
	"trae_cli",
}

func isKnownFGAgentName(name string) bool {
	for _, n := range knownFGAgentNames {
		if name == n {
			return true
		}
	}
	return false
}

// Only the live wrapper needs a fallback. Its own environment predates the
// CLI's PATH shims and can contain credentials, so keep it out of the run files.
func releaseAgentShell(terminalID string) ([]string, []string, error) {
	socket, err := ptyd.SocketPath()
	if err != nil {
		return nil, nil, err
	}
	argv, env, err := (&ptyd.Client{Socket: socket}).ReleaseAgent(terminalID)
	if errors.Is(err, ptyd.ErrUnavailable) || errors.Is(err, ptyd.ErrNoAnswer) {
		argv, env = ptyd.FallbackShellHandoff(terminalID, os.Getenv("LOOM_CONTEXT"), os.Environ())
		return argv, env, nil
	}
	return argv, env, err
}

func preserveHCIntoEnv(env []string) []string {
	out := append([]string(nil), env...)
	for _, key := range []string{"HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE"} {
		val := os.Getenv(key)
		if val == "" {
			continue
		}
		out = replaceOrAppendEnv(out, key, val)
	}
	return out
}

func startClearHCTerminalAgentLabels() <-chan struct{} {
	if strings.TrimSpace(os.Getenv("HC_TERMINAL_SOCKET")) == "" || strings.TrimSpace(os.Getenv("HC_TERMINAL_ID")) == "" {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		clearHCTerminalAgentLabels()
	}()
	return done
}

func clearHCTerminalAgentLabels() {
	sock := strings.TrimSpace(os.Getenv("HC_TERMINAL_SOCKET"))
	termAddr := strings.TrimSpace(os.Getenv("HC_TERMINAL_ID"))
	if sock == "" || termAddr == "" {
		return
	}
	owned := false
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:    sock,
		Owned:     &owned,
		AutoStart: false,
	})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, _ = cl.TerminalLabel(ctx, termAddr, map[string]string{
		"argo.run":    "",
		"argo.launch": "",
	})
}

// Wrappers can overlap for one run, so each gets its own shims and claim.
type foregroundShim struct {
	dir, bin *os.Root
	names    []string
}

func (fg *foregroundShim) close() {
	if fg.bin != nil {
		fg.bin.Close()
	}
	if fg.dir != nil {
		fg.dir.Close()
	}
}

func (fg *foregroundShim) prepare(run, engine string, env []string) ([]string, error) {
	runDir, err := store.Dir(run)
	if err != nil {
		return env, err
	}
	exe, err := paths.Executable()
	if err != nil {
		return env, err
	}
	dir, err := os.MkdirTemp(runDir, fgDirPrefix)
	if err != nil {
		return env, err
	}
	fg.dir, err = os.OpenRoot(dir)
	if err != nil {
		return env, err
	}
	if err := fg.dir.Mkdir(fgBinSubdir, 0700); err != nil {
		return env, err
	}
	fg.bin, err = os.OpenRoot(filepath.Join(dir, fgBinSubdir))
	if err != nil {
		return env, err
	}
	sid, err := unix.Getsid(0)
	if err != nil {
		return env, err
	}
	if err := writeForegroundFile(fg.dir, fgSessionFile, strconv.Itoa(sid)+"\n", 0600); err != nil {
		return env, err
	}

	path := fg.bin.Name()
	if old, _ := envPath(env); old != "" {
		path += string(os.PathListSeparator) + old
	}
	out := replaceOrAppendEnv(env, "PATH", path)
	switch engine {
	case "claude":
		fg.names = []string{"claude"}
	case "codex":
		fg.names = []string{"codex", "node"}
	default:
		fg.names = append([]string{"node"}, knownFGAgentNames...)
		// Non-exec agy wrappers may invoke AGY_REAL_BIN directly.
		if orig := resolveOrigAgyRealBin(env, fg.bin.Name()); orig != "" {
			fg.names = append(fg.names, "agy-real")
			out = replaceOrAppendEnv(out, fgOrigAgyRealBinEnv, orig)
			out = replaceOrAppendEnv(out, "AGY_REAL_BIN", filepath.Join(fg.bin.Name(), "agy-real"))
		}
	}
	// Preserve the _fg arguments and O_EXCL claim protocol across upgrades.
	stableExe := shellQuoteSingle(install.StablePath(exe))
	for _, name := range fg.names {
		mode := name
		if name == "node" {
			mode = "codex-node"
		}
		body := "#!/bin/sh\nexec " + stableExe + " _fg " + shellQuoteSingle(dir) + " " + shellQuoteSingle(mode) + " \"$@\"\n"
		if err := writeForegroundFile(fg.bin, name, body, 0700); err != nil {
			return env, err
		}
	}
	return out, nil
}

func writeForegroundFile(dir *os.Root, name, body string, mode os.FileMode) error {
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(body)
	return errors.Join(err, f.Close())
}

// Only remove known entries in this launch's original directories. Remove
// directories when empty so unexpected content stays available.
func (fg *foregroundShim) cleanup() error {
	for _, dir := range []*os.Root{fg.dir, fg.bin} {
		opened, err := dir.Stat(".")
		if err != nil {
			return err
		}
		current, err := os.Lstat(dir.Name())
		if err != nil {
			return err
		}
		if !os.SameFile(opened, current) {
			return fmt.Errorf("foreground directory changed: %s", dir.Name())
		}
	}
	if err := removeForegroundFiles(fg.bin, fg.names...); err != nil {
		return err
	}
	if err := removeForegroundFiles(fg.dir, fgSessionFile, fgClaimedFile); err != nil {
		return err
	}
	if err := fg.dir.Remove(fgBinSubdir); err != nil {
		return err
	}
	return os.Remove(fg.dir.Name())
}

func removeForegroundFiles(dir *os.Root, names ...string) error {
	for _, name := range names {
		info, err := dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !isForegroundFile(info) {
			return fmt.Errorf("unexpected foreground file: %s", filepath.Join(dir.Name(), name))
		}
		if err := dir.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func resolveOrigAgyRealBin(env []string, fgDir string) string {
	var envAgyReal, envHome string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "AGY_REAL_BIN="); ok {
			envAgyReal = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			envHome = strings.TrimSpace(v)
		}
	}
	cand := envAgyReal
	if cand == "" {
		home := envHome
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			cand = filepath.Join(home, ".local", "bin", "agy-real")
		}
	}
	if cand == "" {
		return ""
	}
	cleanCand := filepath.Clean(cand)
	if fgDir != "" && filepath.Clean(filepath.Dir(cleanCand)) == filepath.Clean(fgDir) {
		return ""
	}
	st, err := os.Stat(cleanCand)
	if err != nil || st.IsDir() || st.Mode()&0111 == 0 {
		return ""
	}
	return cleanCand
}

func preclaimDirectNativeCLI(dir, execPath string, childPID int) {
	base := filepath.Base(execPath)
	if !isKnownFGAgentName(base) {
		return
	}
	// If execPath is @openai/codex/bin/codex.js (a node entry script),
	// do NOT preclaim — let fg-bin/node swap in the native vendor codex binary!
	if base == "codex" {
		if _, _, ok := resolveCodexVendorFromEntryScript(execPath); ok {
			return
		}
	}
	if isShellWrapperScript(execPath) {
		return
	}
	claimForeground(dir, childPID)
}

func claimForeground(dir string, pid int) bool {
	f, err := os.OpenFile(filepath.Join(dir, fgClaimedFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false
	}
	if err == nil {
		_, err = f.WriteString(strconv.Itoa(pid) + "\n")
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "argo: 认领前台进程组失败：%v\n", err)
	}
	return err == nil
}

func isShellWrapperScript(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var head [128]byte
	n, _ := io.ReadFull(f, head[:])
	if n < 2 || head[0] != '#' || head[1] != '!' {
		return false
	}
	line, _, _ := bytes.Cut(head[:n], []byte{'\n'})
	return !bytes.Contains(line, []byte("node")) && !bytes.Contains(line, []byte("bun"))
}

func readClaimedFGPGID(dir string) int {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0
	}
	defer root.Close()
	return foregroundClaimPID(root)
}

func isForegroundFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}

// Read the claim in the original launch directory, even if it was renamed.
func foregroundClaimPID(dir *os.Root) int {
	if dir == nil {
		return 0
	}
	info, err := dir.Lstat(fgClaimedFile)
	if err != nil || !isForegroundFile(info) {
		return 0
	}
	f, err := dir.OpenFile(fgClaimedFile, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return 0
	}
	var b [32]byte
	n, err := f.ReadAt(b[:], 0)
	if err != io.EOF {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func replaceOrAppendEnv(env []string, key, val string) []string {
	prefix := key + "="
	replaced := false
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if !replaced {
				out = append(out, prefix+val)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}

func stripPathEntry(rawPath, removeDir string) string {
	cleanRemove := filepath.Clean(removeDir)
	var kept []string
	for _, part := range filepath.SplitList(rawPath) {
		if part == "" {
			continue
		}
		if filepath.Clean(part) == cleanRemove {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func lookupInPathList(name, pathList string) (string, error) {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		st, err := os.Stat(cand)
		if err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand, nil
		}
	}
	return "", exec.ErrNotFound
}

func removeEnvKey(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// fgCommand implements the hidden `argo _fg <runDir> <engine> [args...]` shim.
func fgCommand(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: argo _fg <runDir> <engine> [args...]")
	}
	runDir := args[0]
	mode := args[1]
	restArgs := args[2:]

	fgDir := filepath.Join(runDir, fgBinSubdir)
	strippedPath := stripPathEntry(os.Getenv("PATH"), fgDir)
	cleanEnv := replaceOrAppendEnv(os.Environ(), "PATH", strippedPath)

	if mode == "codex-node" {
		if len(restArgs) >= 1 {
			if vendorBin, pkgRoot, ok := resolveCodexVendorFromEntryScript(restArgs[0]); ok {
				if tryClaimAndPromoteFG(runDir) {
					// Promoted (or already promoted in this exact PID by fg-bin/codex).
				}
				execEnv := applyCodexManagedEnv(cleanEnv, pkgRoot)
				execArgv := append([]string{"codex"}, restArgs[1:]...)
				return syscall.Exec(vendorBin, execArgv, execEnv)
			}
		}
		realNode, err := lookupInPathList("node", strippedPath)
		if err != nil {
			return fmt.Errorf("_fg resolve node: %w", err)
		}
		// Keep current environment if fg.claimed is not claimed yet so a later
		// codex-real invocation in the same wrapper still hits fg-bin/node.
		nodeEnv := os.Environ()
		if readClaimedFGPGID(runDir) > 0 {
			nodeEnv = cleanEnv
		}
		return syscall.Exec(realNode, append([]string{"node"}, restArgs...), nodeEnv)
	}

	if mode == "agy-real" {
		realAgyBin := strings.TrimSpace(os.Getenv(fgOrigAgyRealBinEnv))
		if realAgyBin == "" {
			var err error
			realAgyBin, err = lookupInPathList("agy-real", strippedPath)
			if err != nil {
				return fmt.Errorf("_fg resolve agy-real: %w", err)
			}
		}
		execEnv := removeEnvKey(cleanEnv, fgOrigAgyRealBinEnv)
		execEnv = replaceOrAppendEnv(execEnv, "AGY_REAL_BIN", realAgyBin)
		tryClaimAndPromoteFG(runDir)
		return syscall.Exec(realAgyBin, append([]string{"agy"}, restArgs...), execEnv)
	}

	targetName := mode
	realBin, err := lookupInPathList(targetName, strippedPath)
	if err != nil {
		return fmt.Errorf("_fg resolve %s: %w", targetName, err)
	}

	if mode == "agy" {
		if isShellWrapperScript(realBin) && strings.TrimSpace(os.Getenv(fgOrigAgyRealBinEnv)) != "" {
			// Defer fg.claimed so the wrapper's AGY_REAL_BIN invocation hits
			// fg-bin/agy-real and promotes the real agy binary with argv[0]="agy".
			return syscall.Exec(realBin, append([]string{"agy"}, restArgs...), cleanEnv)
		}
		execEnv := removeEnvKey(cleanEnv, fgOrigAgyRealBinEnv)
		if orig := strings.TrimSpace(os.Getenv(fgOrigAgyRealBinEnv)); orig != "" {
			execEnv = replaceOrAppendEnv(execEnv, "AGY_REAL_BIN", orig)
		}
		tryClaimAndPromoteFG(runDir)
		return syscall.Exec(realBin, append([]string{"agy"}, restArgs...), execEnv)
	}

	if mode == "codex" {
		if vendorBin, pkgRoot, ok := resolveCodexVendorFromEntryScript(realBin); ok {
			tryClaimAndPromoteFG(runDir)
			execEnv := applyCodexManagedEnv(cleanEnv, pkgRoot)
			return syscall.Exec(vendorBin, append([]string{"codex"}, restArgs...), execEnv)
		}
		// If realBin is a shell wrapper around codex-real (e.g. ~/.local/bin/codex),
		// claim & promote this PID now and keep fg-bin/node in PATH if realBin is
		// a shell script so `exec codex-real` inside realBin swaps in vendor codex!
		promoted := tryClaimAndPromoteFG(runDir)
		execEnv := cleanEnv
		if promoted && isShellWrapperScript(realBin) {
			execEnv = os.Environ()
		}
		return syscall.Exec(realBin, append([]string{"codex"}, restArgs...), execEnv)
	}

	tryClaimAndPromoteFG(runDir)
	return syscall.Exec(realBin, append([]string{targetName}, restArgs...), cleanEnv)
}

func sameSessionAsWrapper(runDir string) bool {
	b, err := os.ReadFile(filepath.Join(runDir, fgSessionFile))
	if err != nil {
		return true
	}
	wantSid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || wantSid <= 0 {
		return true
	}
	curSid, err := unix.Getsid(0)
	if err != nil {
		return false
	}
	return curSid == wantSid
}

func tryClaimAndPromoteFG(runDir string) bool {
	if !sameSessionAsWrapper(runDir) {
		return false
	}
	selfPID := os.Getpid()
	if !claimForeground(runDir, selfPID) {
		// An exec chain such as codex -> codex-real -> node keeps its PID.
		return readClaimedFGPGID(runDir) == selfPID
	}

	_ = syscall.Setpgid(0, 0)
	if isTTY(0) {
		_ = tcsetpgrp(0, selfPID)
	}
	return true
}

func applyCodexManagedEnv(env []string, pkgRoot string) []string {
	var filtered []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "CODEX_MANAGED_BY_NPM", "CODEX_MANAGED_BY_BUN", "CODEX_MANAGED_BY_PNPM", "CODEX_MANAGED_BY_VITE_PLUS":
			continue
		}
		filtered = append(filtered, kv)
	}
	filtered = replaceOrAppendEnv(filtered, "CODEX_MANAGED_PACKAGE_ROOT", pkgRoot)
	filtered = replaceOrAppendEnv(filtered, "CODEX_MANAGED_BY_NPM", "1")
	return filtered
}

func codexPlatformPackageAndTriple(goos, goarch string) (pkg, triple string) {
	switch goos {
	case "linux":
		switch goarch {
		case "amd64":
			return "@openai/codex-linux-x64", "x86_64-unknown-linux-musl"
		case "arm64":
			return "@openai/codex-linux-arm64", "aarch64-unknown-linux-musl"
		}
	case "darwin":
		switch goarch {
		case "amd64":
			return "@openai/codex-darwin-x64", "x86_64-apple-darwin"
		case "arm64":
			return "@openai/codex-darwin-arm64", "aarch64-apple-darwin"
		}
	}
	return "", ""
}

// resolveCodexVendorFromEntryScript checks whether scriptPath resolves (through
// symlinks like codex-real -> ../lib/node_modules/@openai/codex/bin/codex.js)
// to an @openai/codex Node entry script and locates its native vendor binary.
func resolveCodexVendorFromEntryScript(scriptPath string) (vendorBin, pkgRoot string, ok bool) {
	if scriptPath == "" {
		return "", "", false
	}
	real, err := filepath.EvalSymlinks(scriptPath)
	if err != nil {
		return "", "", false
	}
	slash := filepath.ToSlash(real)
	if !strings.HasSuffix(slash, "/bin/codex.js") {
		return "", "", false
	}
	pkgRoot = filepath.Dir(filepath.Dir(real))
	platPkg, triple := codexPlatformPackageAndTriple(runtime.GOOS, runtime.GOARCH)
	if platPkg == "" || triple == "" {
		return "", "", false
	}

	var roots []string
	// 1. Nested node_modules inside @openai/codex and ancestor node_modules (Node require.resolve order).
	for cur := pkgRoot; ; {
		roots = append(roots, filepath.Join(cur, "node_modules", filepath.FromSlash(platPkg), "vendor"))
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// 2. Direct vendor directory inside @openai/codex.
	roots = append(roots, filepath.Join(pkgRoot, "vendor"))

	for _, vr := range roots {
		cand := filepath.Join(vr, triple, "bin", "codex")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand, pkgRoot, true
		}
	}
	return "", "", false
}

// Test hooks for verifying that agent wrapper process-group signals are never
// sent after cmd.Wait has reaped the child leader PID or to an unverified fgPGID.
var (
	agentHangupGrace      = hangupGrace
	killAgentProcessGroup = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(-pid, sig)
	}
	waitAgentCmd = func(cmd *exec.Cmd) error {
		return cmd.Wait()
	}
)

type agentChildExit struct {
	sighup bool
	err    error
}

type agentChildGroup struct {
	mu              sync.Mutex
	pid             int
	wrapperPGID     int
	wrapperSID      int
	fgDir           *os.Root
	verifiedFGPID   int
	verifiedFGStart string
	reaped          bool
}

func (g *agentChildGroup) signal(sig syscall.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.signalLocked(sig)
}

func (g *agentChildGroup) signalIfAlive(p *os.Process, sig syscall.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	if p != nil && errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return
	}
	g.signalLocked(sig)
}

func (g *agentChildGroup) signalLocked(sig syscall.Signal) {
	if g.reaped || g.pid <= 0 {
		return
	}
	// Verify any claimed foreground grandchild PGID before signaling g.pid:
	// if g.pid exits immediately on sig, its grandchild can be reparented
	// before a subsequent tree check runs.
	fgPGID := g.verifiedFGPGIDLocked()
	_ = killAgentProcessGroup(g.pid, sig)
	if fgPGID > 0 {
		_ = killAgentProcessGroup(fgPGID, sig)
	}
}

func (g *agentChildGroup) finishAndRelease(killGroups bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return
	}
	if killGroups {
		g.signalLocked(syscall.SIGKILL)
	}
	g.reaped = true
}

func (g *agentChildGroup) verifiedFGPGIDLocked() int {
	fgPGID := foregroundClaimPID(g.fgDir)
	if fgPGID <= 0 || fgPGID == g.wrapperPGID || fgPGID == g.pid {
		return 0
	}
	if g.fgPGIDOwnedLocked(fgPGID) {
		return fgPGID
	}
	return 0
}

func (g *agentChildGroup) fgPGIDOwnedLocked(fgPGID int) bool {
	if fgPGID <= 0 || g.wrapperSID <= 0 {
		return false
	}
	// Fast path: the claimed foreground group leader itself still exists.
	sid, sErr := unix.Getsid(fgPGID)
	pgid, pErr := unix.Getpgid(fgPGID)
	if sErr == nil && pErr == nil {
		if sid != g.wrapperSID || pgid != fgPGID {
			return false
		}
		if g.wrapperSID == os.Getpid() {
			// This wrapper is the session leader, so only descendants of this
			// terminal session can share g.wrapperSID.
			return true
		}
		if g.verifiedFGPID == fgPGID && g.verifiedFGStart != "" && procid.Start(fgPGID) == g.verifiedFGStart {
			return true
		}
		if slices.Contains(procid.Tree(g.pid), fgPGID) {
			g.verifiedFGPID = fgPGID
			g.verifiedFGStart = procid.Start(fgPGID)
			return true
		}
		if fg, ok := tcgetpgrp(0); ok && fg == fgPGID {
			g.verifiedFGPID = fgPGID
			g.verifiedFGStart = procid.Start(fgPGID)
			return true
		}
		return false
	}
	// If the leader itself was reaped by its parent wrapper shell, a descendant
	// may still keep PGID fgPGID alive inside this session.
	if !errors.Is(sErr, syscall.ESRCH) && !errors.Is(pErr, syscall.ESRCH) {
		return false
	}
	if syscall.Kill(-fgPGID, 0) != nil {
		return false
	}
	for _, p := range procid.Tree(g.pid) {
		if p == g.pid {
			continue
		}
		if pPGID, err := unix.Getpgid(p); err == nil && pPGID == fgPGID {
			if pSID, err := unix.Getsid(p); err == nil && pSID == g.wrapperSID {
				return true
			}
		}
	}
	if g.wrapperSID == os.Getpid() {
		if pids, ok := procid.TakeTreeSnapshot().PIDs(); ok {
			for _, p := range pids {
				if p == g.wrapperPGID || p == g.pid {
					continue
				}
				if pPGID, err := unix.Getpgid(p); err == nil && pPGID == fgPGID {
					if pSID, err := unix.Getsid(p); err == nil && pSID == g.wrapperSID {
						return true
					}
				}
			}
		}
	}
	return false
}

// waitAgentChild forwards SIGTERM/SIGHUP to the agent's process groups while
// keeping cmd.Process.Pid pinned as an unreaped zombie until all group signals
// have finished and the hangupGrace timer is stopped.
func waitAgentChild(cmd *exec.Cmd, fgDir *os.Root, signals <-chan os.Signal) (err error, hungUp bool, ttyGone bool) {
	wrapperSID, _ := unix.Getsid(0)
	group := &agentChildGroup{
		pid:         cmd.Process.Pid,
		wrapperPGID: syscall.Getpgrp(),
		wrapperSID:  wrapperSID,
		fgDir:       fgDir,
	}
	var hangupTimer *time.Timer
	stopHangupTimer := func() {
		if hangupTimer != nil {
			hangupTimer.Stop()
		}
	}
	defer stopHangupTimer()

	drainSIGHUP := func() {
		for {
			select {
			case sig := <-signals:
				if sig == syscall.SIGHUP && !hungUp {
					hungUp, ttyGone = true, ttyHungUp(0)
				}
			default:
				return
			}
		}
	}

	if !hasWaitChildExitNoReap {
		done := make(chan error, 1)
		go func() {
			werr := waitAgentCmd(cmd)
			group.finishAndRelease(false)
			done <- werr
		}()
	waitFallback:
		for {
			select {
			case err = <-done:
				stopHangupTimer()
				drainSIGHUP()
				break waitFallback
			case sig := <-signals:
				switch sig {
				case syscall.SIGTERM:
					group.signalIfAlive(cmd.Process, syscall.SIGTERM)
				case syscall.SIGHUP:
					if !hungUp {
						hungUp = true
						ttyGone = ttyHungUp(0)
						group.signalIfAlive(cmd.Process, syscall.SIGHUP)
						group.signalIfAlive(cmd.Process, syscall.SIGCONT)
						hangupTimer = time.AfterFunc(agentHangupGrace, func() {
							group.signalIfAlive(cmd.Process, syscall.SIGKILL)
						})
					}
				}
			}
		}
		return err, hungUp, ttyGone
	}

	exited := make(chan agentChildExit, 1)
	go func() {
		sighup, werr := waitChildExitNoReap(group.pid)
		exited <- agentChildExit{sighup: sighup, err: werr}
	}()
	var exitInfo agentChildExit
wait:
	for {
		select {
		case exitInfo = <-exited:
			// A group kill signals the whole terminal at once: the agent can
			// die of it before this loop reads the wrapper's own copy.
			drainSIGHUP()
			if !hungUp && (exitInfo.sighup || ttyHungUp(0)) {
				hungUp, ttyGone = true, ttyHungUp(0)
			} else if hungUp && !ttyGone && ttyHungUp(0) {
				ttyGone = true
			}
			break wait
		case sig := <-signals:
			switch sig {
			case syscall.SIGTERM:
				group.signal(syscall.SIGTERM)
			case syscall.SIGHUP:
				if !hungUp {
					hungUp = true
					ttyGone = ttyHungUp(0)
					group.signal(syscall.SIGHUP)
					group.signal(syscall.SIGCONT)
					hangupTimer = time.AfterFunc(agentHangupGrace, func() {
						group.signal(syscall.SIGKILL)
					})
				}
			}
		}
	}
	stopHangupTimer()
	// While cmd.Process.Pid is still an unreaped zombie pinning PGID pid, kill
	// any surviving processes in the agent's process groups on hangup and
	// disable further group signals before cmd.Wait reaps pid.
	group.finishAndRelease(hungUp && exitInfo.err == nil)
	err = waitAgentCmd(cmd)
	return err, hungUp, ttyGone
}
