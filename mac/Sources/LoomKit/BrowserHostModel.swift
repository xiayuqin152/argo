import Dispatch
import Foundation

/// A group close binds a request-time native snapshot to one successful HTTP
/// commit. Absence in that commit can close only captured instances; explicit
/// deleted members also cover a late hello the native catalog has not seen yet.
/// Neither URL nor socket epoch is tab identity. This never replaces the catalog.
public struct BrowserGroupClosures: Sendable {
    private struct Instance: Hashable, Sendable {
        let id: String
        let created: String
        init(_ tab: BrowserTab) { id = tab.id; created = tab.created ?? "" }
        init(id: String, created: String) { self.id = id; self.created = created }
    }
    private struct Snapshot: Sendable {
        let ws: String
        let group: String
        let tabs: Set<Instance>
    }
    private struct Receipt: Equatable, Sendable {
        let ws: String
        let group: String
        let epoch: String
        let revision: Int
        let tabs: Set<Instance>
        func matches(_ tab: BrowserTab) -> Bool {
            tab.ws == ws && tab.group == group && tabs.contains(Instance(tab))
        }
    }
    private var snapshots: [String: Snapshot] = [:]
    private var receipts: [Receipt] = []
    private var closed: Set<String> = []

    public init() {}

    public mutating func prepare(_ body: [String: Any], catalog: BrowserCatalog) -> Bool {
        guard let id = body["requestId"] as? String, !id.isEmpty, snapshots[id] == nil,
              let ws = body["ws"] as? String, !ws.isEmpty,
              let group = body["group"] as? String, !group.isEmpty else { return false }
        snapshots[id] = Snapshot(ws: ws, group: group, tabs: Set(catalog.tabs
            .filter { $0.ws == ws && $0.group == group }.map(Instance.init)))
        return true
    }

    private func snapshot(_ body: [String: Any]) -> (String, Snapshot)? {
        guard let id = body["requestId"] as? String, let snapshot = snapshots[id],
              body["ws"] as? String == snapshot.ws, body["group"] as? String == snapshot.group else { return nil }
        return (id, snapshot)
    }

    @discardableResult
    public mutating func cancel(_ body: [String: Any]) -> Bool {
        guard let (id, _) = snapshot(body) else { return false }
        snapshots[id] = nil
        return true
    }

    public mutating func cancelAll() { snapshots.removeAll() }

    public func hasSnapshot(_ body: [String: Any]) -> Bool { snapshot(body) != nil }

    private static func instances(_ value: Any?) -> Set<Instance>? {
        guard let members = value as? [[String: Any]] else { return nil }
        var ids: Set<String> = []
        var result: Set<Instance> = []
        for member in members {
            guard let id = member["id"] as? String, !id.isEmpty,
                  let created = member["created"] as? String, ids.insert(id).inserted else { return nil }
            result.insert(Instance(id: id, created: created))
        }
        return result
    }

    /// nil rejects an unprepared, mismatched or malformed confirmation. Even a
    /// malformed response consumes its matching snapshot; it cannot leak it or
    /// grant a later message authority to infer absence from another commit.
    public mutating func confirm(_ body: [String: Any], catalog: BrowserCatalog) -> [String]? {
        guard let (id, snapshot) = snapshot(body) else { return nil }
        defer { snapshots[id] = nil }
        guard let closure = body["closure"] as? [String: Any],
              let epoch = closure["epoch"] as? String,
              let revision = closure["revision"] as? Int, revision > 0,
              var tabs = Self.instances(closure["tabs"]),
              let live = Self.instances(closure["live"]),
              Set(tabs.map(\.id)).isDisjoint(with: live.map(\.id)) else { return nil }
        tabs.formUnion(snapshot.tabs.subtracting(live))
        let receipt = Receipt(ws: snapshot.ws, group: snapshot.group, epoch: epoch, revision: revision, tabs: tabs)
        if !tabs.isEmpty, !receipts.contains(receipt) { receipts.append(receipt) }
        let ids = catalog.tabs.filter { receipt.matches($0) && !closed.contains($0.id) }.map(\.id)
        closed.formUnion(ids)
        return ids
    }

    public func contains(_ id: String) -> Bool { closed.contains(id) }

    public mutating func reconcile(_ catalog: BrowserCatalog, epoch: String) {
        receipts.removeAll { !$0.epoch.isEmpty && $0.epoch == epoch && catalog.revision >= $0.revision }
        closed = Set(catalog.tabs.filter { tab in receipts.contains { $0.matches(tab) } }.map(\.id))
    }
}

/// Outstanding provisional popup requests. A response must match both the
/// request id and provisional id; old-epoch/unknown responses can only close
/// that provisional, never adopt a tab.
public enum BrowserAdoptionMatch: Equatable, Sendable {
    case matched(provisional: String)
    case stale(provisional: String)
    case unknown
}

public struct BrowserAdoptionMap: Equatable, Sendable {
    private var pending: [String: String] = [:]

    public init() {}

    public mutating func begin(requestId: String, provisional: String) {
        pending[requestId] = provisional
    }

    public mutating func resolve(requestId: String?, provisional: String?) -> BrowserAdoptionMatch {
        guard let provisional else { return .unknown }
        if let requestId, pending[requestId] == provisional {
            pending[requestId] = nil
            return .matched(provisional: provisional)
        }
        if let key = pending.first(where: { $0.value == provisional })?.key {
            pending[key] = nil
            return .stale(provisional: provisional)
        }
        return .unknown
    }

    public mutating func clear() {
        pending.removeAll()
    }

    public var isEmpty: Bool { pending.isEmpty }
}

/// The live WebSocket ownership. Ordinary close callbacks are accepted only
/// for the task that is currently connected; a late close from the previous
/// socket after a reconnect cannot tear down the healthy link.
public struct BrowserSocketOwner: Equatable, Sendable {
    private var generation: Int?
    private var taskIdentifier: Int?
    private var droppedGeneration: Int?
    private var droppedTaskIdentifier: Int?

    public init() {}

    public mutating func begin(generation: Int, taskIdentifier: Int) {
        self.generation = generation
        self.taskIdentifier = taskIdentifier
        // A new connection supersedes the prior socket for permanent-close
        // ownership immediately.
        droppedGeneration = nil
        droppedTaskIdentifier = nil
    }

    /// The current socket failed before a reconnect was registered. Keep its
    /// identity as the immediately dropped socket so a late 4000 can still be
    /// terminal; a later begin() supersedes it.
    public mutating func dropCurrent() {
        droppedGeneration = generation
        droppedTaskIdentifier = taskIdentifier
        generation = nil
        taskIdentifier = nil
    }

    public mutating func clear() {
        generation = nil
        taskIdentifier = nil
        droppedGeneration = nil
        droppedTaskIdentifier = nil
    }

    public func owns(taskIdentifier: Int) -> Bool {
        self.taskIdentifier == taskIdentifier
    }

    /// A permanent close is terminal when it belongs to the live socket, or to
    /// the immediately dropped socket while waiting for a reconnect. It is
    /// ignored once a newer socket owns the link.
    public func ownsPermanentClose(taskIdentifier: Int) -> Bool {
        if self.taskIdentifier == taskIdentifier { return true }
        return self.taskIdentifier == nil && droppedTaskIdentifier == taskIdentifier
    }

    public var current: (generation: Int, taskIdentifier: Int)? {
        guard let generation, let taskIdentifier else { return nil }
        return (generation, taskIdentifier)
    }

    public var dropped: (generation: Int, taskIdentifier: Int)? {
        guard let droppedGeneration, let droppedTaskIdentifier else { return nil }
        return (droppedGeneration, droppedTaskIdentifier)
    }
}

/// Native grant approval generation. Sleep, disconnect, workspace departure,
/// a new epoch/connection or a new prompt invalidates an older sheet callback.
public struct BrowserApprovalTicket: Equatable, Sendable {
    public let generation: Int
    public let epoch: String
    public let workspace: String
}

public struct BrowserGrantApproval: Equatable, Sendable {
    public private(set) var generation = 0
    public private(set) var workspace: String?

    public init() {}

    public mutating func invalidate() {
        generation += 1
        workspace = nil
    }

    public mutating func begin(epoch: String, workspace: String) -> BrowserApprovalTicket {
        generation += 1
        self.workspace = workspace
        return BrowserApprovalTicket(generation: generation, epoch: epoch, workspace: workspace)
    }

    public func accepts(_ ticket: BrowserApprovalTicket, connected: Bool, ready: Bool,
                        epoch: String, displayedWorkspace: String) -> Bool {
        connected && ready
            && ticket.generation == generation
            && ticket.workspace == workspace
            && ticket.epoch == epoch
            && (displayedWorkspace.isEmpty || displayedWorkspace == ticket.workspace)
    }
}

/// Contract deadlines that are also independent local timeouts.
public enum BrowserHostTimeouts {
    public static let ready: TimeInterval = 10
    public static let stableLink: TimeInterval = 1
}

/// Commands are authorized against the exact live connection scope. The same
/// checks are used at dispatch and before every awaited continuation so a
/// same-workspace regrant cannot reuse an old command token.
public enum BrowserAuthorization {
    public static func dispatch(command: BrowserCommand, epoch: String, ready: Bool,
                                appliedRevision: Int, grant: BrowserGrant?,
                                tabs: [BrowserTab], now: UInt64) -> BrowserError? {
        if command.epoch != epoch { return .controlRevoked }
        guard ready else { return .hostNotReady }
        if command.catalogRevision > appliedRevision { return .catalogStale }
        guard let grant else { return .controlRequired }
        if grant.token != command.grant || !grant.covers(command.workspace)
            || !grant.isActive(epoch: command.epoch, workspace: command.workspace, now: now) {
            return .controlRevoked
        }
        return scope(command, tabs: tabs)
    }

    /// Continuation check: no catalog/duplicate checks, but epoch, readiness,
    /// exact grant token/workspace/TTL, tab ownership and takeover are repeated.
    public static func continuation(command: BrowserCommand, epoch: String, ready: Bool,
                                    grant: BrowserGrant?, tabs: [BrowserTab],
                                    now: UInt64) -> BrowserError? {
        if command.epoch != epoch { return .controlRevoked }
        guard ready else { return .hostNotReady }
        guard let grant else { return .controlRequired }
        if grant.token != command.grant || !grant.covers(command.workspace)
            || !grant.isActive(epoch: command.epoch, workspace: command.workspace, now: now) {
            return .controlRevoked
        }
        // An admitted ask owns the takeover it just established. Other
        // writes still stop, and a new ask is checked normally at dispatch.
        return scope(command, tabs: tabs, ownAssistance: command.op == "ask-user")
    }

    private static func scope(_ command: BrowserCommand, tabs: [BrowserTab], ownAssistance: Bool = false) -> BrowserError? {
        if let meta = command.tabMeta {
            return meta.ws == command.workspace
                ? nil
                : BrowserError("scope_mismatch", "tabMeta 工作区不匹配")
        }
        guard let id = command.tab else {
            return command.op == "open" ? nil : BrowserError("tab_not_found", "没有这个标签")
        }
        guard let tab = tabs.first(where: { $0.id == id }) else {
            // Agent open is preallocated and absent from the catalog until the
            // success reply commits it.
            return command.op == "open" ? nil : BrowserError("tab_not_found", "标签已不在目录里")
        }
        guard tab.ws == command.workspace else {
            return BrowserError("tab_not_found", "tab 不属于授权工作区")
        }
        if tab.takeover && !ownAssistance {
            let mutatingScreenshot = command.op == "screenshot"
                && BrowserCapturePolicy.mutates(full: command.bool("full"),
                                                ref: command.string("ref"),
                                                selector: command.string("selector"),
                                                hasClip: command.args["clip"] != nil,
                                                width: command.number("width"),
                                                height: command.number("height"),
                                                hideSelectors: BrowserCapturePlan.hideSelectors(from: command.args["hideSelectors"]),
                                                scrollSelector: command.string("scrollSelector"),
                                                padding: command.number("padding"))
            if BrowserRequest.mutates(command.op, args: command.args) || mutatingScreenshot {
                return .takenOver
            }
        }
        return nil
    }
}

/// Synchronous permission/deadline gate checked before and after every awaited
/// continuation, native input, JS evaluation and reply. `deadline` is local
/// monotonic uptime, never wall-clock time. `sleep` is main-actor isolated: it calls
/// `checkBody`, which reads the host's main-actor state, and a non-isolated async
/// `sleep` would resume on the global executor after SE-0338 (the F-N1 shape).
public final class BrowserGate {
    private let checkBody: () throws -> Void
    private let deadline: UInt64?

    public init(deadline: UInt64? = nil, _ check: @escaping () throws -> Void) {
        self.deadline = deadline
        self.checkBody = check
    }

    public static func deadline(now: UInt64, milliseconds: Int) -> UInt64 {
        let nanos = UInt64(max(0, milliseconds)).multipliedReportingOverflow(by: 1_000_000)
        guard !nanos.overflow else { return UInt64.max }
        let sum = now.addingReportingOverflow(nanos.partialValue)
        return sum.overflow ? UInt64.max : sum.partialValue
    }

    public func check() throws {
        if let deadline, DispatchTime.now().uptimeNanoseconds >= deadline {
            throw BrowserError("timeout", "命令超过本地 deadline")
        }
        try checkBody()
    }

    /// Remaining seconds until `deadline`, capped at `maxSeconds`.
    /// Returns `maxSeconds` when no deadline is set, or `0` once expired.
    public func remainingSeconds(
        cap maxSeconds: TimeInterval,
        now: UInt64 = DispatchTime.now().uptimeNanoseconds
    ) -> TimeInterval {
        guard maxSeconds > 0 else { return 0 }
        guard let deadline else { return maxSeconds }
        guard deadline > now else { return 0 }
        let remaining = Double(deadline - now) / 1_000_000_000
        return min(maxSeconds, remaining)
    }

    @MainActor
    public func sleep(_ nanos: UInt64) async throws {
        try check()
        try await Task.sleep(nanoseconds: nanos)
        try check()
    }
}

/// Production initial-readiness state. A stale hello is reconciled by sending
/// `ready` again for each newer catalog until a server frame proves readiness;
/// after that later structural catalogs never make the host non-ready.
public struct BrowserHandshake: Equatable, Sendable {
    public private(set) var ready = false
    public private(set) var revision = 0
    public private(set) var readySentRevision = -1
    public private(set) var initialReadySettled = false

    public init() {}

    public mutating func reset() {
        ready = false
        revision = 0
        readySentRevision = -1
        initialReadySettled = false
    }

    /// Apply hello and return the revision to send in the first `ready`.
    public mutating func start(revision: Int) -> Int {
        self.revision = revision
        ready = true
        readySentRevision = revision
        initialReadySettled = false
        return revision
    }

    /// Apply a catalog. Returns a revision when another initial `ready` is
    /// required. Once settled it only advances the applied revision.
    public mutating func catalog(revision: Int) -> Int? {
        guard revision >= self.revision else { return nil }
        self.revision = revision
        guard !initialReadySettled, readySentRevision != revision else { return nil }
        readySentRevision = revision
        return revision
    }

    /// A grant ack, command, or other post-ready server frame proves the
    /// initial handshake succeeded.
    public mutating func settleInitial() {
        initialReadySettled = true
    }

    /// Only an active `grantState` proves `hs.ready == true` on loomd; inactive
    /// frames (`host_not_ready`, `usage`, `workspace_not_found`, ungranted
    /// `expired`) can arrive while the server is still waiting for a matching
    /// initial `ready`.
    public mutating func observeGrantState(active: Bool) {
        if active { initialReadySettled = true }
    }

    /// Only a `uiResult` that passed loomd's readiness check proves
    /// `hs.ready == true`; `client_unavailable` and `usage` can be sent while
    /// `!hs.ready`.
    public mutating func observeUIResult(ok: Bool, code: String) {
        if ok || (!code.isEmpty && code != "client_unavailable" && code != "usage") {
            initialReadySettled = true
        }
    }

    /// Only a `closedAck` that passed loomd's readiness check proves
    /// `hs.ready == true`; `client_unavailable` and `usage` can be sent while
    /// `!hs.ready`.
    public mutating func observeClosedAck(ok: Bool, code: String) {
        if ok || (!code.isEmpty && code != "client_unavailable" && code != "usage") {
            initialReadySettled = true
        }
    }

    /// A `host_not_ready` rejection for a pending grant may retry immediately
    /// only when a newer `ready` revision has already been sent since that
    /// grant was issued; otherwise wait for the incoming `catalog` -> `ready`
    /// -> `reconcileGrant()` to avoid a tight retry spin loop.
    public func shouldRetryPendingGrant(reason: String, issuedAtReadyRevision: Int) -> Bool {
        ready && reason == "host_not_ready" && readySentRevision > issuedAtReadyRevision
    }

    public mutating func disconnected() {
        ready = false
    }
}

/// Connection retry policy. `ReconnectCycle` owns the three-failure budget.
/// A stable browser link, a manual retry, or a different verified local
/// runtime starts a new cycle.
/// Close code 4000 is a server replacement and is permanently terminal even if
/// the preceding `replaced` JSON frame was lost.
public final class BrowserReconnectPolicy {
    public static let exhaustedMessage = "连续 3 次连接失败。点重试会重新连接，之后 Agent 操作浏览器需要你重新允许。"
    public enum Action: Equatable, Sendable {
        case reconnect(after: TimeInterval)
        case exhausted
        case stopped
    }

    private let cycle: ReconnectCycle
    private var localProcess: (pid: Int, start: String)?

    public init(maxFailures: Int = 3, queue: DispatchQueue = .main) {
        cycle = ReconnectCycle(maxFailures: maxFailures, queue: queue)
    }

    public var failureCount: Int { cycle.failureCount }
    public var isExhausted: Bool { cycle.isExhausted }

    /// A failed probe clears the active connection. Keep just the process
    /// identity so rebinding to the same daemon cannot replenish its budget.
    public func bindVerifiedLocalRuntime(_ identity: LocalRuntimeConnectionIdentity) {
        let process = (identity.pid, identity.start)
        if let previous = localProcess, previous != process {
            cycle.resetForManualReconnect()
        }
        localProcess = process
    }

    /// The URLSession close-code path and the JSON `replaced` path share this
    /// exact predicate; code 4000 is terminal even if JSON was lost.
    public static func isPermanentClose(_ code: Int?) -> Bool {
        code == 4000
    }

    public func transportClosed(code: Int?) -> Action {
        if Self.isPermanentClose(code) {
            cycle.cancelPendingRetry()
            return .stopped
        }
        let failure = cycle.recordFailure()
        if failure.exhausted { return .exhausted }
        return .reconnect(after: failure.delay ?? 0)
    }

    public func stableLink() {
        guard !cycle.isExhausted else { return }
        cycle.resetAfterStableLink()
    }

    public func manualRetry() {
        cycle.resetForManualReconnect()
    }

    public func stop() {
        cycle.cancelPendingRetry()
    }
}

/// Uncommitted Agent `open` pages. They remain owned until the server catalog
/// commits the ID; cancellation, rollback, revoke, epoch loss and disconnect
/// abandon them without touching canonical tabs.
public struct BrowserPendingOpens: Equatable, Sendable {
    public private(set) var tabs: [String: BrowserTab] = [:]

    public init() {}

    public func contains(_ id: String) -> Bool { tabs[id] != nil }

    public mutating func begin(_ tab: BrowserTab) -> Bool {
        guard tabs[tab.id] == nil else { return false }
        tabs[tab.id] = tab
        return true
    }

    @discardableResult
    public mutating func commit(_ id: String) -> BrowserTab? {
        tabs.removeValue(forKey: id)
    }

    @discardableResult
    public mutating func abandon(_ id: String) -> BrowserTab? {
        tabs.removeValue(forKey: id)
    }

    public mutating func abandonAll() -> [BrowserTab] {
        let all = tabs.values.sorted { $0.id < $1.id }
        tabs.removeAll()
        return all
    }
}

/// Provisional popup IDs whose WKWebView closed via `webViewDidClose(_:)`
/// before loomd's `adopted` or `adoptError` frame arrived. Late `adopted`
/// responses immediately emit `closed(reason: "web_close")` without allocating
/// a second WKWebView, while `adoptError`, epoch changes, disconnect, and
/// shutdown clear pending IDs without surfacing spurious errors.
public struct BrowserClosedProvisionals: Equatable, Sendable {
    public private(set) var ids: Set<String> = []

    public init() {}

    public var isEmpty: Bool { ids.isEmpty }

    public func contains(_ id: String) -> Bool { ids.contains(id) }

    public mutating func markClosed(_ id: String) {
        ids.insert(id)
    }

    @discardableResult
    public mutating func clear(_ id: String) -> Bool {
        ids.remove(id) != nil
    }

    /// Consumes a pre-closed provisional on `adopted`. Only valid while the
    /// controller is open and the epoch matches; mismatches still clear `id`
    /// without authorizing a `closed` frame.
    public mutating func consumeForAdopt(_ id: String, closed: Bool, epochMatches: Bool) -> Bool {
        let wasClosed = ids.remove(id) != nil
        guard !closed, epochMatches else { return false }
        return wasClosed
    }

    public mutating func clearAll() {
        ids.removeAll()
    }
}

/// Active command bookkeeping. Records are bounded to commands that still have
/// a running task; cancel/expiry/finish remove them.
public struct BrowserActiveCommand: Equatable, Sendable {
    public var id: Int
    public var epoch: String
    public var tab: String?
    public var op: String
    public var deadlineUptime: UInt64
    public var isOpen: Bool { op == "open" }

    public init(id: Int, epoch: String, tab: String?, op: String, deadlineUptime: UInt64) {
        self.id = id
        self.epoch = epoch
        self.tab = tab
        self.op = op
        self.deadlineUptime = deadlineUptime
    }
}

public struct BrowserCommandBook: Equatable, Sendable {
    public private(set) var records: [Int: BrowserActiveCommand] = [:]

    public init() {}

    public func record(_ id: Int) -> BrowserActiveCommand? { records[id] }

    public mutating func register(_ record: BrowserActiveCommand) -> Bool {
        guard records[record.id] == nil else { return false }
        records[record.id] = record
        return true
    }

    @discardableResult
    public mutating func finish(_ id: Int) -> BrowserActiveCommand? {
        records.removeValue(forKey: id)
    }

    @discardableResult
    public mutating func cancel(_ id: Int, epoch: String? = nil) -> BrowserActiveCommand? {
        guard let record = records[id] else { return nil }
        if let epoch, record.epoch != epoch { return nil }
        records[id] = nil
        return record
    }

    public mutating func cancelAll(epoch: String? = nil) -> [BrowserActiveCommand] {
        let selected = records.values.filter { epoch == nil || $0.epoch == epoch }
            .sorted { $0.id < $1.id }
        for record in selected { records[record.id] = nil }
        return selected
    }
}

/// The production admission step shared by the WS dispatcher and tests:
/// authorization, local deadline and duplicate-id ownership happen here before
/// any page task starts.
public enum BrowserCommandAdmission {
    public static func admit(_ command: BrowserCommand, epoch: String, ready: Bool,
                             appliedRevision: Int, grant: BrowserGrant?, tabs: [BrowserTab],
                             now: UInt64, book: inout BrowserCommandBook)
        -> Result<BrowserActiveCommand, BrowserError> {
        if let error = BrowserAuthorization.dispatch(command: command, epoch: epoch, ready: ready,
                                                     appliedRevision: appliedRevision, grant: grant,
                                                     tabs: tabs, now: now) {
            return .failure(error)
        }
        let deadline = BrowserGate.deadline(now: now, milliseconds: command.deadlineMs)
        let record = BrowserActiveCommand(id: command.id, epoch: command.epoch,
                                          tab: command.tab ?? command.tabMeta?.id,
                                          op: command.op, deadlineUptime: deadline)
        guard book.register(record) else {
            return .failure(BrowserError("usage", "重复命令 id"))
        }
        return .success(record)
    }
}

/// Host indicator fields are scoped to the displayed workspace. A grant for
/// another workspace is display metadata only, never `available:true`.
public struct BrowserHostAvailability: Equatable, Sendable {
    public let available: Bool
    public let leaseActive: Bool
    public let leaseWorkspace: String

    public init(displayedWorkspace: String, grant: BrowserGrant?, epoch: String, now: UInt64) {
        guard let grant else {
            available = false
            leaseActive = false
            leaseWorkspace = ""
            return
        }
        leaseActive = grant.isActive(epoch: epoch, workspace: grant.workspace, now: now)
        leaseWorkspace = leaseActive ? grant.workspace : ""
        available = leaseActive && grant.covers(displayedWorkspace)
    }
}

/// Screenshot capture policy: a taken-over tab still permits a viewport-only
/// read or an explicit offscreen capture (which never touches the live tab),
/// while live full-page/element/selector/clip captures that scroll or change
/// styles are mutations and must be refused.
public enum BrowserCapturePolicy {
    public static func mutates(full: Bool, ref: String?, selector: String?, hasClip: Bool,
                               width: Double? = nil, height: Double? = nil,
                               hideSelectors: [String] = [],
                               scrollSelector: String? = nil,
                               padding: Double? = nil) -> Bool {
        if width != nil || height != nil || !hideSelectors.isEmpty {
            return false
        }
        let hasScrollSelector = scrollSelector?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false
        let hasPadding = padding.map { $0.isFinite && $0 > 0 } ?? false
        return full || (ref?.isEmpty == false) || (selector?.isEmpty == false) || hasClip || hasScrollSelector || hasPadding
    }

    public static func allowsMutation(takeover: Bool) -> Bool {
        !takeover
    }
}

/// Evaluation fallback policy. A second page call is allowed only for a
/// syntactic-expression fallback and only after rechecking the live gate; a
/// revoke/takeover during the first await must win over the syntax retry.
public enum BrowserEvalRetry {
    public static func allowsFallback(after message: String, check: () throws -> Void) throws -> Bool {
        guard message.contains("SyntaxError") else { return false }
        try check()
        return true
    }
}

/// Production `browserFrame` state. The Web owns visibility (pane/workspace/
/// window/document/overlay/zero-geometry); native never hides for side-by-side
/// terminal/editor focus.
public struct BrowserPane: Equatable, Sendable {
    public var ws: String
    public var tab: String
    public var rect: CGRect
    public var visible: Bool
    public var order: Int
    public var preview: Bool

    public init(ws: String, tab: String, rect: CGRect, visible: Bool, order: Int, preview: Bool = false) {
        self.ws = ws
        self.tab = tab
        self.rect = rect
        self.visible = visible
        self.order = order
        self.preview = preview
    }
}

/// What a `browserFrame` message did to the model. The shell answers a frame
/// by laying out its native views, so only a frame that changed something may
/// cost that work; a page that re-sends what the shell already has (every
/// re-render does) must be a no-op, or the two sides keep each other busy.
public enum BrowserFrameChange: Equatable, Sendable {
    /// Missing `pane` or `ws`; nothing was read.
    case invalid
    /// Same pane, tab, rect and visibility as already applied, and that pane
    /// was already the most recent owner of its tab's native view.
    case unchanged
    case changed
}

public struct BrowserPaneModel: Equatable, Sendable {
    public private(set) var panes: [String: BrowserPane] = [:]
    public private(set) var visibleWorkspace: String?
    private var sequence = 0

    public init() {}

    /// Applies a decoded Web bridge message. `pane` and `ws` are parsed before
    /// any tab value, so `tab:null`/`visible:false` clears the pane. Ownership
    /// of a tab's view goes to the pane whose frame arrived last, so the same
    /// frame from a pane that is not the newest one is a change (the user
    /// focused it) while a repeat from the newest one is not.
    @discardableResult
    public mutating func apply(_ frame: [String: Any]) -> BrowserFrameChange {
        guard let pane = frame["pane"] as? String, let ws = frame["ws"] as? String else { return .invalid }
        let workspaceMoved = visibleWorkspace != ws
        visibleWorkspace = ws
        let visible = (frame["visible"] as? Bool) ?? true
        guard visible, let tab = frame["tab"] as? String else {
            let had = panes[pane] != nil
            panes[pane] = nil
            return had || workspaceMoved ? .changed : .unchanged
        }
        let r = (frame["rect"] as? [String: Any]) ?? frame
        func number(_ key: String) -> CGFloat {
            CGFloat((r[key] as? NSNumber)?.doubleValue ?? 0)
        }
        let rect = CGRect(x: number("x"), y: number("y"),
                          width: max(0, number("width")), height: max(0, number("height")))
        let shown = rect.width > 1 && rect.height > 1
        let preview = frame["preview"] as? Bool ?? false
        if !workspaceMoved, let old = panes[pane], old.order == sequence,
           old.ws == ws, old.tab == tab, old.rect == rect, old.visible == shown, old.preview == preview {
            return .unchanged
        }
        sequence += 1
        panes[pane] = BrowserPane(ws: ws, tab: tab, rect: rect, visible: shown, order: sequence, preview: preview)
        return .changed
    }

    public mutating func rekey(_ pane: String, to tab: String, ws: String) {
        guard var value = panes[pane] else { return }
        panes[pane] = nil
        value.tab = tab
        value.ws = ws
        panes[pane] = value
    }

    /// The page was replaced (reload, renderer restart, reconnect): every
    /// pane it told us about belongs to a document that no longer exists, and
    /// the next `apply` is a fresh start rather than a repeat.
    public mutating func reset() {
        panes.removeAll()
        visibleWorkspace = nil
        sequence = 0
    }

    /// An adopted popup changes its provisional tab id to the server's stable
    /// id while keeping the same pane slot/order.
    public mutating func rekey(tab from: String, to: String, ws: String) {
        for key in Array(panes.keys) {
            guard var value = panes[key], value.tab == from else { continue }
            value.tab = to
            value.ws = ws
            panes[key] = value
        }
    }

    public func shownPane(for tab: String, ws: String) -> BrowserPane? {
        panes.values.filter { $0.tab == tab && $0.visible && $0.ws == ws }
            .max { $0.order < $1.order }
    }

    public func isVisible(tab: String, ws: String) -> Bool {
        shownPane(for: tab, ws: ws) != nil
    }
}

/// Geometry of Argo's own popups over the page (U144). The Web posts every
/// drawn popup rectangle in CSS viewport pixels; the shell keeps a native
/// pane only when it misses all of them, and replaces a covered pane with a
/// snapshot whose holes are exactly these intersections. Keeping the decision
/// here (not as a Web-side `visible` flag) lets the snapshot know *why* the
/// pane went away: a covered pane still exists, a hidden one does not.
public enum BrowserOverlayCoverage {
    /// Decodes a `browserOverlay.rects` list. Entries with a missing or
    /// non-positive size are dropped; a malformed entry does not hide the
    /// rest of the list.
    public static func rects(_ raw: Any?) -> [CGRect] {
        guard let list = raw as? [[String: Any]] else { return [] }
        return list.compactMap { item in
            func number(_ key: String) -> CGFloat? {
                guard let n = item[key] as? NSNumber, n.doubleValue.isFinite else { return nil }
                return CGFloat(n.doubleValue)
            }
            guard let x = number("x"), let y = number("y"),
                  let w = number("width"), let h = number("height"), w > 0, h > 0 else { return nil }
            return CGRect(x: x, y: y, width: w, height: h)
        }
    }

    /// The parts of `overlays` that land on `pane`, in pane-local coordinates.
    /// An empty result means the pane is not covered and keeps its live view.
    public static func holes(in pane: CGRect, overlays: [CGRect]) -> [CGRect] {
        guard pane.width > 0, pane.height > 0 else { return [] }
        return overlays.compactMap { overlay in
            let hit = pane.intersection(overlay)
            guard !hit.isNull, hit.width > 0, hit.height > 0 else { return nil }
            return CGRect(x: hit.minX - pane.minX, y: hit.minY - pane.minY,
                          width: hit.width, height: hit.height)
        }
    }

    public static func covers(_ pane: CGRect, overlays: [CGRect]) -> Bool {
        !holes(in: pane, overlays: overlays).isEmpty
    }

    /// Turns popup intersections into a non-overlapping union. The snapshot
    /// mask uses even-odd fill, where two overlapping holes would cancel and
    /// paint the snapshot back over part of the popup (a toast inside a
    /// palette backdrop is the common case). Subtracting is enough because
    /// every rectangle is a rectangle: at most four pieces per subtraction.
    public static func disjoint(_ rects: [CGRect]) -> [CGRect] {
        var out: [CGRect] = []
        for rect in rects where rect.width > 0 && rect.height > 0 {
            var pieces = [rect]
            for kept in out {
                pieces = pieces.flatMap { subtract($0, kept) }
                if pieces.isEmpty { break }
            }
            out.append(contentsOf: pieces)
        }
        return out
    }

    private static func subtract(_ a: CGRect, _ b: CGRect) -> [CGRect] {
        let hit = a.intersection(b)
        guard !hit.isNull, hit.width > 0, hit.height > 0 else { return [a] }
        var out: [CGRect] = []
        if hit.minY > a.minY {
            out.append(CGRect(x: a.minX, y: a.minY, width: a.width, height: hit.minY - a.minY))
        }
        if hit.maxY < a.maxY {
            out.append(CGRect(x: a.minX, y: hit.maxY, width: a.width, height: a.maxY - hit.maxY))
        }
        if hit.minX > a.minX {
            out.append(CGRect(x: a.minX, y: hit.minY, width: hit.minX - a.minX, height: hit.height))
        }
        if hit.maxX < a.maxX {
            out.append(CGRect(x: hit.maxX, y: hit.minY, width: a.maxX - hit.maxX, height: hit.height))
        }
        return out
    }
}
