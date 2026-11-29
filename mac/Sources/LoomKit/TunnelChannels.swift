#if canImport(Network)
import Foundation
import Network

/// All state and callbacks live on Tunnel's serial queue. Each flow is
/// tracked before dialing, so close also covers pending local/attach opens.
final class TunnelChannels {
    typealias Open = (GatewayOp, String?, Int?, @escaping (Result<OpenedStream, GatewayError>) -> Void) -> Void
    private final class Entry {
        var spec: MacCapChannelSpec?
        let target: ChannelTarget?
        var bytesIn: Int64 = 0
        var bytesOut: Int64 = 0
        var listener: NWListener?
        /// The to-mac port is registered as this host's (only once it is bound).
        var claimed = false
        var ready: ((Result<MacCapChannelSpec, Error>) -> Void)?

        init(spec: MacCapChannelSpec? = nil, target: ChannelTarget?) {
            self.spec = spec
            self.target = target
        }

        func finish(_ result: Result<MacCapChannelSpec, Error>) {
            let ready = self.ready
            self.ready = nil
            ready?(result)
        }
    }

    private final class Flow {
        let channel: String
        let local: NWConnection
        var remote: NWConnection?
        var splice: Splice?
        var transferred: ((Bool, Int) -> Void)?
        var closed = false
        var filter: MacCapUSBMuxGuard?
        var consentTask: Task<Void, Never>?
        var authorize: (@Sendable (String) async throws -> Void)?
        var queue: DispatchQueue?
        var onClose: (() -> Void)?

        init(channel: String, local: NWConnection) { self.channel = channel; self.local = local }

        func close() {
            guard !closed else { return }
            closed = true
            consentTask?.cancel()
            local.cancel()
            remote?.cancel()
            splice?.close()
            splice = nil
            let done = onClose
            onClose = nil
            done?()
        }

        func join(_ opened: OpenedStream) {
            guard !closed else { opened.connection.cancel(); return }
            remote = opened.connection
            let splice = Splice(local, opened.connection)
            self.splice = splice
            splice.transferred = transferred
            if let filter, let queue {
                splice.filterAtoB = { try filter.receive($0) }
                splice.filterBtoA = { [weak self] data, done in
                    guard let self, !self.closed else { done(.failure(CancellationError())); return }
                    do {
                        let frames = try filter.ingest(data)
                        self.consentTask = Task { [weak self] in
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
                                queue.async { [weak self] in
                                    guard let self, !self.closed else { done(.failure(CancellationError())); return }
                                    done(.success(forwarded))
                                }
                            } catch { queue.async { done(.failure(error)) } }
                        }
                    } catch { done(.failure(error)) }
                }
            }
            splice.onClose = { [weak self] in self?.close() }
            splice.start(toA: opened.rest)
        }
    }

    private let queue: DispatchQueue
    private let host: UUID
    private let hostName: String
    private let ports: ArgoLocalPorts
    private let openStream: Open
    private let refuse: (String, String) -> Void
    var authorizePairRecord: (@Sendable (String) async throws -> Void)?
    private var errors: [String: String] = [:]
    private var listenerRetry = ChannelListenerRetry()
    private var entries: [String: Entry] = [:]
    private var flows: [ObjectIdentifier: Flow] = [:]

    init(queue: DispatchQueue, host: UUID, hostName: String, ports: ArgoLocalPorts = .shared,
         open: @escaping Open, refuse: @escaping (String, String) -> Void) {
        self.queue = queue
        self.host = host
        self.hostName = hostName
        self.ports = ports
        openStream = open
        self.refuse = refuse
    }

    func setTarget(_ name: String, _ target: ChannelTarget?) {
        if let target, entries[name]?.target == target { return }
        close(name)
        if let target { entries[name] = Entry(target: target) }
    }

    func open(_ spec: MacCapChannelSpec, done: @escaping (Result<MacCapChannelSpec, Error>) -> Void) {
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
        do { target = try spec.reverseTarget } catch { done(.failure(error)); return }
        let entry = Entry(spec: spec, target: target)
        entries[spec.name] = entry
        guard spec.kind == .toMac else { done(.success(spec)); return }
        let plan: ChannelListenerPlan
        do { plan = try ChannelListenerPlan(spec) } catch { close(spec.name); done(.failure(error)); return }
        // BG107-01: never listen on a port Argo holds for a host.
        if plan.requestedPort != 0, let own = try? ChannelTarget(host: "127.0.0.1", port: plan.requestedPort),
           let refusal = ports.refusal(target: own, channelHost: host) {
            entries[spec.name] = nil
            done(.failure(refusal))
            return
        }
        entry.ready = done
        listen(plan, entry: entry)
        queue.asyncAfter(deadline: .now() + ChannelListenerRetry.window + 10) { [weak self, weak entry] in
            guard let self, let entry, self.entries[spec.name] === entry, entry.ready != nil else { return }
            entry.finish(.failure(MacCapError(.timeout, "监听 \(plan.address) 超时")))
            self.close(spec.name)
        }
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
                local.start(queue: self.queue)
                self.openStream(.connect, plan.targetHost, spec.port) { result in
                    switch result {
                    case .success(let opened): flow.join(opened)
                    case .failure: flow.close()
                    }
                }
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
            MacCapChannelStats(name: name, state: entry.ready == nil ? "ready" : "opening",
                conns: flows.values.filter { $0.channel == name }.count, bytesIn: entry.bytesIn, bytesOut: entry.bytesOut)
        }
        return active + errors.map { name, reason in
            MacCapChannelStats(name: name, state: "error", conns: 0, bytesIn: 0, bytesOut: 0, lastError: reason)
        }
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
        let flow = Flow(channel: channel, local: local)
        if let entry = entries[channel] {
            flow.transferred = { [weak entry] toMac, count in
                if toMac { entry?.bytesOut += Int64(count) } else { entry?.bytesIn += Int64(count) }
            }
        }
        if entries[channel]?.spec?.kind == .usbmux {
            flow.filter = MacCapUSBMuxGuard(); flow.authorize = authorizePairRecord; flow.queue = queue
        }
        let id = ObjectIdentifier(flow)
        flows[id] = flow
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
        var attached = false
        local.stateUpdateHandler = { [weak self, weak flow] state in
            guard let self, let flow, !flow.closed else { return }
            switch state {
            case .ready where !attached:
                attached = true
                self.openStream(.attach, stream, nil) { result in
                    switch result {
                    case .success(let opened): flow.join(opened)
                    case .failure: flow.close()
                    }
                }
            case .waiting(let error), .failed(let error):
                flow.close()
                self.refuse(stream, "连不上本地 \(target.host):\(target.port)：\(describe(error))")
            case .cancelled: flow.close()
            default: break
            }
        }
        local.start(queue: queue)
    }
}
#endif
