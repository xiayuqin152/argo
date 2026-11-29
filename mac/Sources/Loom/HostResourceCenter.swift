import Foundation
import LoomKit

/// Aggregates `/api/host/resources` from every open host tunnel so each
/// page's status bar can show all connected dev machines in the user's saved
/// host order (docs/api.md v1.26 item 6). The same coalesced request also
/// takes one read-only local Mac sample; one shared sampler means N windows
/// never multiply Mach work on this machine.
///
/// The page owns the cadence: it asks only while visible (30 s, paused when
/// hidden). This center does not poll on its own; it fans one request out
/// over the tunnels that are already open, coalesces requests that arrive
/// together, and pushes the ordered rows plus the local sample back to every
/// page.
@MainActor
final class HostResourceCenter {
    static let shared = HostResourceCenter()

    /// Windows are owned by AppDelegate; this table only observes them.
    private let windows = NSHashTable<LoomWindowController>.weakObjects()
    private var snapshots: [UUID: HostResourceSnapshot] = [:]
    /// One shared local sampler: windows never sample the same Mac themselves.
    private let localResources = LocalResourceSampler()
    private var localSnapshot: LocalResourceSnapshot?
    private var refreshing = false
    private var lastRefresh = Date.distantPast
    /// Bumped when the last window closes or the app terminates. A remote
    /// fan-out from an older generation must never write its result into the
    /// cache read by a newly opened window.
    private var generation = 0
    /// Generation whose CPU priming read is already scheduled.
    private var primedGeneration: Int?

    /// Two pages can tick within the same second; reuse a result this fresh
    /// instead of reading every host twice.
    private static let minimumInterval: TimeInterval = 2
    /// Long enough for the CPU tick counters to move measurably, short enough
    /// that the bar fills in at once. The cache must not answer the primed read.
    private static let primeDelay: UInt64 = 500_000_000
    private static let primeDelayAge: TimeInterval = 0.25

    private init() {}

    func register(_ window: LoomWindowController) {
        windows.add(window)
    }

    /// A window closed. Drop it and refresh the other pages from the cached
    /// readings at once. The host's own reading stays: its session keeps the
    /// connection after the window closes. No new host reads are made.
    func unregister(_ window: LoomWindowController) {
        windows.remove(window)
        if windows.allObjects.isEmpty {
            // Last visible client is gone. Bump the generation so an in-flight
            // remote read cannot repopulate this cache for a later window;
            // drop the CPU baseline so a later sample never averages across
            // the unobserved period.
            generation += 1
            refreshing = false
            snapshots.removeAll()
            lastRefresh = .distantPast
            localResources.reset()
            localSnapshot = nil
        } else {
            for other in windows.allObjects { push(to: other) }
        }
    }

    /// App termination: no window will ask again. Invalidate any in-flight
    /// remote read, drop cached rows and the local interval baseline; no timer
    /// or background read is left.
    func stop() {
        generation += 1
        snapshots.removeAll()
        localSnapshot = nil
        localResources.reset()
        lastRefresh = .distantPast
        refreshing = false
    }

    /// A page asked for fresh numbers (its visible-only timer, or its first
    /// load). Pages that are hidden never call this.
    func request(from window: LoomWindowController) {
        // The local sample is independent of every dev-machine tunnel: take
        // it and push it before any remote await, so a 3 s (or stalled) remote
        // read never delays the Mac's own CPU/memory row. The shared sampler
        // still coalesces bursts from multiple windows.
        localSnapshot = localResources.sample()
        push(to: window)
        primeLocalCPU()
        if refreshing { return } // the in-flight remote refresh pushes to everyone
        let connected = connectedIDs()
        let missing = connected.contains { snapshots[$0] == nil }
        if !snapshots.isEmpty, !missing, Date().timeIntervalSince(lastRefresh) < Self.minimumInterval {
            return // the cached remote rows were just pushed with the local sample
        }
        // Sampling follows the application-owned host sessions, not windows:
        // closing a window must not stop a host's resource reads while the
        // session is still connected.
        let jobs = HostSessionCenter.shared.remoteSessions.compactMap { session -> (UUID, Int, String)? in
            guard let request = session.resourceRequest else { return nil }
            return (session.hostID, request.port, request.token)
        }
        let gen = generation
        refreshing = true
        Task { @MainActor in
            var found: [UUID: HostResourceSnapshot] = [:]
            await withTaskGroup(of: (UUID, HostResourceSnapshot?).self) { group in
                for job in jobs {
                    group.addTask {
                        (job.0, await HostResourceSnapshot.fetch(port: job.1, token: job.2))
                    }
                }
                for await (id, snapshot) in group {
                    if let snapshot { found[id] = snapshot }
                }
            }
            // The last window may have closed and a new one opened while this
            // fan-out was awaiting; that newer generation owns the cache now.
            guard gen == self.generation else { return }
            self.snapshots = found
            self.lastRefresh = Date()
            self.refreshing = false
            for window in self.windows.allObjects { self.push(to: window) }
        }
    }

    /// CPU is an interval measure: the first read, or the first one after the
    /// page was hidden for a while, has no baseline and would leave the bar at
    /// 「CPU —」 until the next 30 s tick. Take one more read half a second
    /// later (an async sleep, not a timer) and push it. Only a request that
    /// found the baseline missing primes; the primed read never schedules more.
    private func primeLocalCPU() {
        guard localResources.needsCPUPrime, primedGeneration != generation else { return }
        let gen = generation
        primedGeneration = gen
        Task { @MainActor in
            try? await Task.sleep(nanoseconds: Self.primeDelay)
            if self.primedGeneration == gen { self.primedGeneration = nil }
            guard gen == self.generation, !self.windows.allObjects.isEmpty else { return }
            self.localSnapshot = self.localResources.sample(maxAge: Self.primeDelayAge)
            for window in self.windows.allObjects { self.push(to: window) }
        }
    }

    /// Hosts whose session currently has a live tunnel token. Saved hosts
    /// without a session are not connected and stay out of the bar.
    private func connectedIDs() -> Set<UUID> {
        Set(HostSessionCenter.shared.remoteSessions.compactMap {
            $0.resourceRequest != nil ? $0.hostID : nil
        })
    }

    /// Local runtimes that are online now.
    private func localOnlineIDs() -> Set<UUID> {
        Set(HostSessionCenter.shared.all.compactMap { $0.isLocal && $0.metricsRequest != nil ? $0.hostID : nil })
    }

    /// Rows follow HostStore.shared.hosts, the order the user saved them in.
    /// Failed reads stay in the list with
    /// no resources, so the page can say 「状态未知」 for that host.
    private func push(to window: LoomWindowController) {
        let entries = HostResourcesPayload.entries(
            // The local host is listed (U165: the monitor can switch to the
            // Mac) but carries no server-style snapshot; its bar numbers are
            // the native local sample below.
            hosts: HostStore.shared.hosts,
            connected: connectedIDs().union(localOnlineIDs()),
            snapshots: snapshots,
            current: window.hostID)
        window.pushHostResources(entries, local: localSnapshot)
    }
}
