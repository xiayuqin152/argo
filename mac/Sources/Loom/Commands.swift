import AppKit
import LoomKit

/// A command the page implements (`window.loom.command(id)`), with the menu
/// item and shortcut that forwards it.
struct WebCommand {
    let id: String
    let title: String
    let key: String
    let modifiers: NSEvent.ModifierFlags
}

enum Commands {
    // The catalog lives in LoomKit so the ids, titles and shortcuts are
    // testable on Linux. The page handles these shortcuts itself while it has
    // focus (WKWebView gives keydown to the page before the menu); the menu
    // items cover the cases where the page did not take the key and make the
    // shortcuts discoverable.
    //
    // feat/custom-shortcuts: `overrides` is the page's id → equivalent map
    // (a nil equivalent clears the key). The menu reads the same source as the
    // page, so a label and the page's actual binding never diverge.
    typealias Overrides = [String: ShortcutSettings.Equivalent?]

    private static func convert(_ specs: [WebCommandSpec], _ overrides: Overrides) -> [WebCommand] {
        specs.map { WebCommand.overriding($0, overrides) }
    }

    static func file(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.file, overrides) }
    static func edit(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.edit, overrides) }
    static func go(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.go, overrides) }
    static func view(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.view, overrides) }
    static func agent(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.agent, overrides) }
    static func tabs(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.tabs, overrides) }
    static func panes(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.panes, overrides) }
    // Hidden second keys: an overridden id loses its alias key, because the
    // page replaced that command's whole key set with the one new binding.
    static func aliases(_ overrides: Overrides = [:]) -> [WebCommand] {
        CommandMenu.aliases.map { spec in
            if overrides[spec.id] != nil {
                return WebCommand(id: spec.id, title: spec.title, key: "", modifiers: [])
            }
            return WebCommand(spec)
        }
    }
    static func help(_ overrides: Overrides = [:]) -> [WebCommand] { convert(CommandMenu.help, overrides) }
    static func closeTab(_ overrides: Overrides = [:]) -> WebCommand {
        switch overrides[CommandMenu.closeTab.id] {
        case .some(.some(let equivalent)): return WebCommand(CommandMenu.closeTab, equivalent)
        case .some(.none): return WebCommand(id: CommandMenu.closeTab.id, title: CommandMenu.closeTab.title, key: "", modifiers: [])
        case .none: return WebCommand(CommandMenu.closeTab)
        }
    }
}

extension WebCommand {
    init(_ spec: WebCommandSpec) {
        var modifiers: NSEvent.ModifierFlags = []
        if spec.modifiers.contains(.command) { modifiers.insert(.command) }
        if spec.modifiers.contains(.shift) { modifiers.insert(.shift) }
        if spec.modifiers.contains(.option) { modifiers.insert(.option) }
        if spec.modifiers.contains(.control) { modifiers.insert(.control) }
        self.init(id: spec.id, title: spec.title, key: spec.key, modifiers: modifiers)
    }

    /// Build with a user override: a non-nil equivalent replaces the default
    /// key; an explicit nil clears it (the item stays, with no key equivalent).
    init(_ spec: WebCommandSpec, _ override: ShortcutSettings.Equivalent) {
        var modifiers: NSEvent.ModifierFlags = []
        if override.modifiers.contains(.command) { modifiers.insert(.command) }
        if override.modifiers.contains(.shift) { modifiers.insert(.shift) }
        if override.modifiers.contains(.option) { modifiers.insert(.option) }
        if override.modifiers.contains(.control) { modifiers.insert(.control) }
        self.init(id: spec.id, title: spec.title, key: override.key, modifiers: modifiers)
    }

    /// The command for a spec under the override table: an explicit nil in the
    /// table clears the key, a missing entry keeps the default.
    static func overriding(_ spec: WebCommandSpec, _ overrides: Commands.Overrides) -> WebCommand {
        switch overrides[spec.id] {
        case .some(.some(let equivalent)): return WebCommand(spec, equivalent)
        case .some(.none): return WebCommand(id: spec.id, title: spec.title, key: "", modifiers: [])
        case .none: return WebCommand(spec)
        }
    }
}

extension NSMenuItem {
    /// A menu item whose action carries the page command id.
    static func web(_ command: WebCommand) -> NSMenuItem {
        let item = NSMenuItem(title: command.title, action: #selector(LoomWindowController.runWebCommand(_:)), keyEquivalent: command.key)
        item.keyEquivalentModifierMask = command.modifiers
        item.representedObject = command.id
        return item
    }
}

enum MainMenu {
    @MainActor
    static func build(overrides: Commands.Overrides = [:]) -> NSMenu {
        let main = NSMenu()

        let app = NSMenu(title: "Argo")
        app.addItem(withTitle: "关于 Argo", action: #selector(AppDelegate.showAbout(_:)), keyEquivalent: "")
        app.addItem(.separator())
        app.addItem(.web(WebCommand.overriding(CommandMenu.settings, overrides)))
        app.addItem(withTitle: "管理远程…", action: #selector(AppDelegate.showHostSettings(_:)), keyEquivalent: "")
        app.addItem(withTitle: "体检…", action: #selector(AppDelegate.showDoctor(_:)), keyEquivalent: "")
        app.addItem(.separator())
        let services = NSMenuItem(title: "服务", action: nil, keyEquivalent: "")
        let servicesMenu = NSMenu(title: "服务")
        services.submenu = servicesMenu
        NSApp.servicesMenu = servicesMenu
        app.addItem(services)
        app.addItem(.separator())
        app.addItem(withTitle: "隐藏 Argo", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        let others = app.addItem(withTitle: "隐藏其他", action: #selector(NSApplication.hideOtherApplications(_:)), keyEquivalent: "h")
        others.keyEquivalentModifierMask = [.command, .option]
        app.addItem(withTitle: "全部显示", action: #selector(NSApplication.unhideAllApplications(_:)), keyEquivalent: "")
        app.addItem(.separator())
        // FT49-04: ⌘Q asks first while Agents run; other quits never do.
        app.addItem(withTitle: "退出 Argo（远程上的终端和 Agent 继续运行）", action: #selector(AppDelegate.quitFromMenu(_:)), keyEquivalent: "q")
        // BG241-01: 「不再提示」 keeps the answer; this brings the question back.
        app.addItem(withTitle: QuitPrompt.toggleTitle(nil), action: #selector(AppDelegate.toggleQuitPrompt(_:)), keyEquivalent: "")
        add(app, to: main)

        let file = NSMenu(title: "文件")
        file.addItem(withTitle: "添加远程…", action: #selector(AppDelegate.addHost(_:)), keyEquivalent: "")
        file.addItem(.separator())
        Commands.file(overrides).forEach { file.addItem(.web($0)) }
        file.addItem(.separator())
        file.addItem(.web(Commands.closeTab(overrides)))
        let closeWindow = file.addItem(withTitle: "关闭窗口", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        closeWindow.keyEquivalentModifierMask = [.command, .shift]
        file.addItem(withTitle: "重新连接", action: #selector(LoomWindowController.reconnect(_:)), keyEquivalent: "")
        add(file, to: main)

        // Standard selectors go to the first responder, so copy, paste and undo
        // work in the web view and in native text fields alike.
        let edit = NSMenu(title: "编辑")
        edit.addItem(withTitle: "撤销", action: Selector(("undo:")), keyEquivalent: "z")
        let redo = edit.addItem(withTitle: "重做", action: Selector(("redo:")), keyEquivalent: "z")
        redo.keyEquivalentModifierMask = [.command, .shift]
        edit.addItem(.separator())
        edit.addItem(withTitle: "剪切", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "拷贝", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "粘贴", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "全选", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        edit.addItem(.separator())
        Commands.edit(overrides).forEach { edit.addItem(.web($0)) }
        add(edit, to: main)

        let go = NSMenu(title: "转到")
        Commands.go(overrides).forEach { go.addItem(.web($0)) }
        go.addItem(.separator())
        Commands.tabs(overrides).forEach { go.addItem(.web($0)) }
        go.addItem(.separator())
        Commands.panes(overrides).forEach { go.addItem(.web($0)) }
        // Second keys of the items above: hidden, still dispatched.
        for alias in Commands.aliases(overrides) {
            let item = NSMenuItem.web(alias)
            item.isHidden = true
            item.allowsKeyEquivalentWhenHidden = true
            go.addItem(item)
        }
        add(go, to: main)

        let view = NSMenu(title: "视图")
        Commands.view(overrides).forEach { view.addItem(.web($0)) }
        view.addItem(.separator())
        let fullScreen = view.addItem(withTitle: "进入全屏幕", action: #selector(NSWindow.toggleFullScreen(_:)), keyEquivalent: "f")
        fullScreen.keyEquivalentModifierMask = [.command, .control]
        add(view, to: main)

        let agent = NSMenu(title: "Agent")
        Commands.agent(overrides).forEach { agent.addItem(.web($0)) }
        add(agent, to: main)

        let window = NSMenu(title: "窗口")
        window.addItem(withTitle: "最小化", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        window.addItem(withTitle: "缩放", action: #selector(NSWindow.performZoom(_:)), keyEquivalent: "")
        window.addItem(.separator())
        window.addItem(withTitle: "前置全部窗口", action: #selector(NSApplication.arrangeInFront(_:)), keyEquivalent: "")
        NSApp.windowsMenu = window
        add(window, to: main)

        // FT8-01: as NSApp.helpMenu the system adds its menu search field,
        // which finds every item above, the forwarded web commands included.
        let help = NSMenu(title: "帮助")
        Commands.help(overrides).forEach { help.addItem(.web($0)) }
        help.addItem(.separator())
        help.addItem(withTitle: "体检…", action: #selector(AppDelegate.showDoctor(_:)), keyEquivalent: "")
        help.addItem(withTitle: "复制诊断信息", action: #selector(AppDelegate.copyDiagnostics(_:)), keyEquivalent: "")
        NSApp.helpMenu = help
        add(help, to: main)

        return main
    }

    private static func add(_ menu: NSMenu, to main: NSMenu) {
        let item = NSMenuItem(title: menu.title, action: nil, keyEquivalent: "")
        item.submenu = menu
        main.addItem(item)
    }
}
