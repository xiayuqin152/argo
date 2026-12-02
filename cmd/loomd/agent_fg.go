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
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/agent/store"
	"loom/internal/herdrcore"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/ptyd"
)

const (
	fgBinSubdir         = "fg-bin"
	fgClaimedFile       = "fg.claimed"
	fgSessionFile       = "fg.sid"
	shellHandoffFile    = "shell-handoff.json"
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

type shellHandoffRecord struct {
	Command []string `json:"command"`
	Env     []string `json:"env"`
}

func writeShellHandoffFallback(run string, terminalID string) {
	if terminalID == "" {
		return
	}
	cmd, env := ptyd.FallbackShellHandoff(terminalID, os.Getenv("LOOM_CONTEXT"), os.Environ())
	if len(cmd) == 0 {
		return
	}
	_ = store.WriteCache(run, shellHandoffFile, shellHandoffRecord{Command: cmd, Env: env})
}

func readShellHandoffFallback(run string) ([]string, []string, bool) {
	var rec shellHandoffRecord
	if err := store.Read(run, shellHandoffFile, &rec); err != nil || len(rec.Command) == 0 {
		return nil, nil, false
	}
	return rec.Command, rec.Env, true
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

// prepareForegroundShim writes <runDir>/fg-bin shims and prepends <runDir>/fg-bin
// to env's PATH so real agent CLI binaries (claude, codex, agy, traex, traecli,
// trae-cli, trae_cli) promote themselves into the terminal's foreground process
// group even through non-exec bash or Node wrappers.
func prepareForegroundShim(run, engine, directArgv0 string, env []string) ([]string, string, error) {
	runDir, err := store.Dir(run)
	if err != nil {
		return env, "", err
	}
	_ = os.Remove(filepath.Join(runDir, fgClaimedFile))
	_ = os.Remove(filepath.Join(runDir, fgSessionFile))
	if sid, serr := unix.Getsid(0); serr == nil && sid > 0 {
		_ = os.WriteFile(filepath.Join(runDir, fgSessionFile), []byte(strconv.Itoa(sid)+"\n"), 0600)
	}

	exe, err := paths.Executable()
	if err != nil {
		return env, "", err
	}
	stableExe := install.StablePath(exe)
	fgDir := filepath.Join(runDir, fgBinSubdir)
	fgDirExisted := false
	if err := os.Mkdir(fgDir, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			fgDirExisted = true
		}
		if err := os.MkdirAll(fgDir, 0700); err != nil {
			return env, "", err
		}
	}

	writeShim := func(name, modeName string) error {
		shimPath := filepath.Join(fgDir, name)
		body := "#!/bin/sh\nexec " + shellQuoteSingle(stableExe) + " _fg " + shellQuoteSingle(runDir) + " " + shellQuoteSingle(modeName) + " \"$@\"\n"
		if fgDirExisted {
			if st, err := os.Lstat(shimPath); err == nil && st.Mode().IsRegular() && st.Mode().Perm() == 0700 && st.Size() == int64(len(body)) {
				if existing, err := os.ReadFile(shimPath); err == nil && string(existing) == body {
					return nil
				}
			}
		}
		tmp := shimPath + ".tmp"
		if err := os.WriteFile(tmp, []byte(body), 0700); err != nil {
			return err
		}
		return os.Rename(tmp, shimPath)
	}

	emitAgy := false
	switch engine {
	case "claude":
		if err := writeShim("claude", "claude"); err != nil {
			return env, "", err
		}
	case "codex":
		if err := writeShim("codex", "codex"); err != nil {
			return env, "", err
		}
		if err := writeShim("node", "codex-node"); err != nil {
			return env, "", err
		}
	default:
		// Cover engine == "other" (and any custom engine) with shims for all
		// known Persona agent CLI binary names plus node for codex-node.
		for _, name := range knownFGAgentNames {
			if err := writeShim(name, name); err != nil {
				return env, "", err
			}
		}
		if err := writeShim("node", "codex-node"); err != nil {
			return env, "", err
		}
		emitAgy = true
	}

	curPath := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			curPath = v
		}
	}
	newPath := fgDir
	if curPath != "" {
		newPath = fgDir + string(os.PathListSeparator) + curPath
	}
	outEnv := replaceOrAppendEnv(append([]string(nil), env...), "PATH", newPath)

	// Support non-exec agy bash wrappers that invoke ${AGY_REAL_BIN:-$HOME/.local/bin/agy-real}.
	if emitAgy {
		if origAgyReal := resolveOrigAgyRealBin(env, fgDir); origAgyReal != "" {
			if err := writeShim("agy-real", "agy-real"); err != nil {
				return env, "", err
			}
			outEnv = replaceOrAppendEnv(outEnv, fgOrigAgyRealBinEnv, origAgyReal)
			outEnv = replaceOrAppendEnv(outEnv, "AGY_REAL_BIN", filepath.Join(fgDir, "agy-real"))
		}
	}

	_ = directArgv0
	return outEnv, runDir, nil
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

func maybePreclaimDirectNativeCLI(runDir, engine, execPath string, childPID int) {
	_ = engine
	if runDir == "" || childPID <= 0 || execPath == "" {
		return
	}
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
	claimPath := filepath.Join(runDir, fgClaimedFile)
	f, err := os.OpenFile(claimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(strconv.Itoa(childPID) + "\n")
	_ = f.Close()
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

func readClaimedFGPGID(runDir string) int {
	if runDir == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(runDir, fgClaimedFile))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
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
	claimPath := filepath.Join(runDir, fgClaimedFile)
	f, err := os.OpenFile(claimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		// Already claimed: if claimed by this exact PID (e.g. fg-bin/codex exec'd
		// a shell wrapper which then exec'd codex-real -> fg-bin/node), keep it!
		return readClaimedFGPGID(runDir) == selfPID
	}
	_, _ = f.WriteString(strconv.Itoa(selfPID) + "\n")
	_ = f.Close()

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
