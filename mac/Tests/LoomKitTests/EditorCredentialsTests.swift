import Foundation
import XCTest
@testable import LoomKit

@MainActor
private final class EditorRegistrationTransport: DesktopRegistrationTransport {
    var onOpen: (() -> Void)?
    var onClose: ((String?) -> Void)?
    var onMessage: ((String) -> Void)?
    func start() {}
    func send(_ text: String) {}
    func stop() {}
    func open() { onOpen?() }
    func receive(_ text: String) { onMessage?(text) }
}

@MainActor
final class EditorCredentialsTests: XCTestCase {
    private let hostID = UUID(uuidString: "22222222-2222-4222-8222-222222222222")!
    private let origin = "http://127.0.0.1:52002"

    private func message(origin: String = "http://127.0.0.1:52002",
                         cookie: [String: Any]? = nil) -> [String: Any] {
        [
            "type": "editor",
            "ok": true,
            "hostID": hostID.uuidString.lowercased(),
            "editor": ["origin": origin, "expiresAt": "2026-11-04T12:34:56.123456789Z"],
            "cookie": cookie ?? [
                "name": "loom_editor_52002", "value": "secret",
                "path": "/vscode/", "httpOnly": true, "sameSite": "Strict",
                "expires": "2026-11-04T12:34:56.123456789Z",
            ],
        ]
    }

    func testParsesTheNativeEditorInstructionAndNanosecondExpiry() async throws {
        let credentials = try XCTUnwrap(EditorCredentials(message: message()))
        XCTAssertEqual(credentials.hostID, hostID)
        XCTAssertEqual(credentials.origin, origin)
        XCTAssertEqual(credentials.cookie.name, "loom_editor_52002")
        XCTAssertEqual(credentials.cookie.value, "secret")
        XCTAssertEqual(credentials.cookie.path, "/vscode/")
        XCTAssertTrue(credentials.cookie.httpOnly)
        XCTAssertEqual(credentials.cookie.expires, credentials.expiresAt)
    }

    func testRejectsAnythingThatCouldLoadAnotherOriginOrLeakABroaderCookie() async {
        XCTAssertNil(EditorCredentials(message: message(origin: "http://localhost:52002")))
        XCTAssertNil(EditorCredentials(message: message(origin: "https://127.0.0.1:52002")))
        XCTAssertNil(EditorCredentials(message: message(origin: "http://127.0.0.1:52002/vscode/")))
        XCTAssertNil(EditorCredentials(message: message(cookie: [
            "name": "loom_editor_52002", "value": "secret", "path": "/", "httpOnly": true,
            "sameSite": "Strict", "expires": "2026-11-04T12:34:56Z",
        ])), "a path outside /vscode/ would leak the credential to the whole origin")
        XCTAssertNil(EditorCredentials(message: message(cookie: [
            "name": "loom", "value": "secret", "path": "/vscode/", "httpOnly": true,
            "sameSite": "Strict", "expires": "2026-11-04T12:34:56Z",
        ])))
        var notOk = message(); notOk["ok"] = false
        XCTAssertNil(EditorCredentials(message: notOk))
        var wrongType = message(); wrongType["type"] = "result"
        XCTAssertNil(EditorCredentials(message: wrongType))
    }

    func testCookieInstallPolicyIsHttpOnlyStrictAndNeverSecure() async throws {
        let credentials = try XCTUnwrap(EditorCredentials(message: message()))
        let install = EditorCookieInstall(cookie: credentials.cookie)
        XCTAssertEqual(install.domain, "127.0.0.1")
        XCTAssertEqual(install.path, "/vscode/")
        XCTAssertEqual(install.name, "loom_editor_52002")
        XCTAssertEqual(install.value, "secret")
        XCTAssertTrue(install.httpOnly)
        XCTAssertFalse(install.secure, "a Secure cookie would not reach plain-HTTP loopback")
        XCTAssertEqual(install.sameSite, .strict)
        XCTAssertEqual(install.expires, credentials.cookie.expires)
    }

    func testOnlyRegisteredEditorOriginsMayBeFramed() async {
        let registered: Set<String> = [origin]
        XCTAssertTrue(EditorOrigins.acceptsFrame(isMainFrame: false, url: URL(string: origin + "/vscode/")!, registered: registered))
        XCTAssertFalse(EditorOrigins.acceptsFrame(isMainFrame: true, url: URL(string: origin + "/vscode/")!, registered: registered),
                       "the top-level page never navigates to an editor origin")
        XCTAssertFalse(EditorOrigins.acceptsFrame(isMainFrame: false, url: URL(string: "http://127.0.0.1:52003/vscode/")!, registered: registered))
        XCTAssertFalse(EditorOrigins.acceptsFrame(isMainFrame: false, url: URL(string: "http://localhost:52002/vscode/")!, registered: registered))
        XCTAssertFalse(EditorOrigins.acceptsFrame(isMainFrame: false, url: URL(string: "https://127.0.0.1:52002/vscode/")!, registered: registered))
        XCTAssertFalse(EditorOrigins.acceptsFrame(isMainFrame: false, url: URL(string: origin + "/vscode/")!, registered: registered,
                                                  pageOrigin: origin), "an E_host can never be the local page origin")
        XCTAssertEqual(EditorOrigins.origin(of: URL(string: origin + "/vscode/x")!), origin)
        XCTAssertEqual(EditorOrigins.panelMessage("确定吗？", editorHostName: "SG 开发机"), "来自远程 SG 开发机 的编辑器\n\n确定吗？")
        XCTAssertEqual(EditorOrigins.panelMessage("确定吗？", editorHostName: nil), "确定吗？")
        XCTAssertNil(EditorOrigins.origin(of: URL(string: "http://127.0.0.1:0/")!))
    }

    func testSecurityOriginParsingRejectsOpaqueAndNonLoopbackTuples() {
        XCTAssertEqual(EditorOrigins.origin(protocol: "http", host: "127.0.0.1", port: 52002), origin)
        XCTAssertNil(EditorOrigins.origin(protocol: "", host: "", port: 0), "opaque sandboxed origin must stay nil")
        XCTAssertNil(EditorOrigins.origin(protocol: "https", host: "127.0.0.1", port: 52002))
        XCTAssertNil(EditorOrigins.origin(protocol: "http", host: "localhost", port: 52002))
        XCTAssertNil(EditorOrigins.origin(protocol: "http", host: "127.0.0.1", port: 0))
        XCTAssertNil(EditorOrigins.origin(protocol: "http", host: "127.0.0.1", port: 65536))
    }

    func testAboutNavigationPolicyBlocksTopAndOpaqueSubframesWhilePreservingEditorLifecycle() {
        let local = "http://127.0.0.1:4413"
        let editorA = "http://127.0.0.1:52002"
        let editorB = "http://127.0.0.1:52003"
        let blank = URL(string: "about:blank")!
        let srcdoc = URL(string: "about:srcdoc")!
        let other = URL(string: "about:preferences")!

        // Never navigate the main frame to about:*.
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: true, sourceIsMainFrame: true,
            sourceOrigin: local, sourceEditor: nil, currentOrigin: local, pageOrigin: local))
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: true, sourceIsMainFrame: false,
            sourceOrigin: editorA, sourceEditor: editorA, currentOrigin: local, pageOrigin: local))
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: true, sourceIsMainFrame: false,
            sourceOrigin: nil, sourceEditor: nil, currentOrigin: local, pageOrigin: local))

        // Trusted main page may unload/evict an editor iframe or open about:blank/srcdoc child.
        XCTAssertTrue(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: false, sourceIsMainFrame: true,
            sourceOrigin: local, sourceEditor: nil, currentOrigin: editorA, pageOrigin: local))
        XCTAssertTrue(EditorOrigins.allowsAboutFrame(
            url: srcdoc, targetIsMainFrame: false, sourceIsMainFrame: true,
            sourceOrigin: local, sourceEditor: nil, currentOrigin: nil, pageOrigin: local))

        // Registered editor may open about:blank / about:srcdoc child within its own origin only.
        XCTAssertTrue(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: false, sourceIsMainFrame: false,
            sourceOrigin: editorA, sourceEditor: editorA, currentOrigin: nil, pageOrigin: local))
        XCTAssertTrue(EditorOrigins.allowsAboutFrame(
            url: srcdoc, targetIsMainFrame: false, sourceIsMainFrame: false,
            sourceOrigin: editorA, sourceEditor: editorA, currentOrigin: editorA, pageOrigin: local))
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: false, sourceIsMainFrame: false,
            sourceOrigin: editorA, sourceEditor: editorA, currentOrigin: editorB, pageOrigin: local))
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: false, sourceIsMainFrame: false,
            sourceOrigin: editorA, sourceEditor: editorA, currentOrigin: local, pageOrigin: local))

        // Opaque / blob / sandboxed subframes and non-blank/srcdoc about URLs are rejected.
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: blank, targetIsMainFrame: false, sourceIsMainFrame: false,
            sourceOrigin: nil, sourceEditor: nil, currentOrigin: nil, pageOrigin: local))
        XCTAssertFalse(EditorOrigins.allowsAboutFrame(
            url: other, targetIsMainFrame: false, sourceIsMainFrame: true,
            sourceOrigin: local, sourceEditor: nil, currentOrigin: nil, pageOrigin: local))
    }

    func testTargetsLocalPortBlocksAllLoopbackAliasesAndPopupResolutionAttributesEditorHost() {
        for blocked in [
            "http://127.0.0.1:4413/api/health",
            "http://localhost:4413/",
            "http://[::1]:4413/api/sessions",
            "http://0x7f.0.0.1:4413/",
            "https://localhost:4413/",
        ] {
            XCTAssertTrue(EditorOrigins.targetsLocalPort(URL(string: blocked)!, port: 4413), blocked)
        }
        XCTAssertTrue(EditorOrigins.targetsLocalPort(URL(string: "http://localhost/")!, port: 80))
        XCTAssertTrue(EditorOrigins.targetsLocalPort(URL(string: "https://127.0.0.1/")!, port: 443))
        for allowed in [
            "http://localhost:4414/",
            "http://127.0.0.1:8080/",
            "https://example.com:4413/",
            "file:///tmp/x",
        ] {
            XCTAssertFalse(EditorOrigins.targetsLocalPort(URL(string: allowed)!, port: 4413), allowed)
        }
        XCTAssertFalse(EditorOrigins.targetsLocalPort(URL(string: "http://127.0.0.1:4413/")!, port: 0))

        let local = "http://127.0.0.1:4413"
        let lookup: (String) -> UUID? = { [hostID, origin] in $0 == origin ? hostID : nil }
        XCTAssertEqual(EditorOrigins.resolvePopupHost(
            sourceIsMainFrame: true, sourceOrigin: local, pageOrigin: local, editorHostID: lookup), .focusedHost)
        XCTAssertEqual(EditorOrigins.resolvePopupHost(
            sourceIsMainFrame: false, sourceOrigin: origin, pageOrigin: local, editorHostID: lookup), .editorHost(hostID))
        XCTAssertEqual(EditorOrigins.resolvePopupHost(
            sourceIsMainFrame: false, sourceOrigin: nil, pageOrigin: local, editorHostID: lookup), .reject)
        XCTAssertEqual(EditorOrigins.resolvePopupHost(
            sourceIsMainFrame: false, sourceOrigin: "http://127.0.0.1:59999", pageOrigin: local, editorHostID: lookup), .reject)
        XCTAssertEqual(EditorOrigins.resolvePopupHost(
            sourceIsMainFrame: true, sourceOrigin: nil, pageOrigin: local, editorHostID: lookup), .reject)
    }

    func testCommittedLocalOriginExtractionCoversWorkspaceAndReconnectURLs() {
        XCTAssertEqual(EditorOrigins.origin(of: URL(string: "http://127.0.0.1:4413/")!), "http://127.0.0.1:4413")
        XCTAssertEqual(EditorOrigins.origin(of: URL(string: "http://127.0.0.1:4413/?t=bootstrap-token")!), "http://127.0.0.1:4413")
        XCTAssertEqual(EditorOrigins.origin(of: URL(string: "http://127.0.0.1:4414/#loom-key=deadbeef")!), "http://127.0.0.1:4414")
        XCTAssertNil(EditorOrigins.origin(of: URL(string: "http://localhost:4413/")!))
        XCTAssertNil(EditorOrigins.origin(of: URL(string: "https://127.0.0.1:4413/")!))
        XCTAssertNil(EditorOrigins.origin(of: URL(string: "about:blank")!))
        XCTAssertNil(EditorOrigins.origin(of: URL(string: "blob:http://127.0.0.1:4413/preview")!))
    }

    func testResolvePanelMessageFailsClosedForOpaqueAndRetiredFrames() {
        let local = "http://127.0.0.1:4413"
        let lookup: (String) -> String? = { [origin] in
            switch $0 {
            case origin: return "SG 开发机"
            case "http://127.0.0.1:52009": return ""
            default: return nil
            }
        }

        // Local main page and same-origin local subframes keep their message unchanged.
        XCTAssertEqual(EditorOrigins.resolvePanelMessage(
            "确定吗？", sourceOrigin: local, pageOrigin: local, editorHostName: lookup), "确定吗？")
        // Online registered remote editor (and its inherited-origin about:blank child) is attributed.
        XCTAssertEqual(EditorOrigins.resolvePanelMessage(
            "确定吗？", sourceOrigin: origin, pageOrigin: local, editorHostName: lookup), "来自远程 SG 开发机 的编辑器\n\n确定吗？")
        // Opaque sandboxed child iframes (e.g. sandbox="allow-scripts allow-modals" or srcdoc) fail closed.
        XCTAssertNil(EditorOrigins.resolvePanelMessage(
            "伪造提示", sourceOrigin: nil, pageOrigin: local, editorHostName: lookup))
        // Retired / offline or unknown remote editor origins fail closed.
        XCTAssertNil(EditorOrigins.resolvePanelMessage(
            "已断开编辑器的提示", sourceOrigin: "http://127.0.0.1:59999", pageOrigin: local, editorHostName: lookup))
        // Empty display name from lookup fails closed rather than displaying an unattributed dialog.
        XCTAssertNil(EditorOrigins.resolvePanelMessage(
            "空宿主名提示", sourceOrigin: "http://127.0.0.1:52009", pageOrigin: local, editorHostName: lookup))
        // Invalid pageOrigin never matches an opaque nil sourceOrigin.
        XCTAssertNil(EditorOrigins.resolvePanelMessage(
            "无效本地来源", sourceOrigin: nil, pageOrigin: "", editorHostName: lookup))
        XCTAssertNil(EditorOrigins.resolvePanelMessage(
            "非规范本地来源", sourceOrigin: nil, pageOrigin: "http://localhost:4413", editorHostName: lookup))
    }

    func testThePageGetsAnExactAcknowledgementWithoutTheCookieValue() async throws {
        let credentials = try XCTUnwrap(EditorCredentials(message: message()))
        let script = EditorCookieScript.event(hostID: hostID, credentials: credentials, ok: true)
        XCTAssertTrue(script.contains(#""type":"editorCookie""#))
        XCTAssertTrue(script.contains(hostID.uuidString.lowercased()))
        XCTAssertTrue(script.contains(#""origin""#))
        XCTAssertTrue(script.contains("127.0.0.1:52002"))
        XCTAssertFalse(script.contains("secret"), "the cookie value never reaches page JavaScript")
        let failed = EditorCookieScript.event(hostID: hostID, credentials: nil, ok: false, message: "无法安装")
        XCTAssertTrue(failed.contains(#""ok":false"#))
        XCTAssertTrue(failed.contains("无法安装"))
        XCTAssertFalse(failed.contains("origin"))
    }

    func testTheCoordinatorDeliversTheEditorInstructionAndStillReportsTheResult() async {
        var made: [EditorRegistrationTransport] = []
        let coordinator = DesktopRegistrationCoordinator { _, _ in
            let transport = EditorRegistrationTransport(); made.append(transport); return transport
        }
        var delivered: EditorCredentials?
        var replies: [(UUID?, Bool)] = []
        coordinator.onEditor = { delivered = $0 }
        coordinator.onReply = { hostID, ok, _ in replies.append((hostID, ok)) }
        let localID = UUID(uuidString: "11111111-1111-4111-8111-111111111111")!
        coordinator.handle(.online(DesktopHostRegistration(
            hostID: localID, kind: .local, name: "本机", endpoint: "127.0.0.1:51001",
            bearer: String(repeating: "a", count: 64), capabilities: ["serve.local"])))
        made[0].open()
        made[0].receive(#"{"type":"editor","hostID":"22222222-2222-4222-8222-222222222222","ok":true,"editor":{"origin":"http://127.0.0.1:52002","expiresAt":"2026-11-04T12:34:56.123456789Z"},"cookie":{"name":"loom_editor_52002","value":"secret","path":"/vscode/","httpOnly":true,"sameSite":"Strict","expires":"2026-11-04T12:34:56.123456789Z"}}"#)
        XCTAssertEqual(delivered?.origin, origin)
        XCTAssertEqual(delivered?.cookie.value, "secret")
        made[0].receive(#"{"type":"result","requestID":"e1","hostID":"22222222-2222-4222-8222-222222222222","ok":true}"#)
        XCTAssertEqual(replies.count, 2)
        XCTAssertEqual(replies[1].0, hostID)
        XCTAssertEqual(replies[1].1, true)
    }
}
