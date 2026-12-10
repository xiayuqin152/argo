import Foundation
import XCTest
@testable import LoomKit

/// FT28-01: the shell's half of 「导出配置…」.
final class ConfigTransferTests: XCTestCase {
    func testPortableHostsDropTheLocalRuntimeAndThePairingIdentity() throws {
        var sg = LoomHost(name: "SG", address: "sg.example.com", gatewayPort: 6779, fingerprint: "fp-sg", deviceID: "dev-secret-id")
        sg.localPort = 4100
        sg.socksPort = 4101
        sg.browserViaDevMachine = false
        let hosts = [LoomHost.local(), sg]
        let portable = ConfigTransfer.portableHosts(hosts)
        XCTAssertEqual(portable.map(\.name), ["SG"])
        XCTAssertEqual(portable[0].fingerprint, "fp-sg")
        XCTAssertFalse(portable[0].browserViaDevMachine)
        let json = String(decoding: try JSONEncoder().encode(portable), as: UTF8.self)
        XCTAssertFalse(json.contains("dev-secret-id"))
        XCTAssertFalse(json.contains(sg.id.uuidString), "the saved host id is per Mac")
    }

    func testFetchAnswersOnlyAJSONObject() {
        let object = Data("{\"host\":\"sg\"}".utf8)
        XCTAssertEqual(ConfigTransfer.decode((object, 200)).0, object)
        XCTAssertEqual(ConfigTransfer.decode((object, 404)).1, "这台主机的 Argo 版本较旧，没有导出接口")
        XCTAssertNil(ConfigTransfer.decode((Data("[1]".utf8), 200)).0)
        XCTAssertEqual(ConfigTransfer.decode(nil).1, "连接超时")
    }

    func testTheEventCarriesHostsAndMachinesAsJSON() throws {
        let host = ConfigTransfer.PortableHost(name: "名字\"\u{2028}", address: "a", gatewayPort: 1, localPort: 0, socksPort: 0,
                                               browserViaDevMachine: true, autoInstall: true, target: "", fingerprint: "f", transport: .direct)
        let script = ConfigTransfer.script(id: 7, currentName: "SG", hosts: [host], machines: [
            .init(name: "BOE", config: Data("{\"host\":\"boe\",\"sections\":{}}".utf8), error: nil),
            .init(name: "旧机", config: nil, error: "这台主机的 Argo 版本较旧，没有导出接口"),
        ])
        let start = try XCTUnwrap(script.range(of: "})(", options: .backwards))
        let json = String(script[start.upperBound...].dropLast(2))
        let event = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(json.utf8)) as? [String: Any])
        XCTAssertEqual(event["type"] as? String, "configExport")
        XCTAssertEqual(event["id"] as? Int, 7)
        XCTAssertEqual((event["hosts"] as? [[String: Any]])?.first?["name"] as? String, "名字\"\u{2028}")
        let machines = try XCTUnwrap(event["machines"] as? [[String: Any]])
        XCTAssertEqual((machines[0]["config"] as? [String: Any])?["host"] as? String, "boe")
        XCTAssertTrue(machines[1]["config"] is NSNull)
        XCTAssertEqual(machines[1]["error"] as? String, "这台主机的 Argo 版本较旧，没有导出接口")
    }

    func testTheWindowAnswersForOtherHostsOnlyAndHonorsOpenPanelParameters() throws {
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.configTransfer))
        let text = try LoomSource.read("LoomWindow.swift")
        XCTAssertFalse(text.contains("import UniformTypeIdentifiers"), "no hardcoded .json UTType import")
        let bridge = try LoomSource.slice(text, from: "case \"configExport\":", to: "case \"layoutSave\":")
        XCTAssertTrue(bridge.contains("let routed"), "configExport must route through the active host session")
        XCTAssertTrue(bridge.contains("exportConfiguration(id: id, currentSession: routed)"))
        let export = try LoomSource.slice(text, from: "private func exportConfiguration(id: Int, currentSession: HostSession)", to: "// MARK: WKUIDelegate")
        XCTAssertTrue(export.contains("let own = currentSession.hostID"))
        XCTAssertTrue(export.contains("HostSessionCenter.shared.orderedSessions"), "must include local Mac session in deterministic order")
        XCTAssertFalse(export.contains("remoteSessions"), "must not omit local Mac when focused on a remote host")
        XCTAssertTrue(export.contains("other.metricsRequest"), "must use metricsRequest so local Mac session is readable")
        XCTAssertFalse(export.contains("other.resourceRequest"), "resourceRequest returns nil for local Mac")
        XCTAssertTrue(export.contains("other.hostID != own"), "the page reads its own host; the shell must not add it twice")
        XCTAssertTrue(export.contains("currentSession.displayName"))
        XCTAssertFalse(export.contains("session.displayName"))
        XCTAssertTrue(export.contains("ConfigTransfer.portableHosts(HostStore.shared.hosts)"))
        XCTAssertFalse(export.contains("DeviceTokenStore"), "no credential is read")
        let panel = try LoomSource.slice(text, from: "runOpenPanelWith parameters", to: "func webView(_ webView: WKWebView, createWebViewWith")
        XCTAssertTrue(panel.contains("frame.isMainFrame"))
        XCTAssertTrue(panel.contains("panel.allowsMultipleSelection = parameters.allowsMultipleSelection"))
        XCTAssertTrue(panel.contains("panel.canChooseDirectories = parameters.allowsDirectories"))
        XCTAssertTrue(panel.contains("panel.canChooseFiles = !parameters.allowsDirectories"))
        XCTAssertTrue(panel.contains("sheetPrompts.run("))
        XCTAssertTrue(panel.contains("panel?.cancel(nil)"))
        XCTAssertTrue(panel.contains("return (!closed && response == .OK) ? panel.urls : nil"))
        XCTAssertFalse(panel.contains("allowedContentTypes = [.json]"), "must not block Chat attachments or image restore pickers")
    }
}
