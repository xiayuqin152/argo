#if canImport(Network)
import Foundation
import Network
import os

/// Control state and lifecycle callbacks live on Tunnel's control `queue`;
/// active data-plane splices run on `dataQueue` so large transfers never block
/// control heartbeats or channel management.
final class TunnelChannels: @unchecked Sendable {
    typealias Open = (GatewayOp, String?, Int?, @escaping () -> Bool,
                      @escaping (Result<OpenedStream, GatewayError>) -> Void) -> OpenGateTicket?
    private final class Entry: @unchecked Sendable {
        private struct ByteCounters: Sendable {
            var bytesIn: Int64 = 0
            var bytesOut: Int64 = 0
        }

        var spec: MacCapChannelSpec?
        let target: ChannelTarget?
        var openToken: UUID?
        private let counters = OSAllocatedUnfairLock(initialState: ByteCounters())
        var listener: NWListener?
        /// The to-mac port is registered as this host's (only once it is bound).
        var claimed = false
        var ready: ((Result<MacCapChannelSpec, Error>) -> Void)?

        init(spec: MacCapChannelSpec? = nil, target: ChannelTarget?, openToken: UUID? = nil) {
            self.spec = spec
            self.target = target
            self.openToken = openToken
        }

        func recordBytes(toMac: Bool, count: Int) {
            let delta = Int64(count)
            counters.withLock { c in
                if toMac { c.bytesOut += delta } else { c.bytesIn += delta }
            }
        }

        func byteCounts() -> (bytesIn: Int64, bytesOut: Int64) {
            counters.withLock { ($0.bytesIn, $0.bytesOut) }
        }

        func finish(_ result: Result<MacCapChannelSpec, Error>) {
            let ready = self.ready
            self.ready = nil
            ready?(result)
        }
    }

    private final class Flow: @unchecked Sendable {
        let channel: String
        let local: NWConnection
        let queue: DispatchQueue
        let dataQueue: DispatchQueue
        var remote: NWConnection?
        var splice: Splice?
        var transferred: ((Bool, Int) -> Void)?
        var closed = false
        var attached = false
        var openTicket: OpenGateTicket?
        var filter: MacCapUSBMuxGuard?
        private let consentLock = NSLock()
        private var consentTask: Task<Void, Never>?
        private var consentCancelled = false
        var authorize: (@Sendable (String) async throws -> Void)?
        var onClose: (() -> Void)?

        init(channel: String, local: NWConnection, queue: DispatchQueue, dataQueue: DispatchQueue) {
            self.channel = channel
            self.local = local
            self.queue = queue
            self.dataQueue = dataQueue
        }

        /// Whether this flow can still use a gate slot. Runs on the control
        /// queue, like every other access to `closed` and to `local.state`.
        func isLive() -> Bool {
            guard !closed else { return false }
            switch local.state {
            case .failed, .cancelled: return false
            default: return true
            }
        }

        /// Arms the flow with the ticket of its queued gate job; a flow that
        /// closed while the open was being submitted cancels it at once.
        func setOpenTicket(_ ticket: OpenGateTicket?) {
            guard let ticket, ticket.isWaiting else { return }
            if closed {
                ticket.cancel()
            } else {
                openTicket = ticket
            }
        }

        private func isConsentCancelled() -> Bool {
            consentLock.lock()
            let cancelled = consentCancelled
            consentLock.unlock()
            return cancelled
        }

        private func installConsentTask(_ task: Task<Void, Never>) {
            consentLock.lock()
            if consentCancelled {
                consentLock.unlock()
                task.cancel()
                return
            }
            consentTask = task
            consentLock.unlock()
        }

        func close() {
            guard !closed else { return }
            closed = true
            openTicket?.cancel()
            openTicket = nil
            consentLock.lock()
            consentCancelled = true
            let task = consentTask
            consentTask = nil
            consentLock.unlock()
            task?.cancel()
            local.cancel()
            remote?.cancel()
            splice?.close()
            splice = nil
            let done = onClose
            onClose = nil
            done?()
        }

        func join(_ opened: OpenedStream) {
            openTicket = nil
            guard !closed else { opened.connection.cancel(); return }
            remote = opened.connection
            let splice = Splice(local, opened.connection, queue: dataQueue)
            self.splice = splice
            splice.transferred = transferred
            if let filter {
                let dataQueue = self.dataQueue
                splice.filterAtoB = { try filter.receive($0) }
                splice.filterBtoA = { [weak self] data, done in
                    guard let self, !self.isConsentCancelled() else { done(.failure(CancellationError())); return }
                    do {
                        let frames = try filter.ingest(data)
                        // Steady-state data plane fast path: once Connect is established,
                        // frames carry no pairRecordID. Forward directly on dataQueue
                        // without spawning a Task, locking, or copying single-frame chunks.
                        if !frames.contains(where: { $0.pairRecordID != nil }) {
                            if frames.count == 1 {
                                done(.success(frames[0].data))
                            } else {
                                var output = Data()
                                for frame in frames { output.append(frame.data) }
                                done(.success(output))
                            }
                            return
                        }
                        let task = Task { [weak self] in
                            do {
                                var output = Data()
                                for frame in frames {
                                    if let id = frame.pairRecordID {
                                        guard let authorize = self?.authorize else { throw MacCapError(.denied, "配对记录读取默认拒绝") }
                                        try await authorize(id)
                                    }
                                    try Task.checkCancellation()
                                    output.append(frame.data)
                                }
                                let forwarded = output
                                dataQueue.async { [weak self] in
                                    guard let self, !self.isConsentCancelled() else { done(.failure(CancellationError())); return }
                                    done(.success(forwarded))
                                }
                            } catch {
                                dataQueue.async { done(.failure(error)) }
                            }
                        }
                        self.installConsentTask(task)
                    } catch { done(.failure(error)) }
                }
            }
            let controlQueue = self.queue
            splice.onClose = { [weak self] in
                controlQueue.async { self?.close() }
            }
            splice.start(toA: opened.rest)
        }
    }

    private let queue: DispatchQueue
    private let dataQueue: DispatchQueue
    private let host: UUID
    private let hostName: String
    private let ports: ArgoLocalPorts
    private let openStream: Open
    private let refuse: (String, String) -> Void
    private let onActivity: (() -> Void)?
    var authorizePairRecord: (@Sendable (String) async throws -> Void)?
    private var errors: [String: String] = [:]
    private var listenerRetry = ChannelListenerRetry()
    private var entries: [String: Entry] = [:]
    private var flows: [ObjectIdentifier: Flow] = [:]

    init(queue: DispatchQueue, dataQueue: DispatchQueue? = nil, host: UUID, hostName: String,
         ports: ArgoLocalPorts = .shared,
         open: @escaping Open, refuse: @escaping (String, String) -> Void,
         onActivity: (() -> Void)? = nil) {
        self.queue = queue
        self.dataQueue = dataQueue ?? queue
        self.host = host
        self.hostName = hostName
        self.ports = ports
        openStream = open
        self.refuse = refuse
        self.onActivity = onActivity
    }

    var hasActivity: Bool { !entries.isEmpty || !flows.isEmpty }

    func setTarget(_ name: String, _ target: ChannelTarget?) {
        if let target, entries[name]?.target == target { return }
        close(name)
        if let target {
            entries[name] = Entry(target: target)
            onActivity?()
        }
    }

    func open(_ spec: MacCapChannelSpec, token: UUID? = nil, done: @escaping (Result<MacCapChannelSpec, Error>) -> Void) {
        do { try spec.validate() } catch { done(.failure(error)); return }
        if let old = entries[spec.name] {
            guard old.spec == spec, old.ready == nil else {
                done(.failure(MacCapError(.denied, "通道 \(spec.name) 已打开或正在打开")))
                return
            }
            done(.success(spec))
            return
        }
        errors[spec.name] = nil
        let target: ChannelTarget?
        do { target = try spec.reverseTarget } catch {
            errors[spec.name] = Self.errorMessage(error)
            onActivity?()
            done(.failure(error))
            return
        }
        let entry = Entry(spec: spec, target: target, openToken: token)
        entries[spec.name] = entry
        onActivity?()
        guard spec.kind == .toMac else { done(.success(spec)); return }
        let plan: ChannelListenerPlan
        do { plan = try ChannelListenerPlan(spec) } catch {
            close(spec.name)
            errors[spec.name] = Self.errorMessage(error)
            onActivity?()
            done(.failure(error))
            return
        }
        // BG107-01: never listen on a port Argo holds for a host.
        if plan.requestedPort != 0, let own = try? ChannelTarget(host: "127.0.0.1", port: plan.requestedPort),
           let refusal = ports.refusal(target: own, channelHost: host) {
            entries[spec.name] = nil
            errors[spec.name] = refusal.message
            onActivity?()
            done(.failure(refusal))
            return
        }
        entry.ready = done
        listen(plan, entry: entry)
        queue.asyncAfter(deadline: .now() + ChannelListenerRetry.window + 10) { [weak self, weak entry] in
            guard let self, let entry, self.entries[spec.name] === entry, entry.ready != nil else { return }
            let reason = "监听 \(plan.address) 超时"
            entry.finish(.failure(MacCapError(.timeout, reason)))
            self.close(spec.name)
            self.errors[spec.name] = reason
        }
    }

    private static func errorMessage(_ error: Error) -> String {
        (error as? MacCapError)?.message ?? error.localizedDescription
    }

    private func listen(_ plan: ChannelListenerPlan, entry: Entry) {
        let spec = plan.spec
        let listenPort: NWEndpoint.Port = plan.requestedPort == 0 ? .any : NWEndpoint.Port(rawValue: UInt16(plan.requestedPort))!
        let params = LoopbackListener.parameters(port: listenPort)
        params.allowLocalEndpointReuse = false
        do {
            let listener = try NWListener(using: params)
            entry.listener = listener
            listener.newConnectionHandler = { [weak self, weak entry] local in
                guard let self, let entry, self.entries[spec.name] === entry, Tunnel.isLoopback(local.endpoint) else {
                    local.cancel()
                    return
                }
                guard let flow = self.track(spec.name, local) else { return }
                local.stateUpdateHandler = { [weak self, weak flow] state in
                    guard let self else { return }
                    switch state {
                    case .failed, .cancelled:
                        self.queue.async { [weak flow] in
                            guard let flow, !flow.closed else { return }
                            flow.close()
                        }
                    default:
                        break
                    }
                }
                local.start(queue: self.dataQueue)
                let ticket = self.openStream(.connect, plan.targetHost, spec.port, { [weak flow] in flow?.isLive() ?? false }) { result in
                    switch result {
                    case .success(let opened): flow.join(opened)
                    case .failure: flow.close()
                    }
                }
                flow.setOpenTicket(ticket)
            }
            listener.stateUpdateHandler = { [weak self, weak entry, weak listener] state in
                guard let self, let entry, let listener, self.entries[spec.name] === entry, entry.listener === listener else { return }
                switch state {
                case .ready:
                    do {
                        guard let boundPort = listener.port.map({ Int($0.rawValue) }) else { throw MacCapError(.failed, "Mac 未返回实际监听端口") }
                        let resolved = try plan.resolved(boundPort: boundPort)
                        guard self.ports.claim(boundPort, .init(host: self.host, hostName: self.hostName, service: "to-mac 通道 \(spec.name)", channel: spec.name)) else {
                            throw MacCapError(.denied, "Mac 127.0.0.1:\(boundPort) 是 Argo 给另一台主机开的端口")
                        }
                        entry.claimed = true
                        entry.spec = resolved
                        self.listenerRetry.didBind(port: boundPort)
                        entry.finish(.success(resolved))
                    } catch {
                        entry.finish(.failure(error))
                        self.close(spec.name)
                        self.errors[spec.name] = Self.errorMessage(error)
                    }
                case .failed(let error): self.listenFailed(plan, entry: entry, error: error)
                default: break
                }
            }
            listener.start(queue: queue)
        } catch { listenFailed(plan, entry: entry, error: error) }
    }

    private func listenFailed(_ plan: ChannelListenerPlan, entry: Entry, error: Error) {
        guard entries[plan.spec.name] === entry else { return }
        let addressInUse: Bool
        if let failure = error as? NWError, case .posix(.EADDRINUSE) = failure { addressInUse = true } else { addressInUse = false }
        let listener = entry.listener
        entry.listener = nil
        listener?.cancel()
        if entry.ready != nil, let delay = listenerRetry.delay(name: plan.spec.name, port: plan.requestedPort,
            addressInUse: addressInUse, now: ProcessInfo.processInfo.systemUptime) {
            queue.asyncAfter(deadline: .now() + delay) { [weak self, weak entry] in
                guard let self, let entry, self.entries[plan.spec.name] === entry, entry.ready != nil, entry.listener == nil else { return }
                self.listen(plan, entry: entry)
            }
            return
        }
        let detail = addressInUse ? "端口已被占用，请换一个端口或留空自动分配" : ((error as? NWError).map { describe($0) } ?? error.localizedDescription)
        let reason = "无法监听 \(plan.address)：\(detail)"
        entry.finish(.failure(MacCapError(.failed, reason)))
        close(plan.spec.name)
        errors[plan.spec.name] = reason
    }

    func stats() -> [MacCapChannelStats] {
        let active = entries.map { name, entry in
            let counts = entry.byteCounts()
            return MacCapChannelStats(name: name, state: entry.ready == nil ? "ready" : "opening",
                conns: flows.values.filter { $0.channel == name }.count, bytesIn: counts.bytesIn, bytesOut: counts.bytesOut)
        }
        return active + errors.map { name, reason in
            MacCapChannelStats(name: name, state: "error", conns: 0, bytesIn: 0, bytesOut: 0, lastError: reason)
        }
    }

    func cancelOpening(_ name: String, token: UUID) {
        guard let entry = entries[name], entry.openToken == token, entry.ready != nil else { return }
        close(name)
    }

    func close(_ name: String) {
        errors[name] = nil
        let entry = entries.removeValue(forKey: name)
        entry?.listener?.cancel()
        if let entry, entry.claimed, let spec = entry.spec {
            listenerRetry.didClose(name: name, port: spec.listenPort, now: ProcessInfo.processInfo.systemUptime)
            ports.release(spec.listenPort, host: host)
        }
        entry?.finish(.failure(MacCapError(.aborted, "通道已关闭")))
        for flow in Array(flows.values) where flow.channel == name { flow.close() }
    }

    func closeAll() {
        errors = [:]
        for name in Array(entries.keys) { close(name) }
        disconnect()
    }

    /// A network reconnect keeps registrations and local listeners, but no
    /// stream from the old control session can outlive that session.
    func disconnect() {
        for flow in Array(flows.values) { flow.close() }
    }

    private func track(_ channel: String, _ local: NWConnection) -> Flow? {
        guard flows.count < Tunnel.maxReverse else { local.cancel(); return nil }
        let flow = Flow(channel: channel, local: local, queue: queue, dataQueue: dataQueue)
        if let entry = entries[channel] {
            flow.transferred = { [weak entry] toMac, count in
                entry?.recordBytes(toMac: toMac, count: count)
            }
        }
        if entries[channel]?.spec?.kind == .usbmux {
            flow.filter = MacCapUSBMuxGuard(); flow.authorize = authorizePairRecord
        }
        let id = ObjectIdentifier(flow)
        flows[id] = flow
        onActivity?()
        flow.onClose = { [weak self] in self?.flows[id] = nil }
        return flow
    }

    func reverse(stream: String, channel: String) {
        guard let target = entries[channel]?.target else {
            refuse(stream, "Mac 上没有打开通道 \(channel)")
            return
        }
        // BG85-01: checked again for every connection: a host may have opened
        // its tunnel on this port after the channel did.
        if let refusal = ports.refusal(target: target, channelHost: host) {
            refuse(stream, refusal.message)
            return
        }
        let tcp = NWProtocolTCP.Options()
        tcp.connectionTimeout = 5
        tcp.noDelay = true
        let params = NWParameters(tls: nil, tcp: tcp)
        if target.unixPath == nil { params.requiredInterfaceType = .loopback }
        params.preferNoProxies = true
        let local: NWConnection
        if let path = target.unixPath { local = NWConnection(to: .unix(path: path), using: params) }
        else { local = NWConnection(host: NWEndpoint.Host(target.host), port: NWEndpoint.Port(rawValue: UInt16(target.port))!, using: params) }
        guard let flow = track(channel, local) else { refuse(stream, "同时打开的通道连接过多"); return }
        local.stateUpdateHandler = { [weak self, weak flow] state in
            guard let self else { return }
            self.queue.async {
                guard let flow, !flow.closed else { return }
                switch state {
                case .ready where !flow.attached:
                    flow.attached = true
                    let ticket = self.openStream(.attach, stream, nil, { [weak flow] in flow?.isLive() ?? false }) { result in
                        switch result {
                        case .success(let opened): flow.join(opened)
                        case .failure: flow.close()
                        }
                    }
                    flow.setOpenTicket(ticket)
                case .waiting(let error), .failed(let error):
                    let hadSplice = flow.splice != nil
                    flow.close()
                    if !hadSplice {
                        self.refuse(stream, "连不上本地 \(target.host):\(target.port)：\(describe(error))")
                    }
                case .cancelled: flow.close()
                default: break
                }
            }
        }
        local.start(queue: dataQueue)
    }
}
#endif
