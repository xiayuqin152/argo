import Foundation

/// Records every spliced local↔gateway stream so a control rebuild can close
/// the streams that belonged to the path that failed.
///
/// `dropControl` marks every stream that exists at that moment as suspect.
/// Streams opened afterwards are not suspect, because they went out over the
/// path that the new control is using now. A suspect stream is still closed
/// only when it moved no bytes since the drop: traffic in either direction —
/// a download receiving, an upload sending — is evidence that the path
/// carries data, and aborting a healthy transfer is not an acceptable cost.
///
/// Thread-safe: all mutable state is guarded by `lock`, and `close()` callbacks
/// are always invoked after unlocking.
public final class SpliceRegistry: @unchecked Sendable {
    private struct Entry {
        var suspect = false
        var movedSinceSuspect = false
        let close: () -> Void
    }

    private let lock = NSLock()
    private var entries: [ObjectIdentifier: Entry] = [:]
    /// True between the first drop of a control outage and the hello that
    /// settles it. Later failures of the same reconnect cycle call
    /// `markSuspect` again; they must not capture streams opened after the
    /// first drop or reset the traffic evidence.
    private var suspecting = false
    /// Monotonically increasing outage counter; 0 while `!suspecting`.
    private var generationCounter: UInt64 = 0
    private var suspectGeneration: UInt64 = 0

    public init() {}

    public var count: Int {
        lock.lock()
        let n = entries.count
        lock.unlock()
        return n
    }

    /// Non-zero monotonically increasing generation while an outage is active,
    /// or `0` in steady state when no streams are suspect.
    public var activeSuspectGeneration: UInt64 {
        lock.lock()
        let gen = suspectGeneration
        lock.unlock()
        return gen
    }

    public func add(_ object: AnyObject, close: @escaping () -> Void) {
        let key = ObjectIdentifier(object)
        lock.lock()
        entries[key] = Entry(close: close)
        lock.unlock()
    }

    public func remove(_ object: AnyObject) {
        let key = ObjectIdentifier(object)
        lock.lock()
        entries.removeValue(forKey: key)
        lock.unlock()
    }

    /// The control stream dropped: every stream that exists now may have gone
    /// through the path that just failed. A later `add` is not suspect, and a
    /// repeated call before the hello changes nothing (the failed reconnect
    /// attempts must not capture streams opened in between).
    public func markSuspect() {
        lock.lock()
        defer { lock.unlock() }
        guard !suspecting else { return }
        suspecting = true
        generationCounter &+= 1
        if generationCounter == 0 { generationCounter = 1 }
        suspectGeneration = generationCounter
        var idx = entries.startIndex
        while idx != entries.endIndex {
            entries.values[idx].suspect = true
            entries.values[idx].movedSinceSuspect = false
            entries.formIndex(after: &idx)
        }
    }

    /// A suspect stream carried bytes after the drop, in either direction.
    /// Non-suspect streams and already-evidenced streams return immediately.
    public func noteActivity(_ object: AnyObject) {
        lock.lock()
        guard suspecting else {
            lock.unlock()
            return
        }
        let key = ObjectIdentifier(object)
        if let idx = entries.index(forKey: key),
           entries.values[idx].suspect,
           !entries.values[idx].movedSinceSuspect {
            entries.values[idx].movedSinceSuspect = true
        }
        lock.unlock()
    }

    /// Closes the suspect streams that have been silent since the drop and
    /// keeps the ones that moved data. Returns how many were closed.
    @discardableResult
    public func closeSuspect() -> Int {
        lock.lock()
        suspecting = false
        suspectGeneration = 0
        var toRemove: [ObjectIdentifier] = []
        var toClose: [() -> Void] = []
        var idx = entries.startIndex
        while idx != entries.endIndex {
            if entries.values[idx].suspect {
                if entries.values[idx].movedSinceSuspect {
                    entries.values[idx].suspect = false
                    entries.values[idx].movedSinceSuspect = false
                } else {
                    toRemove.append(entries[idx].key)
                    toClose.append(entries.values[idx].close)
                }
            }
            entries.formIndex(after: &idx)
        }
        for key in toRemove {
            entries.removeValue(forKey: key)
        }
        lock.unlock()
        for close in toClose { close() }
        return toClose.count
    }

    /// Closes everything: the tunnel is stopping or the local transport that
    /// carried these streams is gone.
    public func closeAll() {
        lock.lock()
        suspecting = false
        suspectGeneration = 0
        let all = Array(entries.values)
        entries.removeAll(keepingCapacity: false)
        lock.unlock()
        for entry in all { entry.close() }
    }
}
