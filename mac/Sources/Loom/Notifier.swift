import AppKit
import Foundation
import LoomKit
import UserNotifications

/// UNNotificationSound has no volume control for ordinary notifications. Named
/// macOS sounds therefore play through NSSound at the chosen volume; the alert
/// itself still goes through UNUserNotificationCenter. Copy AppKit's cached
/// named NSSound per playback so overlapping notices keep independent volume
/// and completion state, and retain each copy until playback finishes.
@MainActor
private final class NotificationSoundPlayer: NSObject, NSSoundDelegate {
    static let shared = NotificationSoundPlayer()
    private var playing: [ObjectIdentifier: NSSound] = [:]

    @discardableResult
    func play(_ choice: AgentNotificationSound, volume: Int) -> Bool {
        guard let name = choice.soundName,
              let sound = NSSound(named: NSSound.Name(name))?.copy() as? NSSound else { return false }
        sound.volume = Float(AgentNotificationSettings.normalizedVolume(volume)) / 100
        sound.delegate = self
        let id = ObjectIdentifier(sound)
        playing[id] = sound
        guard sound.play() else {
            playing.removeValue(forKey: id)
            return false
        }
        return true
    }

    func sound(_ sound: NSSound, didFinishPlaying didFinish: Bool) {
        playing.removeValue(forKey: ObjectIdentifier(sound))
    }
}

/// System notifications; only available when running from the .app bundle.
@MainActor
enum Notifier {
    nonisolated static let hostKey = "host"
    nonisolated static let targetKey = "loom.agent.target"
    private static let soundKey = "loom.notify.sound"
    private static let volumeKey = "loom.notify.volume"
    /// The one-time 「通知没有弹出」 hint was shown (FT16-03 ③). Not a setting.
    private static let deniedHintKey = "loom.notify.deniedHintShown"
    private static var gate = NotificationGate(hintShown: UserDefaults.standard.bool(forKey: deniedHintKey))
    /// The system's current answer changed (FT16-03): every page shows it.
    static var onPermission: ((NotificationPermission) -> Void)?
    /// A needs-you notice was dropped while denied; true when a page showed the hint.
    static var onDroppedNeedsYou: ((UUID) -> Bool)?
    static var permission: NotificationPermission? { gate.permission }
    /// Notifications posted while the permission prompt is open, one per
    /// identifier (BH-NEXT-13).
    private static var pending = PendingNotifications<UNMutableNotificationContent>()
    /// Transient MacCap ask notifications posted during this launch so the
    /// startup stale-ask sweep never removes a live card's notice.
    private static var activeMacCapAsks: Set<String> = []
    /// Last reconciled active waiting set per host and generation counter to
    /// drop stale async `getDeliveredNotifications` callbacks and avoid XPC churn.
    private static var reconciledWaiting: [UUID: Set<String>] = [:]
    private static var reconcileGen: [UUID: UInt64] = [:]

    static var available: Bool { Bundle.main.bundleIdentifier != nil && Bundle.main.bundleURL.pathExtension == "app" }

    static func setUp(delegate: UNUserNotificationCenterDelegate) {
        guard available else { return }
        UNUserNotificationCenter.current().delegate = delegate
        refreshPermission()
        reconcileDeliveredOnLaunch()
    }

    /// Reads what macOS allows now (System Settings may have changed it while
    /// Argo was in the background). Reading never shows the permission prompt.
    static func refreshPermission() {
        guard available else { return }
        Task {
            let status = await UNUserNotificationCenter.current().notificationSettings().authorizationStatus
            await MainActor.run { apply(gate.read(permission(of: status))) }
        }
    }

    nonisolated static func permission(of status: UNAuthorizationStatus) -> NotificationPermission {
        switch status {
        case .authorized, .provisional: return .granted
        case .denied: return .denied
        case .notDetermined: return .notDetermined
        @unknown default: return .notDetermined
        }
    }

    private static func apply(_ result: (changed: Bool, flush: Bool)) {
        UserDefaults.standard.set(gate.hintShown, forKey: deniedHintKey)
        if result.flush {
            for item in pending.drain() { add(item.content, identifier: item.identifier) }
        } else if gate.request == .denied {
            _ = pending.drain()
        }
        if result.changed, let permission = gate.permission { onPermission?(permission) }
    }

    /// Posts a notification; clicking it brings the host's window forward.
    /// An Agent notification passes its stable identifier and target so the
    /// shell can withdraw or replace it and focus the exact run (D54), and
    /// its kind's presentation (FT5-02); other notices keep the default sound.
    static func post(title: String, body: String, hostName: String, hostID: UUID,
                     reply: AttentionQuestion? = nil, identifier: String? = nil,
                     target: AttentionTarget? = nil, threadIdentifier: String? = nil, switchCLI: Bool = false, silent: Bool = false,
                     continueNotice: AgentContinueNotice? = nil, needsYou: Bool = false, budget: Bool = false,
                     presentation: NotificationPresentation? = nil,
                     sound: AgentNotificationSound = .systemDefault, volume: Int = 100) {
        guard available else { return }
        let content = UNMutableNotificationContent()
        content.title = title
        content.subtitle = hostName
        content.body = body
        content.userInfo = [hostKey: hostID.uuidString]
        // A silent post updates a notice already shown (a grouped error's count).
        // A named sound travels with the content so a post held for the system
        // permission prompt plays only when it is actually handed to macOS.
        let audible = !silent && sound != .none
        content.sound = audible && sound == .systemDefault ? .default : nil
        if audible, sound.soundName != nil {
            content.userInfo[soundKey] = sound.rawValue
            content.userInfo[volumeKey] = AgentNotificationSettings.normalizedVolume(volume)
        }
        if let presentation {
            // Done defaults to .none and therefore keeps FT5-02's passive
            // presentation. Choosing any audible sound is an explicit opt-in
            // to an active notification; a silent replacement stays passive.
            content.interruptionLevel = presentation.passive && !audible ? .passive : .active
            content.relevanceScore = presentation.relevance
        }
        if let threadIdentifier { content.threadIdentifier = threadIdentifier }
        if let reply { NotifyReply.prepare(content, question: reply, host: hostID) }
        if let continueNotice { NotifyReply.prepare(content, continuing: continueNotice) }
        if switchCLI { NotifyReply.prepareSwitchCLI(content) }
        if budget { NotifyReply.prepareBudget(content) }
        if let target, let data = try? JSONEncoder().encode(target) {
            content.userInfo[targetKey] = String(decoding: data, as: UTF8.self)
        }
        let id = identifier ?? (content.categoryIdentifier.isEmpty ? UUID().uuidString : content.categoryIdentifier)
        if id.hasPrefix(AttentionNotice.macCapAskPrefix) { activeMacCapAsks.insert(id) }
        switch gate.post(needsYou: needsYou) {
        case .add:
            add(content, identifier: id)
        case .drop(let hint):
            // macOS does not allow it. The first lost needs-you notice is
            // explained once in the page, which also says how to allow it.
            if hint, onDroppedNeedsYou?(hostID) == true {
                gate.hinted()
                UserDefaults.standard.set(true, forKey: deniedHintKey)
            }
        case .hold:
            pending.add(id, content)
        case .ask:
            pending.add(id, content)
            UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge]) { granted, _ in
                Task { @MainActor in apply(gate.answered(granted: granted)) }
            }
        }
    }

    /// An explicit preview does not create a banner and needs no notification
    /// permission. System-default and mute intentionally have no preview.
    @discardableResult
    static func preview(sound: AgentNotificationSound, volume: Int) -> Bool {
        guard available else { return false }
        return NotificationSoundPlayer.shared.play(sound, volume: volume)
    }

    /// The settings page's test button uses the same permission gate, content
    /// construction, named-sound playback and presentation as a real notice.
    /// It deliberately bypasses Agent switches and visible-run suppression:
    /// the user just asked for this exact test while the settings page is focused.
    static func test(kind: AgentNotificationKind, settings: AgentNotificationSettings, hostName: String, hostID: UUID) {
        guard kind == .waiting || kind == .done else { return }
        let choice = settings.sound(for: kind)
        let category = kind == .done ? "已完成" : "等你回答"
        post(title: "Argo 测试通知", body: "这是一条「\(category)」测试通知，使用该类通知保存的声音与音量。",
             hostName: hostName, hostID: hostID, identifier: "loom.test.\(UUID().uuidString)",
             needsYou: true, presentation: kind.presentation, sound: choice.sound, volume: choice.volume)
    }

    /// Removes delivered and still-queued notifications by their stable id.
    static func withdraw(_ identifiers: [String]) {
        guard available, !identifiers.isEmpty else { return }
        let ids = Set(identifiers)
        activeMacCapAsks.subtract(ids)
        pending.remove(ids)
        UNUserNotificationCenter.current().removePendingNotificationRequests(withIdentifiers: identifiers)
        UNUserNotificationCenter.current().removeDeliveredNotifications(withIdentifiers: identifiers)
    }

    /// Removes leftover transient `loom.maccap.ask.*` notifications left in
    /// Notification Center by prior app runs (e.g. an update or crash while a
    /// 60 s approval card was open).
    static func reconcileDeliveredOnLaunch() {
        guard available else { return }
        UNUserNotificationCenter.current().getDeliveredNotifications { notifications in
            let delivered = notifications.map(\.request.identifier)
            let stale = AttentionNotice.staleDeliveredMacCapAskIdentifiers(delivered: delivered)
            guard !stale.isEmpty else { return }
            Task { @MainActor in
                let toRemove = stale.filter { !activeMacCapAsks.contains($0) }
                guard !toRemove.isEmpty else { return }
                withdraw(toRemove)
            }
        }
    }

    /// Removes any delivered `loom.waiting.<host>.*` notifications that do not
    /// match an active waiting question in the host's complete snapshot
    /// (including leftovers delivered before an app update & relaunch).
    static func reconcileDeliveredWaiting(hostID: UUID, activeQuestions: [AttentionQuestion]) {
        guard available else { return }
        let active = AttentionNotice.activeWaitingIdentifiers(host: hostID, questions: activeQuestions)
        guard reconciledWaiting[hostID] != active else { return }
        reconciledWaiting[hostID] = active
        let gen = (reconcileGen[hostID] ?? 0) &+ 1
        reconcileGen[hostID] = gen
        UNUserNotificationCenter.current().getDeliveredNotifications { notifications in
            let delivered = notifications.map(\.request.identifier)
            let stale = AttentionNotice.staleDeliveredWaitingIdentifiers(
                delivered: delivered, host: hostID, activeIdentifiers: active)
            guard !stale.isEmpty else { return }
            Task { @MainActor in
                guard reconcileGen[hostID] == gen else { return }
                withdraw(stale)
            }
        }
    }

    /// Clears delivered waiting notifications and reconciliation state when a
    /// host is deleted.
    static func forgetHost(_ hostID: UUID) {
        reconciledWaiting.removeValue(forKey: hostID)
        let gen = (reconcileGen[hostID] ?? 0) &+ 1
        reconcileGen[hostID] = gen
        guard available else { return }
        UNUserNotificationCenter.current().getDeliveredNotifications { notifications in
            let delivered = notifications.map(\.request.identifier)
            let stale = AttentionNotice.staleDeliveredWaitingIdentifiers(
                delivered: delivered, host: hostID, activeIdentifiers: [])
            Task { @MainActor in
                guard reconcileGen[hostID] == gen else { return }
                reconcileGen.removeValue(forKey: hostID)
                guard !stale.isEmpty else { return }
                withdraw(stale)
            }
        }
    }

    static func post(_ notice: AgentNotification, hostName: String, settings: AgentNotificationSettings) {
        let choice = settings.sound(for: notice.kind)
        post(title: String(notice.title.prefix(200)), body: String(notice.body.prefix(1000)),
             hostName: hostName, hostID: notice.host, reply: notice.question,
             identifier: notice.identifier, target: notice.target,
             threadIdentifier: notice.threadIdentifier, switchCLI: notice.offersSwitchCLI, silent: notice.silent,
             continueNotice: AgentContinueNotice(notice),
             needsYou: notice.kind == .waiting || notice.kind == .error || notice.kind == .budget, budget: notice.offersBudget,
             presentation: notice.kind.presentation, sound: choice.sound, volume: choice.volume)
    }

    private static func add(_ content: UNMutableNotificationContent, identifier: String) {
        if let raw = content.userInfo[soundKey] as? String,
           let sound = AgentNotificationSound(rawValue: raw) {
            let volume = content.userInfo[volumeKey] as? Int ?? 100
            NotificationSoundPlayer.shared.play(sound, volume: volume)
        }
        UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: identifier, content: content, trigger: nil))
    }
}
