import AppKit
import ApplicationServices
import LoomKit

// Accessibility reading for `loomd mac apps|windows|tree` (L1: no focus
// change, no cursor movement).
//
// The attribute helpers and the tree walk (node and depth limits, cycle
// check, eliding unnamed AXGroup/AXUnknown wrappers, redacting secure text
// values) are adapted from Orca's computer-use-macos provider
// (stablyai/orca native/computer-use-macos/Sources/OrcaComputerUseMacOS/main.swift,
// AXSnapshotReader and SnapshotRenderHeuristics; MIT License, Copyright (c)
// 2026 Lovecast Inc.). Orca's execution path (activating the window before
// every click, HID events, pasting through the clipboard) is not used.

/// AXUIElement is a CFType that may be used from any thread.
struct AXRef: @unchecked Sendable {
    let element: AXUIElement
}

enum AX {
    static func trusted() -> Bool { AXIsProcessTrusted() }

    static func app(_ pid: pid_t) -> AXUIElement {
        let element = AXUIElementCreateApplication(pid)
        // A hung app must not hold the bridge for the default 6 s per call.
        AXUIElementSetMessagingTimeout(element, 1.5)
        return element
    }

    static func raw(_ element: AXUIElement, _ attribute: String) -> CFTypeRef? {
        var value: CFTypeRef?
        guard AXUIElementCopyAttributeValue(element, attribute as CFString, &value) == .success else { return nil }
        return value
    }

    static func string(_ element: AXUIElement, _ attribute: String) -> String? {
        guard let value = raw(element, attribute) else { return nil }
        if CFGetTypeID(value) == CFStringGetTypeID(), let text = value as? String {
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }
        if CFGetTypeID(value) == CFURLGetTypeID(), let url = value as? URL { return url.absoluteString }
        return nil
    }

    static func bool(_ element: AXUIElement, _ attribute: String) -> Bool? {
        raw(element, attribute) as? Bool
    }

    static func number(_ element: AXUIElement, _ attribute: String) -> NSNumber? {
        raw(element, attribute) as? NSNumber
    }

    static func element(_ element: AXUIElement, _ attribute: String) -> AXUIElement? {
        guard let value = raw(element, attribute), CFGetTypeID(value) == AXUIElementGetTypeID() else { return nil }
        return (value as! AXUIElement)
    }

    static func elements(_ element: AXUIElement, _ attribute: String) -> [AXUIElement] {
        guard let value = raw(element, attribute), CFGetTypeID(value) == CFArrayGetTypeID() else { return [] }
        return (value as? [AXUIElement]) ?? []
    }

    static func actions(_ element: AXUIElement) -> [String] {
        var value: CFArray?
        guard AXUIElementCopyActionNames(element, &value) == .success, let value else { return [] }
        return (value as? [String]) ?? []
    }

    static func settable(_ element: AXUIElement, _ attribute: String) -> Bool {
        var settable = DarwinBoolean(false)
        return AXUIElementIsAttributeSettable(element, attribute as CFString, &settable) == .success && settable.boolValue
    }

    static func pid(_ element: AXUIElement) -> pid_t? {
        var pid: pid_t = 0
        return AXUIElementGetPid(element, &pid) == .success ? pid : nil
    }

    /// Frame in global screen coordinates (top-left origin, like CGWindow bounds).
    static func frame(_ element: AXUIElement) -> CGRect? {
        guard let p = raw(element, kAXPositionAttribute), let s = raw(element, kAXSizeAttribute),
              CFGetTypeID(p) == AXValueGetTypeID(), CFGetTypeID(s) == AXValueGetTypeID() else { return nil }
        var point = CGPoint.zero
        var size = CGSize.zero
        guard AXValueGetValue(p as! AXValue, .cgPoint, &point), AXValueGetValue(s as! AXValue, .cgSize, &size) else { return nil }
        return CGRect(origin: point, size: size)
    }

    static func role(_ element: AXUIElement) -> String { string(element, kAXRoleAttribute) ?? "AXUnknown" }

    /// Password fields: never read, never typed into.
    static func isSecure(_ element: AXUIElement) -> Bool {
        role(element) == "AXSecureTextField" || string(element, kAXSubroleAttribute) == "AXSecureTextField"
    }

    static func focused(app pid: pid_t) -> AXUIElement? {
        element(app(pid), kAXFocusedUIElementAttribute)
    }
}

/// Refs handed out by `tree`: `e<N>`, unique for the life of the shell, so a
/// tree of another window never makes an older ref point somewhere else.
final class AXRefStore: @unchecked Sendable {
    struct Entry {
        let element: AXUIElement
        let pid: pid_t
        let window: CGWindowID?
    }

    private let lock = NSLock()
    private var next = 1
    private var entries: [Int: Entry] = [:]
    private var order: [Int] = []
    static let capacity = 6000

    func add(_ element: AXUIElement, pid: pid_t, window: CGWindowID?) -> String {
        lock.lock()
        defer { lock.unlock() }
        let n = next
        next += 1
        entries[n] = Entry(element: element, pid: pid, window: window)
        order.append(n)
        if order.count > Self.capacity {
            let drop = order.count - Self.capacity
            for old in order.prefix(drop) { entries[old] = nil }
            order.removeFirst(drop)
        }
        return "e\(n)"
    }

    func lookup(_ ref: String) throws -> Entry {
        var text = ref
        if text.hasPrefix("@") { text.removeFirst() }
        if text.hasPrefix("ref=") { text.removeFirst(4) }
        guard text.hasPrefix("e"), let n = Int(text.dropFirst()) else { throw MacCapError.usage("ref 格式不对：\(ref)（应为 eN）") }
        lock.lock()
        defer { lock.unlock() }
        guard let entry = entries[n] else { throw MacCapError(.notFound, "ref \(ref) 已失效，请重新 tree") }
        // A ref of an app that quit points at nothing.
        guard NSRunningApplication(processIdentifier: entry.pid) != nil else {
            throw MacCapError(.notFound, "ref \(ref) 所属的 App 已退出")
        }
        return entry
    }

    func clear() {
        lock.lock()
        entries = [:]
        order = []
        lock.unlock()
    }
}

/// Windows and apps, from CGWindowList and NSWorkspace (no focus change).
enum MacCapWindows {
    struct Info {
        let id: CGWindowID
        let pid: pid_t
        let owner: String
        let title: String?
        let bounds: CGRect
        let onScreen: Bool

        var json: [String: Any] {
            var out: [String: Any] = ["id": Int(id), "pid": Int(pid), "app": owner, "onScreen": onScreen,
                                      "bounds": ["x": bounds.minX, "y": bounds.minY, "width": bounds.width, "height": bounds.height]]
            if let title { out["title"] = title }
            return out
        }
    }

    static func list(all: Bool, pids: Set<pid_t>? = nil) -> [Info] {
        let options: CGWindowListOption = all ? [.optionAll, .excludeDesktopElements] : [.optionOnScreenOnly, .excludeDesktopElements]
        guard let raw = CGWindowListCopyWindowInfo(options, kCGNullWindowID) as? [[String: Any]] else { return [] }
        // Reading includes Argo's own windows. Self-targeted input is denied
        // separately by MacCapBackgroundPolicy.authorizeTarget.
        return raw.compactMap { info in
            guard (info[kCGWindowLayer as String] as? Int) == 0,
                  let id = info[kCGWindowNumber as String] as? Int,
                  let pid = info[kCGWindowOwnerPID as String] as? Int,
                  pids?.contains(pid_t(pid)) ?? true,
                  let boundsDict = info[kCGWindowBounds as String] as? NSDictionary,
                  let bounds = CGRect(dictionaryRepresentation: boundsDict as CFDictionary),
                  bounds.width >= 40, bounds.height >= 40 else { return nil }
            let title = (info[kCGWindowName as String] as? String).flatMap { $0.isEmpty ? nil : $0 }
            return Info(id: CGWindowID(id), pid: pid_t(pid), owner: info[kCGWindowOwnerName as String] as? String ?? "",
                        title: title, bounds: bounds, onScreen: (info[kCGWindowIsOnscreen as String] as? Bool) ?? false)
        }
    }

    static func window(_ id: CGWindowID) -> Info? { list(all: true).first { $0.id == id } }

    static func apps() -> [[String: Any]] {
        NSWorkspace.shared.runningApplications.filter { $0.activationPolicy == .regular }.map { app in
            var out: [String: Any] = ["pid": Int(app.processIdentifier), "name": app.localizedName ?? "",
                                      "active": app.isActive, "hidden": app.isHidden]
            if let id = app.bundleIdentifier { out["bundleId"] = id }
            return out
        }
    }

    /// An app by pid, bundle id or (case-insensitive) name.
    static func resolveApp(_ query: String) throws -> NSRunningApplication {
        let apps = NSWorkspace.shared.runningApplications.filter { $0.activationPolicy != .prohibited }
        if let pid = Int32(query), let app = apps.first(where: { $0.processIdentifier == pid }) { return app }
        if let app = apps.first(where: { $0.bundleIdentifier?.caseInsensitiveCompare(query) == .orderedSame }) { return app }
        let named = apps.filter { $0.localizedName?.caseInsensitiveCompare(query) == .orderedSame }
        if named.count == 1 { return named[0] }
        if named.count > 1 { throw MacCapError.usage("有多个叫 \(query) 的 App，请用 pid 或 bundle id") }
        throw MacCapError(.notFound, "没有正在运行的 App：\(query)")
    }

    /// The AX window that is the CG window `info`: same frame (and title when
    /// several match). AX has no public window-number attribute.
    static func axWindow(for info: Info) -> AXUIElement? {
        let candidates = AX.elements(AX.app(info.pid), kAXWindowsAttribute).filter { window in
            guard let frame = AX.frame(window) else { return false }
            return abs(frame.minX - info.bounds.minX) <= 2 && abs(frame.minY - info.bounds.minY) <= 2
                && abs(frame.width - info.bounds.width) <= 2 && abs(frame.height - info.bounds.height) <= 2
        }
        return MacCapWindowMatch.unique(candidates, expectedTitle: info.title) {
            AX.string($0, kAXTitleAttribute)
        }
    }

    /// The CG window id of an AX window (by frame), for screenshots.
    static func cgWindow(for window: AXUIElement, pid: pid_t) -> Info? {
        guard let frame = AX.frame(window) else { return nil }
        let title = AX.string(window, kAXTitleAttribute)
        let matches = list(all: true).filter { info in
            info.pid == pid && abs(frame.minX - info.bounds.minX) <= 2 && abs(frame.minY - info.bounds.minY) <= 2
                && abs(frame.width - info.bounds.width) <= 2 && abs(frame.height - info.bounds.height) <= 2
        }
        return MacCapWindowMatch.unique(matches, expectedTitle: title) { $0.title }
    }
}

/// Renders an AX subtree as indented text with `[eN]` refs.
final class AXTreeRenderer {
    private(set) var lines: [String] = []
    private(set) var count = 0
    private(set) var truncated = false
    private let maxNodes: Int
    private let maxDepth: Int
    private let refs: AXRefStore
    private let pid: pid_t
    private let window: CGWindowID?
    private let origin: CGPoint

    static let meaningfulActions: Set<String> = ["AXPress", "AXConfirm", "AXPick", "AXOpen", "AXIncrement", "AXDecrement", "AXShowMenu", "AXCancel"]

    init(refs: AXRefStore, pid: pid_t, window: CGWindowID?, origin: CGPoint, maxNodes: Int, maxDepth: Int) {
        self.refs = refs
        self.pid = pid
        self.window = window
        self.origin = origin
        self.maxNodes = maxNodes
        self.maxDepth = maxDepth
    }

    func render(_ element: AXUIElement, depth: Int = 0, ancestors: [AXUIElement] = []) {
        guard count < maxNodes, depth < maxDepth else { truncated = true; return }
        guard !ancestors.contains(where: { CFEqual($0, element) }) else { return }
        let role = AX.role(element)
        let children = AX.elements(element, kAXChildrenAttribute)
        let title = AX.string(element, kAXTitleAttribute)
        let label = AX.string(element, kAXDescriptionAttribute)
        let secure = AX.isSecure(element)
        let value = secure ? "[已隐藏]" : valueText(element)
        let actions = AX.actions(element).filter { Self.meaningfulActions.contains($0) }
        let settable = !secure && AX.settable(element, kAXValueAttribute)
        let name = title ?? label
        // Unnamed wrappers add depth, not meaning.
        if (role == "AXGroup" || role == "AXUnknown"), name == nil, value == nil, actions.isEmpty, !settable {
            for child in children { render(child, depth: depth, ancestors: ancestors + [element]) }
            return
        }
        count += 1
        let ref = refs.add(element, pid: pid, window: window)
        var line = String(repeating: "  ", count: depth) + "[\(ref)] \(role)"
        if let name { line += " \"\(clip(name, 120))\"" }
        if let value { line += " value=\"\(clip(value, 200))\"" }
        if let frame = AX.frame(element) {
            line += MacCapAXFrame.windowRelative(frame, origin: origin).map { " " + $0 } ?? " @坐标无效"
        }
        var traits: [String] = actions
        if settable { traits.append("settable") }
        if secure { traits.append("secure") }
        if AX.bool(element, kAXEnabledAttribute) == false { traits.append("disabled") }
        if AX.bool(element, kAXFocusedAttribute) == true { traits.append("focused") }
        if !traits.isEmpty { line += " (" + traits.joined(separator: ",") + ")" }
        lines.append(line)
        for child in children { render(child, depth: depth + 1, ancestors: ancestors + [element]) }
    }

    private func valueText(_ element: AXUIElement) -> String? {
        if let text = AX.string(element, kAXValueAttribute) { return text }
        return AX.number(element, kAXValueAttribute)?.stringValue
    }

    private func clip(_ text: String, _ limit: Int) -> String {
        let flat = text.replacingOccurrences(of: "\n", with: " ").replacingOccurrences(of: "\"", with: "'")
        return flat.count > limit ? String(flat.prefix(limit)) + "…" : flat
    }
}
