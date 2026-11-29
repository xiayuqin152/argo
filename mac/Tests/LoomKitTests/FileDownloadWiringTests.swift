import Foundation
import XCTest
@testable import LoomKit

/// FT3-02 「下载到 Mac」: the AppKit side cannot run on Linux, so the call
/// sites are pinned by reading the source; the transfer, the quarantine
/// mark and the prompt are MacFileDownload (FileTransferTests).
final class FileDownloadWiringTests: XCTestCase {
    func testTheWindowRoutesFileDownloadToTheMessageHostWithItsWindow() throws {
        let text = try LoomSource.read("LoomWindow.swift")
        let route = try LoomSource.slice(text, from: "case \"fileDownload\":", to: "case \"pastedPath\":")
        XCTAssertTrue(route.contains("FileTransferCenter.shared.download(body, host: target, hostName: routed?.displayName ?? \"远程\", window: window)"))
        XCTAssertFalse(route.contains("host: hostID"), "the page host must not replace the resource host")
        XCTAssertFalse(text.contains("\"fileTransferCancel\", \"fileDownload\""), "not through the drag-transfer handler without a window")
    }

    // BG75-01: nothing is written before the user confirms on the Mac, the
    // save keeps its default quarantine mark, and an executable is not
    // selected in Finder.
    func testTheCenterConfirmsOnTheMacThenSavesQuarantinedAndRevealsOnlyDocuments() throws {
        let text = try LoomSource.read("FileTransferCenter.swift")
        let body = try LoomSource.slice(text, from: "func download(_ body:", to: "static func script(")
        XCTAssertTrue(body.contains("guard let host, let connection = connections[host], connection.supported else"), "only the message's routed host connection")
        XCTAssertTrue(body.contains("host == nil ? \"下载缺少有效的来源主机\""), "legacy callers receive an error instead of waiting without a host")
        let sheet = try XCTUnwrap(body.range(of: "alert.beginSheetModal(for: window)"))
        let confirmed = try XCTUnwrap(body.range(of: "guard answer == .alertFirstButtonReturn else {"))
        let save = try XCTUnwrap(body.range(of: "MacFileDownload.save(file, from: connection.endpoint, into: downloads)"))
        XCTAssertTrue(sheet.lowerBound < confirmed.lowerBound && confirmed.lowerBound < save.lowerBound, "the write waits for the Mac-side click")
        XCTAssertFalse(body.contains("quarantine:"), "the default quarantine mark is never replaced here")
        XCTAssertTrue(body.contains("if prompt.reveal { NSWorkspace.shared.activateFileViewerSelecting([saved]) }"))
        XCTAssertTrue(body.contains("!confirming.contains(host)"), "one confirmation per host at a time")
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.fileDownload), "a page asks this shell, not an old one")
        // FT131-03: a directory goes through the same confirmation and save.
        let dir = try XCTUnwrap(body.range(of: "MacFileDownload.saveDirectory(file, limits: limits, from: connection.endpoint, into: downloads)"))
        XCTAssertTrue(confirmed.lowerBound < dir.lowerBound, "the zip waits for the Mac-side click too")
        XCTAssertTrue(body.contains("MacFileDownload.directoryPrompt(for: name, host: hostName, limits: $0)"))
        XCTAssertTrue(body.contains("\"skipped\": skipped"))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.fileDownloadDir))
    }
}
