import Foundation
import LoomKit

/// Dedicated Mac browser host connection (wire v2). The server owns the tab
/// catalog; this object owns the live WKWebView pages, the native user grant,
/// epoch/cancellation state, and never falls back to a server browser.
@MainActor
final class BrowserHostConnection {
    private let port: Int
    private let token: String
    private let tabs: BrowserTabsController
    private let session: URLSession
    private let closeRelay: BrowserCloseRelay
    private var task: URLSessionWebSocketTask?
    private var stopped = false
    private var exhausted = false
    private var generation = 0
    private var reconnectWork: DispatchWorkItem?
    private var readyDeadlineWork: DispatchWorkItem?
    private var stableWork: DispatchWorkItem?

    private var epoch = ""
    private var protocolVersion = 1
    private var handshake = BrowserHandshake()
    private var grantTtlMs = 15_000
    /// The loomd takes the global grant (hello `grantScopes` has "all").
    private var supportsAll = false
    private let access = BrowserAgentAccess.shared
    private var grant: BrowserGrant?
    private var pendingGrant: (token: String, workspace: String, readyRevision: Int)?
    private var commandTasks: [Int: Task<Void, Never>] = [:]
    private var deadlineTasks: [Int: Task<Void, Never>] = [:]
    private var commands = BrowserCommandBook()
    private var adoptions = BrowserAdoptionMap()
    private var sockets = BrowserSocketOwner()
    /// Open command id -> preallocated tab. Kept after a successful reply until
    /// the catalog commit, so cancel/revoke can still close that one page.
    private var openTabs: [Int: String] = [:]
    private var heartbeatTimer: Timer?
    private let reconnectPolicy: BrowserReconnectPolicy

    /// Called once when the three-failure budget is exhausted. LoomWindow
    /// presents an explicit retry action; the host never auto-regrants.
    var onExhausted: (() -> Void)?

    static let maxMessage = 16 * 1024 * 1024
    private static let jsonDecoder = JSONDecoder()

    private struct CatalogEnvelope: Decodable {
        let catalog: BrowserCatalog
    }

    private struct AdoptedTabEnvelope: Decodable {
        let tab: BrowserTab
    }

    private var ready: Bool { handshake.ready }

    init(port: Int, token: String, tabs: BrowserTabsController, recovery: BrowserReconnectPolicy) {
        self.port = port
        self.token = token
        self.tabs = tabs
        self.reconnectPolicy = recovery
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCache = nil
        let relay = BrowserCloseRelay()
        self.closeRelay = relay
        self.session = URLSession(configuration: config, delegate: relay, delegateQueue: nil)
        relay.owner = self
        wireTabsCallbacks()
    }

    private func wireTabsCallbacks() {
        tabs.onState = { [weak self] tab, state in self?.sendState(tab: tab, state: state) }
        tabs.onUserClose = { [weak self] tab, reason in self?.sendClosed(tab: tab, reason: reason) }
        tabs.onAdopt = { [weak self] request in self?.sendAdopt(request) }
        tabs.onUI = { [weak self] request in self?.sendUI(request) }
        tabs.onTakeoverIdle = { [weak self] tab, idle in
            guard let self, self.ready, !self.epoch.isEmpty else { return }
            self.send(["type": "takeoverIdle", "epoch": self.epoch, "tab": tab, "idle": idle])
        }
        // D66 修订: the toolbar's 允许/停止 Agent is the one global switch.
        tabs.onGrantRequest = { [weak self] ws in self?.allowEverywhere(requested: ws) }
        tabs.onGrantRevoke = { [weak self] _ in self?.access.setAllowed(false) }
        tabs.onDialog = { [weak self] notice in self?.sendDialog(notice) }
        tabs.onDialogClosed = { [weak self] notice in self?.sendDialogClosed(notice) }
        tabs.onDownload = { [weak self] notice in self?.sendDownload(notice) }
        tabs.onAgentDownload = { [weak self] notice, file, ws in
            guard let self, !self.stopped, self.ready, !self.epoch.isEmpty else { throw BrowserError("client_unavailable", "本地浏览器连接已结束") }
            let endpoint = try FileTransferEndpoint(port: self.port, token: self.token)
            _ = try await FileTransferRelay.uploadAgentDownload(file, name: notice.name, ws: ws, tab: notice.tab, id: notice.id,
                                                                epoch: self.epoch, to: endpoint)
        }
        tabs.onGrantAllow = { [weak self] ws in self?.allowEverywhere(requested: ws) }
        tabs.onTransferEndpoint = { [weak self] in
            guard let self, !self.stopped, self.ready else { return nil }
            return try? FileTransferEndpoint(port: self.port, token: self.token)
        }
        tabs.onLocalUpload = { [weak self] file, name in
            guard let self, !self.stopped else { throw BrowserError("client_unavailable", "本地浏览器连接已结束") }
            return try await FileTransferRelay.uploadLocal(file, name: name, to: FileTransferEndpoint(port: self.port, token: self.token))
        }
        tabs.onGrantDecline = { [weak self] id, reason in
            guard let self else { return }
            self.send(["type": "grantRequestResult", "epoch": self.epoch, "id": id, "allowed": false, "reason": reason])
        }
    }

    func start() {
        stopped = false
        access.listen(self) { [weak self] in self?.reconcileGrant() }
        exhausted = reconnectPolicy.isExhausted
        if exhausted {
            tabs.setHostState(connected: false, ready: false, grant: nil, reason: "failed")
            return
        }
        connect()
    }

    /// Explicit user retry after the automatic three-failure budget is spent.
    /// A stopped/replaced host cannot be revived.
    func retry() {
        guard exhausted, !stopped else { return }
        exhausted = false
        reconnectPolicy.manualRetry()
        tabs.setHostState(connected: false, ready: false, grant: nil, reason: "retrying")
        connect()
    }

    func stop(reason: String = "disconnect") {
        guard !stopped else { return }
        stopped = true
        access.stopListening(self)
        exhausted = false
        generation += 1
        adoptions.clear()
        sockets.clear()
        openTabs.removeAll()
        reconnectPolicy.stop()
        reconnectWork?.cancel(); reconnectWork = nil
        readyDeadlineWork?.cancel(); readyDeadlineWork = nil
        stableWork?.cancel(); stableWork = nil
        heartbeatTimer?.invalidate(); heartbeatTimer = nil
        revokeGrant(reason: reason, sendToServer: true)
        cancelAll(reason: "closed")
        task?.cancel(with: .goingAway, reason: nil)
        task = nil
        handshake.disconnected()
        session.invalidateAndCancel()
        tabs.hostStopped(reason: reason)
        tabs.detachHostCallbacks()
    }

    private func connect() {
        guard !stopped, !exhausted,
              let url = URL(string: "ws://127.0.0.1:\(port)/api/browser/host") else { return }
        generation += 1
        let gen = generation
        var request = URLRequest(url: url)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        request.timeoutInterval = 15
        let socket = session.webSocketTask(with: request)
        socket.maximumMessageSize = Self.maxMessage
        task = socket
        socket.resume()
        sockets.begin(generation: gen, taskIdentifier: socket.taskIdentifier)
        receive(socket, gen)
        scheduleReadyDeadline(gen)
    }

    private func receive(_ socket: URLSessionWebSocketTask, _ gen: Int) {
        socket.receive { [weak self] result in
            Task { @MainActor in
                guard let self, gen == self.generation, !self.stopped, !self.exhausted else { return }
                switch result {
                case .failure:
                    self.dropped(gen)
                case .success(let message):
                    if case .string(let text) = message { self.handle(text) }
                    if !self.stopped, !self.exhausted { self.receive(socket, gen) }
                }
            }
        }
    }

    private func scheduleReadyDeadline(_ gen: Int) {
        readyDeadlineWork?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self, gen == self.generation, !self.stopped, !self.exhausted,
                  self.task != nil, !self.handshake.ready else { return }
            self.dropped(gen)
        }
        readyDeadlineWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + BrowserHostTimeouts.ready, execute: work)
    }

    private func scheduleStableReset(_ gen: Int) {
        stableWork?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self, gen == self.generation, !self.stopped, !self.exhausted,
                  self.task != nil, self.handshake.ready else { return }
            // Only a validated protocol that stayed up for the short stable
            // window starts a new failure cycle. Brief/malformed links do not.
            self.reconnectPolicy.stableLink()
        }
        stableWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + BrowserHostTimeouts.stableLink, execute: work)
    }

    private func dropped(_ gen: Int, code: Int? = nil) {
        guard gen == self.generation, !stopped, !exhausted else { return }
        generation += 1
        readyDeadlineWork?.cancel(); readyDeadlineWork = nil
        stableWork?.cancel(); stableWork = nil
        adoptions.clear()
        sockets.dropCurrent()
        openTabs.removeAll()
        task?.cancel(with: .abnormalClosure, reason: nil)
        task = nil
        heartbeatTimer?.invalidate(); heartbeatTimer = nil
        handshake.disconnected()
        clearGrant(reason: "disconnect", sendToServer: false)
        cancelAll(reason: "disconnect")
        tabs.hostStopped(reason: "disconnect")
        handleReconnect(reconnectPolicy.transportClosed(code: code))
    }

    private func handleReconnect(_ action: BrowserReconnectPolicy.Action) {
        switch action {
        case .stopped:
            stop(reason: "replaced")
        case .exhausted:
            exhausted = true
            reconnectWork?.cancel(); reconnectWork = nil
            adoptions.clear()
            tabs.setHostState(connected: false, ready: false, grant: nil, reason: "failed")
            tabs.hostStopped(reason: "failed")
            onExhausted?()
        case .reconnect(let delay):
            reconnectWork?.cancel()
            let work = DispatchWorkItem { [weak self] in
                guard let self, !self.stopped, !self.exhausted, self.task == nil else { return }
                self.reconnectWork = nil
                self.connect()
            }
            reconnectWork = work
            DispatchQueue.main.asyncAfter(deadline: .now() + delay, execute: work)
        }
    }

    /// Called by the URLSession WebSocket delegate. Close 4000 must stop even
    /// when the preceding `replaced` JSON frame never reached this process.
    fileprivate func socketClosed(code: Int, taskIdentifier: Int) {
        if BrowserReconnectPolicy.isPermanentClose(code) {
            // Current socket, or the one immediately dropped while a retry is
            // pending. Once a newer socket is registered, an old 4000 is
            // superseded and must not tear down the healthy link.
            if sockets.ownsPermanentClose(taskIdentifier: taskIdentifier) {
                stop(reason: "replaced")
            }
            return
        }
        // A normal close from an already-replaced socket must not tear down the
        // current connection, and the receive failure may have handled this
        // generation already. Never count one disconnect as two failures.
        guard let owned = sockets.current, owned.taskIdentifier == taskIdentifier,
              owned.generation == generation, let current = task,
              current.taskIdentifier == taskIdentifier, !stopped, !exhausted else { return }
        dropped(generation, code: code)
    }

    // MARK: Receive

    private func handle(_ text: String) {
        guard let object = BrowserFrames.decode(text), let type = object["type"] as? String else { return }
        switch type {
        case "hello": handleHello(object, raw: text)
        case "catalog": handleCatalog(object, raw: text)
        case "grantState": handleGrantState(object)
        case "heartbeatAck": handleHeartbeatAck(object)
        case "historyRejected":
            guard object["epoch"] as? String == epoch,
                  object["token"] as? String == grant?.token,
                  let ws = object["ws"] as? String, grant?.covers(ws) == true,
                  let tab = object["tab"] as? String, let op = object["op"] as? String,
                  let error = object["error"] as? String else { return }
            tabs.recordRejectedHistory(tab: tab, ws: ws, op: op, ref: object["ref"] as? String ?? "", error: error)
        case "command": handleCommand(object)
        case "cancel": handleCancel(object)
        case "closedAck": handleClosedAck(object)
        case "uiResult": handleUIResult(object)
        case "rollback": handleRollback(object)
        case "adopted": handleAdopted(object, raw: text)
        case "adoptError": handleAdoptError(object)
        case "grantRequest":
            // Already allowed everywhere: answer without a card (an older
            // loomd asks per workspace; a current one is granted on ready).
            if access.allowed, !access.suspended, let ws = object["workspace"] as? String {
                reconcileGrant(requested: ws)
                break
            }
            guard (object["epoch"] as? String) == epoch else { return }
            tabs.showGrantRequest(object)
        case "grantRequestCancel":
            guard (object["epoch"] as? String) == epoch, let id = object["id"] as? String else { return }
            tabs.cancelGrantRequest(id: id)
        case "replaced":
            revokeGrant(reason: "replaced", sendToServer: false)
            tabs.setHostState(connected: false, ready: false, grant: nil, reason: "replaced")
            stop(reason: "replaced")
        default:
            break
        }
    }

    private func handleHello(_ object: [String: Any], raw: String) {
        guard let epoch = object["epoch"] as? String, !epoch.isEmpty,
              let catalog = try? Self.jsonDecoder.decode(CatalogEnvelope.self, from: Data(raw.utf8)).catalog else { return }
        let protocolVersion = (object["protocol"] as? Int) ?? 1
        guard protocolVersion == 1 else { return }
        self.epoch = epoch
        self.protocolVersion = protocolVersion
        supportsAll = BrowserGrantPlan.supportsAll(hello: object)
        cancelAll(reason: "epoch")
        adoptions.clear()
        openTabs.removeAll()
        heartbeatTimer?.invalidate(); heartbeatTimer = nil
        readyDeadlineWork?.cancel(); readyDeadlineWork = nil
        handshake.reset()
        grant = nil
        pendingGrant = nil
        tabs.hostStopped(reason: "replaced")
        if let deadlines = object["deadlines"] as? [String: Any],
           let ttl = (deadlines["grantTtlMs"] as? NSNumber)?.intValue, ttl > 0 {
            grantTtlMs = ttl
        }
        tabs.setHostState(connected: true, ready: false, grant: nil, reason: "")
        let applied = apply(catalog) {
            let readyRevision = handshake.start(revision: catalog.revision)
            send(["type": "ready", "protocol": protocolVersion, "epoch": epoch,
                  "revision": readyRevision, "claims": true, "hostID": tabs.hostID.uuidString.lowercased()])
        }
        guard applied else { return }
        scheduleStableReset(generation)
        reconcileGrant()
    }

    private func handleCatalog(_ object: [String: Any], raw: String) {
        guard let epoch = object["epoch"] as? String, epoch == self.epoch,
              let catalog = try? Self.jsonDecoder.decode(CatalogEnvelope.self, from: Data(raw.utf8)).catalog,
              catalog.revision >= handshake.revision else { return }
        var sentReady = false
        let applied = apply(catalog) {
            if let readyRevision = handshake.catalog(revision: catalog.revision) {
                sentReady = true
                send(["type": "ready", "protocol": protocolVersion, "epoch": epoch,
                      "revision": readyRevision, "claims": true, "hostID": tabs.hostID.uuidString.lowercased()])
            }
        }
        guard applied else { return }
        if sentReady {
            tabs.resyncLiveTabs()
        }
        reconcileGrant()
    }

    private func apply(_ catalog: BrowserCatalog, beforeReceipt: () -> Void) -> Bool {
        let applied = tabs.applyCatalog(catalog, epoch: epoch)
        if applied {
            beforeReceipt()
            // This receipt carries no event content. loomd owns the checked
            // handoff/reuse transitions and persists them only for this epoch.
            send(["type": "catalogApplied", "epoch": epoch, "hostID": tabs.hostID.uuidString.lowercased(),
                  "revision": catalog.revision])
            pruneOpenTabs()
            if handshake.ready {
                tabs.setHostState(connected: true, ready: true, grant: grant, reason: "")
            }
        }
        return applied
    }

    /// A committed catalog tab is no longer an uncommitted Agent page.
    private func pruneOpenTabs() {
        openTabs = openTabs.filter { tabs.catalog.tab($0.value) == nil }
    }

    private func handleGrantState(_ object: [String: Any]) {
        guard let epoch = object["epoch"] as? String, epoch == self.epoch else { return }
        let active = (object["active"] as? Bool) ?? false
        handshake.observeGrantState(active: active)
        let token = object["token"] as? String
        let workspace = object["workspace"] as? String ?? ""
        let reason = object["reason"] as? String ?? ""
        if active, let token {
            if let pending = pendingGrant, pending.token == token, pending.workspace == workspace {
                let ttlNanos = UInt64(max(1, grantTtlMs)) * 1_000_000
                let next = BrowserGrant(epoch: epoch, token: token, workspace: workspace,
                                        expiresAtUptime: DispatchTime.now().uptimeNanoseconds + ttlNanos)
                grant = next
                pendingGrant = nil
                startHeartbeat()
                tabs.setHostState(connected: true, ready: true, grant: next, reason: "")
            } else if let current = grant, current.token == token {
                // Duplicate ack for the grant we already hold; refresh its
                // monotonic TTL without disturbing a newer pending request.
                let ttlNanos = UInt64(max(1, grantTtlMs)) * 1_000_000
                grant?.expiresAtUptime = DispatchTime.now().uptimeNanoseconds + ttlNanos
                tabs.setHostState(connected: true, ready: true, grant: grant, reason: "")
            }
            // An ack for some older token is ignored: it must never replace or
            // clear the current grant.
        } else if token == nil || pendingGrant?.token == token || grant?.token == token {
            let rejectedPending = (token == nil || pendingGrant?.token == token) ? pendingGrant : nil
            let shouldRetry = rejectedPending.map {
                handshake.shouldRetryPendingGrant(reason: reason, issuedAtReadyRevision: $0.readyRevision)
            } ?? false
            clearGrant(reason: shouldRetry ? "" : reason, sendToServer: false)
            if shouldRetry, let rejectedPending {
                reconcileGrant(requested: supportsAll ? nil : rejectedPending.workspace)
            }
        }
    }

    private func handleHeartbeatAck(_ object: [String: Any]) {
        guard let epoch = object["epoch"] as? String, epoch == self.epoch,
              let token = object["token"] as? String, grant?.token == token else { return }
        let ttlNanos = UInt64(max(1, grantTtlMs)) * 1_000_000
        grant?.expiresAtUptime = DispatchTime.now().uptimeNanoseconds + ttlNanos
        tabs.setHostState(connected: true, ready: true, grant: grant, reason: "")
    }

    // MARK: Grant

    /// The user allowed Agents (card or toolbar): the global switch turns on
    /// for every host; an older loomd also gets the workspace it asked for.
    private func allowEverywhere(requested ws: String) {
        access.setAllowed(true)
        reconcileGrant(requested: ws)
    }

    /// Bring this connection's grant in line with the global decision.
    @discardableResult
    private func reconcileGrant(requested: String? = nil) -> BrowserGrantAction {
        let action = BrowserGrantPlan.reconcile(allowed: access.allowed, suspended: access.suspended,
                                                ready: !stopped && ready && !epoch.isEmpty, supportsAll: supportsAll,
                                                held: pendingGrant?.workspace ?? grant?.workspace, requested: requested)
        switch action {
        case .none: break
        case .grantAll: allowGrant(ws: BrowserGrant.allWorkspaces)
        case .grantWorkspace(let ws): allowGrant(ws: ws)
        case .revoke: revokeGrant(reason: access.suspension ?? "user")
        }
        return action
    }

    /// A grant for `ws` (or every workspace) on this connection. A grant for
    /// another scope is replaced (the server fails that grant's in-flight
    /// commands as switched).
    private func allowGrant(ws: String) {
        guard ready, pendingGrant == nil, grant?.workspace != ws else { return }
        if grant != nil { clearGrant(reason: "", sendToServer: false) }
        let token = "g_" + UUID().uuidString.lowercased()
        pendingGrant = (token, ws, handshake.readySentRevision)
        send(["type": "grant", "epoch": epoch, "token": token, "workspace": ws])
    }

    private func revokeGrant(reason: String, sendToServer: Bool = true) {
        if sendToServer {
            if let grant {
                send(["type": "revoke", "epoch": epoch, "token": grant.token, "reason": normalizedReason(reason)])
            } else if let pendingGrant {
                // The user may revoke while the native grant ack is in flight;
                // the ordered socket still lets the server clear that token.
                send(["type": "revoke", "epoch": epoch, "token": pendingGrant.token, "reason": normalizedReason(reason)])
            }
        }
        clearGrant(reason: reason, sendToServer: false)
    }

    private func clearGrant(reason: String, sendToServer: Bool) {
        heartbeatTimer?.invalidate(); heartbeatTimer = nil
        pendingGrant = nil
        guard grant != nil || sendToServer else {
            tabs.setHostState(connected: task != nil, ready: ready, grant: nil, reason: reason)
            return
        }
        grant = nil
        cancelAll(reason: "revoked")
        tabs.setHostState(connected: task != nil, ready: ready, grant: nil, reason: reason)
    }

    private func normalizedReason(_ reason: String) -> String {
        switch reason {
        case "user", "lock", "sleep", "quit", "disconnect", "replaced": return reason
        default: return "user"
        }
    }

    private func startHeartbeat() {
        heartbeatTimer?.invalidate()
        let timer = Timer(timeInterval: 5, repeats: true) { [weak self] _ in
            Task { @MainActor in
                guard let self, let grant = self.grant else { return }
                let now = DispatchTime.now().uptimeNanoseconds
                guard now < grant.expiresAtUptime else {
                    self.clearGrant(reason: "expired", sendToServer: false)
                    return
                }
                self.send(["type": "heartbeat", "epoch": self.epoch, "token": grant.token,
                           "workspace": grant.workspace])
            }
        }
        heartbeatTimer = timer
        heartbeatTimer?.tolerance = 0.5 // MAC-12: 10 % of the interval
        RunLoop.main.add(timer, forMode: .common)
    }

    // MARK: Commands

    private func handleCommand(_ object: [String: Any]) {
        handshake.settleInitial()
        guard let command = BrowserCommand.parse(object) else {
            if let id = (object["id"] as? NSNumber)?.intValue {
                reply(id: id, error: BrowserError.badArgs("命令格式不对"))
            }
            return
        }
        let admitted: BrowserActiveCommand
        switch BrowserCommandAdmission.admit(
            command, epoch: epoch, ready: ready,
            appliedRevision: tabs.catalogRevision, grant: grant,
            tabs: tabs.catalog.tabs, now: DispatchTime.now().uptimeNanoseconds,
            book: &commands) {
        case .failure(let error):
            if error.code == "catalog_stale" {
                send(["type": "resync", "epoch": epoch, "revision": tabs.catalogRevision])
            }
            reply(command, error: error)
            return
        case .success(let record):
            admitted = record
        }
        if admitted.isOpen, let tab = admitted.tab { openTabs[admitted.id] = tab }
        let deadline = admitted.deadlineUptime
        let gate = BrowserGate(deadline: deadline) { [weak self] in
            guard let self else { throw BrowserError.cancelled }
            guard !Task.isCancelled, self.commands.record(command.id) != nil else {
                throw BrowserError.cancelled
            }
            if let error = BrowserAuthorization.continuation(
                command: command, epoch: self.epoch, ready: self.ready,
                grant: self.grant, tabs: self.tabs.catalog.tabs,
                now: DispatchTime.now().uptimeNanoseconds) {
                throw error
            }
        }
        let task = Task { @MainActor [weak self] in
            guard let self else { return }
            // One automation runner per command: concurrent commands never
            // share the cancellation gate of another tab/workspace.
            let automation = BrowserAutomation(tabs: self.tabs,
                                               transfer: try? FileTransferEndpoint(port: self.port, token: self.token))
            automation.onActivity = { [weak self] run, tab, op in
                self?.tabs.pushActivity(run: run, tab: tab, op: op)
            }
            let result = await automation.run(command, gate: gate)
            guard !Task.isCancelled, self.commands.record(command.id) != nil,
                  command.epoch == self.epoch else {
                // No reply will be sent. Never leave an uncommitted Agent page
                // behind after cancel/revoke/epoch loss.
                if command.op == "open", let tab = admitted.tab {
                    self.tabs.closeUncommitted(tab)
                    self.openTabs[command.id] = nil
                }
                self.finishCommand(command.id)
                return
            }
            switch result {
            case .success(let value):
                do {
                    // The last await may have outlived the local TTL/deadline.
                    // Recheck the exact command gate immediately before a
                    // success reply can commit any server-side state.
                    try gate.check()
                } catch let error as BrowserError {
                    if command.op == "open", let tab = admitted.tab {
                        self.tabs.closeUncommitted(tab)
                        self.openTabs[command.id] = nil
                    }
                    self.reply(command, error: error)
                    self.finishCommand(command.id)
                    return
                } catch {
                    if command.op == "open", let tab = admitted.tab {
                        self.tabs.closeUncommitted(tab)
                        self.openTabs[command.id] = nil
                    }
                    self.reply(command, error: BrowserError("failed", "最终权限检查失败"))
                    self.finishCommand(command.id)
                    return
                }
                self.reply(command, result: value)
            case .failure(let error):
                self.openTabs[command.id] = nil
                self.reply(command, error: error)
            }
            self.finishCommand(command.id)
        }
        commandTasks[command.id] = task
        scheduleDeadline(admitted)
    }

    private func scheduleDeadline(_ record: BrowserActiveCommand) {
        deadlineTasks[record.id]?.cancel()
        let now = DispatchTime.now().uptimeNanoseconds
        let nanos = record.deadlineUptime > now ? record.deadlineUptime - now : 0
        let task = Task { @MainActor [weak self] in
            try? await Task.sleep(nanoseconds: nanos)
            guard !Task.isCancelled else { return }
            self?.deadlineReached(record.id)
        }
        deadlineTasks[record.id] = task
    }

    private func deadlineReached(_ id: Int) {
        guard let record = commands.cancel(id), record.epoch == epoch else { return }
        deadlineTasks[id]?.cancel(); deadlineTasks[id] = nil
        commandTasks[id]?.cancel(); commandTasks[id] = nil
        openTabs[id] = nil
        if record.isOpen, let tab = record.tab { tabs.closeUncommitted(tab) }
        reply(id: id, error: BrowserError("timeout", "命令超过本地 deadline"))
    }

    private func finishCommand(_ id: Int) {
        commands.finish(id)
        commandTasks[id] = nil
        deadlineTasks[id]?.cancel(); deadlineTasks[id] = nil
    }

    private func handleClosedAck(_ object: [String: Any]) {
        guard let epoch = object["epoch"] as? String, epoch == self.epoch,
              let tab = object["tab"] as? String else { return }
        let ok = (object["ok"] as? Bool) ?? false
        handshake.observeClosedAck(ok: ok, code: object["code"] as? String ?? "")
        tabs.closedAck(tab: tab, ok: ok,
                       error: object["error"] as? String)
    }

    private func handleUIResult(_ object: [String: Any]) {
        guard let epoch = object["epoch"] as? String, epoch == self.epoch,
              let requestId = object["requestId"] as? String else { return }
        let ok = (object["ok"] as? Bool) ?? false
        handshake.observeUIResult(ok: ok, code: object["code"] as? String ?? "")
        tabs.uiResult(requestId: requestId, ok: ok,
                      error: object["error"] as? String)
    }

    private func handleRollback(_ object: [String: Any]) {
        guard let epoch = object["epoch"] as? String, epoch == self.epoch,
              let tab = object["tab"] as? String else { return }
        guard tabs.catalog.tab(tab) == nil else { return }
        if let id = (object["id"] as? NSNumber)?.intValue {
            _ = commands.cancel(id)
            deadlineTasks[id]?.cancel(); deadlineTasks[id] = nil
            commandTasks[id]?.cancel(); commandTasks[id] = nil
            openTabs[id] = nil
        }
        openTabs = openTabs.filter { $0.value != tab }
        tabs.closeUncommitted(tab)
    }

    private func handleCancel(_ object: [String: Any]) {
        guard let id = (object["id"] as? NSNumber)?.intValue,
              (object["epoch"] as? String) == epoch else { return }
        if let record = commands.cancel(id) {
            deadlineTasks[id]?.cancel(); deadlineTasks[id] = nil
            commandTasks[id]?.cancel(); commandTasks[id] = nil
            if record.isOpen, let tab = record.tab { tabs.closeUncommitted(tab) }
        } else if let tab = openTabs[id] {
            // The successful reply already finished the command record; the
            // server may still cancel before catalog commit.
            tabs.closeUncommitted(tab)
        }
        openTabs[id] = nil
    }

    private func cancelAll(reason: String) {
        _ = reason
        let cancelled = commands.cancelAll()
        for record in cancelled {
            deadlineTasks[record.id]?.cancel(); deadlineTasks[record.id] = nil
            commandTasks[record.id]?.cancel(); commandTasks[record.id] = nil
            if record.isOpen, let tab = record.tab { tabs.closeUncommitted(tab) }
        }
        commandTasks.removeAll()
        deadlineTasks.removeAll()
        // A successful open reply may already have finished its command record.
        // Local revoke/epoch/disconnect still drops every uncommitted page.
        tabs.abandonUncommitted()
        openTabs.removeAll()
    }

    private func reply(_ command: BrowserCommand, result: Any) {
        send(BrowserFrames.result(command.id, epoch: epoch, result: result))
    }
    private func reply(_ command: BrowserCommand, error: BrowserError) {
        send(BrowserFrames.error(command.id, epoch: epoch, error))
    }
    private func reply(id: Int, error: BrowserError) {
        send(["type": "reply", "id": id, "epoch": epoch, "ok": false, "error": error.message, "code": error.code])
    }

    // MARK: Page bridge callbacks

    private func sendState(tab: String, state: BrowserTabState) {
        guard !stopped, ready, !epoch.isEmpty else { return }
        send(["type": "state", "epoch": epoch, "tab": tab, "seq": state.seq,
              "fields": ["url": state.url, "title": state.title, "loading": state.loading,
                         "canGoBack": state.canGoBack, "canGoForward": state.canGoForward,
                         "takeover": state.takeover]])
    }

    private func sendClosed(tab: String, reason: String) {
        guard !stopped, ready, !epoch.isEmpty, task != nil else {
            tabs.closedAck(tab: tab, ok: false, error: BrowserError.hostNotReady.message)
            return
        }
        send(["type": "closed", "epoch": epoch, "tab": tab, "reason": reason])
    }

    private func sendDialog(_ notice: BrowserDialogNotice) {
        guard !stopped, ready, !epoch.isEmpty else { return }
        var message: [String: Any] = [
            "type": "dialog", "epoch": epoch, "tab": notice.tab, "id": notice.id,
            "kind": notice.kind, "message": String(notice.message.prefix(64 * 1024)),
            "autoHandled": false,
        ]
        if let prompt = notice.defaultPrompt {
            message["defaultPrompt"] = String(prompt.prefix(64 * 1024))
        }
        send(message)
    }

    private func sendDialogClosed(_ notice: BrowserDialogClosed) {
        guard !stopped, ready, !epoch.isEmpty else { return }
        send(["type": "dialogClosed", "epoch": epoch, "tab": notice.tab,
              "id": notice.id, "accepted": notice.accepted])
    }

    private func sendDownload(_ notice: BrowserDownloadNotice) {
        guard !stopped, ready, !epoch.isEmpty else { return }
        var message: [String: Any] = ["type": "download", "epoch": epoch, "tab": notice.tab, "id": notice.id,
                                      "name": String(notice.name.prefix(4096)), "state": notice.state,
                                      "receivedBytes": notice.received, "totalBytes": notice.total]
        if notice.agent {
            message["agent"] = true
            if let error = notice.error { message["error"] = String(error.prefix(500)) }
        }
        send(message)
    }

    private func sendAdopt(_ request: BrowserAdoptRequest) {
        guard ready, !epoch.isEmpty else {
            tabs.rejectProvisional(request.provisional, epoch: epoch, code: "host_not_ready", error: BrowserError.hostNotReady.message)
            return
        }
        adoptions.begin(requestId: request.requestId, provisional: request.provisional)
        var message: [String: Any] = [
            "type": "adopt", "requestId": request.requestId, "epoch": epoch,
            "provisional": request.provisional, "ws": request.ws, "url": request.url,
            "user": request.user,
        ]
        if let opener = request.opener { message["opener"] = opener }
        if let group = request.group { message["group"] = group }
        if let claim = request.claim { message["claim"] = claim }
        send(message)
    }

    private func sendUI(_ request: BrowserUIRequest) {
        guard ready, !epoch.isEmpty else {
            tabs.uiResult(requestId: request.requestId, ok: false, error: BrowserError.hostNotReady.message)
            return
        }
        var message: [String: Any] = [
            "type": "ui", "requestId": request.requestId, "epoch": epoch,
            "action": request.action, "ws": request.ws,
        ]
        if let tab = request.tab { message["tab"] = tab }
        if let tabs = request.tabs { message["tabs"] = tabs }
        if let name = request.name { message["name"] = name }
        if let active = request.active { message["active"] = active }
        send(message)
    }

    private func handleAdopted(_ object: [String: Any], raw: String) {
        guard let provisional = resolveAdoption(object) else { return }
        guard let epoch = object["epoch"] as? String, epoch == self.epoch,
              let tab = try? Self.jsonDecoder.decode(AdoptedTabEnvelope.self, from: Data(raw.utf8)).tab else {
            tabs.rejectProvisional(provisional, epoch: self.epoch, code: "epoch",
                                   error: "标签确认来自已经结束的连接")
            return
        }
        tabs.adopt(provisional: provisional, tab: tab, epoch: epoch)
    }

    private func handleAdoptError(_ object: [String: Any]) {
        guard let provisional = resolveAdoption(object) else { return }
        let code = object["code"] as? String ?? "failed"
        let error = object["error"] as? String ?? "未能接入浏览器标签"
        guard let epoch = object["epoch"] as? String, epoch == self.epoch else {
            tabs.rejectProvisional(provisional, epoch: self.epoch, code: "epoch",
                                   error: "标签接入结果来自已经结束的连接")
            return
        }
        tabs.rejectProvisional(provisional, epoch: epoch, code: code, error: error)
    }

    /// Exact requestId+provisional correlation. A response that matches no
    /// outstanding request is ignored; one that names a known provisional but a
    /// wrong request closes only that provisional and never adopts a tab.
    private func resolveAdoption(_ object: [String: Any]) -> String? {
        switch adoptions.resolve(requestId: object["requestId"] as? String,
                                 provisional: object["provisional"] as? String) {
        case .matched(let provisional):
            return provisional
        case .stale(let provisional):
            tabs.rejectProvisional(provisional, epoch: self.epoch, code: "epoch",
                                   error: "adoption response did not match its request")
            return nil
        case .unknown:
            return nil
        }
    }

    // MARK: Send

    private func send(_ object: [String: Any]) {
        guard let socket = task, let text = BrowserFrames.encode(object) else { return }
        let gen = generation
        socket.send(.string(text)) { [weak self] error in
            guard error != nil else { return }
            Task { @MainActor in self?.dropped(gen) }
        }
    }
}

/// URLSession delegate that turns the transport close code into the host state
/// machine callback on the main actor. A weak owner avoids a session/self
/// retain cycle.
private final class BrowserCloseRelay: NSObject, URLSessionWebSocketDelegate {
    weak var owner: BrowserHostConnection?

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
