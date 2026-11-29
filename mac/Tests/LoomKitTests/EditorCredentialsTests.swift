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
