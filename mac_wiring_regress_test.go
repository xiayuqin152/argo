package loom

import (
	"loom/internal/apiproto"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Round 2 (N2): the Linux Swift tests can only run LoomKit, not the AppKit
// shell, so the real wiring in Loom/LoomWindow.swift and Loom/HostSession.swift
// is pinned here. Each assertion names the line that makes the corresponding
// review item true; deleting or bypassing that line turns this test red.
//
// Mutation: remove `applyReady(ready.connected(` from runRemote → red.

func readMacSource(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("mac", "Sources", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// sectionFrom returns at most n lines starting at the first occurrence of
// marker. A missing marker fails the test by name, so a renamed function is a
// visible failure rather than a silently vacuous assertion.
func sectionFrom(t *testing.T, rel, src, marker string, n int) string {
	t.Helper()
	at := strings.Index(src, marker)
	if at < 0 {
		t.Fatalf("%s: marker %q not found", rel, marker)
	}
	lines := strings.Split(src[at:], "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// sectionUntil keeps wiring assertions inside explicit source boundaries
// without depending on how many lines earlier wiring takes up.
func sectionUntil(t *testing.T, rel, src, marker, endMarker string) string {
	t.Helper()
	at := strings.Index(src, marker)
	if at < 0 {
		t.Fatalf("%s: marker %q not found", rel, marker)
	}
	section := src[at:]
	end := strings.Index(section[len(marker):], endMarker)
	if end < 0 {
		t.Fatalf("%s: end marker %q after %q not found", rel, endMarker, marker)
	}
	return section[:len(marker)+end]
}

func requireContains(t *testing.T, rel, section, want string) {
	t.Helper()
	if !strings.Contains(section, want) {
		t.Errorf("%s: wiring section does not contain %q", rel, want)
	}
}

func requireNotContains(t *testing.T, rel, section, unwanted string) {
	t.Helper()
	if strings.Contains(section, unwanted) {
		t.Errorf("%s: wiring section must not contain %q", rel, unwanted)
	}
}

func TestMacShellWiringRoundTwo(t *testing.T) {
	const (
		hostSession = "Loom/HostSession.swift"
		window      = "Loom/LoomWindow.swift"
		menuBar     = "Loom/MenuBarCenter.swift"
		menuState   = "LoomKit/MenuBarState.swift"
		hostStore   = "Loom/HostStore.swift"
		macCap      = "Loom/MacCap/MacCapCenter.swift"
		browserTabs = "Loom/BrowserTabs.swift"
		layoutStore = "LoomKit/HostLayoutStore.swift"
	)

	// F1: the successful remote pass runs the page-dependent work itself, and a
	// new pass starts from a clean delivery state.
	hs := readMacSource(t, hostSession)
	remote := sectionFrom(t, hostSession, hs, "private func runRemote(seq: Int) async {", 150)
	requireContains(t, hostSession, remote, "applyReady(ready.connected(")
	connect := sectionFrom(t, hostSession, hs, "private func connect(manual: Bool) {", 30)
	requireContains(t, hostSession, connect, "ready.beginConnect()")

	// F1/F7: binding an already-loaded page marks the session loaded, and an
	// online host whose upgrade was deferred gets its retry pass.
	lw := readMacSource(t, window)
	bind := sectionFrom(t, window, lw, "func bind(_ session: HostSession) {", 30)
	requireContains(t, window, bind, "session.pageDidLoad()")
	requireContains(t, window, bind, "upgradeDeferred")
	requireContains(t, window, bind, "startIfNeeded()")

	// F2: page-driven focus changes and host removal all go through the one
	// place that yields the other hosts' native browser views.
	setTitle := sectionFrom(t, window, lw, `case "setTitle":`, 5)
	requireContains(t, window, setTitle, "setFocusedHost(")
	browserFrame := sectionFrom(t, window, lw, `if type == "browserFrame" {`, 4)
	requireContains(t, window, browserFrame, "setFocusedHost(")
	unbind := sectionFrom(t, window, lw, "func unbind(_ id: UUID) {", 12)
	requireContains(t, window, unbind, "setFocusedHost(")

	// N3: delivering a queued request must not move focus before the page does.
	flush := sectionFrom(t, window, lw, "private func flushShellNavigation() {", 25)
	requireNotContains(t, window, flush, "setFocusedHost(")
	// N5: a failed delivery is restored for the next didFinish.
	requireContains(t, window, flush, "restoreFocus(")
	requireContains(t, window, flush, "restoreSettings(")
	// N2: the boot wait is the LoomKit script, not an inline copy.
	requireContains(t, window, lw, "NativeBridge.afterBoot(")

	// F4: the 待连接 row connects the host, not only opens the window.
	mc := readMacSource(t, menuBar)
	requireContains(t, menuBar, mc, "case .connectHost(let id): AppDelegate.shared?.connectHost(id)")
	ms := readMacSource(t, menuState)
	requireContains(t, menuState, ms, "case .deferred: return .connectHost(id)")

	// N1/F9: every piece of host-local state is removed together.
	store := readMacSource(t, hostStore)
	deleted := sectionFrom(t, hostStore, store, "func delete(_ id: UUID, completion:", 45)
	for _, want := range []string{
		"TailcatCredentialStore.delete(id)",
		"MacCapCenter.shared.forget(id)",
		"MacCapCenter.shared.audit.remove(host: id.uuidString)",
		"layouts.delete(hostID: id)",
		"PageHangStore().delete(hostID: id)",
		"DomainCleanupJournal.file(host: id)",
		"BrowserCookieSettings(host: id).remove()",
		"BrowserZoomSettings.remove(host: id)",
		"BrowserHistorySettings(host: id).removeAll()",
		"LegacyBrowserTabsCleanup.defaultsKey(host: id)",
		`NSWindow.removeFrame(usingName: "loom.window.\(id.uuidString)")`,
		"BrowserTabsController.purgeStore(hostID: id)",
	} {
		requireContains(t, hostStore, deleted, want)
	}

	cap := readMacSource(t, macCap)
	forget := sectionFrom(t, macCap, cap, "func forget(_ host: UUID) {", 12)
	for _, want := range []string{
		"policies.removeValue(forKey: host)",
		"UserDefaults.standard.removeObject(forKey: MacCapPolicyStore.key(host))",
		"MacCapChannelService.revokeSaved(host: host)",
	} {
		requireContains(t, macCap, forget, want)
	}

	// N4: a real cleanup failure reaches the caller instead of being swallowed.
	layout := readMacSource(t, layoutStore)
	layoutDelete := sectionFrom(t, layoutStore, layout, "public func delete(hostID: UUID) throws {", 6)
	requireContains(t, layoutStore, layoutDelete, "try manager.removeItem")
	requireNotContains(t, layoutStore, layout, "try? manager.removeItem")
	tabs := readMacSource(t, browserTabs)
	purge := sectionFrom(t, browserTabs, tabs, "static func purgeStore(hostID: UUID, completion:", 12)
	requireContains(t, browserTabs, purge, "completion(error)")
}

// Editor E_host lifecycle (E9/E7): the origin is retired with the host, its// cookie is deleted from the shared store, and iframe navigation is bound to
// the initiating frame. Removing any line below turns this test red.
func TestEditorOriginRetirementWiring(t *testing.T) {
	const (
		center = "Loom/HostSessionCenter.swift"
		window = "Loom/LoomWindow.swift"
	)
	cs := readMacSource(t, center)
	reg := sectionFrom(t, center, cs, "session.core.onRegistration = {", 12)
	for _, want := range []string{"retireEditorOrigin(id)", "retireEditorOrigin(registration.hostID)"} {
		requireContains(t, center, reg, want)
	}
	remove := sectionFrom(t, center, cs, "func remove(_ id: UUID) {", 8)
	requireContains(t, center, remove, "retireEditorOrigin(id)")
	retire := sectionFrom(t, center, cs, "private func retireEditorOrigin(_ id: UUID) {", 5)
	requireContains(t, center, retire, "onEditorOriginRetired?(id, origin)")
	prune := sectionFrom(t, center, cs, "private func publish() {", 8)
	requireContains(t, center, prune, "retireEditorOrigin(id)")

	lw := readMacSource(t, window)
	hook := sectionFrom(t, window, lw, "HostSessionCenter.shared.onEditorOriginRetired", 3)
	requireContains(t, window, hook, "deleteEditorCookie(origin)")
	del := sectionFrom(t, window, lw, "private func deleteEditorCookie(_ origin: String) {", 12)
	for _, want := range []string{"loom_editor_\\(port)", "getAllCookies", "store.delete(cookie"} {
		requireContains(t, window, del, want)
	}
	requireContains(t, window, lw, "private var committedLocalOrigin: String?")
	commit := sectionUntil(t, window, lw, "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!)", "\n    }")
	requireContains(t, window, commit, "if let origin = webView.url.flatMap(EditorOrigins.origin(of:))")
	requireContains(t, window, commit, "committedLocalOrigin = origin")

	policy := sectionUntil(t, window, lw, "func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async", "\n    }")
	for _, want := range []string{
		"sourceEditor", "currentEditor", "pageOrigin", "acceptsFrame(isMainFrame: false",
		"Self.frameOrigin(action.sourceFrame)", "action.targetFrame.flatMap(Self.frameOrigin)",
		"EditorOrigins.allowsAboutFrame(", "EditorOrigins.targetsLocalPort(url, port: session.localPort)",
		"action.sourceFrame.isMainFrame && (source == nil || sameLocal || source == committedLocalOrigin)",
		"return sameLocal ? .allow : .cancel",
	} {
		requireContains(t, window, policy, want)
	}
	requireNotContains(t, window, policy, `if url.scheme == "about" { return .allow }`)
	requireNotContains(t, window, policy, "source == nil || source == local")

	frameOrigin := sectionUntil(t, window, lw, "private static func frameOrigin(_ frame: WKFrameInfo) -> String? {", "\n    }")
	requireContains(t, window, frameOrigin, "frame.securityOrigin")
	requireContains(t, window, frameOrigin, "EditorOrigins.origin(protocol: origin.protocol, host: origin.host, port: origin.port)")
	requireNotContains(t, window, frameOrigin, "request.url")

	popup := sectionUntil(t, window, lw, "func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,", "\n    }")
	for _, want := range []string{
		"EditorOrigins.targetsLocalPort(url, port: session.localPort)",
		"EditorOrigins.resolvePopupHost(",
		"HostSessionCenter.shared.editorHostID(forOrigin:",
		"openLink(url, action.modifierFlags, host: targetHost)",
	} {
		requireContains(t, window, popup, want)
	}
	requireNotContains(t, window, popup, `url.host == "127.0.0.1" && url.port == session.localPort`)

	panelHelper := sectionUntil(t, window, lw, "private func jsPanelMessage(_ message: String, initiatedByFrame frame: WKFrameInfo) -> String? {", "\n    }")
	for _, want := range []string{
		"EditorOrigins.resolvePanelMessage(",
		"sourceOrigin: Self.frameOrigin(frame)",
		"HostSessionCenter.shared.editorHostName(forOrigin: $0)",
	} {
		requireContains(t, window, panelHelper, want)
	}

	uiSection := sectionUntil(t, window, lw, "func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage", "private func showJSModalAlert(")
	for _, want := range []string{
		"guard let text = jsPanelMessage(message, initiatedByFrame: frame) else { return }",
		"guard let text = jsPanelMessage(message, initiatedByFrame: frame) else { return false }",
		"guard let text = jsPanelMessage(prompt, initiatedByFrame: frame) else { return nil }",
	} {
		requireContains(t, window, uiSection, want)
	}
	requireNotContains(t, window, uiSection, "editorHostName(for: frame.request.url)")
	requireNotContains(t, window, uiSection, "EditorOrigins.panelMessage(")

	requireContains(t, center, cs, "func editorHostID(forOrigin origin: String?) -> UUID?")
}

// R1: the page learns the browser egress that is actually applied, not the
// saved switch. `browserViaDevMachine` is sent in every host row; a value the
// connection pass recorded after configureNetwork wins. Deleting any line below
// turns this test red.
func TestBrowserViaDevMachineFieldWiring(t *testing.T) {
	const (
		hosts       = "LoomKit/NativeHosts.swift"
		hostSession = "Loom/HostSession.swift"
	)
	nh := readMacSource(t, hosts)
	requireContains(t, hosts, nh, "public var browserViaDevMachine: Bool")
	requireContains(t, hosts, nh, `"browserViaDevMachine": browserViaDevMachine`)
	requireContains(t, hosts, nh, "browserViaDevMachine: Bool = false")

	hs := readMacSource(t, hostSession)
	attach := sectionFrom(t, hostSession, hs, "func attach(tabs: BrowserTabsController) {", 15)
	requireContains(t, hostSession, attach, "let reserved = tunnel != nil ? tunnel!.socksPort : activeSocksPort")
	requireContains(t, hostSession, attach, "BrowserEgress.socksPort(for: host, reserved: reserved)")
	requireContains(t, hostSession, attach, "recordAppliedEgress(egress)")
	remote := sectionFrom(t, hostSession, hs, "private func runRemote(seq: Int) async {", 80)
	requireContains(t, hostSession, remote, "BrowserEgress.socksPort(for: host, reserved: ports.1)")
	requireContains(t, hostSession, remote, "recordAppliedEgress(egress)")
	row := sectionFrom(t, hostSession, hs, "func hostRow(routeFault: String?) -> NativeHostRow {", 10)
	requireContains(t, hostSession, row, "browserViaDevMachine: host.isLocal ? false : appliedViaDevMachine")
	requireNotContains(t, hostSession, row, "host.browserViaDevMachine")
	record := sectionFrom(t, hostSession, hs, "private func recordAppliedEgress(_ socksPort: Int?) {", 10)
	requireContains(t, hostSession, record, "let applied = socksPort != 0")
	// X4: on its own `onChange` only redraws the window title; the host list is
	// pushed through the core's change hook.
	requireContains(t, hostSession, record, "core.onChange?()")
}

// The first server command id is the JSON number 1. Keep NSNumber/CFBoolean
// handling on the shared, tested parser so it cannot become a fake usage error
// before BrowserAutomation returns the actual access denial.
func TestBrowserCommandJSONIntegerBoundaryWiring(t *testing.T) {
	const kit = "LoomKit/Browser.swift"
	source := readMacSource(t, kit)
	integer := sectionFrom(t, kit, source, "private func integer(_ value: Any?) -> Int? {", 6)
	requireContains(t, kit, integer, "MacCapJSON.int(value)")
	requireNotContains(t, kit, integer, "value is Bool")

	const host = "Loom/BrowserHost.swift"
	connection := readMacSource(t, host)
	handle := sectionFrom(t, host, connection, "private func handleCommand(_ object: [String: Any]) {", 9)
	requireContains(t, host, handle, `BrowserError.badArgs("命令格式不对")`)
}

// R2/X1: a dev machine's browser running with direct egress must not navigate to
// a loopback host (that would be this Mac's port). The page has its own guard;
// the shell is the boundary that also covers Agent/CLI opens. The decision is
// LoomKit's `refusesLoopback`, shared with the unit tests.
func TestLoopbackEgressBoundaryWiring(t *testing.T) {
	const (
		egress = "LoomKit/BrowserEgress.swift"
		tabs   = "Loom/BrowserTabs.swift"
		auto   = "Loom/BrowserAutomation.swift"
	)
	be := readMacSource(t, egress)
	requireContains(t, egress, be, "public static func isLoopback(_ url: URL) -> Bool")
	requireContains(t, egress, be, "public static func refusesLoopback(url: URL, remote: Bool, viaDevMachine: Bool) -> Bool")
	requireContains(t, egress, be, "inet_pton(AF_INET6")
	requireContains(t, egress, be, `while host.hasSuffix(".")`)
	requireContains(t, egress, be, "public static func forwardTarget(_ url: URL) -> BrowserForwardTarget?")
	requireContains(t, egress, be, "public static func checkedForwardPath(_ raw: String) -> String?")
	requireContains(t, egress, be, "public static func systemOpen(url: URL, remote: Bool) -> BrowserSystemOpen")
	requireContains(t, egress, be, "case refused(String)")
	// N4: pre-check normalizes the host the same way the final check does.
	requireContains(t, egress, be, "precomposedStringWithCompatibilityMapping")
	requireContains(t, egress, be, `replacingOccurrences(of: "\u{3002}", with: ".")`)
	requireContains(t, egress, be, "digits.isEmpty ? 0 : UInt64(digits, radix: 16)")

	bt := readMacSource(t, tabs)
	cfg := sectionFrom(t, tabs, bt, "func configureNetwork(socksPort: Int?, report: Bool = true) {", 26)
	requireContains(t, tabs, cfg, "egressViaDevMachine = socksPort > 0")
	msg := sectionFrom(t, tabs, bt, "func loopbackRefusalMessage(for url: URL) -> String? {", 12)
	requireContains(t, tabs, msg, "BrowserEgress.refusesLoopback(url: url, remote: hostIsRemote, viaDevMachine: egressViaDevMachine)")
	requireContains(t, tabs, msg, "没有经远程出网")
	requireContains(t, tabs, msg, "环回地址")
	requireContains(t, tabs, msg, "浏览器经隧道打开")
	prov := sectionFrom(t, tabs, bt, "private func openProvisional(url: URL", 16)
	requireContains(t, tabs, prov, "loopbackRefusalMessage(for: url) == nil")
	policy := sectionFrom(t, tabs, bt, "func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async", 20)
	requireContains(t, tabs, policy, "loopbackRefusalMessage(for: url)")
	popup := sectionFrom(t, tabs, bt, "func adopterForPopup(configuration:", 12)
	requireContains(t, tabs, popup, "reportLoopbackRefusal(refusal, url: url)")
	// N2: a page notice, not a window-modal alert, and a counter for Agent moves.
	refusal := sectionFrom(t, tabs, bt, "private func reportLoopbackRefusal(_ message: String, url: URL) {", 8)
	requireContains(t, tabs, refusal, "NativeBridge.loopbackRefusal(message, hostID: hostID, url: url.absoluteString)")
	requireContains(t, tabs, refusal, "loopbackRefusalCount += 1")
	requireContains(t, tabs, bt, "func takeLoopbackRefusal(after mark: Int) -> String?")

	ba := readMacSource(t, auto)
	requireContains(t, auto, ba, "tabs.loopbackRefusalMessage(for: url)")
	gotoCase := sectionFrom(t, auto, ba, `case "goto":`, 10)
	requireContains(t, auto, gotoCase, "tabs.loopbackRefusalMessage(for: target)")
	requireContains(t, auto, gotoCase, `throw BrowserError("blocked_egress", refusal)`)
	// N3: the other navigation exits report it too.
	history := sectionFrom(t, auto, ba, `case "back", "forward":`, 16)
	requireContains(t, auto, history, "tabs.loopbackRefusalMessage(for: target)")
	requireContains(t, auto, history, `throw BrowserError("blocked_egress", refusal)`)
	reload := sectionFrom(t, auto, ba, `case "reload":`, 10)
	requireContains(t, auto, reload, "tabs.loopbackRefusalMessage(for: current)")
	requireContains(t, auto, reload, `throw BrowserError("blocked_egress", refusal)`)
	requireContains(t, auto, ba, "let mark = tabs.loopbackRefusalMark")
	requireContains(t, auto, ba, "tabs.takeLoopbackRefusal(after: mark)")

	// r40: ephemeral offscreen screenshot views enforce the same loopback
	// and network egress boundary without showing UI alerts.
	offscreenMake := sectionFrom(t, tabs, bt, "func makeOffscreenCaptureView(size: CGSize)", 32)
	requireContains(t, tabs, offscreenMake, "config.websiteDataStore = store")
	requireContains(t, tabs, offscreenMake, "if let networkError = networkSetupError")
	requireContains(t, tabs, offscreenMake, "OffscreenCaptureDelegate(tabs: self)")
	offscreenPolicy := sectionFrom(t, tabs, bt, "private final class OffscreenCaptureDelegate:", 40)
	requireContains(t, tabs, offscreenPolicy, "tabs.networkSetupError")
	requireContains(t, tabs, offscreenPolicy, "tabs.loopbackRefusalMessage(for: url)")
	offscreenPrep := sectionFrom(t, auto, ba, "private func prepareOffscreenCapture(", 20)
	requireContains(t, auto, offscreenPrep, "tabs.loopbackRefusalMessage(for: sourceURL)")
	requireContains(t, auto, offscreenPrep, `throw BrowserError("blocked_egress", refusal)`)
}

// X3/X5/N1: the system-browser exit forwards a dev machine's loopback through
// the tunnel, keeping the link's path, query and scheme. A loopback that cannot
// be forwarded is refused; it never falls back to NSWorkspace.
func TestForwardedSystemOpenWiring(t *testing.T) {
	const (
		hostSession = "Loom/HostSession.swift"
		window      = "Loom/LoomWindow.swift"
	)
	hs := readMacSource(t, hostSession)
	open := sectionFrom(t, hostSession, hs, "func openWorkspacePort(_ port: Int, path requestedPath: String? = nil, secure: Bool = false) {", 20)
	requireContains(t, hostSession, open, "BrowserEgress.checkedForwardPath(requestedPath ?? \"/\")")
	requireContains(t, hostSession, open, "BrowserEgress.forwardedURL(port: port, path: path, secure: secure, host: \"localhost\")")
	requireContains(t, hostSession, open, "BrowserEgress.forwardedURL(port: local, path: path, secure: secure)")

	lw := readMacSource(t, window)
	external := sectionFrom(t, window, lw, `case "openExternal":`, 18)
	requireContains(t, window, external, "BrowserEgress.systemOpen(url: url, remote: routed.map { !$0.isLocal } ?? false)")
	requireContains(t, window, external, "case .notRemoteLoopback:")
	requireContains(t, window, external, "case .forward(let target):")
	requireContains(t, window, external, "case .refused(let reason):")
	requireContains(t, window, external, "reportSystemOpenRefusal(reason, hostID: routed.hostID, url: url)")
	openPort := sectionFrom(t, window, lw, `case "openPort":`, 10)
	requireContains(t, window, openPort, `path: body["path"] as? String`)
	requireContains(t, window, openPort, `secure: body["secure"] as? Bool == true`)
	link := sectionFrom(t, window, lw, "private func openLink(_ url: URL, _ flags: NSEvent.ModifierFlags, host: UUID? = nil) {", 24)
	// U159: openLink needs the target host's own session (no fallback to this Mac's).
	requireContains(t, window, link, "BrowserEgress.systemOpen(url: url, remote: !routed.isLocal)")
	requireContains(t, window, link, "case .refused(let reason):")
	requireContains(t, window, link, "reportSystemOpenRefusal(reason, hostID: routed.hostID, url: url)")
	refuse := sectionFrom(t, window, lw, "private func reportSystemOpenRefusal(_ reason: String, hostID: UUID, url: URL) {", 4)
	requireContains(t, window, refuse, "NativeBridge.loopbackRefusal(")
	requireContains(t, window, refuse, "这个远程本地地址无法经隧道打开：")
}

// b_merge (A2 → B): the A2 shell fixes that a one-window, many-host merge can
// silently drop or turn into a compile error only the Mac build sees. Linux
// cannot build the Loom target, so the lines are pinned here.
//
// Mutation: put back `browser.pageDidReset()` in LoomWindow, or drop the
// history removal from HostStore.delete → red.
func TestMultiHostMergeWiring(t *testing.T) {
	const (
		window  = "Loom/LoomWindow.swift"
		app     = "Loom/AppDelegate.swift"
		tabs    = "Loom/BrowserTabs.swift"
		purge   = "Loom/DomainCleanup/Purge.swift"
		session = "Loom/HostSession.swift"
	)
	lw := readMacSource(t, window)
	// S1: the shared page committing a new document or losing its renderer
	// resets every host's browser, not one.
	commit := sectionUntil(t, window, lw, "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!)", "\n    }")
	requireContains(t, window, commit, "for tabs in browsers.values { tabs.pageDidReset() }")
	crash := sectionFrom(t, window, lw, "func webViewWebContentProcessDidTerminate(_ webView: WKWebView)", 12)
	requireContains(t, window, crash, "for tabs in browsers.values { tabs.pageDidReset() }")
	requireNotContains(t, window, lw, "browser.pageDidReset()")
	// layout.patch (D55) survives the per-host layout save, and the flush
	// barrier waits for the writer queue.
	save := sectionFrom(t, window, lw, `case "layoutSave":`, 14)
	requireContains(t, window, save, "layoutWriter.save(hostID: id, snapshot: snapshot, merge:")
	flush := sectionFrom(t, window, lw, `case "layoutFlush":`, 10)
	requireContains(t, window, flush, "layoutWriter.barrier")
	// K-3: 「降级…」 reaches the host the page names.
	requireContains(t, window, lw, "routed?.allowDowngradeNow()")
	requireContains(t, window, lw, "session.confirmDowngrade = { [weak self] skew in await self?.confirmDowngrade(skew, host: id)")

	// D46: an install in progress refuses quit before the one window's layout flush.
	ad := readMacSource(t, app)
	term := sectionFrom(t, app, ad, "func applicationShouldTerminate(", 20)
	block := strings.Index(term, "AppUpdateCenter.shared.blocksTermination")
	guardAt := strings.Index(term, "guard let pending = main, pending.needsLayoutFlush")
	if block < 0 || guardAt < 0 || block > guardAt {
		t.Errorf("%s: the update guard must come before the layout flush guard", app)
	}

	// S7: only the named host's view takes the keyboard back from an overlay.
	bt := readMacSource(t, tabs)
	requireContains(t, tabs, bt, "focus: BrowserOverlayFocus(body, hostID: hostID))")
	// Q3: the history confirmation names its host.
	requireContains(t, tabs, bt, `alert.messageText = "清除「\(hostName())」在本地的浏览历史？"`)

	// Q3/S12: a confirmed domain cleanup also clears that host's history of the domains.
	pg := readMacSource(t, purge)
	requireContains(t, purge, pg, "BrowserHistorySettings(host: hostID)")
	requireContains(t, purge, pg, "history.visits.removing(domains: domains)")

	// M2: a page notification is labeled with the host it names, and its click
	// opens that host (the page sends the card's own hostID).
	notify := sectionFrom(t, window, lw, `case "notify":`, 6)
	requireContains(t, window, notify, "guard let routed else { return }")
	requireContains(t, window, notify, "hostName: routed.displayName, hostID: routed.hostID")
	nf := readMacSource(t, "Loom/Notifier.swift")
	requireContains(t, "Loom/Notifier.swift", nf, "content.userInfo = [hostKey: hostID.uuidString]")
	click := sectionFrom(t, app, ad, "didReceive response: UNNotificationResponse", 12)
	requireContains(t, app, click, "info[Notifier.hostKey]")
	requireContains(t, app, click, "self.focusHost(id)")

	// Background checks use saved providers; an explicit user check may name
	// the current remote and carries that choice through to installation.
	upd := readMacSource(t, "Loom/AppUpdateCenter.swift")
	requireContains(t, "Loom/AppUpdateCenter.swift", upd, "guard session.host.offersAppUpdates || session.hostID == requestedHost,")
	requireContains(t, "Loom/AppUpdateCenter.swift", upd, "session.isOnline, let request = session.resourceRequest else { return nil }")
	requireContains(t, "Loom/AppUpdateCenter.swift", upd, "explicitlyRequested: id == requestedHost")
	requireContains(t, "Loom/AppUpdateCenter.swift", upd, "guard offer.allowsDownload(providerEnabled: session.host.offersAppUpdates) else {")

	// The loomd version warning is one per host.
	hs := readMacSource(t, session)
	requireContains(t, session, hs, "NativeBridge.loomdMismatch(loomdNotice, hostID: hostID)")
}

// U159: a loopback URL opens on the machine of the project it was opened in.
// Every shell entry checks the host's browser (address bar, page/Agent open,
// Agent goto/back/forward/reload, popups, the final navigation policy) or the
// system-browser rule, and none falls back to this Mac's browser or port.
// Mutation: drop the goto pre-check, or let openLink fall back to the page
// host's browser → red.
func TestLoopbackEntriesWiring(t *testing.T) {
	const (
		tabs   = "Loom/BrowserTabs.swift"
		auto   = "Loom/BrowserAutomation.swift"
		window = "Loom/LoomWindow.swift"
		hs     = "Loom/HostSession.swift"
	)
	bt := readMacSource(t, tabs)
	nav := sectionFrom(t, tabs, bt, `case "navigate":`, 4)
	requireContains(t, tabs, nav, "loopbackRefusalMessage(for: url)")
	open := sectionFrom(t, tabs, bt, `case "open":`, 3)
	requireContains(t, tabs, open, "loopbackRefusalMessage(for: url)")
	requireContains(t, tabs, sectionFrom(t, tabs, bt, "func openUserTab(_ url: URL) {", 3), "loopbackRefusalMessage(for: url)")
	requireContains(t, tabs, sectionFrom(t, tabs, bt, "func adopterForPopup(", 5), "loopbackRefusalMessage(for: url)")
	requireContains(t, tabs, bt, "guard loopbackRefusalMessage(for: url) == nil else { return nil }")
	policy := sectionFrom(t, tabs, bt, "// Final boundary: redirects, in-page navigation", 6)
	requireContains(t, tabs, policy, "loopbackRefusalMessage(for: url)")
	requireContains(t, tabs, bt, "private var hostIsRemote: Bool { HostStore.shared.host(hostID)?.isLocal == false }")

	ba := readMacSource(t, auto)
	requireContains(t, auto, sectionFrom(t, auto, ba, `case "goto":`, 10), "\n            if let refusal = tabs.loopbackRefusalMessage(for: target) {")
	requireContains(t, auto, sectionFrom(t, auto, ba, `case "back", "forward":`, 10), "let refusal = tabs.loopbackRefusalMessage(for: target) {")
	requireContains(t, auto, sectionFrom(t, auto, ba, `case "reload":`, 6), "if let current = view.url, let refusal = tabs.loopbackRefusalMessage(for: current) {")
	// An Agent's open (ask-user with a tab meta) is checked before the user is asked.
	requireContains(t, auto, ba, "if let url = BrowserURL.check(meta.url), let refusal = tabs.loopbackRefusalMessage(for: url) {")

	// An Agent's browser commands reach the browser of the host it runs on.
	h := readMacSource(t, hs)
	requireContains(t, hs, sectionFrom(t, hs, h, "private func startBrowserHost() {", 4), "BrowserHostConnection(port: localPort, token: token, tabs: tabs,")

	lw := readMacSource(t, window)
	link := sectionFrom(t, window, lw, "private func openLink(_ url: URL, _ flags: NSEvent.ModifierFlags, host: UUID? = nil) {", 25)
	requireContains(t, window, link, "let targetHost = host ?? focusedHost")
	requireContains(t, window, link, "browsers[targetHost]?.openUserTab(url)")
	requireNotContains(t, window, link, "?? browsers[hostID]")
	requireContains(t, window, link, "guard let routed = bound[targetHost] else { return }")
	ext := sectionFrom(t, window, lw, `case "openExternal":`, 12)
	requireContains(t, window, ext, "if routed == nil, BrowserEgress.isLoopback(url) { return }")
	requireContains(t, window, ext, "BrowserEgress.systemOpen(url: url, remote:")
}

// b_merge round 3 (next → B): the shell owns Agent notifications (D54/D57/D58)
// and next wrote it for a window per host. In the one window a remote host's
// visible runs, terminal signals and page events must be that host's, never
// recorded under this Mac. Mutation: record visibleAgents under the window's
// host, or clear only the page host's set → red.
func TestNotificationsPerHostWiring(t *testing.T) {
	const window = "Loom/LoomWindow.swift"
	lw := readMacSource(t, window)
	vis := sectionFrom(t, window, lw, `case "visibleAgents":`, 16)
	requireContains(t, window, vis, "guard let target else { return }")
	requireContains(t, window, vis, "for other in bound.keys where other != target {")
	requireContains(t, window, vis, "AttentionCenter.shared.setVisible(runs, terminals: terminals, host: target,")
	settings := sectionFrom(t, window, lw, `case "notifySettings":`, 24)
	requireContains(t, window, settings, "for id in bound.keys {")
	agent := sectionFrom(t, window, lw, `case "agentNotice":`, 15)
	requireContains(t, window, agent, "AttentionCenter.shared.scmBuildNotice(")
	requireContains(t, window, agent, "AttentionCenter.shared.agentNotice(")
	requireContains(t, window, agent, "host: target)")
	requireContains(t, window, sectionFrom(t, window, lw, `case "terminalSignal":`, 6), "AttentionCenter.shared.terminalSignal(signal, host: target)")
	query := sectionFrom(t, window, lw, `case "notifySettingsQuery":`, 20)
	requireContains(t, window, query, "AttentionCenter.shared.adoptNotificationSettings(seed, host: id)")
	clear := sectionFrom(t, window, lw, "private func clearVisibleAgents() {", 3)
	requireContains(t, window, clear, "for id in bound.keys { AttentionCenter.shared.clearVisible(host: id, window: ObjectIdentifier(self)) }")
	hide := sectionFrom(t, window, lw, "private func hideForReuse() {", 12)
	requireContains(t, window, hide, "clearVisibleAgents()")
	requireNotContains(t, window, lw, "AttentionCenter.shared.clearVisible(host: hostID,")
	bind := sectionFrom(t, window, lw, "func bind(_ session: HostSession) {", 18)
	requireContains(t, window, bind, "AttentionCenter.shared.adoptNotificationSettings(AttentionCenter.shared.notificationSettings(host: hostID), host: id)")

	app := readMacSource(t, "Loom/AppDelegate.swift")
	remove := sectionFrom(t, "Loom/AppDelegate.swift", app, "func removeHost(_ id: UUID) {", 8)
	at := strings.Index(remove, "AttentionCenter.shared.removeHost(id)")
	unbind := strings.Index(remove, "main?.unbind(id)")
	if at < 0 || unbind < 0 || at > unbind {
		t.Errorf("removeHost must stop the host's notification monitor before the window unbinds it (R2-9)")
	}
}

// D64: a host whose loomd is below this Argo's minimum page protocol is not
// connected: no token, no route, no page; the host shows 「需要升级」 and the
// page's 「升级」 (or a reconnect) pushes the bundled loomd. The Mac's minimum
// can never be above what this loomd speaks.
// Mutation: move the refusal after the token read, or drop the forced plan → red.
func TestLoomdAPIGateWiring(t *testing.T) {
	const (
		hs      = "Loom/HostSession.swift"
		kit     = "LoomKit/LoomdAPI.swift"
		actions = "Loom/HostActions.swift"
	)
	k := readMacSource(t, kit)
	m := regexp.MustCompile(`public static let minimum = (\d+)`).FindStringSubmatch(k)
	if m == nil {
		t.Fatalf("%s: no minimum", kit)
	}
	if min, _ := strconv.Atoi(m[1]); min < 1 || min > apiproto.Version {
		t.Fatalf("LoomdAPI.minimum %d must be within 1...%d (internal/apiproto.Version)", min, apiproto.Version)
	}
	h := readMacSource(t, hs)
	run := sectionFrom(t, hs, h, "private func runRemote(seq: Int) async {", 140)
	gate := strings.Index(run, "if let refusal = LoomdAPI.refusal(hello: hello, hostName: displayName) {")
	token := strings.Index(run, "let token = try await tunnel.loomdToken(timeout:")
	route := strings.Index(run, "core.transportOnline(")
	page := strings.Index(run, "onPage?(ports.0, token)")
	if gate < 0 || token < 0 || route < 0 || page < 0 || gate > token || token > route || route > page {
		t.Errorf("%s: the protocol gate must run before the token read, route registration and page", hs)
	}
	requireContains(t, hs, run, "core.needsUpgrade(reason: refusal)")
	requireContains(t, hs, run, "autoInstall: host.autoInstall || forceUpgrade)")
	requireContains(t, hs, sectionFrom(t, hs, h, "func manualReconnect() {", 6), "if case .needsUpgrade = core.state { forceUpgrade = true }")
	requireContains(t, actions, readMacSource(t, actions), `case "reconnect", "upgrade":`)
}
