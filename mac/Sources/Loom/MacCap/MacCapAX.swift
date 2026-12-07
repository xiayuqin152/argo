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
    private static let systemWideElement: AXUIElement = {
        let element = AXUIElementCreateSystemWide()
        // Global timeout covers system-wide calls and child AXUIElements returned by
        // app/window queries, which do not inherit the per-app timeout alone.
        AXUIElementSetMessagingTimeout(element, 1.5)
        return element
    }()

    static func systemWide() -> AXUIElement {
        systemWideElement
    }

    static func trusted() -> Bool { AXIsProcessTrusted() }

    static func app(_ pid: pid_t) -> AXUIElement {
        _ = systemWideElement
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

    /// Reads multiple attributes in ONE cross-process AX Mach IPC.
    /// Unsupported/missing attributes return `AXValue` sentinels of type `.axError`
    /// (or `kCFNull`) which are decoded to `nil` while preserving slot positions.
    static func multiple(_ element: AXUIElement, _ attributes: [String]) -> [CFTypeRef?]? {
        var rawValues: CFArray?
        let status = AXUIElementCopyMultipleAttributeValues(
            element,
            attributes as CFArray,
            AXCopyMultipleAttributeOptions(rawValue: 0),
            &rawValues
        )
        guard status == .success, let array = rawValues else { return nil }
        let count = CFArrayGetCount(array)
        return MacCapAXBatchValues.decode(
            count: count,
            expectedCount: attributes.count,
            valueAt: { i in
                guard let ptr = CFArrayGetValueAtIndex(array, i) else { return nil }
                return Unmanaged<AnyObject>.fromOpaque(ptr).takeUnretainedValue()
            },
            isSentinel: { isErrorSentinel($0) }
        )
    }

    static func isErrorSentinel(_ value: CFTypeRef) -> Bool {
        if CFGetTypeID(value) == CFNullGetTypeID() { return true }
        if CFGetTypeID(value) == AXValueGetTypeID() {
            return AXValueGetType(value as! AXValue) == .axError
        }
        return false
    }

    static func decodeString(_ value: CFTypeRef?) -> String? {
        guard let value else { return nil }
        if CFGetTypeID(value) == CFStringGetTypeID(), let text = value as? String {
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }
        if CFGetTypeID(value) == CFURLGetTypeID(), let url = value as? URL { return url.absoluteString }
        return nil
    }

    static func decodeBool(_ value: CFTypeRef?) -> Bool? {
        value as? Bool
    }

    static func decodeNumber(_ value: CFTypeRef?) -> NSNumber? {
        value as? NSNumber
    }

    static func decodeElement(_ value: CFTypeRef?) -> AXUIElement? {
        guard let value, CFGetTypeID(value) == AXUIElementGetTypeID() else { return nil }
        return (value as! AXUIElement)
    }

    static func decodeElements(_ value: CFTypeRef?) -> [AXUIElement] {
        guard let value, CFGetTypeID(value) == CFArrayGetTypeID() else { return [] }
        return (value as? [AXUIElement]) ?? []
    }

    static func decodeFrame(position: CFTypeRef?, size: CFTypeRef?) -> CGRect? {
        guard let p = position, let s = size,
              CFGetTypeID(p) == AXValueGetTypeID(), CFGetTypeID(s) == AXValueGetTypeID() else { return nil }
        var point = CGPoint.zero
        var sz = CGSize.zero
        guard AXValueGetValue(p as! AXValue, .cgPoint, &point), AXValueGetValue(s as! AXValue, .cgSize, &sz) else { return nil }
        return CGRect(origin: point, size: sz)
    }

    static func decodeValueText(_ value: CFTypeRef?) -> String? {
        if let text = decodeString(value) { return text }
        return decodeNumber(value)?.stringValue
    }

    static func string(_ element: AXUIElement, _ attribute: String) -> String? {
        decodeString(raw(element, attribute))
    }

    static func bool(_ element: AXUIElement, _ attribute: String) -> Bool? {
        decodeBool(raw(element, attribute))
    }

    static func number(_ element: AXUIElement, _ attribute: String) -> NSNumber? {
        decodeNumber(raw(element, attribute))
    }

    static func element(_ element: AXUIElement, _ attribute: String) -> AXUIElement? {
        decodeElement(raw(element, attribute))
    }

    static func elements(_ element: AXUIElement, _ attribute: String) -> [AXUIElement] {
        decodeElements(raw(element, attribute))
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
        if let values = multiple(element, [kAXPositionAttribute, kAXSizeAttribute]) {
            return decodeFrame(position: values[0], size: values[1])
        }
        return decodeFrame(position: raw(element, kAXPositionAttribute), size: raw(element, kAXSizeAttribute))
    }

    static func role(_ element: AXUIElement) -> String { string(element, kAXRoleAttribute) ?? "AXUnknown" }

    /// Password fields: never read, never typed into.
    static func isSecure(_ element: AXUIElement) -> Bool {
        if let values = multiple(element, [kAXRoleAttribute, kAXSubroleAttribute]) {
            return decodeString(values[0]) == "AXSecureTextField" || decodeString(values[1]) == "AXSecureTextField"
        }
        return role(element) == "AXSecureTextField" || string(element, kAXSubroleAttribute) == "AXSecureTextField"
    }

    static func focused(app pid: pid_t) -> AXUIElement? {
        element(app(pid), kAXFocusedUIElementAttribute)
    }
}

/// Refs handed out by `tree`: `e<N>`, unique for the life of the shell, so a
/// tree of another window never makes an older ref point somewhere else.
final class AXRefStore: @unchecked Sendable {
    struct Entry: @unchecked Sendable {
        let element: AXUIElement
        let pid: pid_t
        let window: CGWindowID?
    }

    private let lock = NSLock()
    private var next = 1
    private var oldest = 1
    private var entries: [Int: Entry] = [:]
    static let capacity = 6000

    func add(_ element: AXUIElement, pid: pid_t, window: CGWindowID?) -> String {
        lock.lock()
        defer { lock.unlock() }
        let n = next
        next += 1
        entries[n] = Entry(element: element, pid: pid, window: window)
        while next - oldest > Self.capacity {
            entries.removeValue(forKey: oldest)
            oldest += 1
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
        entries.removeAll()
        oldest = next
        lock.unlock()
    }
}

/// Windows and apps, from CGWindowList and NSWorkspace (no focus change).
enum MacCapWindows {
    struct Info: Sendable {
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

    private final class WindowHintCache: @unchecked Sendable {
        struct Entry {
            let info: Info
            let element: AXUIElement
        }
        static let shared = WindowHintCache()
        private let lock = NSLock()
        private var byPid: [pid_t: Entry] = [:]

        func get(pid: pid_t) -> Entry? {
            lock.lock(); defer { lock.unlock() }
            return byPid[pid]
        }

        func set(_ info: Info, element: AXUIElement) {
            lock.lock()
            byPid[info.pid] = Entry(info: info, element: element)
            lock.unlock()
        }

        func remove(pid: pid_t) {
            lock.lock()
            byPid.removeValue(forKey: pid)
            lock.unlock()
        }
    }

    private static func parseWindowInfo(_ info: [String: Any], pids: Set<pid_t>? = nil) -> Info? {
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

    static func list(all: Bool, pids: Set<pid_t>? = nil) -> [Info] {
        let options: CGWindowListOption = all ? [.optionAll, .excludeDesktopElements] : [.optionOnScreenOnly, .excludeDesktopElements]
        guard let raw = CGWindowListCopyWindowInfo(options, kCGNullWindowID) as? [[String: Any]] else { return [] }
        // Reading includes Argo's own windows. Self-targeted input is denied
        // separately by MacCapBackgroundPolicy.authorizeTarget.
        return raw.compactMap { parseWindowInfo($0, pids: pids) }
    }

    static func window(_ id: CGWindowID) -> Info? {
        guard id != kCGNullWindowID,
              let raw = CGWindowListCopyWindowInfo([.optionIncludingWindow], id) as? [[String: Any]],
              let first = raw.first else { return nil }
        return parseWindowInfo(first)
    }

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

    static func windowFrameAndTitle(_ window: AXUIElement) -> (frame: CGRect, title: String?)? {
        if let values = AX.multiple(window, [kAXPositionAttribute, kAXSizeAttribute, kAXTitleAttribute]) {
            guard let frame = AX.decodeFrame(position: values[0], size: values[1]) else { return nil }
            return (frame, AX.decodeString(values[2]))
        }
        guard let frame = AX.frame(window) else { return nil }
        return (frame, AX.string(window, kAXTitleAttribute))
    }

    /// The AX window that is the CG window `info`: same frame (and title when
    /// several match). AX has no public window-number attribute.
    static func axWindow(for info: Info) -> AXUIElement? {
        let axWindows = AX.elements(AX.app(info.pid), kAXWindowsAttribute)
        let candidates: [(element: AXUIElement, title: String?)] = axWindows.compactMap { window in
            guard let meta = windowFrameAndTitle(window),
                  MacCapWindowMatch.frameMatches(meta.frame, info.bounds) else { return nil }
            return (window, meta.title)
        }
        if axWindows.count != 1 { WindowHintCache.shared.remove(pid: info.pid) }
        guard let matched = MacCapWindowMatch.unique(candidates, expectedTitle: info.title, title: { $0.title }) else {
            WindowHintCache.shared.remove(pid: info.pid)
            return nil
        }
        return matched.element
    }

    /// The CG window id of an AX window (by frame), for screenshots and focus checks.
    static func cgWindow(for window: AXUIElement, pid: pid_t, knownAXWindowCount: Int? = nil) -> Info? {
        guard let meta = windowFrameAndTitle(window) else { return nil }
        var cachedAXWindowCount = knownAXWindowCount
        func currentAXWindowCount() -> Int {
            if let cachedAXWindowCount { return cachedAXWindowCount }
            let count = AX.elements(AX.app(pid), kAXWindowsAttribute).count
            cachedAXWindowCount = count
            return count
        }
        // Fast path: reuse a single-window CGWindowID hint only when the cached
        // AXUIElement is this exact window (CFEqual) AND the app still exposes
        // only one AX window, preserving MacCapWindowMatch's uniqueness contract.
        if let hint = WindowHintCache.shared.get(pid: pid),
           CFEqual(hint.element, window),
           MacCapWindowMatch.matchesHint(pid: pid, frame: meta.frame, title: meta.title,
                                         candidatePid: hint.info.pid, candidateBounds: hint.info.bounds, candidateTitle: hint.info.title) {
            let axCount = currentAXWindowCount()
            if MacCapWindowMatch.canUseSingleWindowHint(
                sameElement: true,
                axWindowCount: axCount,
                pid: pid, frame: meta.frame, title: meta.title,
                candidatePid: hint.info.pid, candidateBounds: hint.info.bounds, candidateTitle: hint.info.title
            ),
               let live = Self.window(hint.info.id),
               MacCapWindowMatch.matchesHint(pid: pid, frame: meta.frame, title: meta.title,
                                             candidatePid: live.pid, candidateBounds: live.bounds, candidateTitle: live.title) {
                WindowHintCache.shared.set(live, element: window)
                return live
            }
            if axCount != 1 {
                WindowHintCache.shared.remove(pid: pid)
            }
        }
        let pidWindows = list(all: true, pids: [pid])
        let matches = pidWindows.filter { info in
            MacCapWindowMatch.frameMatches(meta.frame, info.bounds)
        }
        guard let matched = MacCapWindowMatch.unique(matches, expectedTitle: meta.title, title: { $0.title }) else {
            WindowHintCache.shared.remove(pid: pid)
            return nil
        }
        if pidWindows.count == 1 && matches.count == 1,
           MacCapWindowMatch.canCacheSingleWindowHint(cgWindowCount: pidWindows.count, axWindowCount: currentAXWindowCount()) {
            WindowHintCache.shared.set(matched, element: window)
        } else {
            WindowHintCache.shared.remove(pid: pid)
        }
        return matched
    }
}

/// Renders an AX subtree as indented text with `[eN]` refs.
final class AXTreeRenderer {
    private(set) var lines: [String] = []
    private(set) var count = 0
    private var visited = 0
    private(set) var truncated = false
    private let maxNodes: Int
    private let maxDepth: Int
    private let maxVisited: Int
    private let maxRawDepth: Int
    private let refs: AXRefStore
    private let pid: pid_t
    private let window: CGWindowID?
    private let origin: CGPoint

    static let meaningfulActions: Set<String> = ["AXPress", "AXConfirm", "AXPick", "AXOpen", "AXIncrement", "AXDecrement", "AXShowMenu", "AXCancel"]
    private static let nodeAttributes: [String] = [
        kAXRoleAttribute,
        kAXSubroleAttribute,
        kAXTitleAttribute,
        kAXDescriptionAttribute,
        kAXValueAttribute,
        kAXChildrenAttribute,
        kAXPositionAttribute,
        kAXSizeAttribute,
        kAXEnabledAttribute,
        kAXFocusedAttribute,
    ]

    init(refs: AXRefStore, pid: pid_t, window: CGWindowID?, origin: CGPoint, maxNodes: Int, maxDepth: Int) {
        self.refs = refs
        self.pid = pid
        self.window = window
        self.origin = origin
        self.maxNodes = maxNodes
        self.maxDepth = maxDepth
        self.maxVisited = max(maxNodes * 8, 2000)
        self.maxRawDepth = max(maxDepth * 4, 64)
    }

    func render(_ element: AXUIElement, depth: Int = 0, ancestors: [AXUIElement] = []) {
        var stack = ancestors
        walk(element, depth: depth, rawDepth: stack.count, ancestors: &stack)
    }

    private func walk(_ element: AXUIElement, depth: Int, rawDepth: Int, ancestors: inout [AXUIElement]) {
        guard count < maxNodes, depth < maxDepth, visited < maxVisited, rawDepth < maxRawDepth else {
            truncated = true
            return
        }
        guard !ancestors.contains(where: { CFEqual($0, element) }) else { return }
        visited += 1
        ancestors.append(element)
        defer { ancestors.removeLast() }

        let role: String
        let subrole: String?
        let title: String?
        let label: String?
        let rawValue: CFTypeRef?
        let children: [AXUIElement]
        let frame: CGRect?
        let enabled: Bool?
        let focused: Bool?

        if let values = AX.multiple(element, Self.nodeAttributes) {
            role = AX.decodeString(values[0]) ?? "AXUnknown"
            subrole = AX.decodeString(values[1])
            title = AX.decodeString(values[2])
            label = AX.decodeString(values[3])
            rawValue = values[4]
            children = AX.decodeElements(values[5])
            frame = AX.decodeFrame(position: values[6], size: values[7])
            enabled = AX.decodeBool(values[8])
            focused = AX.decodeBool(values[9])
        } else {
            role = AX.role(element)
            subrole = AX.string(element, kAXSubroleAttribute)
            title = AX.string(element, kAXTitleAttribute)
            label = AX.string(element, kAXDescriptionAttribute)
            rawValue = AX.raw(element, kAXValueAttribute)
            children = AX.elements(element, kAXChildrenAttribute)
            frame = AX.frame(element)
            enabled = AX.bool(element, kAXEnabledAttribute)
            focused = AX.bool(element, kAXFocusedAttribute)
        }

        let secure = role == "AXSecureTextField" || subrole == "AXSecureTextField"
        let value = secure ? "[已隐藏]" : AX.decodeValueText(rawValue)
        let actions = AX.actions(element).filter { Self.meaningfulActions.contains($0) }
        let settable = !secure && AX.settable(element, kAXValueAttribute)
        let name = title ?? label
        // Unnamed wrappers add depth, not meaning.
        if (role == "AXGroup" || role == "AXUnknown"), name == nil, value == nil, actions.isEmpty, !settable {
            for child in children { walk(child, depth: depth, rawDepth: rawDepth + 1, ancestors: &ancestors) }
            return
        }
        count += 1
        let ref = refs.add(element, pid: pid, window: window)
        var line = String(repeating: "  ", count: depth) + "[\(ref)] \(role)"
        if let name { line += " \"\(clip(name, 120))\"" }
        if let value { line += " value=\"\(clip(value, 200))\"" }
        if let frame {
            line += MacCapAXFrame.windowRelative(frame, origin: origin).map { " " + $0 } ?? " @坐标无效"
        }
        var traits: [String] = actions
        if settable { traits.append("settable") }
        if secure { traits.append("secure") }
        if enabled == false { traits.append("disabled") }
        if focused == true { traits.append("focused") }
        if !traits.isEmpty { line += " (" + traits.joined(separator: ",") + ")" }
        lines.append(line)
        for child in children { walk(child, depth: depth + 1, rawDepth: rawDepth + 1, ancestors: &ancestors) }
    }

    private func clip(_ text: String, _ limit: Int) -> String {
        let flat = text.replacingOccurrences(of: "\n", with: " ").replacingOccurrences(of: "\"", with: "'")
        return flat.count > limit ? String(flat.prefix(limit)) + "…" : flat
    }
}
