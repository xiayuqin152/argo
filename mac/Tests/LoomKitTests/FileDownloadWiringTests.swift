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
        XCTAssertTrue(route.contains("if window != nil && !closed"), route)
        XCTAssertTrue(route.contains("return await self.showAlert(alert, host: host)"), route)
        XCTAssertTrue(route.contains("FileTransferCenter.shared.download(body, host: target, hostName: routed?.displayName ?? \"远程\", presentAlert: presentAlert)"), route)
        XCTAssertFalse(route.contains("host: hostID"), "the page host must not replace the resource host")
        XCTAssertFalse(text.contains("\"fileTransferCancel\", \"fileDownload\""), "not through the drag-transfer handler without a window")
    }

    // BG75-01: nothing is written before the user confirms on the Mac, the
    // save keeps its default quarantine mark, and an executable is not
    // selected in Finder.
    func testTheCenterConfirmsOnTheMacThenSavesQuarantinedAndRevealsOnlyDocuments() throws {
        let text = try LoomSource.read("FileTransferCenter.swift")
        XCTAssertTrue(text.contains("private var confirming: [UUID: UUID] = [:]"))
        let disconnect = try LoomSource.slice(text, from: "func disconnect(_ host: UUID)", to: "func handle(")
        XCTAssertTrue(disconnect.contains("confirming.removeValue(forKey: host)"), disconnect)
        XCTAssertTrue(disconnect.contains("item.task.cancel()"), disconnect)
        let body = try LoomSource.slice(text, from: "func download(_ body:", to: "func pastedPath(")
        XCTAssertTrue(body.contains("guard let host, let connection = connections[host], connection.supported else"), "only the message's routed host connection")
        XCTAssertTrue(body.contains("host == nil ? \"下载缺少有效的来源主机\""), "legacy callers receive an error instead of waiting without a host")
        XCTAssertTrue(body.contains("guard let presentAlert, confirming[host] == nil else"), "one confirmation per host at a time")
        XCTAssertTrue(body.contains("confirming[host] = id"))
        XCTAssertTrue(body.contains("if self?.confirming[host] == id {"))
        XCTAssertTrue(body.contains("active[id] = Active(source: host, target: host, task: task)"))
        XCTAssertTrue(body.contains("defer { self?.active.removeValue(forKey: id) }"))
        let sheet = try XCTUnwrap(body.range(of: "answer = await presentAlert(alert, host)"))
        let confirmed = try XCTUnwrap(body.range(of: "guard !Task.isCancelled, answer == .alertFirstButtonReturn else {"))
        let revalidated = try XCTUnwrap(body.range(of: "guard let current = self.connections[host], current.generation == generation, current.supported else {"))
        let save = try XCTUnwrap(body.range(of: "MacFileDownload.save(file, from: current.endpoint, into: downloads)"))
        let cancelCheck = try XCTUnwrap(body.range(of: "try Task.checkCancellation()"))
        let reveal = try XCTUnwrap(body.range(of: "if prompt.reveal { NSWorkspace.shared.activateFileViewerSelecting([saved]) }"))
        XCTAssertTrue(sheet.lowerBound < confirmed.lowerBound && confirmed.lowerBound < revalidated.lowerBound && revalidated.lowerBound < save.lowerBound, "the write waits for the Mac-side click and revalidates host generation")
        XCTAssertLessThan(save.lowerBound, cancelCheck.lowerBound)
        XCTAssertLessThan(cancelCheck.lowerBound, reveal.lowerBound)
        XCTAssertFalse(body.contains("beginSheetModal"), "confirmation sheets must go through LoomWindow's SheetPromptQueue")
        XCTAssertFalse(body.contains("quarantine:"), "the default quarantine mark is never replaced here")
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.fileDownload), "a page asks this shell, not an old one")
        // FT131-03: a directory goes through the same confirmation and save.
        let dir = try XCTUnwrap(body.range(of: "MacFileDownload.saveDirectory(file, limits: limits, from: current.endpoint, into: downloads)"))
        XCTAssertTrue(revalidated.lowerBound < dir.lowerBound, "the zip waits for the Mac-side click and generation revalidation too")
        XCTAssertTrue(body.contains("MacFileDownload.directoryPrompt(for: name, host: hostName, limits: $0)"))
        XCTAssertTrue(body.contains("\"skipped\": skipped"))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.fileDownloadDir))
    }
}
