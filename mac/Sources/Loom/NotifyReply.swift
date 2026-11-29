import Foundation
import LoomKit
import UserNotifications

/// Registers reply/choice actions and routes responses through the same
/// daemon message delivery used by the menu bar. Notification payloads never
/// consult whichever host, workspace or terminal happens to have focus now.
@MainActor
enum NotifyReply {
    private static let payloadKey = "loom.agent.reply"
    private static var categories: [String: UNNotificationCategory] = [:]
    private static var order: [String] = [] // oldest first; bounds the registered set

    /// A completion/error notice carries its host-qualified target so a click
    /// opens the window and locates that run (D54).
    nonisolated static func target(_ value: Any?) -> AttentionTarget? {
        guard let text = value as? String, let data = text.data(using: .utf8),
              let target = try? JSONDecoder().decode(AttentionTarget.self, from: data),
              target.deliverable else { return nil }
        return target
    }

    static func prepare(_ content: UNMutableNotificationContent, question: AttentionQuestion, host: UUID) {
        let notice = AttentionNotice(host: host, question: question)
        guard let payload = try? JSONEncoder().encode(notice) else { return }
        content.userInfo[payloadKey] = String(decoding: payload, as: UTF8.self)
        let identifier = AttentionNotice.waitingIdentifier(host: host, run: question.run,
                                                            agent: question.agent, questionID: question.questionID)
        content.threadIdentifier = "\(host.uuidString).\(question.run)"
        // A background job is answered after attaching: a click opens it.
        if question.isBackground { return }
        // A browser ask-user is answered on the page: clicking the notice
        // opens its tab (B-01). It, like a terminal-only question, has no
        // reply actions (the LoomKit list is empty).
        let actions: [UNNotificationAction] = notice.replyActions.map { action in
            action.id == AttentionNotice.replyAction
                ? UNTextInputNotificationAction(identifier: action.id, title: action.title, options: [.authenticationRequired],
                                                textInputButtonTitle: "发送", textInputPlaceholder: "输入给 Agent 的回复")
                : UNNotificationAction(identifier: action.id, title: action.title, options: [.authenticationRequired])
        }
        if let reason = question.terminalOnly {
            content.body += "\n" + reason // a click still opens the Agent's terminal
        }
        for line in notice.optionLines { content.body += "\n" + line }
        if question.acceptsReply, question.options.count > AttentionNotice.maxOptions {
            content.body += "\n更多选项可在菜单栏「等你回答」中回答"
        }
        categories[identifier] = UNNotificationCategory(identifier: identifier, actions: actions, intentIdentifiers: [], options: [.customDismissAction])
        order.removeAll { $0 == identifier }
        order.append(identifier)
        while order.count > 64 { categories.removeValue(forKey: order.removeFirst()) }
        UNUserNotificationCenter.current().setNotificationCategories(registered())
        content.categoryIdentifier = identifier
    }

    private static let continueKey = "loom.agent.continue"
    private static var continueRegistered = false

    /// MAC-05: a completion notice gets a 「继续…」 text field. One fixed
    /// category serves every run; the run travels in the payload.
    static func prepare(_ content: UNMutableNotificationContent, continuing notice: AgentContinueNotice) {
        guard let payload = try? JSONEncoder().encode(notice) else { return }
        content.userInfo[continueKey] = String(decoding: payload, as: UTF8.self)
        if !continueRegistered {
            continueRegistered = true
            categories[AgentContinueNotice.category] = UNNotificationCategory(
                identifier: AgentContinueNotice.category,
                actions: [UNTextInputNotificationAction(
                    identifier: AgentContinueNotice.action, title: "继续…", options: [.authenticationRequired],
                    textInputButtonTitle: "发送", textInputPlaceholder: "给 Agent 的下一条指令（在忙就排队）")],
                intentIdentifiers: [], options: [.customDismissAction])
            UNUserNotificationCenter.current().setNotificationCategories(registered())
        }
        content.categoryIdentifier = AgentContinueNotice.category
    }

    /// FT21-02: 「换 CLI 接着做…」 on a stopped automatic continuation. The
    /// response is routed by AppDelegate with the notice's target.
    private static let switchCLICategory = UNNotificationCategory(
        identifier: "loom.notice.switchCLI",
        actions: [UNNotificationAction(identifier: AgentNotification.switchCLIAction, title: "换 CLI 接着做…", options: [.foreground])],
        intentIdentifiers: [], options: [])

    static func prepareSwitchCLI(_ content: UNMutableNotificationContent) {
        UNUserNotificationCenter.current().setNotificationCategories(registered())
        content.categoryIdentifier = switchCLICategory.identifier
    }

    // Budget guard: one fixed category for every crossing. 继续观察 only
    // dismisses; 打开会话 locates the run (like a click); 打断 asks loomd to
    // write the CLI's interrupt key. The run travels in the notice target.
    static let budgetWatchAction = "loom.budget.watch"
    static let budgetOpenAction = "loom.budget.open"
    static let budgetInterruptAction = "loom.budget.interrupt"
    private static let budgetCategory = UNNotificationCategory(
        identifier: "loom.notice.budget",
        actions: [
            UNNotificationAction(identifier: budgetWatchAction, title: "继续观察", options: []),
            UNNotificationAction(identifier: budgetOpenAction, title: "打开会话", options: [.foreground]),
            UNNotificationAction(identifier: budgetInterruptAction, title: "打断", options: [.authenticationRequired]),
        ],
        intentIdentifiers: [], options: [.customDismissAction])

    static func prepareBudget(_ content: UNMutableNotificationContent) {
        UNUserNotificationCenter.current().setNotificationCategories(registered())
        content.categoryIdentifier = budgetCategory.identifier
    }

    /// The categories this app uses. macOS replaces the whole registered set
    /// on every call, so each registration names all of them: a question must
    /// not unregister the budget actions, and vice versa.
    private static func registered() -> Set<UNNotificationCategory> {
        Set(categories.values).union([switchCLICategory, budgetCategory])
    }

    /// true means this is an Agent notification, including a dismissal. Other
    /// notifications keep the existing bring-host-window-forward behavior.
    static func handle(_ response: UNNotificationResponse) async -> Bool {
        let content = response.notification.request.content
        if content.categoryIdentifier == budgetCategory.identifier {
            guard response.actionIdentifier != UNNotificationDismissActionIdentifier else { return true }
            let target = target(content.userInfo[Notifier.targetKey])
            switch response.actionIdentifier {
            case UNNotificationDefaultActionIdentifier, budgetOpenAction:
                if let target { await MainActor.run { AttentionCenter.shared.focus(target) } }
            case budgetInterruptAction:
                // A failed interrupt opens the run instead of pretending it
                // was sent; the terminal is still there to do it by hand.
                var sent = false
                if let target { sent = await AttentionCenter.shared.interrupt(target) }
                if !sent, let target { await MainActor.run { AttentionCenter.shared.focus(target) } }
            default:
                break // 继续观察: the notice is dismissed.
            }
            return true
        }
        if let payload = response.notification.request.content.userInfo[continueKey] as? String,
           let notice = try? JSONDecoder().decode(AgentContinueNotice.self, from: Data(payload.utf8)) {
            guard response.actionIdentifier != UNNotificationDismissActionIdentifier else { return true }
            guard let text = notice.reply(action: response.actionIdentifier, text: (response as? UNTextInputNotificationResponse)?.userText) else {
                AttentionCenter.shared.focus(notice.target) // a click on the notice itself
                return true
            }
            let name = HostStore.shared.host(notice.host)?.displayName ?? "远程"
            if !(await AttentionCenter.shared.reply(notice.entry(hostName: name), text: text)) { AttentionCenter.shared.showPanel() }
            return true
        }
        guard let payload = response.notification.request.content.userInfo[payloadKey] as? String,
              let notice = try? JSONDecoder().decode(AttentionNotice.self, from: Data(payload.utf8)) else { return false }
        if response.actionIdentifier == UNNotificationDismissActionIdentifier { return true }
        if response.actionIdentifier == UNNotificationDefaultActionIdentifier {
            AttentionCenter.shared.focus(notice.target)
            return true
        }
        guard let text = notice.reply(action: response.actionIdentifier, text: (response as? UNTextInputNotificationResponse)?.userText) else { return true }
        let name = HostStore.shared.host(notice.host)?.displayName ?? "远程"
        let entry = AttentionEntry(host: notice.host, hostName: name, question: notice.question)
        if !(await AttentionCenter.shared.reply(entry, text: text)) { AttentionCenter.shared.showPanel() }
        return true
    }
}
