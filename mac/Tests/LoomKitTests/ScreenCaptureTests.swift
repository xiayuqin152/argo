import Foundation
import XCTest
@testable import LoomKit

/// FT22-03: the screencapture run with a fake tool (records its arguments,
/// fails on any other argument vector), its cleanup, the permission rule and
/// how LoomWindow wires them.
final class ScreenCaptureTests: XCTestCase {
    private var base: URL!

    override func setUpWithError() throws {
        // A directory name with spaces and glob characters, reached through a
        // symlink (like macOS /tmp → /private/tmp).
        let real = FileManager.default.temporaryDirectory.appendingPathComponent("argo shot *?[ \(UUID().uuidString)")
        try FileManager.default.createDirectory(at: real, withIntermediateDirectories: true)
        base = real.deletingLastPathComponent().appendingPathComponent("link-\(UUID().uuidString)")
        try FileManager.default.createSymbolicLink(at: base, withDestinationURL: real)
    }

    override func tearDownWithError() throws {
        let real = try FileManager.default.destinationOfSymbolicLink(atPath: base.path)
        try? FileManager.default.removeItem(at: base)
        try? FileManager.default.removeItem(atPath: real)
    }

    /// A fake `screencapture`: checks `-i -x -t png <file>`, logs the file it
    /// was given, then runs `body` with $out set to that file.
    private func fakeTool(_ body: String) throws -> (tool: URL, log: URL) {
        let log = base.appendingPathComponent("args-\(UUID().uuidString).log")
        let tool = base.appendingPathComponent("fake-\(UUID().uuidString).sh")
        try """
        #!/bin/sh
        [ "$#" -eq 5 ] && [ "$1" = -i ] && [ "$2" = -x ] && [ "$3" = -t ] && [ "$4" = png ] || exit 9
        out="$5"
        printf '%s' "$out" > '\(log.path)'
        \(body)
        """.write(to: tool, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: tool.path)
        return (tool, log)
    }

    /// Only the fake's own files remain: no shot directory is left behind.
    private func leftovers() throws -> [String] {
        try FileManager.default.contentsOfDirectory(atPath: base.path).filter { $0.hasPrefix("argo-shot-") }
    }

    func testOutcomesAndCleanup() async throws {
        let png = Data([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3])
        let pngHex = png.map { String(format: "\\%03o", $0) }.joined()
        let cases: [(String, String, ScreenCapture.Outcome)] = [
            ("selection", "printf '\(pngHex)' > \"$out\"", .image(png)),
            ("file then a failing exit", "printf '\(pngHex)' > \"$out\"; exit 1", .image(png)),
            ("Esc", "exit 1", .cancelled),
            ("empty file", ": > \"$out\"", .cancelled),
            ("over 10 MiB", "head -c \(ScreenCapture.maxBytes + 1) /dev/zero > \"$out\"", .tooLarge),
        ]
        for (name, body, want) in cases {
            let fake = try fakeTool(body)
            let got = await ScreenCapture.run(tool: fake.tool, directory: base)
            XCTAssertEqual(got, want, name)
            let out = try String(contentsOf: fake.log, encoding: .utf8)
            XCTAssertTrue(out.hasPrefix(base.path + "/argo-shot-") && out.hasSuffix("/shot.png"), "\(name): \(out)")
            XCTAssertFalse(FileManager.default.fileExists(atPath: out), "\(name): the shot file is removed")
            XCTAssertEqual(try leftovers(), [], name)
        }
    }

    func testAMissingToolFailsAndARetrySucceeds() async throws {
        let missing = base.appendingPathComponent("no-such-tool")
        let first = await ScreenCapture.run(tool: missing, directory: base)
        guard case .failed = first else { return XCTFail("missing tool: \(first)") }
        XCTAssertEqual(try leftovers(), [])
        let fake = try fakeTool("printf 'x' > \"$out\"")
        let retried = await ScreenCapture.run(tool: fake.tool, directory: base)
        XCTAssertEqual(retried, .image(Data("x".utf8)))
        XCTAssertEqual(try leftovers(), [])
    }

    func testPermissionAsksOnceThenOpensSettings() {
        XCTAssertEqual(ScreenCapturePermission.next(granted: true, asked: false), .capture)
        XCTAssertEqual(ScreenCapturePermission.next(granted: true, asked: true), .capture)
        XCTAssertEqual(ScreenCapturePermission.next(granted: false, asked: false), .request)
        XCTAssertEqual(ScreenCapturePermission.next(granted: false, asked: true), .openSettings)
        XCTAssertEqual(ScreenCapturePermission.settingsURL.scheme, "x-apple.systempreferences")
    }

    func testAnswerCarriesExactlyOneResult() throws {
        func detail(_ script: String) throws -> [String: Any] {
            let start = try XCTUnwrap(script.range(of: "})(", options: .backwards)).upperBound
            let end = try XCTUnwrap(script.range(of: ");", options: .backwards)).lowerBound
            return try XCTUnwrap(JSONSerialization.jsonObject(with: Data(script[start..<end].utf8)) as? [String: Any])
        }
        let cases: [(NativeBridge.ScreenCaptureAnswer, String)] = [
            (.outcome(.image(Data([1, 2]))), "png"), (.outcome(.cancelled), "cancelled"), (.outcome(.tooLarge), "tooLarge"),
            (.outcome(.failed("x")), "failed"), (.denied, "denied"), (.busy, "busy"),
        ]
        for (answer, key) in cases {
            let d = try detail(NativeBridge.screenCapture(id: 4, answer))
            XCTAssertEqual(d["type"] as? String, "screenCapture")
            XCTAssertEqual(d["id"] as? Int, 4)
            XCTAssertEqual(Set(d.keys), ["type", "id", key], key)
        }
        XCTAssertTrue(ShellCapability.all.contains("screen.capture"))
    }

    // MARK: AppKit wiring (read as source on Linux)

    func testWindowWiring() throws {
        let src = try LoomSource.read("LoomWindow.swift")
        let capture = try LoomSource.slice(src, from: "private func captureScreen(", to: "// MARK: Mac clipboard")
        let busy = try XCTUnwrap(capture.range(of: "guard !capturing else"))
        let permission = try XCTUnwrap(capture.range(of: "CGPreflightScreenCaptureAccess()"))
        let run = try XCTUnwrap(capture.range(of: "await ScreenCapture.run()"))
        XCTAssertLessThan(busy.lowerBound, permission.lowerBound, "a second request is answered busy, not asked again")
        XCTAssertLessThan(permission.lowerBound, run.lowerBound, "no capture without the permission")
        XCTAssertTrue(capture.contains("defaults.set(true, forKey: ScreenCapturePermission.askedKey)\n            _ = CGRequestScreenCaptureAccess()"), capture)
        XCTAssertTrue(capture.contains("NSWorkspace.shared.open(ScreenCapturePermission.settingsURL)"), capture)
        XCTAssertTrue(capture.contains("self.capturing = false\n                self.evaluate(NativeBridge.screenCapture(id: id, .outcome(outcome)))"), capture)
        let handler = try LoomSource.slice(src, from: "func userContentController(_ controller: WKUserContentController, didReceive", to: "// MARK: WKNavigationDelegate")
        XCTAssertTrue(handler.contains("case \"screenCapture\":\n            captureScreen(body)"), handler)
        let menu = try LoomSource.read("Commands.swift")
        XCTAssertTrue(menu.contains("let agent = NSMenu(title: \"Agent\")\n        Commands.agent(overrides).forEach { agent.addItem(.web($0)) }\n        add(agent, to: main)"), "Mac 菜单「Agent」")
        XCTAssertEqual(CommandMenu.agent.map(\.id), ["agentScreenshot"])
    }
}
