import Foundation
import XCTest
@testable import LoomKit

/// FT45-01: the LD's notes in the update confirmation and in 「关于」.
final class AppUpdateNotesTests: XCTestCase {
    /// Written by the real `loomd app publish <zip> --notes <file>` (probe
    /// 2026-11-06, CRLF file with a trailing blank line and trailing spaces).
    private let loomdJSON = """
    {
      "arch": "arm64",
      "build": "1214",
      "version": "0.1.0",
      "size": 537,
      "sha256": "8e3a52da3e9faffeac07453ddcdcf60fbec4e022497445e9e6f74e26dba85744",
      "publishedAt": "2026-11-05T17:22:23Z",
      "file": "Argo-macos-arm64-8e3a52da3e9faffe.zip",
      "notes": "修好：切回 Agent 窗格不再卡顿\\n新增：⌃⌘J 跳到下一个需要你的 Agent"
    }
    """

    private func manifest(notes: String?) -> AppUpdateManifest {
        AppUpdateManifest(arch: "arm64", build: "1214", version: "0.1.0", commit: "c317cc70", size: 48 << 20,
                          sha256: String(repeating: "a", count: 64), publishedAt: "2026-11-05T17:22:23Z",
                          file: "Argo-macos-arm64-x.zip", notes: notes)
    }

    func testDecodesWhatLoomdWrites() throws {
        let m = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(loomdJSON.utf8))
        XCTAssertEqual(m.notes, "修好：切回 Agent 窗格不再卡顿\n新增：⌃⌘J 跳到下一个需要你的 Agent")
        XCTAssertNil(m.validate(arch: "arm64"))
        let old = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(loomdJSON.replacingOccurrences(
            of: ",\n  \"notes\": \"修好：切回 Agent 窗格不再卡顿\\n新增：⌃⌘J 跳到下一个需要你的 Agent\"", with: "").utf8))
        XCTAssertNil(old.notes, "a package published without notes")
    }

    /// Same limits as loomd's NormalizeNotes, counted in Unicode scalars
    /// (Go runes): an emoji with a skin tone is two.
    func testValidateUsesLoomdsLimits() {
        let line = String(repeating: "修", count: 80)
        for (name, notes, ok) in [
            ("30 lines", Array(repeating: "a", count: 30).joined(separator: "\n"), true),
            ("31 lines", Array(repeating: "a", count: 31).joined(separator: "\n"), false),
            ("80 characters", line, true),
            ("81 characters", line + "修", false),
            ("79 + two-scalar emoji", String(repeating: "修", count: 79) + "👍🏽", false),
            ("tab", "a\tb", false),
            ("right-to-left override", "ok\n\u{202E}gnp.exe", false),
            ("carriage return", "a\r\nb", false),
        ] {
            XCTAssertEqual(manifest(notes: notes).validate(arch: "arm64") == nil, ok, name)
        }
    }

    func testConfirmationListsTheFirstEightLinesAboveTheVersion() {
        let notes = (1...10).map { "修好：第 \($0) 条" }.joined(separator: "\n")
        let offer = AppUpdateOffer(hostID: UUID(), hostName: "SG", manifest: manifest(notes: notes))
        let lines = offer.confirmationText.components(separatedBy: "\n")
        XCTAssertEqual(lines[0], "本版更新：")
        XCTAssertEqual(Array(lines[1...8]), (1...8).map { "修好：第 \($0) 条" })
        XCTAssertEqual(lines[9], "还有 2 条，点「查看全部」")
        XCTAssertEqual(lines[10], "")
        XCTAssertEqual(lines[11], "版本：0.1.0（build 1214）")
        XCTAssertEqual(offer.hiddenNotes, 2)

        let short = AppUpdateOffer(hostID: UUID(), hostName: "SG", manifest: manifest(notes: "修好：切回不卡"))
        XCTAssertTrue(short.confirmationText.hasPrefix("本版更新：\n修好：切回不卡\n\n版本："), short.confirmationText)
        XCTAssertEqual(short.hiddenNotes, 0)
    }

    /// No notes: the version facts only, nothing made up.
    func testConfirmationWithoutNotesIsTheVersionOnly() {
        for notes in [nil, ""] as [String?] {
            let offer = AppUpdateOffer(hostID: UUID(), hostName: "SG", manifest: manifest(notes: notes))
            XCTAssertEqual(offer.confirmationText, "版本：0.1.0（build 1214）\n提交：c317cc70\n来自：SG\n包大小：\(manifest(notes: nil).sizeText)")
            XCTAssertEqual(offer.hiddenNotes, 0)
        }
    }

    /// 「关于」 shows the notes of the build that is running, stored when the
    /// update installed it; another build, or none, shows nothing.
    func testInstalledNotesBelongToTheirBuild() throws {
        let suite = "AppUpdateNotesTests-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }

        AppUpdateInstalledNotes.save(manifest(notes: "修好：切回不卡"), defaults: defaults)
        XCTAssertEqual(AppUpdateInstalledNotes.about(build: "1214", defaults: defaults), "本版更新（build 1214）：\n修好：切回不卡")
        XCTAssertNil(AppUpdateInstalledNotes.about(build: "1215", defaults: defaults), "a manual install of another build")
        AppUpdateInstalledNotes.save(manifest(notes: nil), defaults: defaults)
        XCTAssertNil(AppUpdateInstalledNotes.about(build: "1214", defaults: defaults), "a package without notes clears the old ones")

        defaults.set(Data("{".utf8), forKey: AppUpdateInstalledNotes.key)
        XCTAssertNil(AppUpdateInstalledNotes.about(build: "1214", defaults: defaults))
        XCTAssertNotNil(defaults.data(forKey: AppUpdateInstalledNotes.key + ".corrupt"), "a damaged value is backed up, not dropped")
    }
}

/// AppKit call sites (they do not build on Linux), read as text.
final class AppUpdateNotesWiringTests: XCTestCase {
    /// Only 「更新并重启」 installs; 「查看全部」 exists only when lines are
    /// hidden and returns to the same confirmation; 「提醒我」 only while an
    /// Agent works (FT45-03).
    func testConfirmInstallsOnlyFromTheFirstButton() throws {
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"),
                                        from: "private func confirm(_ offer: AppUpdateOffer", to: "// MARK: Idle reminder")
        XCTAssertTrue(body.contains(#"var buttons: [(String, Button)] = [("更新并重启", .install), ("取消", .cancel)]"#), body)
        XCTAssertTrue(body.contains(#"if offer.hiddenNotes > 0 { buttons.append(("查看全部", .viewAll)) }"#), body)
        XCTAssertTrue(body.contains(#"if remind { buttons.append(("等 Agent 都空闲时提醒我", .remind)) }"#), body)
        XCTAssertEqual(body.components(separatedBy: "action: .install").count, 2, body)
        XCTAssertTrue(body.contains("case .install:\n                return ConfirmChoice(action: .install, skipRemote: skip)"), body)
        XCTAssertTrue(body.contains("buttons.indices.contains(index) ? buttons[index].1 : .cancel"), body)
        XCTAssertTrue(body.contains(#"alert.informativeText = offer.confirmationText + "\n\n" + impact"#), body)
    }

    /// The notes are stored after the bundle was replaced, never before: a
    /// failed or cancelled install leaves 「关于」 unchanged. They are the
    /// confirmed offer's (a republish with new bytes is a stale package and
    /// asks again).
    func testInstalledNotesAreSavedOnlyAfterTheReplacement() throws {
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"),
                                        from: "private func runInstall(", to: "private func cancelInstall()")
        let install = try XCTUnwrap(body.range(of: "AppUpdateInstaller.install("))
        let save = try XCTUnwrap(body.range(of: "AppUpdateInstalledNotes.save(manifest)"))
        let relaunch = try XCTUnwrap(body.range(of: "try scheduleRelaunch(currentApp)"))
        let catchAll = try XCTUnwrap(body.range(of: "} catch {"))
        XCTAssertTrue(install.upperBound < save.lowerBound && save.upperBound < relaunch.lowerBound && save.upperBound < catchAll.lowerBound)
        XCTAssertTrue(body.contains("let manifest = offer.manifest"))
    }

    func testAboutShowsTheRunningBuildsNotes() throws {
        let body = try LoomSource.slice(LoomSource.read("AppDelegate.swift"), from: "@objc func showAbout", to: "\n    }\n")
        XCTAssertTrue(body.contains("AppUpdateInstalledNotes.about(build: build)"), body)
        XCTAssertTrue(body.contains("forInfoDictionaryKey: \"CFBundleVersion\""), body)
    }
}
