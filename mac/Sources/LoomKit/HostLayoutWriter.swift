import Dispatch
import Foundation

/// Writes the page's layout saves to the host's snapshot file off the main
/// thread. The page saves on every sidebar click and every sash drag; the
/// shell used to validate, JSON-encode and atomically write the whole snapshot
/// on the main thread for each one.
///
/// `save` only queues the page's snapshot and returns. One drain at a time reads
/// the stored snapshot, folds the queued saves into it in the order they were
/// received (a `merge` save replaces just the workspaces it carries, a plain one
/// replaces the whole snapshot), and writes the result once, so a backlog costs
/// one write, not one per save.
///
/// `barrier` is the native end of the page's `layoutFlush`: its completion runs
/// after every save queued before it is on disk, so window close and quit still
/// wait for exactly the saves the page sent. A save the sanitizer rejects, or a
/// write that fails, leaves the previous file untouched and makes the next
/// barrier report false until the affected workspaces are written, or a
/// complete replacement for that host succeeds.
public final class HostLayoutWriter: @unchecked Sendable {
    /// One process-wide queue: the read-modify-write of a host's file is atomic
    /// across writers.
    public static let queue = DispatchQueue(label: "loom.layout.writer", qos: .userInitiated)

    private struct Payload: @unchecked Sendable { let value: [String: Any] }

    private enum Item {
        case save(host: UUID, payload: Payload, merge: Bool)
        case pageState(host: UUID, key: String, value: String?, at: Int64)
        case forget(host: UUID)
        case barrier((Bool) -> Void)
    }

    private let store: HostLayoutStore
    private let pageStates: HostPageStateStore?
    private let onPageStateFailure: () -> Void
    private let queue: DispatchQueue
    private let callbackQueue: DispatchQueue
    private let onFailure: () -> Void

    private let lock = NSLock()
    private var pending: [Item] = []
    private var draining = false

    // Confined to `queue`.
    private enum FailedSave: Hashable { case workspace(String), replacement }
    private struct Draft {
        var savedAt: Int
        var lastWs: String?
        var workspaces: [String: Any]
        var validatedStat: RegularFileStat?

        init(_ record: [String: Any]?) {
            self.savedAt = max(0, HostLayoutSanitizer.int(record?["savedAt"]) ?? 0)
            self.lastWs = record?["lastWs"] as? String
            self.workspaces = (record?["workspaces"] as? [String: Any]) ?? [:]
            self.validatedStat = nil
        }

        mutating func apply(savedAt: Int, lastWs: String?, changed: [String: Any]) {
            for (key, record) in changed { workspaces[key] = record }
            self.savedAt = max(self.savedAt, max(0, savedAt))
            if let lastWs, !lastWs.isEmpty, lastWs.count <= 200 {
                self.lastWs = lastWs
            }
        }

        func snapshot(hostID: UUID) -> [String: Any] {
            var out: [String: Any] = [
                "version": HostLayoutStore.version,
                "hostID": hostID.uuidString.lowercased(),
                "savedAt": savedAt,
                "workspaces": workspaces,
            ]
            if let lastWs { out["lastWs"] = lastWs }
            return out
        }
    }
    private struct CachedSnapshot {
        var draft: Draft
        var stat: RegularFileStat
    }

    private var failures: [UUID: Set<FailedSave>] = [:]
    private var work: [UUID: Draft] = [:]
    private var cached: [UUID: CachedSnapshot] = [:]
    /// Writes to disk so far (tests read it to see that a backlog is one write).
    private(set) var writes = 0
    /// Validated snapshot cache hits so far (tests read it to see disk reads skipped).
    private(set) var cacheHits = 0

    /// `onFailure` and every barrier completion run on `callbackQueue` (the main queue in the app).
    /// Page-state writes (`savePageState`) go through the same queue, so a
    /// barrier also waits for them; their failures go to `onPageStateFailure`
    /// and do not change a barrier's layout result.
    public init(store: HostLayoutStore, pageStates: HostPageStateStore? = nil, queue: DispatchQueue = HostLayoutWriter.queue,
                callbackQueue: DispatchQueue = .main, onFailure: @escaping () -> Void,
                onPageStateFailure: @escaping () -> Void = {}) {
        self.store = store
        self.pageStates = pageStates
        self.onPageStateFailure = onPageStateFailure
        self.queue = queue
        self.callbackQueue = callbackQueue
        self.onFailure = onFailure
    }

    /// Queues one page save; never touches the disk on the calling thread.
    public func save(hostID: UUID, snapshot: [String: Any], merge: Bool) {
        enqueue(.save(host: hostID, payload: Payload(value: snapshot), merge: merge))
    }

    /// Queues one page user-state write (value nil = removal).
    public func savePageState(hostID: UUID, key: String, value: String?, at: Int64) {
        enqueue(.pageState(host: hostID, key: key, value: value, at: at))
    }

    /// `completion(ok)` runs once every save queued before this call has been
    /// applied and written; `ok` is false while an earlier save remains failed.
    public func barrier(_ completion: @escaping (Bool) -> Void) {
        enqueue(.barrier(completion))
    }

    /// Retires queued layout and page-state writes for `hostID` and schedules
    /// clearing its in-memory draft, cache and failure state on `queue` so a
    /// deleted host never leaves `barrier` reporting failure.
    public func forget(hostID: UUID) {
        lock.lock()
        pending.removeAll { item in
            switch item {
            case .save(let host, _, _), .pageState(let host, _, _, _), .forget(let host):
                return host == hostID
            case .barrier:
                return false
            }
        }
        pending.insert(.forget(host: hostID), at: 0)
        let start = !draining
        draining = true
        lock.unlock()
        if start { queue.async { self.drain() } }
    }

    /// Retires queued writes for `hostID`, clears its draft, cache and failure
    /// state on `queue`, and removes its layout and page-state files on `queue`
    /// after any in-flight batch completes so deleted files cannot resurrect.
    public func delete(hostID: UUID) throws {
        forget(hostID: hostID)
        try queue.sync {
            var firstError: Error?
            do {
                try store.delete(hostID: hostID)
            } catch {
                firstError = error
            }
            if let pageStates {
                do {
                    try pageStates.delete(hostID: hostID)
                } catch {
                    if firstError == nil { firstError = error }
                }
            }
            if let firstError { throw firstError }
        }
    }

    /// Serializes `HostLayoutStore.delete(hostID:)` onto the process-wide
    /// layout writer queue so host deletion cannot race an in-flight drain.
    public static func delete(hostID: UUID, from store: HostLayoutStore, queue: DispatchQueue = HostLayoutWriter.queue) throws {
        try queue.sync {
            try store.delete(hostID: hostID)
        }
    }

    /// Serializes `HostPageStateStore.delete(hostID:)` onto the process-wide
    /// layout writer queue so host deletion cannot race an in-flight drain.
    public static func deletePageState(hostID: UUID, from store: HostPageStateStore, queue: DispatchQueue = HostLayoutWriter.queue) throws {
        try queue.sync {
            try store.delete(hostID: hostID)
        }
    }

    private func enqueue(_ item: Item) {
        lock.lock()
        pending.append(item)
        let start = !draining
        draining = true
        lock.unlock()
        if start { queue.async { self.drain() } }
    }

    private func drain() {
        while true {
            lock.lock()
            let items = pending
            pending = []
            if items.isEmpty {
                draining = false
                lock.unlock()
                return
            }
            lock.unlock()
            run(items)
        }
    }

    private func fileStat(for host: UUID) -> RegularFileStat? {
        RegularFileStat.read(path: store.fileURL(host).path)
    }

    private static func fits(_ workspaces: [String: Any], adding changed: [String: Any]) -> Bool {
        var total = workspaces.count
        if total + changed.count <= HostLayoutStore.maxWorkspaces { return true }
        for key in changed.keys where workspaces[key] == nil {
            total += 1
            if total > HostLayoutStore.maxWorkspaces { return false }
        }
        return total <= HostLayoutStore.maxWorkspaces
    }

    private func run(_ items: [Item]) {
        var dirty = Set<UUID>()
        var dirtyWorkspaces: [UUID: Set<FailedSave>] = [:]
        var pageWrites: [UUID: [(key: String, value: String?, at: Int64)]] = [:]
        func failed(_ host: UUID, _ saves: Set<FailedSave>) {
            failures[host, default: []].formUnion(saves)
            callbackQueue.async { self.onFailure() }
        }
        func cleared(_ host: UUID, _ saves: Set<FailedSave>) {
            failures[host]?.subtract(saves)
            if failures[host]?.isEmpty == true { failures[host] = nil }
        }
        func flush() {
            for (host, writes) in pageWrites where !(pageStates?.apply(hostID: host, writes: writes) ?? false) {
                callbackQueue.async { self.onPageStateFailure() }
            }
            pageWrites.removeAll()
            for host in dirty {
                guard var draft = work.removeValue(forKey: host) else { continue }
                let merged = draft.snapshot(hostID: host)
                if store.write(merged, hostID: host, validatedStat: draft.validatedStat) {
                    writes += 1
                    cleared(host, dirtyWorkspaces[host] ?? [])
                    draft.validatedStat = nil
                    if let stat = fileStat(for: host) {
                        cached[host] = CachedSnapshot(draft: draft, stat: stat)
                    } else {
                        cached[host] = nil
                    }
                } else {
                    cached[host] = nil
                    let affected = dirtyWorkspaces[host] ?? []
                    failed(host, affected.isEmpty ? [.replacement] : affected)
                }
            }
            dirty.removeAll()
            dirtyWorkspaces.removeAll()
        }
        for item in items {
            switch item {
            case .pageState(let host, let key, let value, let at):
                pageWrites[host, default: []].append((key, value, at))
            case .forget(let host):
                work[host] = nil
                dirty.remove(host)
                dirtyWorkspaces[host] = nil
                pageWrites[host] = nil
                cached[host] = nil
                failures[host] = nil
                pageStates?.forgetCache(hostID: host)
            case .barrier(let completion):
                flush()
                let ok = failures.isEmpty
                callbackQueue.async { completion(ok) }
            case .save(let host, let payload, let merge):
                if merge {
                    let keys = (payload.value["workspaces"] as? [String: Any]).map { Set($0.keys.map { FailedSave.workspace($0) }) } ?? []
                    let affected: Set<FailedSave> = keys.isEmpty ? [.replacement] : keys
                    let hostID = host.uuidString.lowercased()
                    guard HostLayoutSanitizer.int(payload.value["version"]) == HostLayoutStore.version,
                          let got = payload.value["hostID"] as? String,
                          got.lowercased() == hostID,
                          let savedAt = HostLayoutSanitizer.int(payload.value["savedAt"]),
                          let incoming = payload.value["workspaces"] as? [String: Any],
                          let changed = HostLayoutSanitizer.records(incoming) else {
                        // Persist earlier valid queued changes before reporting
                        // this later invalid save; neither may hide the other.
                        flush()
                        failed(host, affected)
                        continue
                    }
                    let lastWs = payload.value["lastWs"] as? String
                    var draft: Draft
                    if work[host] != nil {
                        guard Self.fits(work[host]!.workspaces, adding: changed) else {
                            flush()
                            failed(host, affected)
                            continue
                        }
                        draft = work.removeValue(forKey: host)!
                    } else if let stat = cached[host]?.stat, let currentStat = fileStat(for: host), stat == currentStat {
                        cacheHits += 1
                        guard Self.fits(cached[host]!.draft.workspaces, adding: changed) else {
                            flush()
                            failed(host, affected)
                            continue
                        }
                        draft = cached.removeValue(forKey: host)!.draft
                        draft.validatedStat = currentStat
                    } else {
                        cached[host] = nil
                        let loaded = Draft(store.record(hostID: host))
                        guard Self.fits(loaded.workspaces, adding: changed) else {
                            flush()
                            failed(host, affected)
                            continue
                        }
                        draft = loaded
                    }
                    draft.apply(savedAt: savedAt, lastWs: lastWs, changed: changed)
                    work[host] = draft
                    dirty.insert(host)
                    dirtyWorkspaces[host, default: []].formUnion(keys)
                } else {
                    // Persist preceding merges before a replacement that might
                    // be rejected, so an invalid later save cannot discard them.
                    flush()
                    work[host] = nil
                    cached[host] = nil
                    if store.save(hostID: host, snapshot: payload.value) {
                        writes += 1
                        failures[host] = nil
                    } else {
                        failed(host, [.replacement])
                    }
                }
            }
        }
        flush()
        work.removeAll()
    }
}
