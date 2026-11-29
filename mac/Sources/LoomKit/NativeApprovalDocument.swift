import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// Approval authority belongs to a workspace document loaded by the shell.
/// A same-origin proxy document, including one that changes its history URL
/// to `/`, cannot acquire the native load's WKNavigation identity.
public struct NativeApprovalDocument {
    public private(set) var epoch = 0
    private var navigation: AnyObject?
    private var port = 0
    private var committed = false

    public init() {}

    public mutating func begin(navigation: AnyObject?, port: Int) {
        invalidate()
        self.navigation = navigation
        self.port = port
    }

    public mutating func invalidate() {
        epoch += 1
        navigation = nil
        committed = false
    }

    private func matches(_ navigation: AnyObject?) -> Bool {
        guard let navigation, let expected = self.navigation else { return false }
        return navigation === expected
    }

    public mutating func didStart(navigation: AnyObject?) {
        epoch += 1
        committed = false
        if !matches(navigation) { self.navigation = nil }
    }

    public mutating func didCommit(navigation: AnyObject?, url: URL?) {
        epoch += 1
        committed = matches(navigation) && Self.workspaceURL(url, port: port)
        if !committed { self.navigation = nil }
    }

    /// A cancelled, superseded load must not revoke the newer native load.
    @discardableResult
    public mutating func didFail(navigation: AnyObject?) -> Bool {
        guard matches(navigation) else { return false }
        invalidate()
        return true
    }

    public func accepts(frameRequest: URLRequest, documentURL: URL?, localPort: Int) -> Bool {
        committed && port == localPort
            && Self.workspaceRequest(frameRequest, port: port)
            && Self.workspaceURL(documentURL, port: port)
            && (frameRequest.mainDocumentURL == nil || Self.workspaceURL(frameRequest.mainDocumentURL, port: port))
    }

    /// The only main-frame network route is the workspace root and its native
    /// token bootstrap. Proxy HTML and other daemon routes stay out of it.
    public static func allowsNavigation(_ request: URLRequest, port: Int, token: String?) -> Bool {
        guard request.httpMethod == "GET", request.httpBody == nil, request.httpBodyStream == nil,
              let url = request.url, var parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return false }
        if parts.query != nil {
            guard let token, parts.queryItems == [URLQueryItem(name: "t", value: token)] else { return false }
            parts.query = nil
        }
        return workspaceURL(parts.url, port: port)
    }

    private static func workspaceRequest(_ request: URLRequest, port: Int) -> Bool {
        request.httpMethod == "GET" && request.httpBody == nil && request.httpBodyStream == nil
            && workspaceURL(request.url, port: port)
    }

    private static func workspaceURL(_ url: URL?, port: Int) -> Bool {
        guard let url, let parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return false }
        return parts.scheme == "http" && parts.host == "127.0.0.1" && parts.port == port
            && parts.user == nil && parts.password == nil && parts.percentEncodedPath == "/" && parts.query == nil
    }
}
