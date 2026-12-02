import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

struct RegularFileStat: Equatable {
    let dev: Int64
    let ino: UInt64
    let size: Int64
    let mode: UInt32
    let uid: UInt32
    let gid: UInt32
    let mtimeSec: Int64
    let mtimeNsec: Int64
    let ctimeSec: Int64
    let ctimeNsec: Int64

    static func read(path: String) -> RegularFileStat? {
        #if canImport(Darwin) || canImport(Glibc)
        var st = stat()
        guard lstat(path, &st) == 0,
              (st.st_mode & S_IFMT) == S_IFREG else { return nil }
        #if canImport(Darwin)
        let mtime = st.st_mtimespec
        let ctime = st.st_ctimespec
        #else
        let mtime = st.st_mtim
        let ctime = st.st_ctim
        #endif
        return RegularFileStat(
            dev: Int64(truncatingIfNeeded: st.st_dev),
            ino: UInt64(truncatingIfNeeded: st.st_ino),
            size: Int64(truncatingIfNeeded: st.st_size),
            mode: UInt32(truncatingIfNeeded: st.st_mode),
            uid: UInt32(truncatingIfNeeded: st.st_uid),
            gid: UInt32(truncatingIfNeeded: st.st_gid),
            mtimeSec: Int64(truncatingIfNeeded: mtime.tv_sec),
            mtimeNsec: Int64(truncatingIfNeeded: mtime.tv_nsec),
            ctimeSec: Int64(truncatingIfNeeded: ctime.tv_sec),
            ctimeNsec: Int64(truncatingIfNeeded: ctime.tv_nsec)
        )
        #else
        return nil
        #endif
    }
}

/// Host-scoped layout mirror for the macOS shell (T11).
///
/// The page keeps its canonical layout in localStorage, but a tunnel port can
/// change when another process holds the saved one. That changes the page
/// origin and with it localStorage. This store binds the same snapshot to the
/// stable `LoomHost.id` instead, so reopening the host restores its layout.
///
/// Only layout-shaped data is accepted; terminal output, transcripts, cookies,
/// tokens and credentials are rejected by the sanitizer. The newest record is
/// replaced atomically, so a failed write leaves the last good layout intact.
///
/// Versioned since D68: an older file goes through the numbered `steps`; a
/// file a newer Argo wrote is read-only (not injected, never replaced; the page
/// is told through `hostLayoutStatus`). A file that does not parse is moved
/// aside to `<file>.corrupt-<time>` before anything replaces it. One unusable
/// workspace record in a stored file is skipped, not the whole layout.
public final class HostLayoutStore {
    public static let version = 1
    /// N → N+1, pure. None yet: version 1 is the first shell format.
    static let steps: [Int: ([String: Any]) -> [String: Any]?] = [:]
    public static let maxBytes = 1 << 20
    public static let maxWorkspaces = 200

    public enum FileState: Equatable { case absent, current, newer, unreadable }

    public let directory: URL
    private let manager: FileManager
    private let diagnostics: ShellDiagnostics
    /// Full file reads performed by `read` (tests inspect this to verify lstat-validated writes skip re-reads).
    private(set) var diskReads = 0

    public init(directory: URL? = nil, fileManager: FileManager = .default, diagnostics: ShellDiagnostics = .shared) {
        self.manager = fileManager
        self.diagnostics = diagnostics
        if let directory {
            self.directory = directory
        } else {
            let base = fileManager.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
            self.directory = base.appendingPathComponent("Loom/Layouts", isDirectory: true)
        }
    }

    func fileURL(_ hostID: UUID) -> URL {
        directory.appendingPathComponent("\(hostID.uuidString.lowercased()).json", isDirectory: false)
    }

    /// The stored file at the current version (steps applied), or why there is none.
    func read(_ hostID: UUID) -> (FileState, [String: Any]?) {
        let url = fileURL(hostID)
        guard manager.fileExists(atPath: url.path) else { return (.absent, nil) }
        diskReads += 1
        guard let data = try? Data(contentsOf: url) else { return (.unreadable, nil) }
        guard let object = (try? JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])) as? [String: Any],
              let version = HostLayoutSanitizer.int(object["version"]), version >= 1 else {
            return quarantine(url) ? (.absent, nil) : (.unreadable, nil)
        }
        if version > Self.version { return (.newer, nil) }
        var doc = object
        var n = version
        while n < Self.version {
            guard let step = Self.steps[n], let next = step(doc) else { return (.unreadable, nil) }
            doc = next
            n += 1
        }
        doc["version"] = Self.version
        return (.current, doc)
    }

    private func quarantine(_ url: URL) -> Bool {
        let aside = url.deletingLastPathComponent()
            .appendingPathComponent(url.lastPathComponent + ".corrupt-\(Int(Date().timeIntervalSince1970))")
        do { try manager.moveItem(at: url, to: aside) } catch { return false }
        let message = "布局副本 \(url.lastPathComponent) 无法解析，已原样移到 \(aside.lastPathComponent)；从页面里的布局重新建立。"
        if diagnostics.note(message) { NSLog("Argo: %@", message) }
        return true
    }

    public func fileState(hostID: UUID) -> FileState { read(hostID).0 }

    /// The last valid record for this host, or nil before the first save (and
    /// for a newer or unreadable file).
    public func record(hostID: UUID) -> [String: Any]? {
        guard case (.current, let doc?) = read(hostID) else { return nil }
        return HostLayoutSanitizer.snapshot(doc, hostID: hostID.uuidString.lowercased(), lenient: true)
    }

    /// Persist a page snapshot, replacing the stored one. Returns false for
    /// malformed/oversized data and on any write error; in every false case the
    /// previous file is untouched.
    @discardableResult
    public func save(hostID: UUID, snapshot: [String: Any]) -> Bool {
        guard let clean = HostLayoutSanitizer.snapshot(snapshot, hostID: hostID.uuidString.lowercased()) else { return false }
        return write(clean, hostID: hostID)
    }

    /// Persist a snapshot the sanitizer has already accepted (or merged).
    /// False when it encodes over the limit or the write fails; the previous
    /// file is untouched. When `validatedStat` is supplied by a caller that
    /// already verified the file as `.current` on a serial queue, a matching
    /// `lstat` avoids re-reading and re-parsing the full file from disk.
    func write(_ clean: [String: Any], hostID: UUID, validatedStat: RegularFileStat? = nil) -> Bool {
        // A newer or unreadable file is never replaced.
        let url = fileURL(hostID)
        let statMatches: Bool
        if let validatedStat, let current = RegularFileStat.read(path: url.path), current == validatedStat {
            statMatches = true
        } else {
            statMatches = false
        }
        if !statMatches {
            let state = read(hostID).0
            guard state == .absent || state == .current else { return false }
        }
        guard let data = try? JSONSerialization.data(withJSONObject: clean, options: [.sortedKeys]),
              data.count <= Self.maxBytes else { return false }
        do {
            try manager.createDirectory(at: directory, withIntermediateDirectories: true,
                                        attributes: [.posixPermissions: 0o700])
            try data.write(to: url, options: [.atomic])
            try? manager.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
            return true
        } catch {
            return false
        }
    }

    /// Forgets this host's saved layout. A missing file is already the desired
    /// state; every other error is returned so the caller can tell the user.
    public func delete(hostID: UUID) throws {
        do {
            try manager.removeItem(at: fileURL(hostID))
        } catch let error as NSError where error.domain == NSCocoaErrorDomain
            && error.code == NSFileNoSuchFileError {
            return
        }
    }

    /// JSON for the document-start bootstrap. `null` means there is no record
    /// yet (a first upgrade), so the page keeps its existing localStorage.
    public func bootstrapJSON(hostID: UUID) -> String {
        guard let record = record(hostID: hostID),
              let data = try? JSONSerialization.data(withJSONObject: record, options: [.sortedKeys]) else {
            return "null"
        }
        return HostLayoutSanitizer.javascriptJSON(String(decoding: data, as: UTF8.self))
    }

    public struct BootstrapBundle: Equatable {
        public let layouts: [UUID: String]
        public let states: [UUID: FileState]

        public init(layouts: [UUID: String], states: [UUID: FileState]) {
            self.layouts = layouts
            self.states = states
        }
    }

    /// Reads each unique host's layout file once to collect both its file state
    /// and sanitized bootstrap JSON for the document-start script.
    public func bootstrapBundle(hostIDs: [UUID]) -> BootstrapBundle {
        var layouts: [UUID: String] = [:]
        var states: [UUID: FileState] = [:]
        for id in hostIDs where states[id] == nil {
            let (state, doc) = read(id)
            states[id] = state
            if state == .current, let doc,
               let clean = HostLayoutSanitizer.snapshot(doc, hostID: id.uuidString.lowercased(), lenient: true),
               let data = try? JSONSerialization.data(withJSONObject: clean, options: [.sortedKeys]) {
                layouts[id] = HostLayoutSanitizer.javascriptJSON(String(decoding: data, as: UTF8.self))
            }
        }
        return BootstrapBundle(layouts: layouts, states: states)
    }

    /// The bootstrap JSON of every listed host that has a record. The single window
    /// shows all saved hosts, so the page gets each one's mirror at once.
    public func bootstrapJSONs(hostIDs: [UUID]) -> [UUID: String] {
        bootstrapBundle(hostIDs: hostIDs).layouts
    }
}

/// The layout bridge (and the shell's other page messages) accepts only the
/// top-level page loomd serves through this window's tunnel. An iframe, a
/// different host or a different port never reaches the native store.
public enum LayoutBridgePolicy {
    public static func accepts(isMainFrame: Bool, scheme: String?, host: String?, originPort: Int?, localPort: Int) -> Bool {
        isMainFrame && scheme == "http" && host == "127.0.0.1" && originPort == localPort
    }
}

/// Builds the main-frame-only script that carries the stable host identity, every
/// saved host's latest layout, and what the shell already knows of the hosts and
/// their links into the page before any page script runs. `hostID` is the host
/// that serves the page (the local one); the other hosts' layouts are applied to
/// their own host-scoped records.
public enum HostLayoutBootstrap {
    public static func script(hostID: UUID, hostLayouts: [UUID: String], hostsJSON: String, linksJSON: String,
                              titlebarHeight: Int, titlebarLeftInset: Int,
                              build: Int = 0, caps: [String] = ShellCapability.all,
                              layoutState: HostLayoutStore.FileState = .current, pageStateJSON: String = "null",
                              layoutStates: [UUID: HostLayoutStore.FileState] = [:]) -> String {
        let id = hostID.uuidString.lowercased()
        let layouts = hostLayouts
            .map { (key: $0.key.uuidString.lowercased(), json: $0.value) }
            .filter { !$0.json.isEmpty && $0.json != "null" }
            .sorted { $0.key < $1.key }
            .map { "'\($0.key)':\($0.json)" }
            .joined(separator: ",")
        let statuses = layoutStates.compactMap { host, state -> String? in
            let status: String
            switch state {
            case .newer: status = "newer"
            case .unreadable: status = "unreadable"
            case .current, .absent: return nil
            }
            return "'\(host.uuidString.lowercased())':'\(status)'"
        }.sorted().joined(separator: ",")
        let hosts = hostsJSON.isEmpty ? "[]" : hostsJSON
        let links = linksJSON.isEmpty ? "{}" : linksJSON
        let pageState = pageStateJSON.isEmpty ? "null" : pageStateJSON
        let capabilityList = "[" + caps.map { "\"\($0)\"" }.joined(separator: ",") + "]"
        return "/* loom-host-layout-bootstrap */"
            + "document.documentElement.classList.add('loom-mac');"
            + "window.loomNative={platform:'mac',hostID:'\(id)',"
            + "titlebarHeight:\(max(0, titlebarHeight)),titlebarLeftInset:\(max(0, titlebarLeftInset)),"
            + "hostLayouts:{\(layouts)},hosts:\(hosts),links:\(links),"
            + (layoutState == .newer ? "hostLayoutStatus:'newer'," : "")
            + (layoutState == .unreadable ? "hostLayoutStatus:'unreadable'," : "")
            + "hostLayoutStatuses:{\(statuses)},"
            + "pageState:\(pageState)};"
            // The page reads this object before it can post a native
            // operation; `installKeys` keeps it when it replaces window.loom.
            + "window.loom=window.loom||{};"
            + "window.loom.shell=Object.freeze({build:\(max(0, build)),caps:\(capabilityList)});"
    }
}

/// Structural whitelist shared by load and save. Top-level fields are the page
/// UI keys; context objects are copied except for explicitly sensitive keys so
/// feature branches can add fields such as `editor` without a second format.
public enum HostLayoutSanitizer {
    static let uiKeys: Set<String> = [
        "ctx", "contexts", "sizes", "codeHidden", "codeFocused", "codeFocusRestore", "sidebarHidden", "selected", "moreOpen",
        "moreTouched", "collapsed", "follow", "browser", "wsCollapsed", "editorState", "editorTabs",
    ]
    static let sensitiveKeys: Set<String> = [
        "token", "cookie", "cookies", "authorization", "password", "passwd", "secret",
        "credential", "credentials", "transcript", "transcripts", "output", "buffer",
        "scrollback", "apikey", "api_key", "accesstoken", "refreshtoken", "access_token",
        "refresh_token", "id_token", "sessiontoken", "session_token",
    ]
    static let workspaceID = try! NSRegularExpression(pattern: "^[A-Za-z0-9_-]{1,200}$")
    static let maxDepth = 24
    static let maxArray = 10_000
    static let maxString = 8_192

    /// `lenient` (a stored file): an unusable workspace record is skipped.
    /// A page save stays strict: anything unusable rejects it.
    public static func snapshot(_ raw: [String: Any], hostID: String, lenient: Bool = false) -> [String: Any]? {
        guard int(raw["version"]) == HostLayoutStore.version,
              let got = raw["hostID"] as? String,
              got.lowercased() == hostID.lowercased(),
              let savedAt = int(raw["savedAt"]),
              let workspaces = raw["workspaces"] as? [String: Any],
              workspaces.count <= HostLayoutStore.maxWorkspaces else { return nil }
        guard let cleanWorkspaces = records(workspaces, lenient: lenient) else { return nil }
        var out: [String: Any] = [
            "version": HostLayoutStore.version,
            "hostID": hostID,
            "savedAt": max(0, savedAt),
            "workspaces": cleanWorkspaces,
        ]
        if let last = raw["lastWs"] as? String, !last.isEmpty, last.count <= 200 { out["lastWs"] = last }
        guard jsonBytes(out) <= HostLayoutStore.maxBytes else { return nil }
        return out
    }

    /// A page save that carries only some workspaces' records (`merge`), folded
    /// into the stored snapshot `base` (already clean, or nil before the first
    /// save). Records in the save replace the stored ones; every other stored
    /// record, and the last workspace when the save names none, is kept. nil
    /// when the save is malformed, names another host, or the result would
    /// hold more workspaces than a snapshot may; the caller keeps `base`.
    /// The byte limit is checked where the result is encoded (`HostLayoutStore.write`).
    public static func merged(_ base: [String: Any]?, with delta: [String: Any], hostID: String) -> [String: Any]? {
        guard int(delta["version"]) == HostLayoutStore.version,
              let got = delta["hostID"] as? String,
              got.lowercased() == hostID.lowercased(),
              let savedAt = int(delta["savedAt"]),
              let incoming = delta["workspaces"] as? [String: Any],
              let changed = records(incoming) else { return nil }
        var workspaces = (base?["workspaces"] as? [String: Any]) ?? [:]
        for (key, record) in changed { workspaces[key] = record }
        guard workspaces.count <= HostLayoutStore.maxWorkspaces else { return nil }
        var out: [String: Any] = [
            "version": HostLayoutStore.version,
            "hostID": hostID,
            "savedAt": max(0, savedAt, int(base?["savedAt"]) ?? 0),
            "workspaces": workspaces,
        ]
        if let last = delta["lastWs"] as? String, !last.isEmpty, last.count <= 200 {
            out["lastWs"] = last
        } else if let last = base?["lastWs"] as? String {
            out["lastWs"] = last
        }
        return out
    }

    /// Each workspace id and record checked and cleaned; one bad entry rejects
    /// all, or with `lenient` is skipped.
    static func records(_ workspaces: [String: Any], lenient: Bool = false) -> [String: Any]? {
        var clean: [String: Any] = [:]
        for (key, value) in workspaces {
            let range = NSRange(key.startIndex..<key.endIndex, in: key)
            guard workspaceID.firstMatch(in: key, options: [], range: range) != nil,
                  let rec = value as? [String: Any],
                  let at = int(rec["savedAt"]),
                  let ui = rec["ui"] as? [String: Any],
                  let cleanUi = sanitizeUi(ui) else {
                if lenient { continue }
                return nil
            }
            clean[key] = ["savedAt": max(0, at), "ui": cleanUi]
        }
        return clean
    }

    static func sanitizeUi(_ raw: [String: Any]) -> [String: Any]? {
        var out: [String: Any] = [:]
        for key in uiKeys where raw[key] != nil {
            switch key {
            case "ctx":
                if let s = raw[key] as? String, s.count <= maxString { out[key] = s }
            case "editorTabs":
                // An unusable tab list is left out; the rest of the record stays.
                if let tabs = sanitizeEditorTabs(raw[key]) { out[key] = tabs }
            case "codeFocusRestore":
                if raw[key] is NSNull { out[key] = NSNull() } else if let object = raw[key] as? [String: Any], let safe = safeValue(object) { out[key] = safe }
            case "contexts":
                guard let contexts = raw[key] as? [String: Any] else { return nil }
                var clean: [String: Any] = [:]
                for (ctx, value) in contexts {
                    guard ctx.count <= maxString, let object = value as? [String: Any],
                          let safe = safeValue(object) else { return nil }
                    clean[ctx] = safe
                }
                out[key] = clean
            case "sizes":
                guard let sizes = raw[key] as? [String: Any] else { return nil }
                var clean: [String: Any] = [:]
                for k in ["sidebar", "code"] where sizes[k] != nil {
                    if let n = number(sizes[k]) { clean[k] = n }
                }
                out[key] = clean
            case "selected", "collapsed":
                guard let list = raw[key] as? [Any] else { return nil }
                let strings = list.compactMap { $0 as? String }.filter { $0.count <= maxString }
                guard strings.count == list.count, strings.count <= maxArray else { return nil }
                out[key] = strings
            case "follow":
                guard let map = raw[key] as? [String: Any] else { return nil }
                var clean: [String: Any] = [:]
                for (k, v) in map where k.count <= 200 {
                    if let b = v as? Bool { clean[k] = b }
                }
                out[key] = clean
            case "browser":
                guard let object = raw[key] as? [String: Any], let safe = safeValue(object) else { return nil }
                out[key] = safe
            case "codeHidden", "codeFocused", "sidebarHidden", "moreOpen", "moreTouched", "wsCollapsed":
                if let b = raw[key] as? Bool { out[key] = b }
            case "editorState":
                if let i = int(raw[key]) { out[key] = i }
            default:
                break
            }
        }
        if out["contexts"] == nil { out["contexts"] = [String: Any]() }
        guard jsonBytes(out) <= HostLayoutStore.maxBytes else { return nil }
        return out
    }

    /// One unusable tab (or a duplicate id, or one past 12) is skipped; nil
    /// only when the value is not a tab list at all.
    static func sanitizeEditorTabs(_ value: Any?) -> [String: Any]? {
        guard let raw = value as? [String: Any], let list = raw["tabs"] as? [Any] else { return nil }
        var tabs: [[String: Any]] = [], ids = Set<String>()
        let validText: (String, Int) -> Bool = { text, limit in
            !text.isEmpty && text.count <= limit && !text.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) })
        }
        for item in list where tabs.count < 12 {
            guard let tab = item as? [String: Any],
                  let id = tab["id"] as? String, id.range(of: "^[A-Za-z0-9_-]{1,200}$", options: .regularExpression) != nil, !ids.contains(id),
                  let title = tab["title"] as? String, validText(title, 200), !title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
                  let context = tab["context"] as? String, validText(context, maxString),
                  let roots = tab["roots"] as? [String], !roots.isEmpty, roots.count <= maxArray,
                  roots.allSatisfy({ $0.hasPrefix("/") && validText($0, maxString) }) else { continue }
            ids.insert(id)
            var seen = Set<String>()
            tabs.append(["id": id, "title": title, "context": context, "roots": roots.filter { seen.insert($0).inserted }])
        }
        let active = raw["active"] as? String
        return ["tabs": tabs, "active": active.flatMap { ids.contains($0) ? $0 : nil } ?? tabs.first?["id"] ?? NSNull(), "manual": raw["manual"] as? Bool ?? false]
    }

    static func safeValue(_ value: Any, depth: Int = 0) -> Any? {
        if depth > maxDepth { return nil }
        switch value {
        case is NSNull:
            return NSNull()
        case let n as NSNumber:
            // Keep the JSON number/bool type as-is; NSNumber also bridges to
            // Bool, so testing Bool first could turn split ratios into true.
            return n
        case let s as String:
            return s.count <= maxString ? s : nil
        case let list as [Any]:
            guard list.count <= maxArray else { return nil }
            return list.compactMap { safeValue($0, depth: depth + 1) }
        case let map as [String: Any]:
            var out: [String: Any] = [:]
            for (key, child) in map {
                if sensitiveKeys.contains(key.lowercased()) { continue }
                if let safe = safeValue(child, depth: depth + 1) { out[key] = safe }
            }
            return out
        default:
            return nil
        }
    }

    static func int(_ value: Any?) -> Int? {
        guard let value else { return nil }
        if let i = value as? Int { return i }
        if let n = value as? NSNumber { return n.intValue }
        return nil
    }

    static func number(_ value: Any?) -> NSNumber? {
        guard let value else { return nil }
        if let n = value as? NSNumber { return n }
        if let d = value as? Double { return NSNumber(value: d) }
        if let i = value as? Int { return NSNumber(value: i) }
        return nil
    }

    static func jsonBytes(_ value: Any) -> Int {
        (try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]))?.count ?? Int.max
    }

    /// JSON is embedded in a JavaScript expression, not HTML, but escaping the
    /// separators keeps it safe if a string ever contains them.
    static func javascriptJSON(_ json: String) -> String {
        json.replacingOccurrences(of: "<", with: "\\u003c")
            .replacingOccurrences(of: "\u{2028}", with: "\\u2028")
            .replacingOccurrences(of: "\u{2029}", with: "\\u2029")
    }
}
