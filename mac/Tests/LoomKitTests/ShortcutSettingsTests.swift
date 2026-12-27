import Foundation
import XCTest
@testable import LoomKit

/// feat/custom-shortcuts: the page's id → spec map is parsed into AppKit key
/// equivalents on Linux (Foundation only), including the same reserved-key
/// and bare-modifier refusals the page's shortcuts-model.js enforces.
final class ShortcutSettingsTests: XCTestCase {
    func testParsesLetterAndArrowSpecs() throws {
        let p = try XCTUnwrap(ShortcutSettings.parseSpec("Mod+Shift+P"))
        XCTAssertEqual(p.key, "p")
        XCTAssertTrue(p.modifiers.contains([.command, .shift]))

        let arrow = try XCTUnwrap(ShortcutSettings.parseSpec("Mod+Alt+ArrowLeft"))
        XCTAssertEqual(arrow.key, CommandMenu.ArrowKey.left)
        XCTAssertTrue(arrow.modifiers.contains([.command, .option]))

        let tab = try XCTUnwrap(ShortcutSettings.parseSpec("Ctrl+Tab"))
        XCTAssertEqual(tab.key, "\t")
        XCTAssertTrue(tab.modifiers.contains(.control))
    }

    func testParsesEditingNavigationAndFunctionKeys() throws {
        // AppKit's NSBackspaceCharacter and NS*FunctionKey characters,
        // expressed literally so this parser also runs without AppKit.
        let keys: [(String, String)] = [
            ("Backspace", "\u{8}"), ("Delete", "\u{F728}"),
            ("Home", "\u{F729}"), ("End", "\u{F72B}"),
            ("PageUp", "\u{F72C}"), ("PageDown", "\u{F72D}"),
            ("F1", "\u{F704}"), ("F2", "\u{F705}"), ("F3", "\u{F706}"),
            ("F4", "\u{F707}"), ("F5", "\u{F708}"), ("F6", "\u{F709}"),
            ("F7", "\u{F70A}"), ("F8", "\u{F70B}"), ("F9", "\u{F70C}"),
            ("F10", "\u{F70D}"), ("F11", "\u{F70E}"), ("F12", "\u{F70F}"),
        ]
        for (name, key) in keys {
            let spec = "Mod+Shift+\(name)"
            guard let value = ShortcutSettings.parseSpec(spec) else {
                XCTFail("menu must accept \(spec)")
                continue
            }
            XCTAssertEqual(value.key, key, name)
            XCTAssertEqual(value.key.count, 1, "AppKit requires a single-character key equivalent")
            XCTAssertEqual(value.modifiers, [.command, .shift], name)

            // The native store persists the original spec. Parsing its plist
            // after relaunch must preserve the same menu override.
            let raw = ["switchContext": spec]
            let plist = try PropertyListSerialization.data(fromPropertyList: raw, format: .binary, options: 0)
            let restored = try PropertyListSerialization.propertyList(from: plist, options: [], format: nil)
            let overrides = ShortcutSettings.parse(restored, validIds: ["switchContext"])
            XCTAssertEqual(overrides["switchContext"] ?? nil, value, name)
        }
    }

    func testPunctuationCodeNamesMatchCharacterSpecs() throws {
        for (code, key) in [
            ("BracketLeft", "["), ("BracketRight", "]"), ("Minus", "-"), ("Equal", "="),
            ("Backslash", "\\"), ("Comma", ","), ("Period", "."), ("Slash", "/"),
            ("Backquote", "`"), ("Semicolon", ";"), ("Quote", "'"),
        ] {
            let expected = try XCTUnwrap(ShortcutSettings.parseSpec("Mod+\(key)"))
            XCTAssertEqual(ShortcutSettings.parseSpec("Mod+\(code)"), expected, code)
        }
    }

    func testRejectsBareAndShiftOnlyAndUnknownKeys() {
        XCTAssertNil(ShortcutSettings.parseSpec("P"), "a bare key must not become a menu shortcut")
        XCTAssertNil(ShortcutSettings.parseSpec("Shift+P"), "Shift-only is typing, not a shortcut")
        XCTAssertNil(ShortcutSettings.parseSpec("Mod+F13"), "only F1…F12 are supported")
        XCTAssertNil(ShortcutSettings.parseSpec("Mod+Nope+X"), "unknown modifier")
        XCTAssertNil(ShortcutSettings.parseSpec(""), "empty spec")
    }

    func testRejectsMacReservedSpecs() {
        for spec in ["Mod+Q", "Mod+C", "Mod+V", "Mod+Ctrl+F", "Mod+Alt+H", "Mod+Shift+W"] {
            XCTAssertNil(ShortcutSettings.parseSpec(spec), "\(spec) is owned by a native menu item")
        }
    }

    func testCanonicalOrderingMatchesThePage() {
        let p = ShortcutSettings.parseSpec("Shift+Mod+Ctrl+J").map(ShortcutSettings.canonical)
        XCTAssertEqual(p, "mod+ctrl+shift+j")
    }

    func testParseOverridesKeepsClearedAndDropsUnknownIdsAndBadSpecs() {
        let raw: [String: Any] = [
            "newTerminal": "Mod+Y",
            "toggleSidebar": NSNull(),
            "notARealCommand": "Mod+X",
            "overview": "Shift+P", // rejected by the parser
        ]
        let parsed = ShortcutSettings.parse(raw, validIds: ["newTerminal", "toggleSidebar", "overview"])
        XCTAssertEqual(parsed.count, 2)
        XCTAssertNotNil(parsed["newTerminal"]??.key)
        XCTAssertEqual(parsed["newTerminal"]??.key, "y")
        // An explicit clear survives as an entry whose value is nil.
        XCTAssertTrue(parsed.keys.contains("toggleSidebar"))
        if case .some(let value) = parsed["toggleSidebar"] { XCTAssertNil(value) } else { XCTFail("cleared entry missing") }
        XCTAssertFalse(parsed.keys.contains("notARealCommand"))
        XCTAssertFalse(parsed.keys.contains("overview"))
    }

    func testReservedListIsNotEmpty() {
        XCTAssertTrue(ShortcutSettings.reservedSpecs.contains("mod+q"))
        XCTAssertTrue(ShortcutSettings.reservedSpecs.contains("mod+c"))
    }

    func testOverridableIdsIncludeHelpCommandsAndStoreDelegatesToIt() throws {
        let validIds = CommandMenu.overridableIds
        for spec in CommandMenu.all + CommandMenu.aliases + CommandMenu.help {
            XCTAssertTrue(validIds.contains(spec.id), "missing overridable command id \(spec.id)")
        }
        XCTAssertTrue(validIds.contains("keyboardShortcuts"))
        XCTAssertTrue(validIds.contains("userGuide"))

        let raw: [String: Any] = [
            "userGuide": "Mod+Shift+U",
            "keyboardShortcuts": "Mod+Shift+/",
        ]
        let parsed = ShortcutSettings.parse(raw, validIds: validIds)
        XCTAssertEqual(parsed.count, 2)
        XCTAssertEqual(parsed["userGuide"] ?? nil, ShortcutSettings.Equivalent(key: "u", modifiers: [.command, .shift]))
        XCTAssertEqual(parsed["keyboardShortcuts"] ?? nil, ShortcutSettings.Equivalent(key: "/", modifiers: [.command, .shift]))

        let cleared = ShortcutSettings.parse(["userGuide": NSNull()], validIds: validIds)
        XCTAssertTrue(cleared.keys.contains("userGuide"))
        if case .some(let value) = cleared["userGuide"] {
            XCTAssertNil(value)
        } else {
            XCTFail("cleared help command entry missing")
        }

        let store = try LoomSource.read("ShortcutOverrideStore.swift")
        XCTAssertTrue(store.contains("static var validIds: Set<String> { CommandMenu.overridableIds }"), store)
        let commands = try LoomSource.read("Commands.swift")
        XCTAssertTrue(commands.contains("Commands.help(overrides)"), commands)
    }
}
