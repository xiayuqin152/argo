import Foundation

/// The WebKit data stores of one host (BG117). The Argo browser's store keeps
/// the host id it always had; the main Argo page gets a store of its own,
/// derived from the host id, instead of the shared `.default()` store: cookies
/// are not port-scoped, so a shared store sent host A's `loom_<port>` session
/// cookie to host B's loomd (BG117-02). Both go when the host is removed
/// (BG117-01).
public enum HostDataStores {
    public static func browser(_ host: UUID) -> UUID { host }

    /// A fixed bit flip of the host id: stable across launches, different from
    /// the browser store and from every other host's.
    public static func page(_ host: UUID) -> UUID {
        var bytes = host.uuid
        withUnsafeMutableBytes(of: &bytes) { raw in
            for i in raw.indices { raw[i] ^= 0x5A }
        }
        return UUID(uuid: bytes)
    }

    public static func all(_ host: UUID) -> [UUID] { [browser(host), page(host)] }
}

/// Data stores still to be removed. WebKit refuses to remove a store a web view
/// still uses, and Argo can quit in between, so a removal is kept here until
/// WebKit confirms it and retried at the next launch (BG117-01).
public struct DataStorePurgeQueue {
    public static let key = "loom.dataStores.pendingRemoval"
    private let defaults: UserDefaults
    public private(set) var pending: [UUID]

    public init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        pending = (defaults.stringArray(forKey: Self.key) ?? []).compactMap(UUID.init(uuidString:))
    }

    public mutating func add(_ ids: [UUID]) {
        for id in ids where !pending.contains(id) { pending.append(id) }
        save()
    }

    /// WebKit confirmed the removal (or the store never existed).
    public mutating func done(_ id: UUID) {
        pending.removeAll { $0 == id }
        save()
    }

    private func save() {
        if pending.isEmpty { defaults.removeObject(forKey: Self.key) } else { defaults.set(pending.map(\.uuidString), forKey: Self.key) }
    }
}
