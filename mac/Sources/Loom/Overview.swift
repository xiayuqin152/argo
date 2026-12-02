import AppKit
import LoomKit

/// Connected-host summaries and Dock counts. MenuBarCenter alone owns the
/// status item; a host without a session is excluded from totals. Connection
/// status comes from the host session's real state, never from a single
/// "connected" boolean.
@MainActor
final class Overview {
    static let shared = Overview()
    private var state = MenuBarState()
    private var batchDepth = 0
    private var batchDirty = false
    private var batchNotify = false
    var onChange: (() -> Void)?

    private init() {}

    var snapshot: [MenuBarHost] { state.hosts }
    var total: Int { state.waiting + state.errors }

    /// Host status comes from `HostSessionCenter`, not from an open window, so
    /// a closed window does not drop a connected host from the Dock total.
    func sync(sessions: [HostSession]) {
        var next = state
        next.sync(hosts: sessions.map { session in
            MenuBarHost(id: session.hostID, name: session.displayName, isLocal: session.isLocal,
                        address: session.host.address,
                        status: HostSessionCenter.shared.status(for: session.hostID) ?? .offline,
                        notRunning: session.core.notRunning)
        }, savedOrder: HostStore.shared.hosts.map(\.id))
        guard next != state else { return }
        state = next
        refresh()
    }

    /// Coalesces multiple `update(...)` calls across hosts into at most one Dock
    /// and observer notification. Pass `notify: false` when the caller notifies
    /// the menu bar directly right afterward.
    func batch(notify: Bool = true, _ body: () -> Void) {
        batchDepth += 1
        if notify { batchNotify = true }
        body()
        batchDepth -= 1
        guard batchDepth == 0 else { return }
        let dirty = batchDirty
        let shouldNotify = batchNotify
        batchDirty = false
        batchNotify = false
        guard dirty else { return }
        if shouldNotify {
            refresh()
        } else {
            refreshDock()
        }
    }

    /// Attention counts may arrive separately and never overwrite the status.
    func update(_ id: UUID, status: MenuBarHostStatus? = nil,
                waiting: Int? = nil, error: Int? = nil) {
        var next = state
        next.updateHost(id, status: status, waiting: waiting, errors: error)
        guard next != state else { return }
        state = next
        if batchDepth > 0 {
            batchDirty = true
        } else {
            refresh()
        }
    }

    func refreshDock() {
        let badge = state.dockBadge
        if NSApp.dockTile.badgeLabel != badge {
            NSApp.dockTile.badgeLabel = badge
        }
    }

    private func refresh() {
        refreshDock()
        onChange?()
    }
}
