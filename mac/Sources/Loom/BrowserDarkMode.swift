import CFNetwork
import Foundation
import LoomKit
import WebKit

/// Owns Dark Reader for one host's browser views. Agent automation remains in
/// `loom-agent`; this separate world exposes no automation bridge and only
/// changes the page's rendered theme (plus a cookie-less cross-origin CSS/image
/// fetch relay so Dark Reader can darken CDN stylesheets blocked by CORS).
@MainActor
final class BrowserDarkModeController {
    static let world = WKContentWorld.world(name: "loom-dark-mode")
    static let fetchHandlerName = "argoDarkFetch"
    private static let marker = "// Argo browser dark mode: managed WKUserScript\n"

    // Shared immutable 379 KB Dark Reader library, loaded lazily only when dark mode is enabled.
    private static let librarySource: String? = {
        guard let darkReader = BrowserResources.darkReader,
              let detector = BrowserResources.darkDetector,
              let glue = BrowserResources.darkMode else { return nil }
        return marker + darkReader + "\n;\n" + detector + "\n;\n" + glue
    }()
    private static let libraryScript: WKUserScript? = {
        guard let source = librarySource else { return nil }
        return WKUserScript(source: source, injectionTime: .atDocumentStart, forMainFrameOnly: true, in: world)
    }()

    private struct CacheEntry {
        let payload: [String: Any]
        let expiresAt: UInt64
    }

    private let settings: BrowserDarkModeSettings
    private(set) var configuration: BrowserDarkModeConfiguration
    private var cachedConfig: BrowserDarkModeConfiguration?
    private var cachedConfigScript: WKUserScript?

    private var remoteHost = false
    private var viaDevMachine = false
    private var socksPort: Int? = 0
    private var fetchSession: URLSession?
    private var fetchCache: [String: CacheEntry] = [:]
    private static let cacheTTL: UInt64 = 60_000_000_000
    private static let maxCacheEntries = 64

    init(settings: BrowserDarkModeSettings = BrowserDarkModeSettings()) {
        self.settings = settings
        configuration = settings.configuration
    }

    func install(into configuration: WKWebViewConfiguration) {
        configuration.userContentController.addScriptMessageHandler(
            BrowserDarkFetchRelay(controller: self),
            contentWorld: Self.world,
            name: Self.fetchHandlerName
        )
        replaceScript(in: configuration.userContentController)
    }

    /// Observation recording rebuilds its controller's scripts when it stops;
    /// put the current dark-mode script back with the other base scripts.
    func reinstallAfterBaseReset(in content: WKUserContentController) {
        replaceScript(in: content)
    }

    func configureNetwork(socksPort: Int?, remote: Bool, viaDevMachine: Bool) {
        if self.socksPort == socksPort, self.remoteHost == remote, self.viaDevMachine == viaDevMachine {
            return
        }
        self.socksPort = socksPort
        self.remoteHost = remote
        self.viaDevMachine = viaDevMachine
        fetchSession?.invalidateAndCancel()
        fetchSession = nil
        fetchCache.removeAll()
    }

    func shutdown() {
        fetchSession?.invalidateAndCancel()
        fetchSession = nil
        fetchCache.removeAll()
    }

    func update(_ next: BrowserDarkModeConfiguration, views: [LoomBrowserView], persist: Bool) {
        // A retry with the same configuration may still need to commit the
        // cache after an earlier page-storage failure (persist=false).
        if persist { settings.configuration = next }
        guard next != configuration else { return }
        // Argo's look flipping under 始终暗色 / 跟随网站 changes nothing a page shows.
        let previous = configuration
        let repaint = !next.rendersAs(configuration)
        configuration = next
        guard repaint else { return }
        var controllers: [WKUserContentController] = []
        for view in views {
            let content = view.configuration.userContentController
            if !controllers.contains(where: { $0 === content }) { controllers.append(content) }
            if next.needsApply(for: view.url, after: previous) {
                apply(to: view)
            }
        }
        for content in controllers { replaceScript(in: content) }
    }

    func fetchCrossOriginResource(_ body: Any) async -> [String: Any] {
        guard configuration.darkens else {
            return ["ok": false, "error": "dark mode disabled"]
        }
        guard let dict = body as? [String: Any],
              let rawURL = dict["url"] as? String else {
            return ["ok": false, "error": "invalid request"]
        }
        let responseType = (dict["responseType"] as? String) == "data-url" ? "data-url" : "text"
        guard let socksPort else {
            return ["ok": false, "error": "network setup error"]
        }
        let remote = remoteHost
        let viaDev = viaDevMachine
        guard let url = BrowserDarkFetchPolicy.validatedURL(rawURL, remote: remote, viaDevMachine: viaDev) else {
            return ["ok": false, "error": "blocked url"]
        }
        let cacheKey = "\(responseType)\u{0}\(url.absoluteString)"
        let now = DispatchTime.now().uptimeNanoseconds
        if let cached = fetchCache[cacheKey], cached.expiresAt > now {
            return cached.payload
        }
        let session = activeFetchSession(socksPort: socksPort)
        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.timeoutInterval = 8
        request.cachePolicy = .reloadIgnoringLocalCacheData
        request.httpShouldHandleCookies = false
        let fetcher = DarkFetchTask(remote: remote, viaDevMachine: viaDev, responseType: responseType)
        do {
            let fetched = try await fetcher.run(request: request, on: session)
            let mime = BrowserDarkFetchPolicy.normalizedMimeType(fetched.contentType)
            let payload: [String: Any]
            if responseType == "data-url" {
                let effectiveMime = mime.isEmpty ? "application/octet-stream" : mime
                payload = [
                    "ok": true,
                    "status": fetched.statusCode,
                    "contentType": effectiveMime,
                    "dataURL": "data:\(effectiveMime);base64,\(fetched.data.base64EncodedString())",
                ]
            } else {
                let text = String(data: fetched.data, encoding: .utf8) ?? String(decoding: fetched.data, as: UTF8.self)
                payload = [
                    "ok": true,
                    "status": fetched.statusCode,
                    "contentType": mime.isEmpty ? "text/css" : mime,
                    "text": text,
                ]
            }
            storeCache(cacheKey, payload: payload, now: DispatchTime.now().uptimeNanoseconds)
            return payload
        } catch {
            return ["ok": false, "error": error.localizedDescription]
        }
    }

    private func storeCache(_ key: String, payload: [String: Any], now: UInt64) {
        fetchCache = fetchCache.filter { $0.value.expiresAt > now }
        if fetchCache.count >= Self.maxCacheEntries, let oldest = fetchCache.min(by: { $0.value.expiresAt < $1.value.expiresAt })?.key {
            fetchCache.removeValue(forKey: oldest)
        }
        fetchCache[key] = CacheEntry(payload: payload, expiresAt: now + Self.cacheTTL)
    }

    private func activeFetchSession(socksPort: Int) -> URLSession {
        if let fetchSession { return fetchSession }
        let config = URLSessionConfiguration.ephemeral
        config.httpShouldSetCookies = false
        config.httpCookieAcceptPolicy = .never
        config.urlCache = nil
        config.timeoutIntervalForRequest = 8
        config.timeoutIntervalForResource = 12
        if socksPort > 0 {
            config.connectionProxyDictionary = [
                kCFNetworkProxiesSOCKSEnable as String: 1,
                kCFNetworkProxiesSOCKSProxy as String: "127.0.0.1",
                kCFNetworkProxiesSOCKSPort as String: socksPort,
            ]
        } else {
            config.connectionProxyDictionary = nil
        }
        let session = URLSession(configuration: config)
        fetchSession = session
        return session
    }

    private func apply(to view: LoomBrowserView) {
        guard let json = Self.json(configuration.json) else { return }
        if !configuration.darkens {
            view.evaluateJavaScript("globalThis.__argoDarkMode?.set(\(json));0", in: nil,
                                    in: Self.world, completionHandler: nil)
            return
        }
        Task { @MainActor [weak self, weak view] in
            guard let self, let view else { return }
            let setJS = "globalThis.__argoDarkMode ? (globalThis.__argoDarkMode?.set(\(json)), true) : false"
            let applied: Bool
            do {
                applied = (try await view.evaluateJavaScript(setJS, in: nil, contentWorld: Self.world)) as? Bool == true
            } catch {
                return
            }
            guard !applied,
                  self.configuration.darkens,
                  let latestJSON = Self.json(self.configuration.json),
                  let library = Self.librarySource else { return }
            let bootstrap = "if (globalThis.__argoDarkMode) { globalThis.__argoDarkMode.set(\(latestJSON)); } else { globalThis.__argoDarkConfig=\(latestJSON);\n\(library)\n } 0"
            _ = try? await view.evaluateJavaScript(bootstrap, in: nil, contentWorld: Self.world)
        }
    }

    private func replaceScript(in content: WKUserContentController) {
        let existing = content.userScripts
        let hadManaged = existing.contains { $0.source.hasPrefix(Self.marker) }
        guard configuration.darkens else {
            guard hadManaged else { return }
            let others = existing.filter { !$0.source.hasPrefix(Self.marker) }
            content.removeAllUserScripts()
            for script in others { content.addUserScript(script) }
            return
        }
        if hadManaged {
            let others = existing.filter { !$0.source.hasPrefix(Self.marker) }
            content.removeAllUserScripts()
            for script in others { content.addUserScript(script) }
        }
        guard let seed = currentConfigScript(), let library = Self.libraryScript else {
            NSLog("Argo: 网页暗色资源不完整，已保持网站原主题")
            return
        }
        content.addUserScript(seed)
        content.addUserScript(library)
    }

    private func currentConfigScript() -> WKUserScript? {
        if cachedConfig == configuration, let cachedConfigScript { return cachedConfigScript }
        guard let json = Self.json(configuration.json) else { return nil }
        let seed = Self.marker + "globalThis.__argoDarkConfig=\(json);\n"
        let script = WKUserScript(source: seed, injectionTime: .atDocumentStart, forMainFrameOnly: true, in: Self.world)
        cachedConfig = configuration
        cachedConfigScript = script
        return script
    }

    private static func json(_ object: [String: Any]) -> String? {
        guard let data = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }
}

private final class BrowserDarkFetchRelay: NSObject, WKScriptMessageHandlerWithReply {
    weak var controller: BrowserDarkModeController?

    init(controller: BrowserDarkModeController) {
        self.controller = controller
    }

    func userContentController(_ userContentController: WKUserContentController,
                               didReceive message: WKScriptMessage,
                               replyHandler: @escaping (Any?, String?) -> Void) {
        let body = message.body
        Task { @MainActor [weak controller] in
            guard let controller else {
                replyHandler(["ok": false, "error": "closed"], nil)
                return
            }
            let result = await controller.fetchCrossOriginResource(body)
            replyHandler(result, nil)
        }
    }
}

private struct DarkFetchResult: Sendable {
    let statusCode: Int
    let contentType: String?
    let data: Data
}

private struct DarkFetchError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

/// Executes one bounded, cookie-less cross-origin resource fetch completely off
/// the main actor, validating every redirect and aborting immediately if status,
/// content-type, or size exceeds `BrowserDarkFetchPolicy`.
private final class DarkFetchTask: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let remote: Bool
    private let viaDevMachine: Bool
    private let responseType: String
    private let lock = NSLock()
    private var redirects = 0
    private var statusCode = 0
    private var contentType: String?
    private var data = Data()
    private var failure: Error?
    private var cancelled = false
    private var continuation: CheckedContinuation<DarkFetchResult, Error>?

    init(remote: Bool, viaDevMachine: Bool, responseType: String) {
        self.remote = remote
        self.viaDevMachine = viaDevMachine
        self.responseType = responseType
    }

    func run(request: URLRequest, on session: URLSession) async throws -> DarkFetchResult {
        let task = session.dataTask(with: request)
        task.delegate = self
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { cont in
                lock.lock()
                if cancelled {
                    lock.unlock()
                    cont.resume(throwing: CancellationError())
                    return
                }
                continuation = cont
                lock.unlock()
                task.resume()
            }
        } onCancel: {
            lock.lock()
            cancelled = true
            let cont = continuation
            continuation = nil
            lock.unlock()
            task.cancel()
            cont?.resume(throwing: CancellationError())
        }
    }

    private func finish(_ result: Result<DarkFetchResult, Error>) {
        lock.lock()
        let cont = continuation
        continuation = nil
        lock.unlock()
        cont?.resume(with: result)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        lock.lock()
        redirects += 1
        let count = redirects
        lock.unlock()
        guard count <= BrowserDarkFetchPolicy.maxRedirects,
              let target = request.url?.absoluteString,
              BrowserDarkFetchPolicy.validatedURL(target, remote: remote, viaDevMachine: viaDevMachine) != nil else {
            lock.lock()
            failure = DarkFetchError(message: "blocked redirect")
            lock.unlock()
            completionHandler(nil)
            return
        }
        var next = request
        next.httpShouldHandleCookies = false
        completionHandler(next)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask,
                    didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        guard let http = response as? HTTPURLResponse else {
            lock.lock(); failure = DarkFetchError(message: "non-http response"); lock.unlock()
            completionHandler(.cancel)
            return
        }
        guard (200...299).contains(http.statusCode) else {
            lock.lock(); failure = DarkFetchError(message: "http \(http.statusCode)"); lock.unlock()
            completionHandler(.cancel)
            return
        }
        let ct = http.value(forHTTPHeaderField: "Content-Type")
        guard BrowserDarkFetchPolicy.isAllowedContentType(ct, responseType: responseType) else {
            lock.lock(); failure = DarkFetchError(message: "unsupported content-type"); lock.unlock()
            completionHandler(.cancel)
            return
        }
        if http.expectedContentLength > Int64(BrowserDarkFetchPolicy.maxResponseBytes) {
            lock.lock(); failure = DarkFetchError(message: "response too large"); lock.unlock()
            completionHandler(.cancel)
            return
        }
        lock.lock()
        statusCode = http.statusCode
        contentType = ct
        if http.expectedContentLength > 0 {
            data.reserveCapacity(min(Int(http.expectedContentLength), BrowserDarkFetchPolicy.maxResponseBytes))
        }
        lock.unlock()
        completionHandler(.allow)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive chunk: Data) {
        lock.lock()
        if data.count + chunk.count > BrowserDarkFetchPolicy.maxResponseBytes {
            failure = DarkFetchError(message: "response too large")
            lock.unlock()
            dataTask.cancel()
            return
        }
        data.append(chunk)
        lock.unlock()
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        lock.lock()
        let explicit = failure
        let status = statusCode
        let ct = contentType
        let bytes = data
        lock.unlock()
        if let explicit {
            finish(.failure(explicit))
        } else if let error {
            finish(.failure(error))
        } else if (200...299).contains(status) {
            finish(.success(DarkFetchResult(statusCode: status, contentType: ct, data: bytes)))
        } else {
            finish(.failure(DarkFetchError(message: "http \(status)")))
        }
    }
}
