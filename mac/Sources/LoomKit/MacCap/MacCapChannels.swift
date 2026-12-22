import Foundation

/// The Spec sent by internal/channel, rather than the CLI's OpenParams.
public struct MacCapChannelSpec: Codable, Equatable, Sendable {
    public enum Kind: String, Codable, Sendable {
        case fromMac = "from-mac", toMac = "to-mac", adb, phone, hdc, usbmux
    }

    public let name: String
    public let kind: Kind
    public let target: String
    public let port: Int
    public let serial: String
    public let tcp: Int
    public private(set) var localPort: Int?
    public let label: String?

    public var listenPort: Int { localPort ?? port }
    public func resolvingLocalPort(_ value: Int) -> Self {
        var resolved = self
        resolved.localPort = value
        return resolved
    }

    public init(_ request: MacCapRequest) throws {
        name = try Self.name(request)
        guard let kind = Kind(rawValue: try request.requiredString("kind")) else { throw MacCapError.usage("未知的通道类型") }
        self.kind = kind
        func string(_ key: String) throws -> String {
            guard let value = request.args[key] else { return "" }
            guard let value = value as? String else { throw MacCapError.usage("\(key) 必须是字符串") }
            return value
        }
        func int(_ key: String) throws -> Int {
            guard let value = request.args[key] else { return 0 }
            guard let value = MacCapJSON.int(value) else { throw MacCapError.usage("\(key) 必须是整数") }
            return value
        }
        target = try string("target")
        port = try int("port")
        serial = try string("serial")
        tcp = try int("tcp")
        localPort = request.args["localPort"] == nil ? nil : try int("localPort")
        let text = try string("label")
        label = text.isEmpty ? nil : text
        try validate()
    }

    public static func name(_ request: MacCapRequest) throws -> String {
        let name = try request.requiredString("name")
        guard validName(name) else { throw MacCapError.usage("通道名只能用小写字母、数字和 -（最多 32 个字符）") }
        return name
    }

    /// Initial host frame uses Go's Info shape (optional Spec fields, plus
    /// created/conns/error). A failed restored listener is not a live channel.
    public static func snapshot(_ value: Any?) throws -> [MacCapChannelSpec] {
        guard let entries = value as? [[String: Any]], entries.count <= 32 else {
            throw MacCapError.usage("通道清单必须是最多 32 项的数组")
        }
        var specs: [MacCapChannelSpec] = []
        var names: Set<String> = []
        for entry in entries {
            let request = try MacCapRequest.parse(["id": 0, "op": "channel.open", "args": entry]).get()
            let spec = try MacCapChannelSpec(request)
            guard names.insert(spec.name).inserted else { throw MacCapError.usage("通道清单名称重复") }
            if let error = entry["error"] {
                guard let error = error as? String else { throw MacCapError.usage("通道 error 必须是字符串") }
                if !error.isEmpty { continue }
            }
            specs.append(spec)
        }
        return specs
    }

    private static func validName(_ value: String) -> Bool {
        let bytes = Array(value.utf8)
        func alnum(_ c: UInt8) -> Bool { (97...122).contains(c) || (48...57).contains(c) }
        return (1...32).contains(bytes.count) && alnum(bytes[0]) && bytes.allSatisfy { alnum($0) || $0 == 45 }
    }

    /// The latest integration contract restricts host requests to these two
    /// spellings. Pin localhost to IPv4 loopback instead of resolving DNS.
    public var reverseTarget: ChannelTarget? {
        get throws {
            if kind == .usbmux { return try ChannelTarget(unix: "/var/run/usbmuxd") }
            guard kind == .fromMac || kind == .adb || kind == .hdc else { return nil }
            let ipv6 = target.hasPrefix("[::1]:")
            let parts = target.split(separator: ":", omittingEmptySubsequences: false)
            let host: String
            let rawPort: String
            if ipv6 {
                host = "::1"
                rawPort = String(target.dropFirst(6))
            } else {
                guard parts.count == 2, parts[0] == "127.0.0.1" || parts[0] == "localhost" else {
                    throw MacCapError.usage("Mac 目标只能是回环地址：127.0.0.1、localhost 或 [::1]")
                }
                host = "127.0.0.1"
                rawPort = String(parts[1])
            }
            guard !rawPort.isEmpty, rawPort.utf8.allSatisfy({ (48...57).contains($0) }),
                  let port = Int(rawPort), (1...65535).contains(port), String(port) == rawPort else { throw MacCapError.usage("Mac 目标端口应为 1–65535") }
            return try ChannelTarget(host: host, port: port)
        }
    }

    public var needsPhone: Bool {
        if kind == .adb || kind == .phone || kind == .hdc || kind == .usbmux { return true }
        if let target = try? reverseTarget { return target.port == 5037 || target.port == 8710 }
        return false
    }
    public func canRestore(policy: MacCapHostPolicy) -> Bool {
        MacCapPolicyEngine.decide(.channels, policy: policy) == .allow &&
            (!needsPhone || MacCapPolicyEngine.decide(.phone, policy: policy) == .allow)
    }
    public var auditTarget: String {
        let destination = target.isEmpty ? "127.0.0.1:\(port)" : target
        return "\(name) → \(destination)" + (kind == .toMac ? "（Mac TCP \(listenPort == -1 ? "自动分配" : String(listenPort))）" : (tcp == 0 ? "" : "（远程 TCP \(tcp)）"))
    }

    /// The TCP authorization card's text. The dev-machine port refuses other
    /// users' processes (loomd checks the client socket's owner uid), but
    /// every program of the user's own account can use it (audit M1).
    public func tcpConfirmation(host: String, caller: String) -> String {
        "\(host)：\(caller) 想打开 \(auditTarget)。远程只接受你本人账号的进程连这个端口，但该账号下的任何程序都能通过它使用这项服务。"
    }

    public func validate() throws {
        guard Self.validName(name), (name == "adb") == (kind == .adb), (name == "hdc") == (kind == .hdc), (name == "usbmux") == (kind == .usbmux) else { throw MacCapError.usage("通道名无效（adb 为保留名称）") }
        if let label {
            guard label.utf8.count <= 160, !label.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else { throw MacCapError.usage("标签最多 160 字节，不能包含控制字符") }
        }
        guard kind == .toMac || localPort == nil else { throw MacCapError.usage("localPort 仅用于 to-mac") }
        guard tcp == 0 || (1024...65535).contains(tcp) else { throw MacCapError.usage("TCP 端口应在 1024–65535") }
        switch kind {
        case .fromMac, .adb, .hdc:
            _ = try reverseTarget
            guard port == 0, serial.isEmpty else { throw MacCapError.usage("反向通道不接受 port 或 serial") }
            if kind == .hdc, target != "127.0.0.1:8710" { throw MacCapError.usage("hdc 通道只连接 Mac 127.0.0.1:8710") }
            if kind == .adb, target != "127.0.0.1:5037" { throw MacCapError.usage("adb 通道只连接本地端口 5037") }
        case .usbmux:
            guard target == "/var/run/usbmuxd", port == 0, serial.isEmpty else { throw MacCapError.usage("usbmux 只连接 /var/run/usbmuxd") }
        case .toMac:
            guard (1...65535).contains(port), tcp == 0, serial.isEmpty, localPort == nil || localPort == -1 || (1024...65535).contains(listenPort) else { throw MacCapError.usage("to-mac 端口无效") }
            if !target.isEmpty {
                guard let url = URL(string: "tcp://" + target), let host = url.host, !host.isEmpty, url.port == port, url.user == nil, url.password == nil, url.path.isEmpty, url.query == nil, url.fragment == nil else { throw MacCapError.usage("远程目标应为 host:port") }
            }
        case .phone:
            guard (1...65535).contains(port), target.isEmpty,
                  serial.isEmpty || (serial.utf8.count <= 64 && serial.utf8.allSatisfy({
                      (65...90).contains($0) || (97...122).contains($0) || (48...57).contains($0) || [46, 95, 58, 45].contains($0)
                  })) else { throw MacCapError.usage("手机端口或设备序列号无效") }
        }
    }
}

/// Tunnel implements the Network.framework side; tests use an in-memory peer.
public struct MacCapChannelStats: Sendable, Equatable {
    public let name: String
    public let state: String
    public let conns: Int
    public let bytesIn: Int64
    public let bytesOut: Int64
    public var lastError: String? = nil
    public var json: [String: Any] {
        var result: [String: Any] = ["name": name, "state": state, "conns": conns, "bytesIn": bytesIn, "bytesOut": bytesOut]
        if let lastError { result["lastError"] = lastError }
        return result
    }
}

public protocol MacCapChannelTransport: Sendable {
    /// Starts (or with nil stops) the periodic channel-stats push. The values
    /// arrive on the main queue every 2 s, so the caller never has to read
    /// them synchronously from the data queue. Default: no stats to push.
    func observeChannelStats(_ observe: (@Sendable ([MacCapChannelStats]) -> Void)?)
    /// Asynchronously computes and delivers a fresh live channel-stats snapshot
    /// to the active observer, bypassing periodic deduplication. Default: no-op.
    func publishChannelStats()
    func openChannel(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec
    func closeChannel(_ name: String)
    func closeChannels()
    func setPairRecordAuthorizer(_ authorize: @escaping @Sendable (String) async throws -> Void)
}

public extension MacCapChannelTransport {
    func observeChannelStats(_ observe: (@Sendable ([MacCapChannelStats]) -> Void)?) {}
    func publishChannelStats() {}
}

/// Per-host saved intent. Suspending closes every live stream while keeping
/// intent for a new connection; revoking permission also clears saved intent.
@MainActor
public final class MacCapChannelService {
    private let transport: any MacCapChannelTransport
    private let defaults: UserDefaults
    private let key: String
    private let host: UUID
    private let ports: ArgoLocalPorts
    private var specs: [String: MacCapChannelSpec] = [:]
    private var openOnTransport: Set<String> = []
    private var loaded = false
    private var revision = 0
    private var pending: [String: MacCapChannelSpec] = [:]
    private var cancelled: Set<String> = []

    private static let keyPrefix = "loom.maccap.channels."

    private static func key(_ host: UUID) -> String { keyPrefix + host.uuidString }

    public init(host: UUID, transport: any MacCapChannelTransport, defaults: UserDefaults = .standard,
                ports: ArgoLocalPorts = .shared) {
        self.transport = transport
        self.defaults = defaults
        self.host = host
        self.ports = ports
        key = Self.key(host)
    }

    private static func decodeSaved(_ data: Data) throws -> [String: MacCapChannelSpec] {
        let saved = try JSONDecoder().decode([MacCapChannelSpec].self, from: data)
        guard saved.count <= 32 else { throw MacCapError(.failed, "保存的通道超过 32 条") }
        var next: [String: MacCapChannelSpec] = [:]
        for spec in saved {
            try spec.validate()
            guard next[spec.name] == nil else { throw MacCapError(.failed, "保存的通道名称重复") }
            next[spec.name] = spec
        }
        return next
    }

    private func load() throws {
        guard !loaded else { return }
        if let raw = defaults.object(forKey: key) {
            guard let data = raw as? Data else { throw MacCapError(.failed, "保存的通道格式错误") }
            specs = try Self.decodeSaved(data)
        }
        loaded = true
    }

    private func save() throws {
        defaults.set(try JSONEncoder().encode(specs.values.sorted { $0.name < $1.name }), forKey: key)
    }

    @discardableResult public func open(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec {
        try load()
        try spec.validate()
        // BG85-01: never a port Argo listens on for a host (its own included):
        // not as a from-mac target, and not as a to-mac listener, which would
        // take over the port's registration (BG107-01).
        let ownPort = spec.kind == .toMac ? (spec.listenPort == -1 ? nil : try ChannelTarget(host: "127.0.0.1", port: spec.listenPort)) : try spec.reverseTarget
        let selfChannel = (spec.kind == .toMac && specs[spec.name] == spec) ? spec.name : nil
        if let ownPort, let refusal = ports.refusal(target: ownPort, channelHost: host, forToMacChannel: selfChannel) { throw refusal }
        guard pending[spec.name] == nil else { throw MacCapError(.unavailable, "通道 \(spec.name) 正在打开或恢复，请稍后重试") }
        if let old = specs[spec.name], old != spec { throw MacCapError(.denied, "通道 \(spec.name) 已存在，请先关闭") }
        let reserved = Set(specs.keys).union(pending.keys)
        guard reserved.contains(spec.name) || reserved.count < 32 else { throw MacCapError(.denied, "最多同时开 32 条通道") }
        let rev = revision
        let alreadyOpen = openOnTransport.contains(spec.name) && specs[spec.name] == spec
        guard !Task.isCancelled else { throw MacCapError(.aborted, "通道操作已中止") }
        pending[spec.name] = spec
        defer { pending[spec.name] = nil; cancelled.remove(spec.name) }
        let resolved = try await transport.openChannel(spec)
        if rev != revision || cancelled.contains(spec.name) {
            transport.closeChannel(spec.name)
            throw MacCapError(.aborted, "通道操作已中止")
        }
        if Task.isCancelled {
            if !alreadyOpen {
                transport.closeChannel(spec.name)
            }
            throw MacCapError(.aborted, "通道操作已中止")
        }
        openOnTransport.insert(resolved.name)
        specs[spec.name] = resolved
        try save()
        return resolved
    }

    public func close(_ name: String) throws {
        if pending[name] != nil { cancelled.insert(name) }
        openOnTransport.remove(name)
        transport.closeChannel(name)
        try load()
        specs[name] = nil
        try save()
    }

    public func suspend(closeTransport: Bool = true) {
        revision += 1
        if closeTransport {
            openOnTransport.removeAll()
            transport.closeChannels()
        }
    }

    public func revoke() {
        suspend()
        specs = [:]
        loaded = true
        Self.revokeSaved(hostKey: key, defaults: defaults)
    }

    /// Every host with a stored channel record in `defaults`, including offline
    /// hosts and hosts whose archive entry is unreadable.
    public static func storedHosts(defaults: UserDefaults = .standard) -> [UUID] {
        defaults.dictionaryRepresentation().keys.compactMap { key in
            guard key.hasPrefix(keyPrefix) else { return nil }
            return UUID(uuidString: String(key.dropFirst(keyPrefix.count)))
        }
    }

    public static func revokeSaved(host: UUID, defaults: UserDefaults = .standard) {
        revokeSaved(hostKey: Self.key(host), defaults: defaults)
    }

    public static func revokeSavedPhone(host: UUID, defaults: UserDefaults = .standard) {
        let hostKey = Self.key(host)
        guard let raw = defaults.object(forKey: hostKey) else { return }
        guard let data = raw as? Data, let decoded = try? decodeSaved(data) else {
            revokeSaved(hostKey: hostKey, defaults: defaults)
            return
        }
        let kept = decoded.values.filter { !$0.needsPhone }.sorted { $0.name < $1.name }
        if kept.isEmpty {
            revokeSaved(hostKey: hostKey, defaults: defaults)
        } else if let encoded = try? JSONEncoder().encode(kept) {
            defaults.set(encoded, forKey: hostKey)
        }
    }

    private static func revokeSaved(hostKey: String, defaults: UserDefaults) {
        defaults.removeObject(forKey: hostKey)
    }

    public func saved() throws -> [MacCapChannelSpec] {
        try load()
        return specs.values.sorted { $0.name < $1.name }
    }

    /// The daemon owns which channels remain open; local storage records
    /// consent to an exact Spec. Never adopt new/changed Specs from a list.
    public func reconcile(_ current: [MacCapChannelSpec], closed: (MacCapChannelSpec, MacCapError?) -> Void = { _, _ in }) throws -> [MacCapChannelSpec] {
        try load()
        var live: [String: MacCapChannelSpec] = [:]
        for spec in current {
            try spec.validate()
            guard live[spec.name] == nil else { throw MacCapError.usage("通道清单名称重复") }
            live[spec.name] = spec
        }
        for (name, spec) in specs.merging(pending, uniquingKeysWith: { _, pending in pending }) where live[name] != spec {
            do {
                try close(name)
                closed(spec, nil)
            } catch {
                closed(spec, error as? MacCapError ?? MacCapError(.failed, error.localizedDescription))
                throw error
            }
        }
        return try saved()
    }

    /// Reconciles `current` against saved consent, closes any saved specs that
    /// cannot restore under `policy`, and computes the minimal coarse revocation
    /// scope (if any) to send back to loomd.
    public func synchronize(_ current: [MacCapChannelSpec], policy: MacCapHostPolicy,
                            closed: (MacCapChannelSpec, MacCapError?) -> Void = { _, _ in }) throws -> MacCapChannelSyncPlan {
        let candidates = try reconcile(current, closed: closed)
        let plan = MacCapChannelSyncPlan.plan(current: current, candidates: candidates, policy: policy)
        for spec in plan.closeSaved {
            do {
                try close(spec.name)
                closed(spec, nil)
            } catch {
                closed(spec, error as? MacCapError ?? MacCapError(.failed, error.localizedDescription))
                throw error
            }
        }
        return plan
    }
}

public enum MacCapChannelRevokeScope: String, Equatable, Sendable {
    case all
    case phone
}

public struct MacCapChannelSyncPlan: Equatable, Sendable {
    public let restore: [MacCapChannelSpec]
    public let closeSaved: [MacCapChannelSpec]
    public let revokeScope: MacCapChannelRevokeScope?
    public let unrestorable: [MacCapChannelSpec]

    public init(restore: [MacCapChannelSpec], closeSaved: [MacCapChannelSpec],
                revokeScope: MacCapChannelRevokeScope?, unrestorable: [MacCapChannelSpec] = []) {
        self.restore = restore
        self.closeSaved = closeSaved
        self.revokeScope = revokeScope
        self.unrestorable = unrestorable
    }

    /// Computes which channels Mac should restore, which non-restorable local
    /// saved specs must be cleared, what coarse `channels-revoked` scope
    /// (if any) can be sent to loomd without tearing down any restorable live
    /// channel, and which remaining unrestorable channels need terminal error
    /// stats so they do not stay stuck in `"restoring"`.
    public static func plan(current: [MacCapChannelSpec], candidates: [MacCapChannelSpec],
                            policy: MacCapHostPolicy) -> MacCapChannelSyncPlan {
        let restorable = candidates.filter { current.contains($0) && $0.canRestore(policy: policy) }
        let closeSaved = candidates.filter { !$0.canRestore(policy: policy) }
        guard !current.isEmpty else {
            return MacCapChannelSyncPlan(restore: [], closeSaved: closeSaved, revokeScope: nil, unrestorable: [])
        }
        let hasUnrestorableNonPhone = current.contains { !$0.needsPhone && !restorable.contains($0) }
        let hasUnrestorablePhone = current.contains { $0.needsPhone && !restorable.contains($0) }
        let hasRestorablePhone = current.contains { $0.needsPhone && restorable.contains($0) }
        let revokeScope: MacCapChannelRevokeScope?
        if hasUnrestorableNonPhone && restorable.isEmpty {
            revokeScope = .all
        } else if hasUnrestorablePhone && !hasRestorablePhone {
            revokeScope = .phone
        } else {
            revokeScope = nil
        }
        let unrestorable: [MacCapChannelSpec]
        switch revokeScope {
        case .all:
            unrestorable = []
        case .phone:
            unrestorable = current.filter { !$0.needsPhone && !restorable.contains($0) }
        case nil:
            unrestorable = current.filter { !restorable.contains($0) }
        }
        return MacCapChannelSyncPlan(restore: restorable, closeSaved: closeSaved,
                                     revokeScope: revokeScope, unrestorable: unrestorable)
    }
}

extension MacCapChannelStats {
    public static let maxChannels = 32

    /// Merges live transport stats with terminal pre-transport restore errors.
    /// Live transport entries take precedence on name collisions, entries are
    /// ordered deterministically by channel name, and the merged count never
    /// exceeds loomd's 32-channel wire limit.
    public static func merge(transport: [MacCapChannelStats], restoreErrors: [String: String]) -> [MacCapChannelStats] {
        var byName: [String: MacCapChannelStats] = [:]
        byName.reserveCapacity(min(Self.maxChannels, transport.count + restoreErrors.count))
        for stat in transport.sorted(by: { $0.name < $1.name }) {
            guard byName.count < Self.maxChannels || byName[stat.name] != nil else { break }
            byName[stat.name] = stat
        }
        for name in restoreErrors.keys.sorted() {
            guard byName.count < Self.maxChannels else { break }
            guard byName[name] == nil, let message = restoreErrors[name], !message.isEmpty else { continue }
            byName[name] = MacCapChannelStats(name: name, state: "error", conns: 0, bytesIn: 0, bytesOut: 0, lastError: message)
        }
        return byName.values.sorted { $0.name < $1.name }
    }
}

public enum MacCapChannelRestorePolicy {
    public static let unrestorableErrorMessage = "此通道未在本 Mac 保存授权或配置已变更，未自动恢复；请在远程重新打开"
    public static let synchronizeFallbackErrorMessage = "本 Mac 通道授权记录读取失败，未自动恢复；请重新打开或关闭后重试"

    /// Returns a concise, bounded non-empty Chinese error message safe to repeat
    /// across up to 32 channels within loomd's 64 KiB wire frame limit.
    public static func synchronizeErrorMessage(for error: Error) -> String {
        if let capError = error as? MacCapError {
            let trimmed = capError.message.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty {
                let bounded = trimmed.count > 160 ? String(trimmed.prefix(160)) + "…" : trimmed
                return "通道同步失败：\(bounded)"
            }
        }
        return synchronizeFallbackErrorMessage
    }

    /// Returns true only when a restore failure is terminal and the channel
    /// should publish `state: "error"` to loomd instead of staying stuck in
    /// `"restoring"` or surfacing spurious errors after cancellation, close,
    /// suspension, or policy narrowing.
    public static func shouldRecordTerminalError(
        error: MacCapError,
        elapsed: TimeInterval,
        isTaskCancelled: Bool,
        revisionMatches: Bool,
        channelCancelled: Bool,
        stillSaved: Bool,
        canRestore: Bool,
        alreadyActive: Bool
    ) -> Bool {
        guard !isTaskCancelled, revisionMatches, !channelCancelled,
              stillSaved, canRestore, !alreadyActive else { return false }
        guard error.code != .aborted else { return false }
        return ChannelListenerRetry.restoreDelay(error: error, elapsed: elapsed) == nil
    }
}
