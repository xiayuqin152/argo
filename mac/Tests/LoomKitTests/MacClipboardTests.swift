import Foundation
import XCTest
@testable import LoomKit

/// MAC-01 / MAC-02: the shell's clipboard rules, and how LoomWindow wires them.
final class MacClipboardTests: XCTestCase {
    func testClipboardWriteAcceptsOnlyNonEmptyTextWithinOneMiB() {
        XCTAssertEqual(ClipboardWrite.text("hi"), "hi")
        XCTAssertEqual(ClipboardWrite.text("中文"), "中文")
        XCTAssertNil(ClipboardWrite.text(""))
        XCTAssertNil(ClipboardWrite.text(nil))
        XCTAssertNil(ClipboardWrite.text(42))
        XCTAssertNil(ClipboardWrite.text(["a"]))
        let limit = String(repeating: "a", count: ClipboardWrite.maxBytes)
        XCTAssertEqual(ClipboardWrite.text(limit)?.utf8.count, 1 << 20)
        XCTAssertNil(ClipboardWrite.text(limit + "a"))
        // The bound is UTF-8 bytes, like the page's decoded OSC 52 payload.
        XCTAssertNil(ClipboardWrite.text(String(repeating: "中", count: ClipboardWrite.maxBytes / 3 + 1)))
    }

    func testImagePickPrefersPNGAndIgnoresFinderFileIcons() {
        XCTAssertEqual(ClipboardImage.pick(types: ["public.png", "public.tiff"]), .png)
        XCTAssertEqual(ClipboardImage.pick(types: ["public.tiff"]), .tiff)
        XCTAssertNil(ClipboardImage.pick(types: ["public.utf8-plain-text"]))
        XCTAssertNil(ClipboardImage.pick(types: []))
        XCTAssertNil(ClipboardImage.pick(types: ["public.file-url", "public.tiff", "public.utf8-plain-text"]))
        XCTAssertEqual(ClipboardImage.maxBytes, 10 << 20)
    }

    func testControlVIsPlainControlV() {
        XCTAssertTrue(PasteKeyGate.isControlV(characters: "v", control: true, command: false, option: false, shift: false))
        XCTAssertTrue(PasteKeyGate.isControlV(characters: "V", control: true, command: false, option: false, shift: false))
        XCTAssertFalse(PasteKeyGate.isControlV(characters: "v", control: false, command: true, option: false, shift: false))
        XCTAssertFalse(PasteKeyGate.isControlV(characters: "v", control: true, command: true, option: false, shift: false))
        XCTAssertFalse(PasteKeyGate.isControlV(characters: "v", control: true, command: false, option: true, shift: false))
        XCTAssertFalse(PasteKeyGate.isControlV(characters: "v", control: true, command: false, option: false, shift: true))
        XCTAssertFalse(PasteKeyGate.isControlV(characters: "c", control: true, command: false, option: false, shift: false))
        XCTAssertFalse(PasteKeyGate.isControlV(characters: nil, control: true, command: false, option: false, shift: false))
    }

    func testRecognizedImageReadFailureIsDistinctFromNoImage() {
        XCTAssertEqual(ClipboardImage.result(png: nil), .failed)
        XCTAssertEqual(ClipboardImage.result(png: Data()), .failed)
        let png = Data([0x89, 0x50, 0x4e, 0x47])
        XCTAssertEqual(ClipboardImage.result(png: png), .image(png))
        let limit = Data(repeating: 0, count: ClipboardImage.maxBytes)
        XCTAssertEqual(ClipboardImage.result(png: limit), .image(limit))
        XCTAssertEqual(ClipboardImage.result(png: limit + Data([0])), .tooLarge)
    }

    func testGateAnswersOncePerRecentPress() {
        var gate = PasteKeyGate()
        let t0 = Date(timeIntervalSince1970: 1_000)
        XCTAssertFalse(gate.consume(at: t0), "no press: the page cannot read the clipboard")
        gate.pressed(at: t0)
        XCTAssertTrue(gate.consume(at: t0.addingTimeInterval(0.01)))
        XCTAssertFalse(gate.consume(at: t0.addingTimeInterval(0.02)), "one answer per press")
        gate.pressed(at: t0)
        gate.pressed(at: t0.addingTimeInterval(0.1))
        XCTAssertTrue(gate.consume(at: t0.addingTimeInterval(0.2)))
        XCTAssertTrue(gate.consume(at: t0.addingTimeInterval(0.2)))
        XCTAssertFalse(gate.consume(at: t0.addingTimeInterval(0.2)))
        gate.pressed(at: t0)
        XCTAssertFalse(gate.consume(at: t0.addingTimeInterval(PasteKeyGate.window + 0.01)), "a stale press expires")
    }

    func testClipboardImageAnswerCarriesExactlyOneResult() throws {
        func detail(_ script: String) throws -> [String: Any] {
            let start = try XCTUnwrap(script.range(of: "})(", options: .backwards)).upperBound
            let end = try XCTUnwrap(script.range(of: ");", options: .backwards)).lowerBound
            return try XCTUnwrap(JSONSerialization.jsonObject(with: Data(script[start..<end].utf8)) as? [String: Any])
        }
        let png = Data([0x89, 0x50, 0x4e, 0x47])
        let image = try detail(NativeBridge.clipboardImage(id: 7, .image(png)))
        XCTAssertEqual(image["type"] as? String, "clipboardImage")
        XCTAssertEqual(image["id"] as? Int, 7)
        XCTAssertEqual(image["png"] as? String, png.base64EncodedString())
        XCTAssertNil(image["none"]); XCTAssertNil(image["tooLarge"])
        let none = try detail(NativeBridge.clipboardImage(id: 8, .none))
        XCTAssertEqual(none["none"] as? Bool, true); XCTAssertNil(none["png"])
        let large = try detail(NativeBridge.clipboardImage(id: 9, .tooLarge))
        XCTAssertEqual(large["tooLarge"] as? Bool, true); XCTAssertNil(large["png"])
        for (id, answer, key) in [(10, ClipboardImage.Answer.failed, "failed"), (11, .denied, "denied")] {
            let failed = try detail(NativeBridge.clipboardImage(id: id, answer))
            XCTAssertEqual(failed[key] as? Bool, true)
            XCTAssertEqual(Set(failed.keys), Set(["type", "id", key]))
        }
        XCTAssertTrue(NativeBridge.clipboardImage(id: 1, .none).contains("new CustomEvent(\"loom:native\""))
    }

    func testShellAnnouncesBothClipboardCapabilities() {
        XCTAssertTrue(ShellCapability.all.contains("clipboard.write"))
        XCTAssertTrue(ShellCapability.all.contains("clipboard.image"))
    }

    // MARK: LoomWindow wiring (AppKit, read as source on Linux)

    func testClipboardWriteIsGatedOnTheKeyWindowAndNeverReads() throws {
        let src = try LoomSource.read("LoomWindow.swift")
        let write = try LoomSource.slice(src, from: "private func writeClipboard(", to: "private func answerClipboardImage(")
        XCTAssertTrue(write.contains("ClipboardWrite.text(body[\"text\"])"), write)
        XCTAssertTrue(write.contains("NSApp.isActive"), write)
        XCTAssertTrue(write.contains("window?.isKeyWindow == true"), write)
        XCTAssertFalse(write.contains("string(forType"), "OSC 52 never reads the clipboard")
        let handler = try LoomSource.slice(src, from: "func userContentController(_ controller: WKUserContentController, didReceive", to: "// MARK: WKNavigationDelegate")
        XCTAssertTrue(handler.contains("case \"clipboardWrite\":\n            writeClipboard(body)"), handler)
        XCTAssertTrue(handler.contains("case \"clipboardImage\":\n            answerClipboardImage(body)"), handler)
    }

    func testClipboardImageReadsDataOnlyAfterAPressAndAnImageType() throws {
        let src = try LoomSource.read("LoomWindow.swift")
        let answer = try LoomSource.slice(src, from: "private func answerClipboardImage(", to: "// MARK:")
        let gate = try XCTUnwrap(answer.range(of: "pasteKeys.consume(at: Date())"))
        let pick = try XCTUnwrap(answer.range(of: "ClipboardImage.pick(types:"))
        let read = try XCTUnwrap(answer.range(of: "board.data(forType:"))
        XCTAssertLessThan(gate.lowerBound, read.lowerBound, "data is read only after the press was used up")
        XCTAssertLessThan(pick.lowerBound, read.lowerBound, "types decide before any data is read")
        XCTAssertTrue(answer.contains("window?.isKeyWindow == true"), answer)
        XCTAssertTrue(answer.contains("ClipboardImage.result(png: png)"), answer)
        XCTAssertTrue(answer.contains("NativeBridge.clipboardImage(id: id, .denied)"), answer)
        XCTAssertTrue(answer.contains("NativeBridge.clipboardImage(id: id, .none)"), answer)
        // Every request is answered: the page holds the pane's input behind it.
        XCTAssertEqual(answer.components(separatedBy: "NativeBridge.clipboardImage(").count - 1, 3, answer)
        XCTAssertTrue(answer.contains("evaluate("), answer)
        let lastRead = try XCTUnwrap(answer.range(of: "board.data(forType:", options: .backwards))
        let bg = try XCTUnwrap(answer.range(of: "DispatchQueue.global("))
        let convert = try XCTUnwrap(answer.range(of: "NSBitmapImageRep("))
        let backToMain = try XCTUnwrap(answer.range(of: "DispatchQueue.main.async"))
        XCTAssertLessThan(lastRead.lowerBound, bg.lowerBound, "pasteboard data is read on the main thread before background conversion")
        XCTAssertLessThan(bg.lowerBound, convert.lowerBound, "TIFF->PNG conversion runs off the main thread")
        XCTAssertLessThan(convert.lowerBound, backToMain.lowerBound, "evaluation dispatches back to the main thread after encoding")
        XCTAssertTrue(answer.contains("@Sendable"), "background dispatch closure must be explicitly @Sendable so it does not inherit @MainActor")
        XCTAssertTrue(answer.contains("MainActor.assumeIsolated"), "main-queue callback must re-enter @MainActor isolation")
    }

    func testPasteKeyMonitorObservesWithoutChangingKeys() throws {
        let src = try LoomSource.read("LoomWindow.swift")
        let install = try LoomSource.slice(src, from: "keyMonitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown)", to: "private func notePasteKey(")
        XCTAssertTrue(install.contains("self?.notePasteKey(event)\n            return event"), install)
        let note = try LoomSource.slice(src, from: "private func notePasteKey(", to: "// MARK: Mac clipboard")
        XCTAssertTrue(note.contains("event.window === window"), note)
        XCTAssertTrue(note.contains("pasteKeys.pressed(at: Date())"), note)
        let close = try LoomSource.slice(src, from: "func windowWillClose(", to: "onClose?(self)")
        XCTAssertTrue(close.contains("NSEvent.removeMonitor(keyMonitor)"), close)
    }
}
