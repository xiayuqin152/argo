import Foundation
import LoomKit

/// One event subscription per connected development host, independent of the
/// page's selected workspace and WebKit's background-tab timer throttling.
@MainActor
final class AttentionHost {
    let id: UUID
    let name: String
    let client: AttentionClient
    private(set) var snapshot: AttentionSnapshot?
    private(set) var online = false
    private(set) var status = "正在连接"
    var onChange: (() -> Void)?
    /// Each applied snapshot goes to AttentionCenter, which owns the
    /// notification state machine per host (N-1). Rebuilding this host
    /// monitor does not reset it. The flag is AttentionRefreshPlan's `fresh`.
    var onSnapshot: ((AttentionSnapshot, Bool) -> Void)?

    private var stream: Task<Void, Never>?
    private var refresh: Task<Void, Never>?
    private var snapshotRefresh: Task<Void, Never>?
    private var socket: URLSessionWebSocketTask?
    private var ping: Timer?
    private var dirty = false
    private var generation = 0
    private let recovery: HostStreamRecovery
    let supported: Bool
    private var stopped = false
    private var linkAvailable = true
    /// Ticket order and refresh coalescing of this stream's reloads (O1).
    private var plan = AttentionRefreshPlan()

    init(host: LoomHost, port: Int, token: String, supported: Bool, recovery: HostStreamRecovery) {
        id = host.id; name = host.displayName
        self.supported = supported
        self.recovery = recovery
        client = AttentionClient(port: port, token: token)
        recovery.onExternalRestart = { [weak self] in
            Task { @MainActor in self?.restartAfterExternalEvent() }
        }
        recovery.needsRound = { [weak self] in
            guard let self else { return false }
            return !self.stopped && self.linkAvailable && self.stream == nil
        }
    }

    /// Wake, network recovery or a new control hello started a new round for
    /// this stream. Reconnect now unless it is already listening or the tunnel
    /// link is still down; a healthy stream must not be disturbed, and an
    /// outage must not spend this stream's budget.
    private func restartAfterExternalEvent() {
        guard !stopped else { return }
        guard linkAvailable, supported, stream == nil, !recovery.isExhausted else { return }
        status = "正在连接"
        onChange?()
        start()
    }

    /// The tunnel link changed. While it is down no external event may start
    /// this stream (its attempts would fail before the network is back).
    func link(_ live: Bool) {
        guard !stopped else { return }
        linkAvailable = live
        if live { start() } else { pause() }
    }

    func start() {
        guard !stopped else { return }
        guard supported else { status = "Argo 尚未支持通知回复，请升级远程组件"; onChange?(); return }
        guard linkAvailable, stream == nil else { return }
        guard !recovery.isExhausted else { return }
        recovery.pause()
        generation += 1
        plan = AttentionRefreshPlan()
        let gen = generation
        stream = Task { [weak self] in await self?.listen(gen) }
    }

    func pause() {
        generation += 1
        recovery.pause()
        stream?.cancel(); stream = nil
        refresh?.cancel(); refresh = nil
        snapshotRefresh?.cancel(); snapshotRefresh = nil
        socket?.cancel(with: .goingAway, reason: nil); socket = nil
        ping?.invalidate(); ping = nil
        online = false
        status = recovery.isExhausted ? "通知连接已停止（3/3），请手动重新连接远程；合盖唤醒或网络恢复时会再自动尝试" : "状态未知"
        onChange?()
    }

    func stop() {
        guard !stopped else { return }
        stopped = true
        linkAvailable = false
        onChange = nil
        onSnapshot = nil
        recovery.onExternalRestart = nil
        recovery.needsRound = { false }
        pause()
        client.close()
    }

    /// Visibility or a switch changed: ask for a snapshot requested after
    /// it. The cached one, and any response already in flight, may still show
    /// a question the user just answered (R2-5, O1); they cannot release
    /// suppressed notices. A request while one is in flight runs again after
    /// it. A failure leaves the cached snapshot alone and posts nothing.
    func refreshSnapshot() {
        guard !stopped, supported, stream != nil else { return }
        plan.inputsChanged()
        guard plan.requestRefresh() else { return }
        startRefresh(generation)
    }

    private func startRefresh(_ gen: Int) {
        snapshotRefresh?.cancel()
        snapshotRefresh = Task { [weak self] in
            guard let self, !self.stopped, gen == self.generation else { return }
            try? await self.reload(gen)
            guard !self.stopped, gen == self.generation else { return }
            self.snapshotRefresh = nil
            if self.plan.refreshFinished() { self.startRefresh(gen) }
        }
    }

    private func listen(_ gen: Int) async {
        guard !Task.isCancelled, !stopped, gen == generation else { return }
        let current = client.events()
        socket = current
        current.resume()
        ping?.invalidate()
        let timer = Timer(timeInterval: 15, repeats: true) { [weak self] _ in
            current.sendPing { [weak self] error in
                Task { @MainActor in
                    guard let self, !self.stopped, gen == self.generation else { return }
                    guard self.socket === current, self.stream != nil else { return }
                    if error != nil { current.cancel(with: .abnormalClosure, reason: nil) }
                    else {
                        self.recovery.validated()
                        if self.snapshot?.observingTerminals == true { self.refreshSnapshot() }
                    }
                }
            }
        }
        ping = timer
        ping?.tolerance = 1.5 // MAC-12: 10 % of the interval
        RunLoop.main.add(timer, forMode: .common)
        do {
            try await reload(gen)
            while !Task.isCancelled, !stopped, gen == generation {
                _ = try await current.receive()
                try Task.checkCancellation()
                guard !stopped, gen == generation else { return }
                recovery.validated()
                changed()
            }
        } catch {
            guard !Task.isCancelled, !stopped, gen == generation else { return }
            generation += 1
            current.cancel(with: .goingAway, reason: nil)
            socket = nil
            stream = nil
            ping?.invalidate(); ping = nil
            refresh?.cancel(); refresh = nil
            snapshotRefresh?.cancel(); snapshotRefresh = nil
            let failure = recovery.failed()
            online = false
            status = failure.exhausted
                ? "通知连接已停止（3/3），请手动重新连接远程；合盖唤醒或网络恢复时会再自动尝试：\(error.localizedDescription)"
                : "通知连接中断（\(failure.count)/3），自动重连中：\(error.localizedDescription)"
            onChange?()
            if let delay = failure.delay {
                recovery.scheduleRetry(after: delay) { [weak self] in
                    guard let self, !self.stopped else { return }
                    self.start()
                }
            }
        }
    }

    private func reload(_ gen: Int) async throws {
        guard !stopped, gen == generation else { throw CancellationError() }
        guard stream != nil else { throw CancellationError() }
        let ticket = plan.ticket()
        let value = try await client.snapshot()
        try Task.checkCancellation()
        guard !stopped, gen == generation else { throw CancellationError() }
        guard stream != nil else { throw CancellationError() }
        recovery.validated()
        let wasOnline = online
        let previousStatus = status
        let previousSnapshot = snapshot
        online = true; status = "已连接"
        // O1: a response requested before one already applied is older state.
        if case .apply(let fresh) = plan.accept(ticket) {
            snapshot = value
            onSnapshot?(value, fresh)
        }
        if !wasOnline || previousStatus != status || previousSnapshot != snapshot {
            onChange?()
        }
    }

    private func changed() {
        guard !stopped else { return }
        dirty = true
        guard refresh == nil else { return }
        let gen = generation
        refresh = Task { [weak self] in
            guard let self, !self.stopped, gen == self.generation else { return }
            do {
                // A socket's initial run events arrive together; fetch once.
                try await Task.sleep(nanoseconds: 150_000_000)
                while !self.stopped, gen == self.generation, self.dirty {
                    self.dirty = false
                    try await self.reload(gen)
                }
            } catch {
                if !Task.isCancelled, !self.stopped, gen == self.generation {
                    self.online = false; self.status = "状态未知：\(error.localizedDescription)"
                    self.onChange?()
                    self.socket?.cancel(with: .abnormalClosure, reason: nil)
                }
            }
            if gen == self.generation { self.refresh = nil }
        }
    }
}
