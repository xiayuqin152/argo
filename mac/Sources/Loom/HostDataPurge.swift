import AppKit
import LoomKit
import WebKit

/// Removes a removed host's WebKit data stores — the Argo browser's and the
/// main page's (BG117-01). WebKit refuses while a web view still holds a store,
/// so removals wait in `DataStorePurgeQueue` until WebKit confirms one, are
/// retried at the next launch, and a failure is logged and shown.
@MainActor
final class HostDataPurge {
    static let shared = HostDataPurge()

    private var queue = DataStorePurgeQueue()
    private var running = false
    private var again = false

    /// The host's windows are closed; its stores go now (or at the next launch).
    func remove(host id: UUID, name: String) {
        queue.add(HostDataStores.all(id))
        Task { @MainActor in
            // A closed WKWebView lets go of its store a moment after the window.
            try? await Task.sleep(nanoseconds: 500_000_000)
            await self.run(notice: name)
        }
    }

    /// At launch, before any window opens: removals a quit or a busy store left.
    func retryPending() {
        Task { @MainActor in await self.run(notice: nil) }
    }

    private func run(notice name: String?) async {
        if running { again = true; return }
        running = true
        defer { running = false }
        var failures: [String] = []
        repeat {
            again = false
            // A host that never opened its browser has no store: nothing to
            // remove, and looking one up by id would create it (DomainCleanup/Purge).
            let existing: [UUID] = await withCheckedContinuation { continuation in
                WKWebsiteDataStore.fetchAllDataStoreIdentifiers { continuation.resume(returning: $0) }
            }
            for id in queue.pending {
                guard existing.contains(id) else { queue.done(id); continue }
                do {
                    try await WKWebsiteDataStore.remove(forIdentifier: id)
                    queue.done(id)
                } catch {
                    NSLog("Argo 清除已删除主机的浏览器数据（%@）失败：%@", id.uuidString, error.localizedDescription)
                    failures.append(error.localizedDescription)
                }
            }
        } while again
        if let name, let first = failures.first {
            Notifier.post(title: "未能清除「\(name)」的浏览器数据",
                          body: "\(first)。Argo 下次启动时会再清除一次。", hostName: name, hostID: UUID())
        }
    }
}
