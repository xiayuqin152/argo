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

    /// Attention counts may arrive separately and never overwrite the status.
    func update(_ id: UUID, status: MenuBarHostStatus? = nil,
                waiting: Int? = nil, error: Int? = nil) {
        state.updateHost(id, status: status, waiting: waiting, errors: error)
        refresh()
    }

    func refreshDock() {
        NSApp.dockTile.badgeLabel = state.dockBadge
    }

    private func refresh() {
        refreshDock()
        onChange?()
    }
}
