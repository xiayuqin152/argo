import AppKit
import LoomKit

/// The host's channel operations and saved intent. Byte forwarding stays in
/// Tunnel; authorization and audit stay on the Mac host request path.
@MainActor
final class MacCapChannels {
    private let service: MacCapChannelService
    private let hostName: () -> String
    private let policy: () -> MacCapHostPolicy
    private let audit: (String, MacCapChannelSpec, MacCapError?) -> Void
    private let onRestoreErrorsChange: () -> Void
    private var restoring: Task<Void, Never>?
    private var revision = 0
    private var pending: [String: MacCapChannelSpec] = [:]
    private var active: [String: MacCapChannelSpec] = [:]
    private var cancelled: Set<String> = []
    private var synchronized = false
    /// Terminal pre-transport restore errors keyed by channel name, merged into
    /// outbound `channel-stats` so loomd transitions failed channels from
    /// `restoring` to `error`.
    private(set) var restoreErrors: [String: String] = [:]
    /// Subset of `restoreErrors` keys belonging to phone-scoped channels
    /// (including unconsented phone channels absent from `pending` and saved
    /// storage), so `revokePhone()` purges them cleanly.
    private var phoneRestoreErrors: Set<String> = []

    init(hostID: UUID, hostName: @escaping () -> String, transport: any MacCapChannelTransport,
         policy: @escaping () -> MacCapHostPolicy,
         audit: @escaping (String, MacCapChannelSpec, MacCapError?) -> Void,
         onRestoreErrorsChange: @escaping () -> Void = {}) {
        service = MacCapChannelService(host: hostID, transport: transport)
        self.hostName = hostName
        self.policy = policy
        self.audit = audit
        self.onRestoreErrorsChange = onRestoreErrorsChange
    }

    private func recordRestoreError(_ name: String, _ message: String) {
        guard !message.isEmpty, restoreErrors[name] != message else { return }
        restoreErrors[name] = message
        onRestoreErrorsChange()
    }

    private func clearRestoreError(_ name: String, notify: Bool = true) {
        phoneRestoreErrors.remove(name)
        guard restoreErrors.removeValue(forKey: name) != nil else { return }
        if notify { onRestoreErrorsChange() }
    }

    /// Suspends active transport channels after `synchronize` throws (e.g.
    /// corrupt local `UserDefaults` storage) and publishes bounded error stats
    /// for every channel in `snapshot` so loomd exits `"restoring"`.
    func failSynchronize(_ snapshot: [MacCapChannelSpec], error: Error) {
        let hadRestoreErrors = !restoreErrors.isEmpty
        suspend()
        let message = MacCapChannelRestorePolicy.synchronizeErrorMessage(for: error)
        for spec in snapshot {
            restoreErrors[spec.name] = message
            if spec.needsPhone { phoneRestoreErrors.insert(spec.name) }
        }
        if hadRestoreErrors || !restoreErrors.isEmpty { onRestoreErrorsChange() }
    }

    func run(_ request: MacCapRequest) async throws -> [String: Any] {
        if request.op.name == "channel.close" {
            let name = try MacCapChannelSpec.name(request)
            if pending[name] != nil { cancelled.insert(name) }
            active[name] = nil
            clearRestoreError(name)
            try service.close(name)
            return [:]
        }
        let spec = try MacCapChannelSpec(request)
        let resolved = try await open(spec) {
            guard spec.tcp != 0 else { return }
            let card = MacCapCard(title: "允许绑定远程 TCP 端口？",
                                  detail: spec.tcpConfirmation(host: self.hostName(), caller: request.caller), choices: [
                .init(title: "拒绝", value: "deny", isDestructive: true),
                .init(title: "允许", value: "allow", isDefault: true),
            ], timeout: MacCapLimits.askTimeout)
            let answer = await withTaskCancellationHandler { await card.result } onCancel: {
                Task { @MainActor in card.dismiss() }
            }
            guard answer == "allow" else { throw MacCapError(.denied, "用户未允许远程 TCP 端口绑定") }
        }
        return resolved.kind == .toMac ? ["localPort": resolved.listenPort] : [:]
    }

    @discardableResult private func open(_ spec: MacCapChannelSpec, confirmation: (() async throws -> Void)? = nil) async throws -> MacCapChannelSpec {
        guard pending[spec.name] == nil else { throw MacCapError(.unavailable, "通道 \(spec.name) 正在打开或恢复，请稍后重试") }
        let rev = revision
        let wasActive = active[spec.name] == spec
        pending[spec.name] = spec
        defer { pending[spec.name] = nil; cancelled.remove(spec.name) }
        func policyAllows() -> Bool {
            let current = policy()
            return current.enabled &&
                current.grant(.channels) != .off &&
                (!spec.needsPhone || current.grant(.phone) != .off)
        }
        func check() throws {
            guard rev == revision, !cancelled.contains(spec.name), policyAllows(),
                  !Task.isCancelled else {
                throw MacCapError(.aborted, "端口通道已关闭")
            }
        }
        try check()
        clearRestoreError(spec.name)
        try await confirmation?()
        try check()
        if spec.kind == .adb { _ = try await MacCapPhone.startServer() }
        if spec.kind == .hdc { try await MacCapPhone.checkHDC() }
        if spec.kind == .usbmux { try MacCapPhone.checkUSBMux() }
        try check()
        let resolved = try await service.open(spec)
        do {
            try check()
        } catch {
            if !wasActive || rev != revision || cancelled.contains(spec.name) || !policyAllows() {
                active[spec.name] = nil
                try? service.close(spec.name)
            }
            throw error
        }
        active[resolved.name] = resolved
        clearRestoreError(resolved.name)
        return resolved
    }

    func synchronize(_ current: [MacCapChannelSpec]) throws -> MacCapChannelRevokeScope? {
        // Apply the first frame synchronously, before the bridge handles any
        // later live requests. A delayed restore must not overwrite their state.
        let previousErrors = restoreErrors
        let plan = try service.synchronize(current, policy: policy()) { spec, error in
            if pending[spec.name] != nil { cancelled.insert(spec.name) }
            active[spec.name] = nil
            clearRestoreError(spec.name, notify: false)
            audit("channel.close", spec, error)
        }
        synchronized = true
        restoreErrors.removeAll()
        phoneRestoreErrors.removeAll()
        for spec in plan.unrestorable {
            restoreErrors[spec.name] = MacCapChannelRestorePolicy.unrestorableErrorMessage
            if spec.needsPhone { phoneRestoreErrors.insert(spec.name) }
        }
        if restoreErrors != previousErrors { onRestoreErrorsChange() }
        restore(plan.restore)
        return plan.revokeScope
    }

    private func restore(_ candidates: [MacCapChannelSpec]) {
        let rev = revision
        let previous = restoring
        previous?.cancel()
        restoring = Task { @MainActor [weak self] in
            await previous?.value
            guard let self, !Task.isCancelled, rev == self.revision else { return }
            do {
                let started = ProcessInfo.processInfo.systemUptime
                var pendingRestore = candidates
                while !pendingRestore.isEmpty {
                    var retry: [MacCapChannelSpec] = []
                    for spec in pendingRestore {
                        guard !Task.isCancelled, rev == self.revision else { return }
                        // Recheck both saved intent and grants after every delay.
                        guard try service.saved().contains(spec), spec.canRestore(policy: policy()) else { continue }
                        if active[spec.name] == spec { continue }
                        do {
                            let resolved = try await open(spec)
                            audit("channel.open", resolved, nil)
                        } catch is CancellationError {
                            return
                        } catch {
                            guard !Task.isCancelled, rev == self.revision else { return }
                            let failure = error as? MacCapError ?? MacCapError(.failed, error.localizedDescription)
                            audit("channel.open", spec, failure)
                            let elapsed = ProcessInfo.processInfo.systemUptime - started
                            if ChannelListenerRetry.restoreDelay(error: failure, elapsed: elapsed) != nil {
                                retry.append(spec)
                            } else if MacCapChannelRestorePolicy.shouldRecordTerminalError(
                                error: failure,
                                elapsed: elapsed,
                                isTaskCancelled: Task.isCancelled,
                                revisionMatches: rev == self.revision,
                                channelCancelled: cancelled.contains(spec.name),
                                stillSaved: (try? service.saved().contains(spec)) == true,
                                canRestore: spec.canRestore(policy: policy()),
                                alreadyActive: active[spec.name] == spec
                            ) {
                                if spec.needsPhone { phoneRestoreErrors.insert(spec.name) }
                                recordRestoreError(spec.name, failure.message)
                            }
                        }
                    }
                    guard !retry.isEmpty else { return }
                    try await Task.sleep(nanoseconds: UInt64(ChannelListenerRetry.interval * 1_000_000_000))
                    pendingRestore = retry
                }
            } catch is CancellationError {
                return
            } catch {
                guard !Task.isCancelled, rev == self.revision else { return }
                NSLog("Argo 通道恢复失败（%@）：%@", hostName(), error.localizedDescription)
            }
        }
    }

    func suspend(closeTransport: Bool = true) {
        synchronized = false
        revision += 1
        restoring?.cancel()
        active.removeAll()
        restoreErrors.removeAll()
        phoneRestoreErrors.removeAll()
        service.suspend(closeTransport: closeTransport)
    }

    func revoke() {
        suspend()
        service.revoke()
    }

    /// A phone (adb/hdc/usbmux) channel of this host is approved and saved.
    /// Unreadable saved channels are logged and offered as closable, so the
    /// menu never hides a channel it could not read (BG72-04).
    var hasPhone: Bool {
        do {
            return try service.saved().contains { $0.needsPhone }
        } catch {
            NSLog("Argo 读取已保存的通道失败（%@）：%@", hostName(), error.localizedDescription)
            return true
        }
    }

    func revokePhone() {
        restoring?.cancel()
        let pendingPhone = pending.compactMap { $0.value.needsPhone ? $0.key : nil }
        for name in pendingPhone { cancelled.insert(name) }
        var savedPhone: [String] = []
        var firstError: Error?
        var errorsChanged = false
        do {
            savedPhone = try service.saved().filter(\.needsPhone).map(\.name)
        } catch {
            NSLog("Argo 读取已保存的通道失败（%@），已清空不可读记录：%@", hostName(), error.localizedDescription)
            active.removeAll()
            phoneRestoreErrors.removeAll()
            if !restoreErrors.isEmpty { restoreErrors.removeAll(); errorsChanged = true }
            service.revoke()
        }
        for name in Set(pendingPhone).union(savedPhone) {
            active[name] = nil
            phoneRestoreErrors.remove(name)
            if restoreErrors.removeValue(forKey: name) != nil { errorsChanged = true }
            do {
                try service.close(name)
            } catch {
                if firstError == nil { firstError = error }
            }
        }
        for name in phoneRestoreErrors {
            if restoreErrors.removeValue(forKey: name) != nil { errorsChanged = true }
        }
        phoneRestoreErrors.removeAll()
        if errorsChanged { onRestoreErrorsChange() }
        if synchronized {
            do {
                let pendingRestore = try service.saved().filter { active[$0.name] != $0 }
                if !pendingRestore.isEmpty { restore(pendingRestore) }
            } catch {
                if firstError == nil { firstError = error }
            }
        }
        if let firstError {
            NSLog("Argo 手机通道关闭失败（%@）：%@", hostName(), firstError.localizedDescription)
        }
    }
}
