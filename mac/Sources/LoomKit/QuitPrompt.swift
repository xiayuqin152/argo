import Foundation

/// FT49-04: ⌘Q from the app menu while Agents still run or wait. Argo's
/// notifications come from the shell, so after a quit nobody hears that an
/// Agent asks a question; the Agents themselves keep running on their host.
/// The prompt offers to only close the windows (Argo stays in the menu bar).
/// The status menu's 「退出 Argo」, the Dock's Quit, logout and the updater's
/// relaunch are explicit or system quits and never ask.
public enum QuitPrompt {
    /// The answer kept by 「不再提示」 (BG241-01: FT49-04 kept only a
    /// "don't ask" flag, so a remembered 「只关闭窗口」 became a quit and the
    /// Agents' questions went unheard). FT49-04's `loom.quit.noPrompt` names
    /// no answer and is not read: whoever set it is asked once more.
    public static let rememberKey = "loom.quit.remembered"

    public enum Choice: String, Sendable {
        case closeWindows = "close"
        case quit
    }

    public enum Decision: Equatable, Sendable {
        case ask(Text)
        case act(Choice)
    }

    public struct Text: Equatable, Sendable {
        public let title: String
        public let detail: String
    }

    /// `states` are the run states of every connected host's `/api/attention`
    /// snapshot. nil: nothing is running or waiting; quit at once.
    public static func text(states: [String]) -> Text? {
        let waiting = states.filter { $0 == "waiting" }.count
        let running = states.filter { $0 == "working" }.count + waiting
        guard running > 0 else { return nil }
        let asking = waiting > 0 ? "（\(waiting) 个在等你）" : ""
        return Text(title: "还有 \(running) 个 Agent 在运行\(asking)",
                    detail: "退出后不会再收到它们的通知（Agent 不会停）。只关闭窗口的话，Argo 留在菜单栏，照常提醒你。")
    }

    /// What ⌘Q does. The kept answer only applies while Agents run: the
    /// question was about them, so with nothing running ⌘Q quits.
    public static func decide(states: [String], defaults: UserDefaults) -> Decision {
        guard let text = text(states: states) else { return .act(.quit) }
        return remembered(defaults).map(Decision.act) ?? .ask(text)
    }

    public static func remembered(_ defaults: UserDefaults) -> Choice? {
        defaults.string(forKey: rememberKey).flatMap(Choice.init(rawValue:))
    }

    /// The user answered the question; 「不再提示」 keeps that answer.
    public static func answered(_ choice: Choice, dontAskAgain: Bool, defaults: UserDefaults) {
        if dontAskAgain { defaults.set(choice.rawValue, forKey: rememberKey) }
    }

    /// The app menu's 「⌘Q 前先询问」: on brings the question back, off keeps
    /// 「退出」 (no question means ⌘Q quits).
    public static func toggleAsking(_ defaults: UserDefaults) {
        if remembered(defaults) == nil { defaults.set(Choice.quit.rawValue, forKey: rememberKey) } else { defaults.removeObject(forKey: rememberKey) }
    }

    /// The toggle's title names what ⌘Q does instead while it is off.
    public static func toggleTitle(_ remembered: Choice?) -> String {
        let base = "有 Agent 在运行时 ⌘Q 先询问"
        switch remembered {
        case nil: return base
        case .closeWindows: return "\(base)（现在：只关闭窗口）"
        case .quit: return "\(base)（现在：直接退出）"
        }
    }
}
