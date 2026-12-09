package loom

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// OR-4 (docs/api.md v1.15): Orca spawned the local codex every 15 minutes
// and on every window focus to read its quota; macOS XProtect blocked it and
// showed 「已阻止恶意软件」 again and again. The Mac shell never runs an
// agent CLI and never polls quota. Since v1.14 it runs no ssh either; the
// process starts are restricted to the bundled, hash-verified Tailcat helper,
// Device diagnostics (adb/hdc from MacCapPhone.swift, from the known paths
// of adbPath/hdcPath), explicit Mac-approved tools via MacCapRun.swift
// (v1.47, empty allowlist and per-session consent), App bundles the user's Agent asked
// to open (`loomd mac open <App>`, NSWorkspace.openApplication, L0), and the
// approved local runtime command runner in LocalRuntime.swift (the bundled
// local loomd via install/serve/status/stop and the login-shell PATH probe).
// 「在 Mac 上打开」 (feat/open-in-app) is the one user-configured editor launch:
// OpenInAppService.swift runs a preset's own CLI or a command the user saved in
// 设置 › 外部 App. The page sends only an app id, never a command; the service
// resolves it against its catalog and launches it with an argument array.
// The BrowserHost's explicit 「检查网页」 action is the one other user-initiated
// launch: it may only bring Safari forward so Safari's Develop menu can attach
// to the app's WKWebView. 「截图发给当前 Agent…」 (FT22-03) runs the system
// /usr/sbin/screencapture from ScreenCapture.swift, only with that fixed
// path and only from the window's screenCapture case. Build scripts
// (mac/*.sh) are not part of the app and are not checked.
//
// Mutation: add `let p = Process(); p.executableURL = URL(fileURLWithPath:
// "/usr/local/bin/codex")` anywhere in mac/Sources → red.

// spawnAllowed is the number of process starts allowed per file.
var spawnAllowed = map[string]int{"LoomKit/ScreenCapture.swift": 1, "LoomKit/MacCap/MacCapRun.swift": 2, "Loom/MacCap/MacCapHostBridge.swift": 1, "Loom/BrowserInspection.swift": 1, "LoomKit/LocalRuntime.swift": 1, "LoomKit/TailcatForward.swift": 1, "Loom/AppUpdateCenter.swift": 1, "LoomKit/AppUpdateRelaunch.swift": 1, "Loom/OpenInAppService.swift": 4}

// executableAllowed: adb from MacCapPhone's private run, TailcatForward's
// immutable bundled executable (its internal injection is test-only), and
// OpenInApp's plan built from the shell's app catalog (a preset CLI or a
// command the user saved locally).
var executableAllowed = map[string]string{"LoomKit/ScreenCapture.swift": "tool", "LoomKit/LocalRuntime.swift": "executable", "LoomKit/TailcatForward.swift": "executable", "Loom/OpenInAppService.swift": "URL(fileURLWithPath: plan.executable)"}

// appUpdateExecutables is the fixed tool set of the user-confirmed in-app
// updater: extract the zip and relaunch after exit. Signature trust is checked
// in-process through the Security framework (AppUpdateSigning.swift), not a
// spawned codesign. None takes a path or command from a page, a manifest or a
// caller; the download itself goes through the paired host's tunnel.
var appUpdateExecutables = map[string]bool{
	`URL(fileURLWithPath: "/usr/bin/ditto")`: true,
	`URL(fileURLWithPath: "/bin/sh")`:        true,
}

var (
	spawnCall  = regexp.MustCompile(`\bProcess\s*\(\s*\)|\bNSTask\b|\bposix_spawnp?\b|\bexecv[pe]?\s*\(|\bexecl[pe]?\s*\(|(?:^|[^.\w])system\s*\(|\bpopen\s*\(|\bNSUserUnixTask\b|\bNSUserScriptTask\b|\bNSAppleScript\b|\bOSAScript\b|\bopenApplication\s*\(|\blaunchApplication\b|Process\.run\s*\(`)
	executable = regexp.MustCompile(`executableURL\s*=\s*(.+)`)
	// Agent CLIs and quota/usage reading: never named in the app. The approved
	// local runtime may document/preserve CODEX_HOME and CLAUDE_CONFIG_DIR, but
	// those are config paths, not an executable or quota probe.
	agentWord = regexp.MustCompile(`(?i)\b(codex|claude|mycc|gemcc|dscc|altcc|traex|app-server)\b|rate[-_ ]?limit|\bquota\b`)
	// BrowserInspection is allowed exactly one launch: Safari resolved from its
	// bundle id and opened with that same URL. It must not become a generic
	// app/URL launcher, and its only caller is the browserInspect page case.
	safariURL  = regexp.MustCompile(`guard\s+let\s+url\s*=\s*NSWorkspace\.shared\.urlForApplication\s*\(\s*withBundleIdentifier:\s*"com\.apple\.Safari"\s*\)`)
	safariOpen = regexp.MustCompile(`openApplication\s*\(\s*at:\s*url\s*,\s*configuration:\s*configuration\s*\)`)
	openSafari = regexp.MustCompile(`static func openSafari\s*\(\s*completion:\s*@escaping\s*\(Safari\)\s*->\s*Void\s*\)`)
)

// code drops // comments (not the // of a URL inside a string).
func code(line string) string {
	inString := false
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '"' && (i == 0 || line[i-1] != '\\'):
			inString = !inString
		case !inString && strings.HasPrefix(line[i:], "//"):
			return line[:i]
		}
	}
	return line
}

func TestRegressOR4MacShellNeverSpawnsAgentCLIs(t *testing.T) {
	root := filepath.Join("mac", "Sources")
	if _, err := os.Stat(root); err != nil {
		t.Fatal(err)
	}
	spawns := map[string]int{}
	files := 0
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".swift") {
			return err
		}
		files++
		rel, _ := filepath.Rel(root, p)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for n, raw := range strings.Split(string(b), "\n") {
			line := code(raw)
			at := rel + ":" + itoa(n+1)
			if m := spawnCall.FindAllString(line, -1); len(m) > 0 {
				spawns[rel] += len(m)
				if spawnAllowed[rel] == 0 {
					t.Errorf("%s starts a process (%s): %s", at, strings.Join(m, ", "), strings.TrimSpace(raw))
				}
			}
			if m := executable.FindStringSubmatch(line); m != nil {
				rhs := strings.TrimSpace(m[1])
				allowed := rhs == executableAllowed[rel]
				if rel == "Loom/AppUpdateCenter.swift" {
					allowed = appUpdateExecutables[rhs]
				}
				if !allowed {
					t.Errorf("%s runs %s (only adb from MacCapPhone.adbPath is allowed): %s", at, rhs, strings.TrimSpace(raw))
				}
			}
			if strings.Contains(line, "/usr/bin/ssh") || regexp.MustCompile(`"ssh"`).MatchString(line) {
				t.Errorf("%s names ssh: the Mac shell connects through the gateway only (v1.14): %s", at, strings.TrimSpace(raw))
			}
			scan := strings.ReplaceAll(strings.ReplaceAll(line, "CODEX_HOME", ""), "CLAUDE_CONFIG_DIR", "")
			if rel == "LoomKit/MacCap/MacCapFilePolicy.swift" {
				// That file names the coding agents' home credential folders
				// so it can exclude them; it never runs them. Only these exact
				// quoted path segments are allowed — a bare name is still red.
				scan = strings.NewReplacer(`".codex"`, "", `".claude"`, "", `".claude.json"`, "").Replace(scan)
			}
			if m := agentWord.FindString(scan); m != "" {
				t.Errorf("%s names %q: the Mac shell must not run agent CLIs or read their quota: %s", at, m, strings.TrimSpace(raw))
			}
		}
		return nil
	})
	if files == 0 {
		t.Fatal("no Swift sources found")
	}
	for f, n := range spawnAllowed {
		if spawns[f] > n {
			t.Errorf("%s starts %d processes, allowed %d", f, spawns[f], n)
		}
	}
	// Device diagnostics stay private, selecting only the adb/hdc discovery
	// paths. User tools have the separate explicit allowlist path.
	b, err := os.ReadFile(filepath.Join(root, "Loom", "MacCap", "MacCapPhone.swift"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "private static func run(") {
		t.Error("MacCapPhone.run must stay private (fixed device diagnostics only)")
	}
	for _, m := range regexp.MustCompile(`(?m)\brun\(([^\n]*)`).FindAllStringSubmatch(src, -1) {
		call := strings.TrimSpace(m[1])
		if strings.HasPrefix(call, "adb,") || strings.HasPrefix(call, `path, ["-v"],`) || strings.HasPrefix(call, "_ path: String,") || strings.HasPrefix(call, "path: path, args: args, timeout: timeout)") {
			continue
		}
		t.Errorf("MacCapPhone has an unapproved diagnostic call: %s", call)
	}
	for _, m := range regexp.MustCompile(`"([^"]*/[^"]*)"`).FindAllStringSubmatch(src[strings.Index(src, "func adbPath"):strings.Index(src, "func doctor")], -1) {
		if !strings.HasSuffix(m[1], "/adb") && !strings.HasSuffix(m[1], "/platform-tools/adb") && m[1] != "/" {
			t.Errorf("adbPath candidate %q is not an adb", m[1])
		}
	}
	checkMacCapToolRunner(t, root)
	checkScreenCapture(t, root)
	checkSafariInspection(t, root)
	checkLocalRuntimeRunner(t, root)
	checkAppUpdateRelaunch(t, root)
}

// checkAppUpdateRelaunch keeps the detached relaunch helper pinned to the fixed
// POSIX /bin/sh executable and callable only from AppUpdateCenter.scheduleRelaunch.
func checkAppUpdateRelaunch(t *testing.T, root string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "LoomKit", "AppUpdateRelaunch.swift"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, `public static let shell = "/bin/sh"`) {
		t.Error("AppUpdateRelaunch.shell must be pinned to /bin/sh")
	}
	if !strings.Contains(src, "posix_spawn(&child, shell,") {
		t.Error("AppUpdateRelaunch.spawnDetached must spawn only the fixed shell constant")
	}
	if strings.Contains(src, "posix_spawnp(") {
		t.Error("AppUpdateRelaunch must not use PATH-searching posix_spawnp")
	}
	callers := 0
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".swift") {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		raw, _ := os.ReadFile(p)
		for n, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(code(line), "AppUpdateRelaunch.spawnDetached(") {
				callers++
				if filepath.ToSlash(rel) != "Loom/AppUpdateCenter.swift" {
					t.Errorf("%s:%d calls AppUpdateRelaunch.spawnDetached outside Loom/AppUpdateCenter.swift", rel, n+1)
				}
			}
		}
		return nil
	})
	if callers != 1 {
		t.Errorf("AppUpdateRelaunch.spawnDetached has %d call sites, want 1 (AppUpdateCenter.scheduleRelaunch)", callers)
	}
}

// checkScreenCapture keeps the screenshot launch to the system tool: its
// default is /usr/sbin/screencapture and the app calls ScreenCapture.run()
// only without arguments (the tool/directory parameters exist for tests).
func checkScreenCapture(t *testing.T, root string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "LoomKit", "ScreenCapture.swift"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `public static let tool = URL(fileURLWithPath: "/usr/sbin/screencapture")`) {
		t.Error("ScreenCapture.tool must be /usr/sbin/screencapture")
	}
	calls := 0
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".swift") {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		src, _ := os.ReadFile(p)
		for _, m := range regexp.MustCompile(`ScreenCapture\.run\(([^)]*)\)`).FindAllStringSubmatch(string(src), -1) {
			calls++
			if m[1] != "" || filepath.ToSlash(rel) != "Loom/LoomWindow.swift" {
				t.Errorf("%s calls ScreenCapture.run(%s): only LoomWindow, without arguments", rel, m[1])
			}
		}
		return nil
	})
	if calls != 1 {
		t.Errorf("ScreenCapture.run is called %d times, want 1 (LoomWindow.captureScreen)", calls)
	}
}

// checkLocalRuntimeRunner allows only the approved local runtime target set:
// the verified bundled local loomd via the private link, and the login shell
// used solely for bounded PATH extraction. The generic runner helper stays
// private; any other runner/run call in this file is rejected. The existing
// agentWord scan still bans agent CLI/quota probes unless they are explicitly
// added as a non-agent regression (negative mutation tests add one).
func checkLocalRuntimeRunner(t *testing.T, root string) {
	t.Helper()
	const rel = "LoomKit/LocalRuntime.swift"
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, raw := range strings.Split(string(b), "\n") {
		lines = append(lines, code(raw))
	}
	src := strings.Join(lines, "\n")
	if strings.Count(src, "private func run(_ executable: URL") != 1 {
		t.Errorf("%s must keep one private generic runner helper", rel)
	}
	if strings.Count(src, "runner.run(executable: executable") != 1 {
		t.Errorf("%s generic runner call count changed; want one private helper call", rel)
	}
	if strings.Count(src, "runner.run(executable: URL(fileURLWithPath: shell)") != 1 {
		t.Errorf("%s login-shell PATH runner call count changed; want one", rel)
	}
	if strings.Count(src, "let shell = baseEnvironment[\"SHELL\"]") != 1 {
		t.Errorf("%s must derive the PATH probe shell from the user's SHELL/default zsh", rel)
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "runner.run(executable:") {
			if !strings.Contains(trimmed, "runner.run(executable: executable,") &&
				!strings.Contains(trimmed, "runner.run(executable: URL(fileURLWithPath: shell),") {
				t.Errorf("%s has an unapproved runner target: %s", rel, trimmed)
			}
		}
		// All direct helper calls must use the verified bundle or private link.
		if strings.Contains(trimmed, "run(") &&
			!strings.Contains(trimmed, "runner.run(") &&
			!strings.Contains(trimmed, "process.run(") &&
			!strings.Contains(trimmed, "func run(") &&
			!strings.Contains(trimmed, "run(bundle.binary,") &&
			!strings.Contains(trimmed, "run(paths.link,") {
			t.Errorf("%s has an unapproved local command target: %s", rel, trimmed)
		}
	}
}

// checkSafariInspection pins the one narrow non-MacCap launch: the BrowserHost
// user's explicit inspect action opens only Safari. It verifies the sole spawn
// in BrowserInspection is the openApplication of the URL resolved for
// com.apple.Safari, the helper accepts no app/URL argument, and the only call
// site is BrowserTabs.handlePage's browserInspect case.
func checkSafariInspection(t *testing.T, root string) {
	t.Helper()
	const rel = "Loom/BrowserInspection.swift"
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	var codeLines []string
	for _, raw := range strings.Split(string(b), "\n") {
		codeLines = append(codeLines, code(raw))
	}
	src := strings.Join(codeLines, "\n")
	calls := spawnCall.FindAllString(src, -1)
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "openApplication") {
		t.Errorf("%s process starts = %q; want exactly one openApplication", rel, calls)
	}
	if n := len(safariURL.FindAllString(src, -1)); n != 1 {
		t.Errorf("%s Safari URL bindings = %d; want 1", rel, n)
	}
	if n := len(safariOpen.FindAllString(src, -1)); n != 1 {
		t.Errorf("%s openApplication(at: url, configuration:) = %d; want 1", rel, n)
	}
	if n := len(openSafari.FindAllString(src, -1)); n != 1 {
		t.Errorf("%s openSafari(completion:) declarations = %d; want 1", rel, n)
	}
	if executable.MatchString(src) {
		t.Errorf("%s sets executableURL; the Safari launch is the only allowed spawn", rel)
	}

	callers := 0
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".swift") {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		inHandlePage, inInspectCase := false, false
		for n, raw := range strings.Split(string(b), "\n") {
			line := code(raw)
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "func ") {
				inHandlePage = strings.HasPrefix(trimmed, "func handlePage(")
			}
			if strings.HasPrefix(trimmed, "case ") || trimmed == "default:" {
				inInspectCase = trimmed == `case "browserInspect":`
			}
			if strings.Contains(line, "BrowserInspection.openSafari") {
				callers++
				if rel != "Loom/BrowserTabs.swift" || !inHandlePage || !inInspectCase {
					t.Errorf("%s:%d calls BrowserInspection.openSafari outside BrowserTabs.handlePage browserInspect", rel, n+1)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if callers != 1 {
		t.Errorf("BrowserInspection.openSafari has %d call sites; want only BrowserTabs browserInspect", callers)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// Tools resolve to an absolute executable before the process-group runner;
// execution never dispatches through a shell or posix_spawnp.
func checkMacCapToolRunner(t *testing.T, root string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "LoomKit/MacCap/MacCapRun.swift"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(b)
	for _, forbidden := range []string{"posix_spawnp(", "Process(", "/bin/sh", "/bin/bash", "system("} {
		if strings.Contains(source, forbidden) {
			t.Errorf("Mac tool runner includes forbidden shell/PATH dispatch: %s", forbidden)
		}
	}
	if !strings.Contains(source, "POSIX_SPAWN_SETPGROUP") || !strings.Contains(source, "kill(-pid, SIGKILL)") {
		t.Error("Mac tool runner must cancel its process group")
	}
	bridge, err := os.ReadFile(filepath.Join(root, "Loom/MacCap/MacCapHostBridge.swift"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(bridge)
	if strings.Count(text, "rules: policy.toolRules, allowAll: policy.allowAllTools") != 2 {
		t.Error("Mac host must recheck its tool mode at preflight and execution")
	}
	policy, err := os.ReadFile(filepath.Join(root, "LoomKit/MacCap/MacCapPolicy.swift"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(policy), "allowAllTools: Bool = true") {
		t.Error("Mac tools must default to allowing installed executables")
	}
}
