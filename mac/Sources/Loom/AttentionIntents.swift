import AppIntents
import Foundation
import LoomKit

/// FT125-03: the 「等你回答」 panel's Agents for Shortcuts, Spotlight (macOS 15
/// runs them directly) and Raycast's system actions. Everything reads and
/// sends through AttentionCenter; there is no new loomd endpoint. Permission
/// prompts are never answered from here (AttentionShortcuts.refusal).

/// One waiting Agent, identified like the panel's row (host/run/agent/question).
struct WaitingAgentEntity: AppEntity {
    static let typeDisplayRepresentation: TypeDisplayRepresentation = "等你的 Agent"
    static let defaultQuery = WaitingAgentQuery()

    let id: String
    let title: String
    let host: String
    let question: String

    init(_ line: AttentionShortcuts.Line) {
        id = line.id; title = line.title; host = line.host; question = line.question
    }

    var displayRepresentation: DisplayRepresentation {
        DisplayRepresentation(title: "\(title)", subtitle: "\(host) · \(question)")
    }
}

struct WaitingAgentQuery: EntityQuery {
    @MainActor func entities(for identifiers: [String]) async throws -> [WaitingAgentEntity] {
        _ = await AttentionCenter.shared.waitForSnapshot()
        let wanted = Set(identifiers)
        return AttentionCenter.shared.shortcutLines().filter { wanted.contains($0.id) }.map(WaitingAgentEntity.init)
    }

    @MainActor func suggestedEntities() async throws -> [WaitingAgentEntity] {
        _ = await AttentionCenter.shared.waitForSnapshot()
        return AttentionCenter.shared.shortcutLines().map(WaitingAgentEntity.init)
    }
}

struct ListWaitingAgentsIntent: AppIntent {
    static let title: LocalizedStringResource = "列出等我处理的 Agent"
    static let description = IntentDescription("列出在等你回答的 Agent：标题、远程和它在问什么。")
    static let openAppWhenRun = false

    @MainActor func perform() async throws -> some IntentResult & ReturnsValue<String> & ProvidesDialog {
        let online = await AttentionCenter.shared.waitForSnapshot()
        let text = AttentionShortcuts.summary(AttentionCenter.shared.shortcutLines(), online: online)
        return .result(value: text, dialog: "\(text)")
    }
}

struct OpenWaitingAgentIntent: AppIntent {
    static let title: LocalizedStringResource = "打开等我的 Agent"
    static let description = IntentDescription("在 Argo 里打开这个 Agent 的终端。")
    static let openAppWhenRun = true

    @Parameter(title: "Agent") var agent: WaitingAgentEntity

    @MainActor func perform() async throws -> some IntentResult {
        guard let entry = AttentionCenter.shared.entries.first(where: { $0.id == agent.id }) else {
            throw AttentionIntentError.message("这个 Agent 已不在等你回复")
        }
        AttentionCenter.shared.focus(entry.target)
        return .result()
    }
}

struct MessageWaitingAgentIntent: AppIntent {
    static let title: LocalizedStringResource = "给等我的 Agent 发一条消息"
    static let description = IntentDescription("回复 Agent 正在问的问题。权限请求不在这里回答。")
    static let openAppWhenRun = false

    @Parameter(title: "Agent") var agent: WaitingAgentEntity
    @Parameter(title: "消息", inputOptions: String.IntentInputOptions(multiline: true)) var text: String

    @MainActor func perform() async throws -> some IntentResult & ProvidesDialog {
        let center = AttentionCenter.shared
        _ = await center.waitForSnapshot()
        guard let entry = center.entries.first(where: { $0.id == agent.id }) else {
            throw AttentionIntentError.message("这个 Agent 已不在等你回复，消息没有发送")
        }
        if let why = AttentionShortcuts.refusal(entry.question, text: text) { throw AttentionIntentError.message(why) }
        // The same identity-bound /reply as the panel; a failure keeps the
        // text in the panel for 重试.
        guard await center.reply(entry, text: text) else {
            throw AttentionIntentError.message(center.notes[entry.id] ?? "没有发送成功，消息已保留在「等你回答」面板")
        }
        return .result(dialog: "已发送给 \(agent.title)")
    }
}

enum AttentionIntentError: Error, CustomLocalizedStringResourceConvertible {
    case message(String)
    var localizedStringResource: LocalizedStringResource {
        switch self { case .message(let text): return "\(text)" }
    }
}

struct ArgoShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(intent: ListWaitingAgentsIntent(), phrases: ["\(.applicationName) 等我的 Agent", "列出 \(.applicationName) 里等我的 Agent"],
                    shortTitle: "等我的 Agent", systemImageName: "person.crop.circle.badge.questionmark")
        AppShortcut(intent: OpenWaitingAgentIntent(), phrases: ["在 \(.applicationName) 里打开等我的 Agent"],
                    shortTitle: "打开等我的 Agent", systemImageName: "terminal")
        AppShortcut(intent: MessageWaitingAgentIntent(), phrases: ["用 \(.applicationName) 回复等我的 Agent"],
                    shortTitle: "回复 Agent", systemImageName: "arrowshape.turn.up.left")
    }
}
