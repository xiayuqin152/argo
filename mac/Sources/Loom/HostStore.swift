import AppKit
import Foundation
import LoomKit

@MainActor
final class HostStore: ObservableObject {
    static let shared = HostStore()
    private let archive = HostArchive(defaults: .standard)
    private let layouts = HostLayoutStore()
    private let pageStates = HostPageStateStore()

    /// Every saved host's tunnel ports are the authority no channel may reach
    /// or take (BG107-01), whether or not that host is connected.
    @Published private(set) var hosts: [LoomHost] = [] {
        didSet { ArgoLocalPorts.shared.setSavedHosts(hosts) }
    }
    @Published private(set) var storageError: String?
    @Published private(set) var recoveryNotice: String?
    /// Entries kept as stored because this Argo cannot read them (BG162-01).
    @Published private(set) var unreadable: [HostArchive.Unreadable] = []

    private init() {
        hosts = archive.hosts
        let deduplicated = ArgoLocalPorts.deduplicateSavedPorts(&hosts)
        ArgoLocalPorts.shared.setSavedHosts(hosts) // observers do not run in init
        storageError = archive.loadError
        recoveryNotice = archive.recoveryNotice
        unreadable = archive.unreadable
        if deduplicated, !isReadOnly { persist() }
        // BG187-02: an unreadable 「本地」 entry gets a stand-in with its id,
        // never a second local host.
        if let standIn = archive.localStandIn() { hosts.insert(standIn, at: 0) }
        _ = ensureLocalHost()
    }

    func host(_ id: UUID) -> LoomHost? { hosts.first { $0.id == id } }

    var remoteHosts: [LoomHost] { hosts.filter { !$0.isLocal } }
    var localHost: LoomHost { LocalHostIdentity.local(in: hosts) ?? ensureLocalHost() }
    var isReadOnly: Bool { archive.loadError != nil }

    func dismissRecoveryNotice() { recoveryNotice = nil }

    /// Whether 「备份并重置」 applies: the whole record is not a list.
    var canResetList: Bool { archive.listUnreadable }

    /// The user deletes one unreadable entry in 「连接」.
    func removeUnreadable(at index: Int) {
        do {
            try archive.removeUnreadable(at: index)
            unreadable = archive.unreadable
        } catch { storageError = error.localizedDescription }
    }

    /// 「备份并重置」: only after the original is in a backup file.
    func backupAndReset() {
        do {
            let backup = try archive.backupAndReset(keepingLocalFrom: hosts)
            storageError = nil
            hosts = archive.hosts
            unreadable = []
            recoveryNotice = "原远程列表已备份为 \(backup.path)，列表已重置，需要重新配对"
        } catch { storageError = error.localizedDescription }
    }

    /// First launch creates the stable local host in the same saved-host list
    /// used by windows, layouts, browser profiles, notifications and resources.
    @discardableResult
    func ensureLocalHost() -> LoomHost {
        let result = LocalHostIdentity.ensureLocal(in: &hosts)
        if result.created { persist() }
        return result.host
    }

    /// The saved host for a gateway address, so pairing the same dev machine
    /// again keeps its id, its local ports and therefore its page origin.
    func host(address: String, port: Int) -> LoomHost? {
        hosts.first { $0.address.caseInsensitiveCompare(address) == .orderedSame && $0.gatewayPort == port }
    }

    /// Saves edits to a paired host. A new host gets its
    /// local ports on first connect (port probing stays off the main thread).
    func save(_ host: LoomHost) throws {
        var host = host
        var saved = hosts
        host.name = host.name.trimmingCharacters(in: .whitespacesAndNewlines)
        if host.isLocal {
            // No certificate, device pairing or SSH target exists locally.
            host.address = ""
            host.fingerprint = ""
            host.deviceID = ""
            host.target = ""
            host.gatewayPort = 0
            host.transport = .direct
            host.browserViaDevMachine = false
        } else {
            try host.validate()
        }
        if let other = HostNames.clash(host, in: hosts) { throw LoomError.message(HostNames.clashMessage(other.displayName)) }
        if let index = saved.firstIndex(where: { $0.id == host.id }) {
            // The ports belong to the connection, not to the editor's copy.
            host.localPort = hosts[index].localPort
            host.socksPort = hosts[index].socksPort
            saved[index] = host
        } else {
            saved.append(host)
        }
        try archive.save(saved)
        hosts = saved
    }

    /// Saves edits to a paired host: validates archive writability, host fields,
    /// name clash and any Tailcat address before touching the credential store,
    /// then persists credentials before saving the host.
    func saveEdit(_ host: LoomHost, tailcatAddress: String? = nil) throws {
        try archive.requireWritable()
        var named = host
        named.name = named.name.trimmingCharacters(in: .whitespacesAndNewlines)
        if !named.isLocal {
            try named.validate()
        }
        if let other = HostNames.clash(named, in: hosts) { throw LoomError.message(HostNames.clashMessage(other.displayName)) }
        if let tailcatAddress {
            guard !named.isLocal && named.transport == .tailcat && TailcatCode.validAddress(tailcatAddress) else {
                throw LoomError.message("内部错误：Tailcat 凭据格式不对")
            }
            try TailcatCredentialStore.save(tailcatAddress, for: named.id)
        } else if !named.isLocal && named.transport == .tailcat {
            if try TailcatCredentialStore.read(named.id) == nil {
                throw LoomError.message("请粘贴 argo tailcat code 的连接码")
            }
        }
        try save(named)
    }

    /// Stores a fresh pairing: validates archive writability, host fields, name
    /// clash and any Tailcat address before touching the credential store, then
    /// persists credentials before saving the host so a host is never saved
    /// without its credentials.
    func savePairing(_ host: LoomHost, token: String, tailcatAddress: String? = nil) throws {
        try archive.requireWritable()
        try host.validate()
        var named = host
        named.name = named.name.trimmingCharacters(in: .whitespacesAndNewlines)
        if let other = HostNames.clash(named, in: hosts) { throw LoomError.message(HostNames.clashMessage(other.displayName)) }
        guard GatewayCredential.validToken(token) else {
            throw LoomError.message("内部错误：设备凭据格式不对")
        }
        if let tailcatAddress {
            guard TailcatCode.validAddress(tailcatAddress) else {
                throw LoomError.message("内部错误：Tailcat 凭据格式不对")
            }
        }
        try DeviceTokenStore.save(token, for: host.id)
        if let tailcatAddress {
            try TailcatCredentialStore.save(tailcatAddress, for: host.id)
        }
        try save(host)
        if tailcatAddress == nil && host.transport == .direct {
            TailcatCredentialStore.delete(host.id)
        }
        dismissRecoveryNotice()
    }

    /// Deletes the host, its keychain item and every piece of local state that
    /// belonged to it: saved layout, page-hang records, browser profile and
    /// cookie policy, zoom levels and address history, Mac-capability policy/channel consent/audit log, domain cleanup
    /// cleanup journal, legacy tab archive and window frame. The device stays
    /// registered on the dev machine until `loomd devices revoke`.
    ///
    /// `completion` receives the human-readable cleanup failures (empty on
    /// success). The saved host is gone even when one file could not be removed.
    func delete(_ id: UUID, completion: (([String]) -> Void)? = nil) {
        guard !isReadOnly else { completion?([]); return }
        var failures: [String] = []
        func attempt(_ what: String, _ body: () throws -> Void) {
            do { try body() }
            catch { failures.append("\(what)：\(error.localizedDescription)") }
        }
        hosts.removeAll { $0.id == id }
        HostSessionCenter.shared.remove(id)
        DeviceTokenStore.delete(id)
        TailcatCredentialStore.delete(id)
        MacCapCenter.shared.forget(id)
        attempt("Mac 能力审计日志") { try MacCapCenter.shared.audit.remove(host: id.uuidString) }
        attempt("布局文件") { try HostLayoutWriter.delete(hostID: id, from: layouts) }
        attempt("页面状态副本") { try HostLayoutWriter.deletePageState(hostID: id, from: pageStates) }
        attempt("页面挂起记录") { try PageHangStore().delete(hostID: id) }
        attempt("域名清理记录") {
            try DomainCleanupJournal(file: DomainCleanupJournal.file(host: id)).delete()
        }
        BrowserCookieSettings(host: id).remove()
        // The site levels are a list of where the user set a zoom by hand, and
        // the address history is the most sensitive preference left behind;
        // neither may outlive the dev machine it belongs to (finding 10, F5).
        BrowserZoomSettings.remove(host: id)
        BrowserHistorySettings(host: id).removeAll()
        UserDefaults.standard.removeObject(forKey: LegacyBrowserTabsCleanup.defaultsKey(host: id))
        NSWindow.removeFrame(usingName: "loom.window.\(id.uuidString)")
        persist()
        let syncFailures = failures
        BrowserTabsController.purgeStore(hostID: id) { error in
            var reported = syncFailures
            if let error { reported.append("浏览器数据：\(error.localizedDescription)") }
            completion?(reported)
        }
    }

    /// Local ports (HTTP and SOCKS) of every host except `id`.
    func ports(except id: UUID) -> [Int] {
        hosts.filter { $0.id != id }.flatMap { [$0.localPort, $0.socksPort] }.filter { $0 != 0 }
    }

    /// Records the local ports a connection picked; ignored when the host was
    /// deleted meanwhile or when another host already owns a requested port.
    @discardableResult
    func setPorts(local: Int, socks: Int, for id: UUID) -> Bool {
        guard let index = hosts.firstIndex(where: { $0.id == id }) else { return false }
        if local > 0, socks > 0, local == socks { return false }
        let taken = Set(ports(except: id))
        if (local > 0 && taken.contains(local)) || (socks > 0 && taken.contains(socks)) {
            return false
        }
        guard hosts[index].localPort != local || hosts[index].socksPort != socks else { return true }
        hosts[index].localPort = local
        hosts[index].socksPort = socks
        persist()
        return true
    }

    /// Reconciles a verified live local daemon's port against stale offline
    /// remote entries so `ArgoLocalPorts` always protects the live local loomd.
    @discardableResult
    func reconcileLocalPort(_ port: Int, for id: UUID) -> Bool {
        var updated = hosts
        guard ArgoLocalPorts.shared.reconcileLocalSavedPort(port, for: id, in: &updated) else {
            return false
        }
        if updated != hosts {
            hosts = updated
            if !isReadOnly { persist() }
        }
        return true
    }

    private func persist() {
        do { try archive.save(hosts) }
        catch { storageError = error.localizedDescription }
    }
}
