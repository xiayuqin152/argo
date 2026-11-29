import Foundation
import XCTest
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
@testable import LoomKit

final class NativeApprovalDocumentTests: XCTestCase {
    private let port = 24260
    private let root = URL(string: "http://127.0.0.1:24260/#loom-key=fixture")!
    private let proxy = URL(string: "http://127.0.0.1:24260/api/hosts/00000000-0000-0000-0000-000000000099/document")!

    func testOnlyNativeWorkspaceNavigationCanCommitApprovalAuthority() {
        var document = NativeApprovalDocument()
        let native = NSObject(), foreign = NSObject()
        let request = URLRequest(url: root)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.begin(navigation: native, port: port)
        document.didStart(navigation: native)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.didCommit(navigation: native, url: root)
        XCTAssertTrue(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        let oldEpoch = document.epoch
        document.didStart(navigation: foreign)
        XCTAssertGreaterThan(document.epoch, oldEpoch)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        // A proxy document's history.replaceState('/') cannot turn its own
        // navigation identity into the one returned by the shell's load().
        document.didCommit(navigation: foreign, url: root)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.didCommit(navigation: native, url: root)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.begin(navigation: native, port: port)
        document.didCommit(navigation: native, url: proxy)
        XCTAssertFalse(document.accepts(frameRequest: URLRequest(url: proxy), documentURL: proxy, localPort: port))
        document.begin(navigation: native, port: port)
        document.didCommit(navigation: native, url: root)
        XCTAssertTrue(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.invalidate()
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
    }

    func testFullFrameRequestAndCurrentDocumentMustBeWorkspaceRoot() {
        var document = NativeApprovalDocument()
        let native = NSObject()
        document.begin(navigation: native, port: port)
        document.didCommit(navigation: native, url: root)
        let request = URLRequest(url: root)
        for url in [proxy, URL(string: "http://127.0.0.1:24261/")!, URL(string: "https://127.0.0.1:24260/")!,
                    URL(string: "http://localhost:24260/")!, URL(string: "http://u@127.0.0.1:24260/")!,
                    URL(string: "http://127.0.0.1:24260/%2F")!, URL(string: "http://127.0.0.1:24260/?t=ordinary-token")!] {
            XCTAssertFalse(document.accepts(frameRequest: URLRequest(url: url), documentURL: root, localPort: port), url.absoluteString)
            XCTAssertFalse(document.accepts(frameRequest: request, documentURL: url, localPort: port), url.absoluteString)
        }
        var child = request
        child.mainDocumentURL = proxy
        XCTAssertFalse(document.accepts(frameRequest: child, documentURL: root, localPort: port))
        child.mainDocumentURL = root
        XCTAssertTrue(document.accepts(frameRequest: child, documentURL: root, localPort: port))
        var post = request
        post.httpMethod = "POST"
        XCTAssertFalse(document.accepts(frameRequest: post, documentURL: root, localPort: port))
        var body = request
        body.httpBody = Data("unexpected".utf8)
        XCTAssertFalse(document.accepts(frameRequest: body, documentURL: root, localPort: port))
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: nil, localPort: port))
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port + 1))
    }

    func testMainFrameNavigationRejectsProxyHTMLAndUnrecognizedBootstrap() {
        let token = "native-token"
        XCTAssertTrue(NativeApprovalDocument.allowsNavigation(URLRequest(url: root), port: port, token: token))
        XCTAssertTrue(NativeApprovalDocument.allowsNavigation(URLRequest(url: URL(string: "http://127.0.0.1:24260/?t=\(token)")!), port: port, token: token))
        for path in ["/api/hosts/fake/document", "/index.html", "/?t=ordinary-token", "/?t=native-token&t=native-token", "/?t=native-token&x=1", "/%2F"] {
            XCTAssertFalse(NativeApprovalDocument.allowsNavigation(URLRequest(url: URL(string: "http://127.0.0.1:24260" + path)!), port: port, token: token), path)
        }
        var post = URLRequest(url: root)
        post.httpMethod = "POST"
        XCTAssertFalse(NativeApprovalDocument.allowsNavigation(post, port: port, token: token))
    }

    func testSupersededFailureCannotRevokeNewNativeLoadOrReconnect() {
        var document = NativeApprovalDocument()
        let old = NSObject(), new = NSObject()
        let request = URLRequest(url: root)
        document.begin(navigation: old, port: port)
        document.begin(navigation: new, port: port)
        XCTAssertFalse(document.didFail(navigation: old))
        document.didStart(navigation: new)
        document.didCommit(navigation: new, url: root)
        XCTAssertTrue(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        XCTAssertTrue(document.didFail(navigation: new))
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.begin(navigation: nil, port: port)
        document.didCommit(navigation: nil, url: root)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        document.begin(navigation: new, port: port + 1)
        document.didCommit(navigation: new, url: URL(string: "http://127.0.0.1:24261/")!)
        XCTAssertFalse(document.accepts(frameRequest: request, documentURL: root, localPort: port))
        XCTAssertTrue(document.accepts(frameRequest: URLRequest(url: URL(string: "http://127.0.0.1:24261/")!), documentURL: URL(string: "http://127.0.0.1:24261/")!, localPort: port + 1))
    }
}
