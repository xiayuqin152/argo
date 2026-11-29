import Foundation

/// A platform-neutral description of a menu item that forwards a web command
/// (`window.loom.command(id)`). The AppKit shell converts these into
/// `NSMenuItem`s; keeping the table in LoomKit lets its ids, titles and
/// shortcuts be tested on Linux, where AppKit is unavailable.
public struct WebCommandSpec: Equatable, Sendable {
    public let id: String
    public let title: String
    public let key: String
    public let modifiers: Modifiers

    public init(id: String, title: String, key: String, modifiers: Modifiers) {
        self.id = id
        self.title = title
        self.key = key
        self.modifiers = modifiers
    }

    public struct Modifiers: OptionSet, Equatable, Sendable {
        public let rawValue: Int
        public init(rawValue: Int) { self.rawValue = rawValue }

        public static let command = Modifiers(rawValue: 1 << 0)
        public static let shift = Modifiers(rawValue: 1 << 1)
        public static let option = Modifiers(rawValue: 1 << 2)
        public static let control = Modifiers(rawValue: 1 << 3)
    }
}

/// The menus' web-command tables. Order is the menu order. A shortcut may
/// appear once: macOS dispatches key equivalents by the first matching item.
/// A title is the page command's title (web/js register/C), so a command has
/// one name in the menu, the command palette and the page (IA-05,
/// web/dev/test/shortcut-conflicts.test.mjs).
public enum CommandMenu {
    public static let file: [WebCommandSpec] = [
        WebCommandSpec(id: "newTerminal", title: "新建终端", key: "t", modifiers: [.command]),
        WebCommandSpec(id: "newAgent", title: "新建 Agent…", key: "n", modifiers: [.command]),
        WebCommandSpec(id: "reopenClosedTerminal", title: "重新打开关闭的终端", key: "t", modifiers: [.command, .shift]),
        WebCommandSpec(id: "openFolder", title: "用文件夹新建项目…", key: "o", modifiers: [.command]),
        WebCommandSpec(id: "save", title: "保存", key: "s", modifiers: [.command]),
    ]

    public static let edit: [WebCommandSpec] = [
        // What the key actually does here: focus the browser's address bar when
        // a browser pane has the keyboard. The page's sendToAgent id remains the
        // fallback (an editor extension registers it); the title must not claim
        // it (F15).
        WebCommandSpec(id: "sendToAgent", title: "聚焦地址栏", key: "l", modifiers: [.command]),
        // The page routes this to the browser's in-page find bar or, elsewhere,
        // to the terminal search (termsrch.js).
        WebCommandSpec(id: "find", title: "查找", key: "f", modifiers: [.command]),
        WebCommandSpec(id: "browserFindNext", title: "查找下一个", key: "g", modifiers: [.command]),
        // EX1-07: the focused Agent's composer; ⇧⌘M stays VS Code's Problems
        // inside the editor (the menu consumes it there, see script()).
        WebCommandSpec(id: "agentComposer", title: "打开 Agent 多行输入框", key: "m", modifiers: [.command, .shift]),
        // EX1-08: letters on the focused terminal's visible links (termhints.js).
        WebCommandSpec(id: "terminalHints", title: "链接提示：用键盘打开终端里的链接", key: "u", modifiers: [.command, .shift]),
        // U158 / FT42-02: the selected terminal output, or (a browser pane
        // holding the keyboard, the native view included) the page's selection.
        WebCommandSpec(id: "quoteSelection", title: "引用给 Agent（选中的终端输出或网页文字）", key: "l", modifiers: [.command, .shift]),
    ]

    public static let go: [WebCommandSpec] = [
        WebCommandSpec(id: "switchContext", title: "切换上下文…", key: "k", modifiers: [.command]),
        WebCommandSpec(id: "quickOpen", title: "快速打开…", key: "p", modifiers: [.command]),
        WebCommandSpec(id: "commandPalette", title: "命令面板…", key: "p", modifiers: [.command, .shift]),
        WebCommandSpec(id: "search", title: "在全部终端中搜索…", key: "f", modifiers: [.command, .shift]),
        WebCommandSpec(id: "gitPanel", title: "源代码管理", key: "g", modifiers: [.command, .shift]),
        WebCommandSpec(id: "agentsPanel", title: "Agent 会话信息", key: "a", modifiers: [.command, .shift]),
        WebCommandSpec(id: "overview", title: "总览", key: "o", modifiers: [.command, .shift]),
        WebCommandSpec(id: "nextAttention", title: "下一个等你处理的 Agent", key: "j", modifiers: [.command, .control]),
        // EX1-07: the pane head's 「改动」 for the current Agent.
        WebCommandSpec(id: "reviewAgent", title: "审阅 Agent 改动", key: "r", modifiers: [.command, .shift]),
        // K-06 / A-01: page shortcuts that had no menu entry. The menu also
        // carries them while the native browser view holds the keyboard.
        WebCommandSpec(id: "sessionLibrary", title: "历史会话…", key: "h", modifiers: [.command, .shift]),
        WebCommandSpec(id: "focusTerminal", title: "聚焦终端", key: "`", modifiers: [.command, .control]),
        WebCommandSpec(id: "focusSidebar", title: "聚焦侧栏", key: "s", modifiers: [.command, .control]),
        WebCommandSpec(id: "nextWorkspace", title: "本工作区的下一个上下文", key: "]", modifiers: [.command, .control]),
        WebCommandSpec(id: "prevWorkspace", title: "本工作区的上一个上下文", key: "[", modifiers: [.command, .control]),
        WebCommandSpec(id: "previousContext", title: "回到上一个上下文", key: "-", modifiers: [.command, .control]),
        WebCommandSpec(id: "focusLastTerminal", title: "回到上一个终端", key: "\\", modifiers: [.command, .control]),
    ]

    public static let view: [WebCommandSpec] = [
        WebCommandSpec(id: "toggleSidebar", title: "显示/隐藏侧栏", key: "b", modifiers: [.command, .shift]),
        WebCommandSpec(id: "toggleCode", title: "显示/隐藏编辑器", key: "b", modifiers: [.command]),
        WebCommandSpec(id: "toggleCodeFocus", title: "编辑器专注模式", key: "e", modifiers: [.command, .shift]),
        WebCommandSpec(id: "togglePanel", title: "显示/隐藏终端", key: "j", modifiers: [.command]),
        WebCommandSpec(id: "splitEditor", title: "拆分编辑器", key: "\\", modifiers: [.command]),
        WebCommandSpec(id: "splitTerminal", title: "向右拆分终端", key: "d", modifiers: [.command]),
        WebCommandSpec(id: "splitTerminalDown", title: "向下拆分终端", key: "d", modifiers: [.command, .shift]),
        // ⌥⌘I: broadcast in a terminal tab; with a browser pane focused the page
        // opens the Safari inspector instead (K-05).
        WebCommandSpec(id: "broadcastInput", title: "广播输入到本标签的所有终端", key: "i", modifiers: [.command, .option]),
        // The page applies these to the focused browser pane (D42); anywhere else it
        // declines and the key does nothing.
        WebCommandSpec(id: "browserZoomIn", title: "放大网页或终端文字", key: "=", modifiers: [.command]),
        WebCommandSpec(id: "browserZoomOut", title: "缩小网页或终端文字", key: "-", modifiers: [.command]),
        WebCommandSpec(id: "browserZoomReset", title: "网页缩放自适应 / 终端字号还原", key: "0", modifiers: [.command]),
        // ⌘R ⌘[ ⌘]: also only the focused native browser pane, so a terminal or
        // the editor keeps these keys (⌘R belongs to the shell there).
        WebCommandSpec(id: "browserReload", title: "刷新网页", key: "r", modifiers: [.command]),
        // ⇧⌘R belongs to reviewAgent, which delegates to hard reload in a browser pane.
        WebCommandSpec(id: "browserHardReload", title: "硬刷新（忽略缓存）", key: "", modifiers: []),
        WebCommandSpec(id: "browserBack", title: "后退", key: "[", modifiers: [.command]),
        WebCommandSpec(id: "browserForward", title: "前进", key: "]", modifiers: [.command]),
    ]

    /// The 「Agent」 menu: actions on the focused Agent terminal.
    public static let agent: [WebCommandSpec] = [
        WebCommandSpec(id: "agentScreenshot", title: "截图发给当前 Agent…", key: "", modifiers: []),
    ]

    public static let tabs: [WebCommandSpec] = (1...9).map {
        // ⌘9 is the last tab (FT58-04), as in Chrome and iTerm.
        WebCommandSpec(id: "focusTab\($0)", title: $0 < 9 ? "切到第 \($0) 个终端标签" : "切到最后一个终端标签", key: "\($0)", modifiers: [.command])
    }

    /// Arrow keys as AppKit key equivalents (NSUpArrowFunctionKey …), kept as
    /// plain strings so the table stays Foundation-only.
    public enum ArrowKey {
        public static let up = "\u{F700}"
        public static let down = "\u{F701}"
        public static let left = "\u{F702}"
        public static let right = "\u{F703}"
    }

    /// Neighbouring tab and split-pane focus (MAC-08). ⌘[ ⌘] stay the
    /// browser's back/forward; the shifted pair is Safari's and Terminal's
    /// tab switch, ⌘⌥ arrows are iTerm2's and VS Code's pane focus.
    public static let panes: [WebCommandSpec] = [
        WebCommandSpec(id: "nextTab", title: "下一个标签", key: "]", modifiers: [.command, .shift]),
        WebCommandSpec(id: "prevTab", title: "上一个标签", key: "[", modifiers: [.command, .shift]),
        WebCommandSpec(id: "focusPaneLeft", title: "焦点移到左边的窗格", key: ArrowKey.left, modifiers: [.command, .option]),
        WebCommandSpec(id: "focusPaneRight", title: "焦点移到右边的窗格", key: ArrowKey.right, modifiers: [.command, .option]),
        WebCommandSpec(id: "focusPaneUp", title: "焦点移到上面的窗格", key: ArrowKey.up, modifiers: [.command, .option]),
        WebCommandSpec(id: "focusPaneDown", title: "焦点移到下面的窗格", key: ArrowKey.down, modifiers: [.command, .option]),
    ]

    /// Second shortcuts of a command above. A menu item has one key
    /// equivalent, so these become hidden items that still answer their key
    /// (a native browser view holds the keyboard and the page never sees
    /// it). ⌘⇧N is the old 「新建 Agent…」 key, kept after ⌘N took it (MAC-13).
    public static let aliases: [WebCommandSpec] = [
        WebCommandSpec(id: "nextTab", title: "下一个标签", key: "\t", modifiers: [.control]),
        WebCommandSpec(id: "prevTab", title: "上一个标签", key: "\t", modifiers: [.control, .shift]),
        WebCommandSpec(id: "newAgent", title: "新建 Agent…", key: "n", modifiers: [.command, .shift]),
    ]

    public static let closeTab = WebCommandSpec(id: "closeTab", title: "关闭窗格", key: "w", modifiers: [.command])
    public static let settings = WebCommandSpec(id: "settingsPanel", title: "设置…", key: ",", modifiers: [.command])

    /// Every command, in menu order.
    public static var all: [WebCommandSpec] {
        file + edit + go + view + agent + tabs + panes + [closeTab, settings]
    }

    /// One evaluation synchronizes the visible native browser pane before a
    /// command can close it. A stale/other-workspace context consumes the key
    /// without falling back to closing the window or a previously focused PTY.
    public static func script(_ id: String, keyDown: Bool, command: Bool, control: Bool, browserFocus: [String: String]? = nil) -> String {
        // Return/Space selecting a menu item is an explicit menu invocation.
        let respectEditorFocus = keyDown && command && !control
        guard let payload = BrowserFrames.encode(["id": id, "focus": (browserFocus as Any?) ?? NSNull()]) else { return "false" }
        return """
        (function() {
          const shell = window.loom, {id, focus} = \(payload);
          if (!shell || typeof shell.command !== 'function') return false;
          const run = (name) => shell.command(name, \(keyDown && command ? "'key'" : "'menu'")) === true;
          if (focus) {
            // The native browser view holds the keyboard: tell the page which
            // pane/tab it is first, then run the command there. A stale focus
            // is consumed rather than falling back to a PTY or the window.
            if (typeof shell.browser !== 'function' || shell.browser(focus) !== true) return true;
          }
          if (!focus && \(respectEditorFocus) && document.activeElement?.tagName === 'IFRAME' && id !== 'settingsPanel') return true;
          // ⌘L is the address bar when a browser pane has focus (including the
          // native view just announced above); elsewhere it is still the page's
          // sendToAgent command.
          if (id === 'sendToAgent') return run('browserFocusAddress') || run('sendToAgent');
          // ⇧⌘G is Find Previous while the browser find bar is open (Safari's
          // shortcut); gitPanel keeps the key everywhere else.
          if (id === 'gitPanel') return run('browserFindPrevious') || run('gitPanel');
          return run(id);
        })()
        """
    }
}

/// FT8-01: the 「帮助」 menu. Setting it as `NSApp.helpMenu` gives the
/// system's menu search field, which also finds every forwarded web command.
public extension CommandMenu {
    /// `userGuide` is the page command of the built-in 使用说明 (FT8-05,
    /// feat/user-docs); an older page answers false and the shell says so.
    static let help: [WebCommandSpec] = [
        WebCommandSpec(id: "keyboardShortcuts", title: "键盘快捷键", key: "", modifiers: []),
        WebCommandSpec(id: "userGuide", title: "使用说明", key: "", modifiers: []),
    ]

    /// Help commands also work with no Argo window in front (they open one).
    static func isHelp(_ id: String) -> Bool { help.contains { $0.id == id } }
}

/// FT8-01 「复制诊断信息」: what a colleague pastes when asking for help.
/// Versions and connection states only: no addresses, tokens or paths.
public enum DiagnosticsSummary {
    public static func text(app: String, macOS: String, hosts: [MenuBarHost], notes: [String]) -> String {
        var lines = ["Argo \(app)", "macOS \(macOS)"]
        lines.append(hosts.isEmpty ? "远程：无" : "远程：")
        lines += hosts.map { host in
            let name = host.isLocal ? "本地" : host.name.trimmingCharacters(in: .whitespacesAndNewlines)
            return "- \(name.isEmpty ? "未命名远程" : name)：\(host.statusText)"
        }
        if !notes.isEmpty {
            lines.append("壳记录：")
            lines += notes.map { "- \($0)" }
        }
        return lines.joined(separator: "\n")
    }
}
