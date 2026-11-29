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
/// Not thread-safe: every call runs on the owner's serial queue.
public final class SpliceRegistry {
    private struct Entry {
        var suspect = false
        var movedSinceSuspect = false
        let close: () -> Void
    }

    private var entries: [ObjectIdentifier: Entry] = [:]
    /// True between the first drop of a control outage and the hello that
    /// settles it. Later failures of the same reconnect cycle call
    /// `markSuspect` again; they must not capture streams opened after the
    /// first drop or reset the traffic evidence.
    private var suspecting = false

    public init() {}

    public var count: Int { entries.count }

    public func add(_ object: AnyObject, close: @escaping () -> Void) {
        entries[ObjectIdentifier(object)] = Entry(close: close)
    }

    public func remove(_ object: AnyObject) {
        entries.removeValue(forKey: ObjectIdentifier(object))
    }

    /// The control stream dropped: every stream that exists now may have gone
    /// through the path that just failed. A later `add` is not suspect, and a
    /// repeated call before the hello changes nothing (the failed reconnect
    /// attempts must not capture streams opened in between).
    public func markSuspect() {
        guard !suspecting else { return }
        suspecting = true
        for key in Array(entries.keys) {
            entries[key]?.suspect = true
            entries[key]?.movedSinceSuspect = false
        }
    }

    /// A suspect stream carried bytes after the drop, in either direction.
    /// Non-suspect streams ignore this.
    public func noteActivity(_ object: AnyObject) {
        let key = ObjectIdentifier(object)
        guard var entry = entries[key], entry.suspect else { return }
        entry.movedSinceSuspect = true
        entries[key] = entry
    }

    /// Closes the suspect streams that have been silent since the drop and
    /// keeps the ones that moved data. Returns how many were closed.
    @discardableResult
    public func closeSuspect() -> Int {
        defer { suspecting = false }
        let suspect = entries.filter { $0.value.suspect }
        guard !suspect.isEmpty else { return 0 }
        var closed = 0
        for (key, entry) in suspect {
            if entry.movedSinceSuspect {
                entries[key]?.suspect = false
                entries[key]?.movedSinceSuspect = false
            } else {
                entries.removeValue(forKey: key)
                entry.close()
                closed += 1
            }
        }
        return closed
    }

    /// Closes everything: the tunnel is stopping or the local transport that
    /// carried these streams is gone.
    public func closeAll() {
        suspecting = false
        let all = entries.values
        entries = [:]
        for entry in all { entry.close() }
    }
}
