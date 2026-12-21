import AppKit
import LoomKit

/// One window's Mac host connection to its loomd (protocol in
/// LoomKit/MacCap/MacCapProtocol.swift): `ws://127.0.0.1:<port>/api/mac/host`
/// with `Authorization: Bearer <token>` and `Origin: http://127.0.0.1:<port>`,
/// Each request is
/// checked against the host's policy, maybe confirmed on a card, executed at
/// the least disturbing level and audited.
@MainActor
final class MacCapHostBridge {
    private static let iso8601 = ISO8601DateFormatter()
    let hostID: UUID
    /// The name at connect time; the cards and notifications read the saved
    /// host's current 「名称（网关标签）」, so a rename shows at once (D50 Q6).
    private let connectName: String
    var hostName: String { HostStore.shared.host(hostID)?.labeledName ?? connectName }
    private let port: Int
    private let token: String
    private unowned let center: MacCapCenter
    private let transport: any MacCapChannelTransport
    private lazy var channels = MacCapChannels(hostID: hostID, hostName: { [weak self, connectName = self.connectName] in self?.hostName ?? connectName }, transport: transport,
        policy: { [weak self] in
            guard let self, !self.stopped, let policy = self.center.existingPolicy(self.hostID) else {
                return MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false)
            }
            return policy
        }, audit: { [weak self] action, spec, error in
            guard let self, !self.stopped, let op = MacCapOp.named(action) else { return }
            let request = MacCapRequest(id: 0, op: op, run: nil, terminal: nil, args: [:])
            let verb = action == "channel.close" ? "同步关闭" : "恢复"
            record(request, cap: .channels, target: "\(verb) \(spec.auditTarget)",
                   effect: error == nil ? MacCapEffect(.l0, "gateway") : nil, error: error)
            if action == "channel.open", error == nil {
                self.transport.publishChannelStats()
            }
        }, onRestoreErrorsChange: { [weak self] in
            guard let self, !self.stopped else { return }
            self.sendMergedChannelStats()
            self.transport.publishChannelStats()
        })
    private let session: URLSession
    private let closeRelay: MacCapCloseRelay
    private var sockets = BrowserSocketOwner()
    private var task: URLSessionWebSocketTask?
    private var generation = 0
    private let recovery: HostStreamRecovery
    private var stopped = false
    private var linkAvailable = true
    private var pairRecordsAllowed = false
    private var pairEpoch = 0
    private var pingTimer: Timer?
    private var running: [Int: Task<Void, Never>] = [:]
    private var runRelays: [Int: MacCapRunRelay] = [:]
    private var runningKinds: [Int: String] = [:]
    private var runningNeeds: [Int: Set<MacCapability>] = [:]
    private var openingChannels: [Int: (name: String, needsPhone: Bool)] = [:]
    /// One upload state per host connection; it must outlive each request's
    /// short-lived service call so chunks can be collected safely.
    private let files = MacCapFileService()
    /// GUI operations run one at a time; files, clipboard and the rest in parallel.
    private var controlChain: Task<Void, Never>?
    /// Phone operations loomd runs itself, counted in the menu bar's activity.
    private var remote = MacCapRemoteActivity()
    /// One keep-awake owner per concurrent phone command, plus the user takeover.
    private var phoneActivityOwners: [Int: NSObject] = [:]
    private let phoneControlOwner = NSObject()
    /// 「本次会话允许」 answers, per capability and caller (SEC-L2).
    private var sessionGrants = MacCapSessionGrants()
    /// Capabilities whose first 「一直允许」 call was announced (PM-07).
    private var firstUse = MacCapFirstUse()
    private var simulatorOwner = UUID().uuidString
    private var lastTransportStats: [MacCapChannelStats] = []
    private var lastSentStats: [MacCapChannelStats]?

    init(hostID: UUID, hostName: String, port: Int, token: String,
         transport: any MacCapChannelTransport, recovery: HostStreamRecovery, center: MacCapCenter) {
        self.hostID = hostID
        self.connectName = hostName
        self.port = port
        self.token = token
        self.center = center
        self.transport = transport
        self.recovery = recovery
        let config = URLSessionConfiguration.ephemeral
        // Straight to the local port, never through a system proxy.
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCache = nil
        let relay = MacCapCloseRelay()
        self.closeRelay = relay
        self.session = URLSession(configuration: config, delegate: relay, delegateQueue: nil)
        relay.owner = self
        recovery.onExternalRestart = { [weak self] in
            Task { @MainActor in self?.restartAfterExternalEvent() }
        }
        recovery.needsRound = { [weak self] in
            guard let self else { return false }
            return !self.stopped && self.linkAvailable && self.task == nil
        }
    }

    func start() {
        stopped = false
        transport.setPairRecordAuthorizer { [weak self] id in
            guard let self else { throw MacCapError(.denied, "Mac 授权会话已结束") }
            try await self.authorizePairRecord(id)
        }
        // Tunnel computes on its own queue and pushes here: the main thread
        // never waits behind splice traffic for a stats snapshot.
        transport.observeChannelStats { [weak self] stats in
            MainActor.assumeIsolated { self?.pushChannelStats(stats) }
        }
        connect()
    }

    private func pushChannelStats(_ stats: [MacCapChannelStats]) {
        lastTransportStats = stats
        sendMergedChannelStats()
    }

    private func sendMergedChannelStats() {
        guard !stopped, task != nil else { return }
        let merged = MacCapChannelStats.merge(transport: lastTransportStats, restoreErrors: channels.restoreErrors)
        guard merged != lastSentStats else { return }
        lastSentStats = merged
        send(["type": "channel-stats", "channels": merged.map(\.json)])
    }

    func stop(forTermination: Bool = false) {
        guard !stopped else { return }
        stopped = true
        sockets.clear()
        recovery.pause()
        transport.observeChannelStats(nil)
        generation += 1
        pingTimer?.invalidate()
        pingTimer = nil
        task?.cancel(with: .goingAway, reason: nil)
        task = nil
        lastTransportStats = []
        lastSentStats = nil
        abortAll("Argo 与远程的连接已断开", closeChannels: !forTermination)
        clearRequestTracking()
        center.endSession(hostID)
        session.invalidateAndCancel()
    }

    /// Cancels every running call (switch off or disconnect). Cancelled calls
    /// still answer, with code `aborted`, while the connection is up.
    func abortAll(_ reason: String, closeChannels: Bool = true) {
        abortSimulators()
        // loomd sends the operations still running again on the next connection.
        for id in remote.reset() {
            center.end()
            if let owner = phoneActivityOwners.removeValue(forKey: id) {
                KeepAwakeCenter.shared.control(.phone, active: false, owner: owner)
            }
        }
        KeepAwakeCenter.shared.control(.phone, active: false, owner: phoneControlOwner)
        // A card's session answer ends with the connection or the switch.
        sessionGrants.clear()
        firstUse.clear()
        pairEpoch += 1
        pairRecordsAllowed = false
        channels.suspend(closeTransport: closeChannels)
        // Bump the file epoch before cancelling tasks: a detached chunk that
        // was already queued cannot create or publish into the old connection.
        _ = files.abortAll()
        for relay in runRelays.values { relay.cancel() }
        for task in running.values { task.cancel() }
        controlChain?.cancel()
        controlChain = nil
    }

    private func clearRequestTracking() {
        running.removeAll()
        runRelays.removeAll()
        runningKinds.removeAll()
        runningNeeds.removeAll()
        openingChannels.removeAll()
    }

    /// Root/file grant changed: only file work loses its epoch and running
    /// file calls are cancelled; other control work is unaffected.
    func abortFiles(_ reason: String) {
        _ = files.abortAll()
        for (id, name) in runningKinds where name.hasPrefix("fs.") || name == "simulator.install" {
            running[id]?.cancel()
        }
    }

    /// 「电脑操作」收紧：正在执行和排队的后台动作停止。
    func abortControl() {
        for (id, name) in runningKinds where MacCapOp.named(name)?.capability == .control { running[id]?.cancel() }
        controlChain?.cancel()
        controlChain = nil
    }

    /// A narrowed capability: callers that got 「本次会话允许」 ask again, and
    /// in-flight calls (including open approval cards) that require `cap` abort.
    func revokeSession(_ cap: MacCapability) {
        sessionGrants.revoke(cap)
        for (id, needs) in runningNeeds where needs.contains(cap) {
            runRelays[id]?.cancel()
            running[id]?.cancel()
        }
        if cap == .channels {
            for id in openingChannels.keys { running[id]?.cancel() }
        } else if cap == .phone {
            for (id, opening) in openingChannels where opening.needsPhone { running[id]?.cancel() }
        }
    }

    func abortTools() {
        for (id, kind) in runningKinds where kind == "run" { runRelays[id]?.cancel(); running[id]?.cancel() }
    }

    var hasPhoneChannel: Bool { channels.hasPhone }

    func revokeChannels() {
        for id in openingChannels.keys { running[id]?.cancel() }
        channels.revoke()
        send(["type": "channels-revoked", "scope": "all"])
    }

    func revokePhoneChannels() {
        abortSimulators()
        for (id, opening) in openingChannels where opening.needsPhone { running[id]?.cancel() }
        for (id, name) in runningKinds where MacCapOp.named(name)?.capability == .phone { running[id]?.cancel() }
        for (id, needs) in runningNeeds where needs.contains(.phone) { running[id]?.cancel() }
        pairEpoch += 1
        pairRecordsAllowed = false
        channels.revokePhone()
        send(["type": "channels-revoked", "scope": "phone"])
    }

    private func abortSimulators() {
        let owner = simulatorOwner
        simulatorOwner = UUID().uuidString
        for (id, name) in runningKinds where name.hasPrefix("simulator.") { running[id]?.cancel() }
        Task { await MacSimulator.shared.abort(owner: owner) }
    }

    func pushState() {
        guard !stopped, HostStore.shared.host(hostID) != nil else { return }
        send(["type": "status", "state": center.stateJSON(hostID)])
    }

    // MARK: Connection

    func link(_ live: Bool) {
        guard !stopped, live != linkAvailable else { return }
        linkAvailable = live
        if live {
            connect()
        } else {
            sockets.clear()
            recovery.pause()
            generation += 1
            pingTimer?.invalidate(); pingTimer = nil
            task?.cancel(with: .goingAway, reason: nil); task = nil
            lastTransportStats = []
            lastSentStats = nil
            abortAll("远程连接中断")
            clearRequestTracking()
            center.endSession(hostID)
        }
    }

    /// Wake, network recovery or a new control hello started a new round.
    /// Reconnect now unless the stream is already up or the tunnel link is
    /// down; a healthy connection is left alone.
    private func restartAfterExternalEvent() {
        guard !stopped, linkAvailable, task == nil, !recovery.isExhausted else { return }
        connect()
    }

    private func connect() {
        guard !stopped, linkAvailable, task == nil, !recovery.isExhausted,
              let url = URL(string: "ws://127.0.0.1:\(port)/api/mac/host") else { return }
        recovery.pause()
        generation += 1
        clearRequestTracking()
        let gen = generation
        var request = URLRequest(url: url)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        request.timeoutInterval = 15
        let task = session.webSocketTask(with: request)
        task.maximumMessageSize = MacCapLimits.maxFrame
        self.task = task
        self.lastTransportStats = []
        self.lastSentStats = nil
        task.resume()
        sockets.begin(generation: gen, taskIdentifier: task.taskIdentifier)
        send(["type": "status", "ops": MacCapOp.hostNames, "state": center.stateJSON(hostID)])
        transport.publishChannelStats()
        receive(task, gen)
        pingTimer?.invalidate()
        let timer = Timer(timeInterval: 30, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated { self?.ping(gen) }
        }
        pingTimer = timer
        pingTimer?.tolerance = 3 // MAC-12: 10 % of the interval
        RunLoop.main.add(timer, forMode: .common)
    }

    private func ping(_ gen: Int) {
        guard gen == generation, let task else { return }
        task.sendPing { [weak self] error in
            let code = task.closeCode == .invalid ? nil : task.closeCode.rawValue
            Task { @MainActor in
                guard let self, gen == self.generation else { return }
                if error != nil { self.dropped(gen, code: code) } else { self.recovery.validated() }
            }
        }
    }

    private func receive(_ task: URLSessionWebSocketTask, _ gen: Int) {
        task.receive { [weak self] result in
            let code = task.closeCode == .invalid ? nil : task.closeCode.rawValue
            Task { @MainActor in
                guard let self, gen == self.generation else { return }
                switch result {
                case .failure:
                    self.dropped(gen, code: code)
                case .success(let message):
                    self.recovery.validated()
                    if case .string(let text) = message { self.handle(text) }
                    if !self.stopped { self.receive(task, gen) }
                }
            }
        }
    }

    /// Called by the URLSession WebSocket delegate. Close 4000 must stop even
    /// when the preceding `replaced` JSON frame never reached this process or
    /// an outbound send/ping failed first.
    fileprivate func socketClosed(code: Int, taskIdentifier: Int) {
        guard !stopped else { return }
        if BrowserReconnectPolicy.isPermanentClose(code) {
            if sockets.ownsPermanentClose(taskIdentifier: taskIdentifier) {
                stop()
            }
            return
        }
        guard let owned = sockets.current, owned.taskIdentifier == taskIdentifier,
              owned.generation == generation, let current = task,
              current.taskIdentifier == taskIdentifier else { return }
        dropped(generation, code: code)
    }

    private func dropped(_ gen: Int, code: Int? = nil) {
        guard gen == generation, !stopped else { return }
        let taskCode = task.flatMap { $0.closeCode == .invalid ? nil : $0.closeCode.rawValue }
        if BrowserReconnectPolicy.isPermanentClose(code) || BrowserReconnectPolicy.isPermanentClose(taskCode) {
            stop()
            return
        }
        generation += 1
        sockets.dropCurrent()
        pingTimer?.invalidate(); pingTimer = nil
        task?.cancel(with: .abnormalClosure, reason: nil)
        task = nil
        lastTransportStats = []
        lastSentStats = nil
        abortAll("连接中断")
        clearRequestTracking()
        center.endSession(hostID)
        let failure = recovery.failed()
        guard let delay = failure.delay else {
            NSLog("Argo Mac 能力连接已停止（3/3，%@），请手动重新连接远程；合盖唤醒或网络恢复时会再自动尝试", hostName)
            return
        }
        recovery.scheduleRetry(after: delay) { [weak self] in
            guard let self, !self.stopped, self.task == nil else { return }
            self.connect()
        }
    }

    private func send(_ object: [String: Any]) {
        guard task != nil, let text = MacCapJSON.encode(object) else { return }
        sendEncoded(text)
    }

    private func sendEncoded(_ text: String) {
        guard let task else { return }
        let gen = generation
        task.send(.string(text)) { [weak self] error in
            guard error != nil else { return }
            let code = task.closeCode == .invalid ? nil : task.closeCode.rawValue
            Task { @MainActor in self?.dropped(gen, code: code) }
        }
    }

    // MARK: Requests

    private func handle(_ text: String) {
        guard let object = MacCapJSON.decode(text) else { return }
        if (object["type"] as? String) == "channels" {
            do {
                let snapshot = try MacCapChannelSpec.snapshot(object["channels"])
                do {
                    if let revokeScope = try channels.synchronize(snapshot) {
                        send(["type": "channels-revoked", "scope": revokeScope.rawValue])
                    }
                } catch {
                    lastTransportStats = []
                    channels.failSynchronize(snapshot, error: error)
                    NSLog("Argo 通道清单同步失败（%@）：%@", hostName, String(describing: error))
                }
            } catch {
                channels.suspend()
                NSLog("Argo 通道清单同步失败（%@）：%@", hostName, String(describing: error))
            }
            return
        }
        if (object["type"] as? String) == "replaced" {
            // Another Mac (or window) is this loomd's host now; do not fight over it.
            stop()
            return
        }
        if (object["type"] as? String) == "phoneControl" {
            KeepAwakeCenter.shared.control(.phone, active: (object["active"] as? Bool) == true,
                                           owner: phoneControlOwner)
            return
        }
        if (object["type"] as? String) == "activity" {
            let id = MacCapJSON.int(object["id"])
            switch remote.apply(object) {
            case 1:
                center.begin()
                if let id {
                    let owner = NSObject()
                    phoneActivityOwners[id] = owner
                    KeepAwakeCenter.shared.control(.phone, active: true, owner: owner)
                }
            case -1:
                center.end()
                if let id, let owner = phoneActivityOwners.removeValue(forKey: id) {
                    KeepAwakeCenter.shared.control(.phone, active: false, owner: owner)
                }
            default: break
            }
            return
        }
        if (object["type"] as? String) == "run-ack" {
            if let id = MacCapJSON.int(object["id"]), let seq = MacCapJSON.int(object["seq"]) { runRelays[id]?.acknowledge(seq) }
            return
        }
        if (object["type"] as? String) == "cancel" {
            // loomd's caller timed out or was interrupted; the reply is ignored.
            if let id = MacCapJSON.int(object["id"]) { runRelays[id]?.cancel(); running[id]?.cancel() }
            return
        }
        let request: MacCapRequest
        switch MacCapRequest.parse(object, allowBrowserCopy: true) {
        case .failure(let failure):
            if failure.id != nil { send(MacCapJSON.error(failure.id, failure.error)) }
            return
        case .success(let parsed):
            request = parsed
        }
        let id = request.id
        guard running.count < 64, running[id] == nil else { send(MacCapJSON.error(id, MacCapError(.denied, "Mac 请求过多或请求 ID 重复"))); return }
        if request.op.name == "channel.close", let name = request.string("name") {
            for (id, opening) in openingChannels where opening.name == name { running[id]?.cancel() }
        }
        let gen = generation
        let previous = request.op.capability == .control ? controlChain : nil
        let job = Task { @MainActor [weak self] in
            await previous?.value
            guard let self else { return }
            // A call cancelled while it waited its turn never starts; one
            // that already ran reports what actually happened.
            let reply = (Task.isCancelled || gen != self.generation)
                ? MacCapJSON.error(id, MacCapError(.aborted, "操作已中止（Mac 能力已关闭或连接中断）"))
                : await self.execute(request, gen: gen)
            if gen == self.generation, self.task != nil {
                if let text = MacCapJSON.encode(reply)
                    ?? MacCapJSON.encode(MacCapJSON.error(id, MacCapError(.failed, "结果无法编码为 JSON"))) {
                    self.sendEncoded(text)
                }
            }
            if gen == self.generation {
                self.running[id] = nil
                self.runRelays[id] = nil
                self.runningKinds[id] = nil
                self.runningNeeds[id] = nil
                self.openingChannels[id] = nil
            }
        }
        running[id] = job
        runningKinds[id] = request.op.name
        if request.op.name == "channel.open", let name = request.string("name") {
            let needsPhone = (try? MacCapChannelSpec(request).needsPhone) ?? false
            openingChannels[id] = (name: name, needsPhone: needsPhone)
        }
        if request.op.capability == .control { controlChain = job }
    }

    private func execute(_ r: MacCapRequest, gen: Int) async -> [String: Any] {
        if r.op.name == "status" {
            guard !stopped, HostStore.shared.host(hostID) != nil else {
                return MacCapJSON.error(r.id, MacCapError(.aborted, "Mac 能力已关闭"))
            }
            var state = center.stateJSON(hostID)
            state["secureInput"] = MacCapInput.secureInputActive()
            state["ops"] = MacCapOp.hostNames
            return MacCapJSON.result(r.id, state, effect: MacCapEffect(.l0, "state"))
        }
        if r.op.name == BrowserScreenshotCopy.op { return copyBrowserScreenshot(r) }
        let target = Self.auditTarget(r)
        // Closing is always allowed, including after permission was revoked.
        if r.op.name == "channel.close" || r.op.name == "simulator.disconnect" {
            let simulator = r.op.name == "simulator.disconnect"
            let closingCap: MacCapability = simulator ? .phone : .channels
            do {
                let result = simulator
                    ? try await MacSimulator.shared.request(owner: simulatorOwner, op: "disconnect", args: r.args)
                    : try await channels.run(r)
                let effect = MacCapEffect(.l0, simulator ? "simulator" : "gateway")
                record(r, cap: closingCap, target: target, effect: effect, error: nil)
                return MacCapJSON.result(r.id, result, effect: effect)
            } catch {
                let failure = error as? MacCapError ?? MacCapError(.failed, error.localizedDescription)
                record(r, cap: closingCap, target: target, effect: nil, error: failure)
                return MacCapJSON.error(r.id, failure)
            }
        }
        var cap = r.op.capability ?? .control
        var openTarget: MacCapOpenTarget?
        do {
            if r.op.name == "run" {
                guard let argv = r.args["argv"] as? [String] else { throw MacCapError.usage("argv 必须是字符串数组") }
                guard !stopped, let policy = center.existingPolicy(hostID) else { throw MacCapError(.aborted, "Mac 能力已关闭") }
                _ = try MacCapToolRule.resolve(r.requiredString("tool"), args: argv, rules: policy.toolRules, allowAll: policy.allowAllTools)
            }
            if r.op.name == "open" {
                let classified = try MacCapOpenTarget.classify(try r.requiredString("target"), kind: r.string("kind"))
                if r.string("in") != nil {
                    // 「在 Mac 上打开」 with `--in`: the target is a path on the
                    // requesting host, not an App or URL.
                    guard case .path = classified else { throw MacCapError.usage("--in 只能打开路径") }
                }
                openTarget = classified
                switch classified {
                case .url: cap = .browser
                case .app: cap = .control
                case .path: cap = .files
                }
            }
            // Every capability the call needs, asked on one card (PM-06): a
            // phone channel needs 端口通道 and 手机.
            var needs = [cap]
            if r.op.name == "simulator.install" { needs.append(.files) }
            if r.op.name == "channel.open", try MacCapChannelSpec(r).needsPhone { needs.append(.phone) }
            guard !stopped, gen == generation, !Task.isCancelled, center.existingPolicy(hostID) != nil else { throw MacCapError(.aborted, "Mac 能力已关闭") }
            runningNeeds[r.id] = Set(needs)
            var asks: [MacCapability] = []
            for need in needs {
                switch MacCapPolicyEngine.decide(need, policy: center.policy(hostID), session: sessionGrants, caller: r.grantee) {
                case .deny(let error): throw error
                case .ask: asks.append(need)
                case .allow: break
                }
            }
            if !asks.isEmpty { try await ask(r, caps: asks, target: target) }
            // The switch or individual capability grants may have narrowed
            // while the non-modal approval card was open.
            guard !stopped, gen == generation, !Task.isCancelled, let currentPolicy = center.existingPolicy(hostID) else { throw MacCapError(.aborted, "Mac 能力已关闭") }
            if let error = MacCapPolicyEngine.revalidateAfterAsk(needs: needs, asked: asks, policy: currentPolicy, session: sessionGrants, caller: r.grantee) {
                throw error
            }
            // PM-07: nothing asks under 「一直允许」; say so once per connection.
            for need in needs where !asks.contains(need) && firstUse.shouldNotify(need, grant: center.policy(hostID).grant(need)) {
                let notice = MacCapFirstUse.notice(hostName: hostName, cap: need)
                Notifier.post(title: notice.title, body: notice.body, hostName: hostName, hostID: hostID)
            }
        } catch let error as MacCapError {
            guard !stopped else { return MacCapJSON.error(r.id, error) }
            let failure = (center.existingPolicy(hostID)?.enabled == true) ? error : MacCapError(.disabled, "Mac 能力已关闭，操作已中止")
            record(r, cap: cap, target: target, effect: nil, error: failure)
            return MacCapJSON.error(r.id, failure)
        } catch {
            let wrapped = MacCapError(.failed, error.localizedDescription)
            guard !stopped else { return MacCapJSON.error(r.id, wrapped) }
            record(r, cap: cap, target: target, effect: nil, error: wrapped)
            return MacCapJSON.error(r.id, wrapped)
        }

        center.begin()
        defer { center.end() }
        send(["type": "macActivity", "run": r.run ?? "", "terminal": r.terminal ?? "", "op": r.op.name, "target": target,
              "at": Self.iso8601.string(from: Date())])
        do {
            let (result, effect) = try await perform(r, cap: cap, open: openTarget, gen: gen)
            let completedTarget = r.op.name == "channel.open" ? try MacCapChannelSpec(r).completedAuditTarget(result) : target
            record(r, cap: cap, target: completedTarget, effect: effect, error: (result["exitCode"] as? Int).flatMap { $0 == 0 ? nil : MacCapError(.failed, "Mac 工具退出码 \($0)") }, overwrote: (result["overwrote"] as? Bool) == true, warning: result["warning"] as? String)
            return MacCapJSON.result(r.id, result, effect: effect)
        } catch let error as MacCapError {
            guard !stopped else { return MacCapJSON.error(r.id, error) }
            let failure = (center.existingPolicy(hostID)?.enabled == true) ? error : MacCapError(.disabled, "Mac 能力已关闭，操作已中止")
            record(r, cap: cap, target: target, effect: nil, error: failure)
            return MacCapJSON.error(r.id, failure)
        } catch {
            let wrapped = MacCapError(.failed, error.localizedDescription)
            guard !stopped else { return MacCapJSON.error(r.id, wrapped) }
            record(r, cap: cap, target: target, effect: nil, error: wrapped)
            return MacCapJSON.error(r.id, wrapped)
        }
    }

    /// Authenticated host-only PNG delivery. The normal clipboard policy is
    /// checked immediately before writing; audit records size, never PNG data.
    private func copyBrowserScreenshot(_ r: MacCapRequest) -> [String: Any] {
        let target = "\(r.int("bytes") ?? 0) 字节 PNG"
        do {
            guard !stopped, let policy = center.existingPolicy(hostID) else { throw MacCapError(.clipboardOff, "截图复制已取消") }
            try BrowserScreenshotCopy.authorize(policy)
            guard !Task.isCancelled else { throw MacCapError(.clipboardOff, "截图复制已取消") }
            let png = try BrowserScreenshotCopy.png(r.args)
            guard let image = NSBitmapImageRep(data: png), image.pixelsWide > 0, image.pixelsHigh > 0 else {
                throw MacCapError(.usage, "PNG 解码失败")
            }
            let item = NSPasteboardItem()
            guard item.setData(png, forType: .png) else { throw MacCapError(.failed, "无法准备 PNG 剪贴板") }
            NSPasteboard.general.clearContents()
            guard NSPasteboard.general.writeObjects([item]) else { throw MacCapError(.failed, "写入剪贴板失败") }
            let effect = MacCapEffect(.l0, "pasteboard")
            record(r, cap: .clipboard, target: target, effect: effect, error: nil)
            return MacCapJSON.result(r.id, ["copied": true, "bytes": png.count], effect: effect)
        } catch {
            let failure = error as? MacCapError ?? MacCapError(.failed, error.localizedDescription)
            record(r, cap: .clipboard, target: target, effect: nil, error: failure)
            return MacCapJSON.error(r.id, failure)
        }
    }

    /// The `ask` grant: a non-modal card plus a notification; 60 s without an
    /// answer is a refusal.
    private func ask(_ r: MacCapRequest, caps: [MacCapability], target: String) async throws {
        let (title, detail) = MacCapAskText.card(caller: r.caller, caps: caps, action: "\(Self.describe(r.op.name)) \(target)",
                                                 hostName: hostName, opensChannel: r.op.name == "channel.open")
        let names = caps.map(\.title).joined(separator: "、")
        let noticeID = "loom.maccap.ask.\(hostID.uuidString).\(r.id)"
        Notifier.post(title: title, body: detail, hostName: hostName, hostID: hostID, identifier: noticeID)
        defer { Notifier.withdraw([noticeID]) }
        let card = MacCapCard(title: title, detail: detail, choices: [
            .init(title: "拒绝", value: "deny", isDestructive: true),
            .init(title: "本次会话允许", value: "session"),
            .init(title: "允许", value: "once", isDefault: true),
        ], timeout: MacCapLimits.askTimeout)
        let running = Task { @MainActor in await card.result }
        let answer = await withTaskCancellationHandler { await running.value } onCancel: {
            Task { @MainActor in card.dismiss() }
        }
        guard !stopped, !Task.isCancelled, let current = center.existingPolicy(hostID),
              current.enabled, caps.allSatisfy({ current.grant($0) != .off }) else {
            throw MacCapError(.aborted, "Mac 能力授权已收紧")
        }
        switch answer {
        case "once": return
        // Only this caller, only this capability, only this connection (SEC-L2).
        case "session": for cap in caps { sessionGrants.allow(cap, caller: r.grantee) }
        case nil: throw MacCapError(.denied, "用户没有在 60 秒内允许（\(names)）")
        default: throw MacCapError(.denied, "用户拒绝了（\(names)）")
        }
    }

    private struct Box: @unchecked Sendable { let value: [String: Any] }

    private func perform(_ r: MacCapRequest, cap: MacCapability, open: MacCapOpenTarget?, gen: Int) async throws -> ([String: Any], MacCapEffect) {
        if r.op.name.hasPrefix("simulator.") {
            let result = try await MacSimulator.shared.request(owner: simulatorOwner, op: String(r.op.name.dropFirst("simulator.".count)), args: r.args,
                filePolicy: r.op.name == "simulator.install" ? filePolicy() : nil)
            return (result, MacCapEffect(.l0, "simulator", note: "仅操作工作区绑定的 iOS Simulator"))
        }
        switch r.op.name {
        case "run":
            guard let argv = r.args["argv"] as? [String], let timeout = r.int("timeoutMs"), (1...3600000).contains(timeout) else { throw MacCapError.usage("Mac 工具参数或超时无效") }
            guard !stopped, let policy = center.existingPolicy(hostID) else { throw MacCapError(.aborted, "操作已中止（连接中断）") }
            let path = try MacCapToolRule.resolve(r.requiredString("tool"), args: argv, rules: policy.toolRules, allowAll: policy.allowAllTools)
            guard gen == generation, !Task.isCancelled else { throw MacCapError(.aborted, "操作已中止（连接中断）") }
            let relay = MacCapRunRelay()
            runRelays[r.id] = relay
            let process = MacCapProcess(onStop: { relay.cancel() })
            let code = try await withTaskCancellationHandler {
                try await process.run(path: path, args: argv, timeout: Double(timeout) / 1000) { [weak self] stream, data in
                    try relay.emit(stream: stream, data: data) { seq, stream, data in
                        Task { @MainActor [weak self] in
                            guard let self, self.generation == gen, !self.stopped else { relay.cancel(); return }
                            self.send(["type": "run-output", "id": r.id, "seq": seq, "stream": stream, "data": data.base64EncodedString()])
                        }
                    }
                }
            } onCancel: { relay.cancel(); process.cancel() }
            var result: [String: Any] = ["exitCode": Int(code)]
            if let warning = process.outputWarning { result["warning"] = warning }
            return (result, MacCapEffect(.l0, "exec"))
        case "channel.open":
            return (try await channels.run(r), MacCapEffect(.l0, "gateway"))
        case let name where name.hasPrefix("fs."):
            let service = files
            let policy = filePolicy()
            let epoch = service.currentEpoch
            let work = Task.detached(priority: .userInitiated) {
                Box(value: try service.run(name, r, policy: policy, epoch: epoch))
            }
            if Task.isCancelled { work.cancel() }
            let box = try await withTaskCancellationHandler {
                try await work.value
            } onCancel: {
                work.cancel()
            }
            return (box.value, MacCapEffect(.l0, "file"))
        case "open":
            if r.string("in") != nil {
                throw MacCapError(.denied, "指定外部 App 打开可能切到前台；请在页面里点击「在 Mac 上打开」，电脑操作不会代你切换")
            }
            guard let open else { throw MacCapError.usage("open 需要 target") }
            return (try await self.open(open), MacCapEffect(.l0, "workspace_open", note: "已请求后台打开；App 是否显示窗口由它自身决定"))
        case "clip.get":
            let text = NSPasteboard.general.string(forType: .string)
            var result: [String: Any] = ["text": text.map { String($0.prefix(MacCapLimits.maxClipboard)) } ?? NSNull()]
            if let text, text.count > MacCapLimits.maxClipboard { result["truncated"] = true }
            return (result, MacCapEffect(.l0, "pasteboard"))
        case "clip.set":
            guard let text = r.string("text") else { throw MacCapError.usage("缺少参数 text") }
            guard text.utf8.count <= MacCapLimits.maxClipboard else { throw MacCapError(.tooLarge, "剪贴板内容超过 1 MiB") }
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString(text, forType: .string)
            return (["characters": text.count], MacCapEffect(.l0, "pasteboard"))
        case "notify":
            let title = String((r.string("title") ?? "Argo").prefix(200))
            let body = String((r.string("body") ?? "").prefix(1000))
            Notifier.post(title: title, body: body, hostName: hostName, hostID: hostID)
            return ([:], MacCapEffect(.l0, "notification"))
        case "device.status":
            return (await MacCapPhone.bridges(), MacCapEffect(.l0, "device"))
        case "device.pair-record":
            try await authorizePairRecord(r.requiredString("pairRecordID"))
            return ([:], MacCapEffect(.l0, "usbmux"))
        case "phone.doctor":
            return (await MacCapPhone.doctor(), MacCapEffect(.l0, "adb"))
        case "phone.start":
            return (try await MacCapPhone.startServer(), MacCapEffect(.l0, "adb"))
        default:
            let control = MacCapControl(refs: center.refs, indicator: center.highlighter)
            let outcome = try await control.run(r)
            return (outcome.result, outcome.effect)
        }
    }

    private func authorizePairRecord(_ id: String) async throws {
        let r = MacCapRequest(id: 0, op: MacCapOp.named("device.pair-record")!, run: nil, terminal: nil, args: [:])
        do {
            guard !stopped, let current = center.existingPolicy(hostID), current.enabled, current.grant(.phone) != .off, !Task.isCancelled else {
                throw MacCapError(.disabled, "Mac 能力已关闭")
            }
            if !pairRecordsAllowed {
                let gen = generation, epoch = pairEpoch
                let card = MacCapCard(title: "允许读取 iPhone 配对密钥？",
                    detail: "\(hostName) 要读取配对记录 \(id.prefix(100))。配对记录含设备密钥；默认拒绝，允许仅持续到本次连接结束。", choices: [
                        .init(title: "拒绝", value: "deny", isDefault: true, isDestructive: true),
                        .init(title: "本次会话允许", value: "session"),
                    ], timeout: MacCapLimits.askTimeout)
                let answer = await withTaskCancellationHandler { await card.result } onCancel: { Task { @MainActor in card.dismiss() } }
                guard answer == "session", !stopped, generation == gen, pairEpoch == epoch,
                      let after = center.existingPolicy(hostID), after.enabled, after.grant(.phone) != .off, !Task.isCancelled else {
                    throw MacCapError(.denied, "用户未允许读取 iPhone 配对密钥")
                }
                pairRecordsAllowed = true
            }
            record(r, cap: .phone, target: "配对记录 \(id.prefix(100))", effect: MacCapEffect(.l0, "usbmux"), error: nil)
        } catch {
            let failure = error as? MacCapError ?? MacCapError(.denied, "配对记录授权已取消")
            record(r, cap: .phone, target: "配对记录 \(id.prefix(100))", effect: nil, error: failure)
            throw failure
        }
    }

    private func filePolicy() -> MacCapFilePolicy {
        MacCapFilePolicy(home: FileManager.default.homeDirectoryForCurrentUser.path, roots: center.existingPolicy(hostID)?.fileRoots ?? [])
    }

    private func open(_ target: MacCapOpenTarget) async throws -> [String: Any] {
        let config = NSWorkspace.OpenConfiguration()
        config.activates = false
        config.addsToRecentItems = false
        switch target {
        case .url(let url):
            try await Self.open(url, config)
            return ["url": url.absoluteString]
        case .app(let name):
            guard let url = MacAppLocation.applicationURL(name) else { throw MacCapError(.notFound, "没有找到 App：\(name)") }
            let existing = NSWorkspace.shared.runningApplications.first {
                !$0.isTerminated && $0.bundleURL?.resolvingSymlinksInPath() == url.resolvingSymlinksInPath()
            }
            let opened = try await MacCapAppOpen.ensureRunning(existingPid: existing?.processIdentifier) {
                try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Int32, Error>) in
                    NSWorkspace.shared.openApplication(at: url, configuration: config) { app, error in
                        if let error { continuation.resume(throwing: MacCapError(.failed, "打开失败：\(error.localizedDescription)")) }
                        else if let app { continuation.resume(returning: app.processIdentifier) }
                        else { continuation.resume(throwing: MacCapError(.failed, "启动后没有返回 App 进程")) }
                    }
                }
            }
            return ["app": url.path, "pid": Int(opened.pid), "alreadyRunning": opened.alreadyRunning,
                    "note": opened.alreadyRunning ? "App 已在运行，没有重复打开；直接用 windows 或 tree 查看" : "已请求后台启动；App 的启动窗口由它自身决定"]

        case .path(let raw):
            let path = try filePolicy().resolveForOpen(raw)
            try await Self.open(URL(fileURLWithPath: path), config)
            return ["path": path]
        }
    }

    private static func open(_ url: URL, _ config: NSWorkspace.OpenConfiguration) async throws {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            NSWorkspace.shared.open(url, configuration: config) { _, error in
                if let error { continuation.resume(throwing: MacCapError(.failed, "打开失败：\(error.localizedDescription)")) } else { continuation.resume() }
            }
        }
    }

    // MARK: Audit

    private func record(_ r: MacCapRequest, cap: MacCapability, target: String, effect: MacCapEffect?, error: MacCapError?,
                        overwrote: Bool = false, warning: String? = nil) {
        guard !stopped, let savedHost = HostStore.shared.host(hostID) else { return }
        let result: String
        switch error?.code {
        case nil: result = overwrote ? "ok-overwrote" : "ok"
        case .denied?, .disabled?, .secureInput?, .clipboardOff?: result = "denied"
        default: result = "error"
        }
        let entry = MacCapAuditEntry(host: hostID.uuidString, hostName: savedHost.labeledName, caller: r.caller, terminal: r.terminal,
                                     capability: cap.rawValue, op: r.op.name, target: target, level: effect?.level.rawValue,
                                     via: effect?.via, result: result, code: error?.code.rawValue, error: error?.message,
                                     escalated: error?.escalation != nil || effect?.level == .l3, warning: warning)
        let log = center.audit
        let expectedGeneration = log.generation(for: entry.host)
        Task.detached(priority: .utility) { try? log.append(entry, expectedGeneration: expectedGeneration) }
    }

    /// What the call touches, without its contents.
    static func auditTarget(_ r: MacCapRequest) -> String {
        func s(_ key: String) -> String? { r.string(key).map { String($0.prefix(300)) } }
        switch r.op.name {
        case let name where name.hasPrefix("simulator."):
            return "工作区 \(s("workspace") ?? "") · \(s("udid") ?? s("session") ?? "设备清单")"
        case "run": return (s("tool") ?? "") + "（\((r.args["argv"] as? [String])?.count ?? 0) 个参数）"
        case "channel.open":
            return (try? MacCapChannelSpec(r).auditTarget) ?? s("name") ?? ""
        case "channel.close": return s("name") ?? ""
        case let name where name.hasPrefix("fs."): return s("path") ?? ""
        case "open": return s("target") ?? ""
        case "type":
            return "\(r.string("text")?.count ?? 0) 个字符 → " + Self.inputTarget(r)
        case "key": return (s("keys") ?? "") + " → " + Self.inputTarget(r)
        case "clip.set": return "\(r.string("text")?.count ?? 0) 个字符"
        case "notify": return s("title") ?? ""
        case "click":
            if let ref = s("ref") { return ref }
            let point = "\(r.double("x") ?? 0),\(r.double("y") ?? 0)"
            if let win = s("win") { return "窗口 \(win) @\(point)" }
            return point
        case "press", "setvalue": return s("ref") ?? ""
        default:
            if let target = s("target") { return target }
            return s("app") ?? ""
        }
    }

    private static func inputTarget(_ r: MacCapRequest) -> String {
        if let ref = r.string("ref") { return ref }
        if let win = r.string("win") { return "窗口 \(win)" }
        if let x = r.double("x"), let y = r.double("y") { return "\(x),\(y)" }
        return "前台"
    }

    static func describe(_ op: String) -> String {
        if op.hasPrefix("simulator.") { return "使用手机模拟器" }
        switch op {
        case "fs.ls": return "列出文件夹"
        case "fs.stat": return "查看文件信息"
        case "fs.read": return "读取文件"
        case "fs.write": return "写入文件"
        case "fs.find": return "查找文件"
        case "open": return "打开"
        case "clip.get": return "读取剪贴板"
        case "clip.set": return "写入剪贴板"
        case "notify": return "发送通知"
        case "run": return "运行 Mac 允许列表工具"
        case "phone.doctor", "phone.start": return "检查 / 启动 adb"
        case "channel.open": return "打开端口通道"
        case "channel.close": return "关闭端口通道"
        case "apps", "windows": return "查看 App 与窗口"
        case "tree": return "读取界面"
        case "screenshot": return "截取窗口"
        default: return "操作界面（\(op)）"
        }
    }
}

/// URLSession delegate that turns the transport close code into the MacCap
/// bridge callback on the main actor. A weak owner avoids a session/self
/// retain cycle.
private final class MacCapCloseRelay: NSObject, URLSessionWebSocketDelegate {
    weak var owner: MacCapHostBridge?

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask,
                    didCloseWith closeCode: URLSessionWebSocketTask.CloseCode,
                    reason: Data?) {
        let code = closeCode.rawValue
        let taskIdentifier = webSocketTask.taskIdentifier
        Task { @MainActor [weak owner] in
            owner?.socketClosed(code: code, taskIdentifier: taskIdentifier)
        }
    }
}
