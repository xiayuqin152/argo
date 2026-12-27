import Foundation
import XCTest
@testable import LoomKit

final class CommandMenuTests: XCTestCase {
    func testFindIsInEditMenuWithCommandF() {
        let item = CommandMenu.edit.first { $0.id == "find" }
        XCTAssertNotNil(item, "编辑菜单必须有 find")
        XCTAssertEqual(item?.title, "查找")
        XCTAssertEqual(item?.key, "f")
        XCTAssertEqual(item?.modifiers, WebCommandSpec.Modifiers.command)
        // The page command id is the contract between the menu and browser.js,
        // which routes it to the browser find bar or the terminal search.
        XCTAssertEqual(item?.id, "find")
        XCTAssertNil(CommandMenu.edit.first { $0.id == "terminalSearch" }, "⌘F 现在由 find 分流")
    }

    func testBrowserMenuItemsUseChineseTitles() throws {
        for (id, title, key, modifiers): (String, String, String, WebCommandSpec.Modifiers) in [
            ("browserFindNext", "查找下一个", "g", [.command]),
            ("browserReload", "刷新网页", "r", [.command]),
            ("browserBack", "后退", "[", [.command]),
            ("browserForward", "前进", "]", [.command]),
        ] {
            let item = try XCTUnwrap(CommandMenu.all.first { $0.id == id }, id)
            XCTAssertEqual(item.title, title, id)
            XCTAssertEqual(item.key, key, id)
            XCTAssertEqual(item.modifiers, modifiers, id)
        }
        let address = try XCTUnwrap(CommandMenu.edit.first { $0.id == "sendToAgent" })
        XCTAssertEqual(address.key, "l")
        XCTAssertEqual(address.modifiers, [.command])
        // The same key quotes the selection when reading code.
        XCTAssertEqual(address.title, "聚焦地址栏")
        XCTAssertFalse(address.title.contains("发送到 Agent"))
    }

    func testCommandIdsAreUnique() {
        let ids = CommandMenu.all.map(\.id)
        XCTAssertEqual(Set(ids).count, ids.count, "重复的命令 id: \(ids)")
    }

    func testShortcutsAreUnique() {
        var seen: [String: String] = [:]
        for item in CommandMenu.all where !item.key.isEmpty {
            let signature = "\(item.key.lowercased()):\(item.modifiers.rawValue)"
            if let other = seen[signature] {
                XCTFail("快捷键冲突：\(item.id) 与 \(other)")
            }
            seen[signature] = item.id
        }
        // Cmd+F and Cmd+Shift+F are different shortcuts and both are used.
        XCTAssertNotNil(seen["f:1"])
        XCTAssertNotNil(seen["f:3"])
    }

    func testExistingMenusKeepTheirCommands() {
        XCTAssertEqual(CommandMenu.file.map(\.id), ["newTerminal", "newSession", "newAgent", "reopenClosedTerminal", "openFolder", "save"])
        XCTAssertEqual(CommandMenu.go.first?.id, "switchContext")
        XCTAssertEqual(CommandMenu.tabs.count, 9)
        XCTAssertEqual(CommandMenu.closeTab.id, "closeTab")
        // OR-026: 「前往」 gains 「下一个等你处理的 Agent」 (⌃⌘J) after 「总览」.
        let go = CommandMenu.go.map(\.id)
        XCTAssertEqual(go.firstIndex(of: "nextAttention"), go.firstIndex(of: "overview").map { $0 + 1 })
        // FT42-02: 「编辑」 gains 「引用给 Agent」 (⇧⌘L) for the native browser view.
        XCTAssertEqual(CommandMenu.all.count, 6 + 6 + 16 + 13 + 1 + 9 + 6 + 2)
    }

    // UX-C03: 「前往」 has 「回到上一个终端」 on the page's ⌃⌘\ (Mod+Ctrl+\), a
    // Control-Command global, so it also runs while the editor has focus.
    func testFocusLastTerminalIsInGoMenuWithControlCommandBackslash() throws {
        let item = try XCTUnwrap(CommandMenu.go.first { $0.id == "focusLastTerminal" })
        XCTAssertEqual(item.title, "回到上一个终端")
        XCTAssertEqual(item.key, "\\")
        XCTAssertEqual(item.modifiers, [.command, .control])
    }

    // FT58-04: ⌘1–⌘8 the Nth tab, ⌘9 the last one (the page does the same).
    func testCommandNineIsTheLastTab() {
        XCTAssertEqual(CommandMenu.tabs.map(\.key), (1...9).map(String.init))
        XCTAssertEqual(CommandMenu.tabs[1].title, "切到第 2 个终端标签")
        XCTAssertEqual(CommandMenu.tabs[8].title, "切到最后一个终端标签")
    }

    // K-06 / A-01: page shortcuts that are also in the menus, with the page's title.
    func testPageOnlyShortcutsHaveMenuItems() throws {
        for (id, title, key, modifiers): (String, String, String, WebCommandSpec.Modifiers) in [
            ("sessionLibrary", "历史会话…", "h", [.command, .shift]),
            ("focusTerminal", "聚焦终端", "`", [.command, .control]),
            ("focusSidebar", "聚焦侧栏", "s", [.command, .control]),
            ("focusFiles", "聚焦文件树", "e", [.command, .shift]),
            ("splitTerminalDown", "向下拆分终端", "d", [.command, .shift]),
            ("broadcastInput", "广播输入到本标签的所有终端", "i", [.command, .option]),
        ] {
            let item = try XCTUnwrap(CommandMenu.all.first { $0.id == id }, id)
            XCTAssertEqual(item.title, title, id)
            XCTAssertEqual(item.key, key, id)
            XCTAssertEqual(item.modifiers, modifiers, id)
        }
    }

    func testNativeShortcutsMatchTheWorkspaceCommands() throws {
        for (id, key, modifiers): (String, String, WebCommandSpec.Modifiers) in [
            ("newSession", "n", [.command]),
            ("newAgent", "n", [.command, .shift]),
            ("reviewAgent", "r", [.command, .shift]),
            ("agentComposer", "m", [.command, .shift]),
            ("terminalHints", "u", [.command, .shift]),
            ("reopenClosedTerminal", "t", [.command, .shift]),
            ("toggleSidebar", "b", [.command, .shift]),
            ("workspaceFiles", "b", [.command]),
            ("quickOpen", "p", [.command]),
            ("switchContext", "k", [.command]),
            ("settingsPanel", ",", [.command]),
            ("browserZoomIn", "=", [.command]),
            ("browserZoomOut", "-", [.command]),
            ("browserZoomReset", "0", [.command]),
        ] {
            let item = try XCTUnwrap(CommandMenu.all.first { $0.id == id })
            XCTAssertEqual(item.key, key, id)
            XCTAssertEqual(item.modifiers, modifiers, id)
        }
    }

    /// MAC-08: Safari/Terminal tab keys and iTerm2/VS Code pane keys; ⌘[ ⌘]
    /// stay the browser's back/forward.
    func testTabAndPaneNavigationKeys() throws {
        let expected: [(String, String, WebCommandSpec.Modifiers)] = [
            ("nextTab", "]", [.command, .shift]),
            ("prevTab", "[", [.command, .shift]),
            ("focusPaneLeft", "\u{F702}", [.command, .option]),
            ("focusPaneRight", "\u{F703}", [.command, .option]),
            ("focusPaneUp", "\u{F700}", [.command, .option]),
            ("focusPaneDown", "\u{F701}", [.command, .option]),
        ]
        XCTAssertEqual(CommandMenu.panes.map(\.id), expected.map(\.0))
        for (id, key, modifiers) in expected {
            let item = try XCTUnwrap(CommandMenu.panes.first { $0.id == id })
            XCTAssertEqual(item.key, key, id)
            XCTAssertEqual(item.modifiers, modifiers, id)
        }
        XCTAssertEqual(CommandMenu.all.first { $0.id == "browserBack" }?.modifiers, [.command])
    }

    /// Hidden second keys: their ids are menu commands, and no key collides
    /// with the visible table or with another alias.
    func testAliasesAreKnownCommandsWithFreeKeys() {
        let ids = Set(CommandMenu.all.map(\.id))
        var seen = Set(CommandMenu.all.filter { !$0.key.isEmpty }.map { "\($0.key.lowercased()):\($0.modifiers.rawValue)" })
        for alias in CommandMenu.aliases {
            XCTAssertTrue(ids.contains(alias.id), alias.id)
            XCTAssertTrue(seen.insert("\(alias.key.lowercased()):\(alias.modifiers.rawValue)").inserted, "别名快捷键冲突：\(alias.id)")
        }
        XCTAssertEqual(CommandMenu.aliases.map(\.id), ["nextTab", "prevTab"])
    }

    func testCommandScriptRespectsNativeBrowserAndFilePreviewFocus() throws {
        guard let node = ["/usr/bin/node", "/usr/local/bin/node"].first(where: FileManager.default.isExecutableFile(atPath:)) else {
            throw XCTSkip("node not installed")
        }
        let hostID = "11111111-1111-1111-1111-111111111111"
        let focus = ["type": "focus", "hostID": hostID, "pane": "browser:b1", "tab": "tab1", "ws": "ws1"]
        let missingHostFocus = ["type": "focus", "pane": "browser:b1", "tab": "tab1", "ws": "ws1"]
        func run(_ id: String, preview: Bool = false, file: Bool = false, shortcut: Bool = true,
                 browser: Bool = false, customFocus: [String: String]? = nil, accepted: Bool = true,
                 command: Bool = true, control: Bool = false, reject: [String] = []) throws -> String {
            let script = CommandMenu.script(id, keyDown: shortcut, command: command, control: control,
                                            browserFocus: customFocus ?? (browser ? focus : nil))
            let rejected = (try? JSONSerialization.data(withJSONObject: reject)).map { String(decoding: $0, as: UTF8.self) } ?? "[]"
            let setup = """
            const calls=[];
            const reject=new Set(\(rejected));
            const document={activeElement:{tagName:'\(preview ? "IFRAME" : "TEXTAREA")',closest:s=>s==='.file-view-pane' && \(file)}};
            const window={loom:{command:id=>{calls.push(id);return !reject.has(id)},browser:context=>{calls.push(context.pane);if(typeof context?.hostID!=='string'||!context.hostID)return false;return \(accepted)}}};
            const handled=\(script);
            console.log(JSON.stringify({handled,calls}));
            """
            return try Fixture.run(node, ["-e", setup]).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        XCTAssertEqual(try run("closeTab", browser: true), #"{"handled":true,"calls":["browser:b1","closeTab"]}"#)
        XCTAssertEqual(try run("closeTab", preview: true, browser: true), #"{"handled":true,"calls":["browser:b1","closeTab"]}"#,
                       "the native responder overrides the main page's stale preview focus")
        XCTAssertEqual(try run("closeTab", browser: true, accepted: false), #"{"handled":true,"calls":["browser:b1"]}"#,
                       "a stale focus must not fall back to closing a PTY/window")
        XCTAssertEqual(try run("closeTab", customFocus: missingHostFocus), #"{"handled":true,"calls":["browser:b1"]}"#,
                       "a focus event missing hostID is rejected without invoking window.loom.command")
        // The new browser keys: the menu announces the native view's tab first.
        XCTAssertEqual(try run("find", browser: true), #"{"handled":true,"calls":["browser:b1","find"]}"#)
        XCTAssertEqual(try run("browserReload", browser: true), #"{"handled":true,"calls":["browser:b1","browserReload"]}"#)
        XCTAssertEqual(try run("browserBack", browser: true), #"{"handled":true,"calls":["browser:b1","browserBack"]}"#)
        XCTAssertEqual(try run("browserForward", browser: true), #"{"handled":true,"calls":["browser:b1","browserForward"]}"#)
        // ⌘L keeps sendToAgent when no browser pane takes it.
        XCTAssertEqual(try run("sendToAgent", browser: true), #"{"handled":true,"calls":["browser:b1","browserFocusAddress"]}"#)
        XCTAssertEqual(try run("sendToAgent"), #"{"handled":true,"calls":["browserFocusAddress"]}"#)
        XCTAssertEqual(try run("sendToAgent", reject: ["browserFocusAddress"]), #"{"handled":true,"calls":["browserFocusAddress","sendToAgent"]}"#,
                       "焦点不在浏览器时 ⌘L 仍是发送到 Agent")
        // ⇧⌘G is Find Previous while the find bar is open, gitPanel otherwise.
        XCTAssertEqual(try run("gitPanel"), #"{"handled":true,"calls":["browserFindPrevious"]}"#)
        XCTAssertEqual(try run("gitPanel", reject: ["browserFindPrevious"]), #"{"handled":true,"calls":["browserFindPrevious","gitPanel"]}"#)
        for id in ["closeTab", "workspaceFiles", "quickOpen", "focusFiles"] {
            XCTAssertEqual(try run(id, preview: true, file: true), #"{"handled":true,"calls":["\#(id)"]}"#, id)
        }
        for id in ["closeTab", "newTerminal", "reopenClosedTerminal", "switchContext", "find", "focusTab1", "sendToAgent", "gitPanel"] {
            XCTAssertEqual(try run(id, preview: true), #"{"handled":true,"calls":[]}"#, id)
        }
        XCTAssertEqual(try run("newTerminal", preview: true, shortcut: false), #"{"handled":true,"calls":["newTerminal"]}"#,
                       "an explicit menu click can invoke a workspace command")
        XCTAssertEqual(try run("newTerminal", preview: true, command: false), #"{"handled":true,"calls":["newTerminal"]}"#,
                       "Return/Space selecting a native menu item is not a Command shortcut")
        XCTAssertEqual(try run("newTerminal", preview: true, control: true), #"{"handled":true,"calls":["newTerminal"]}"#,
                       "Control-Command globals remain available inside previews")
        XCTAssertEqual(try run("find"), #"{"handled":true,"calls":["find"]}"#)
        XCTAssertEqual(try run("settingsPanel", preview: true), #"{"handled":true,"calls":["settingsPanel"]}"#)
    }

    func testCommandFocusIncludesHostIDForNativeBrowserGuard() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let focus = try LoomSource.slice(tabs, from: "func commandFocus(", to: "private func noticeUserInput(")
        XCTAssertTrue(focus.contains("return focusEvent(view)"), "commandFocus delegates to focusEvent")
        let event = try LoomSource.slice(focus, from: "private func focusEvent(", to: "private func inputTargetTab(")
        XCTAssertTrue(event.contains(#""hostID": hostID.uuidString.lowercased()"#),
                      "focusEvent must include hostID so CommandMenu.script satisfies onNativeBrowser's host guard")
    }
}
