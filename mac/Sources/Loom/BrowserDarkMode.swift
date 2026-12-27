import Foundation
import LoomKit
import Network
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

    private let settings: BrowserDarkModeSettings
    private(set) var configuration: BrowserDarkModeConfiguration
    private var cachedConfig: BrowserDarkModeConfiguration?
    private var cachedConfigScript: WKUserScript?

    private var remoteHost = false
    private var viaDevMachine = false
    private var socksPort: Int? = 0
    private var fetchSession: URLSession?
    private var currentMode: PerformanceMode
    private var fetchCache: BrowserDarkFetchCache<[String: Any]>
    private var fetchBurstGuard = BrowserDarkFetchBurstGuard()
    private var networkGeneration: UInt64 = 0
    private var isShutdown = false

    init(settings: BrowserDarkModeSettings = BrowserDarkModeSettings()) {
        self.settings = settings
        configuration = settings.configuration
        currentMode = PerformanceModeCenter.shared.mode
        fetchCache = BrowserDarkFetchCache<[String: Any]>(mode: PerformanceModeCenter.shared.mode)
    }

    func applyPerformanceMode(_ mode: PerformanceMode) {
        currentMode = mode
        fetchCache.apply(mode: mode, now: DispatchTime.now().uptimeNanoseconds)
    }

    func clearFetchCache() {
        fetchCache = BrowserDarkFetchCache(mode: currentMode)
        fetchBurstGuard.pruneExpired(now: DispatchTime.now().uptimeNanoseconds)
    }

    func install(into configuration: WKWebViewConfiguration) {
        configuration.userContentController.addScriptMessageHandler(
            BrowserDarkFetchRelay(controller: self),
            contentWorld: Self.world,
            name: Self.fetchHandlerName
        )
        replaceScript(in: configuration.userContentController)
    }

    func configureNetwork(socksPort: Int?, remote: Bool, viaDevMachine: Bool) {
        let wasShutdown = isShutdown
        isShutdown = false
        if !wasShutdown, self.socksPort == socksPort, self.remoteHost == remote, self.viaDevMachine == viaDevMachine {
            return
        }
        networkGeneration &+= 1
        self.socksPort = socksPort
        self.remoteHost = remote
        self.viaDevMachine = viaDevMachine
        fetchSession?.invalidateAndCancel()
        fetchSession = nil
        fetchCache.removeAll()
        fetchBurstGuard.removeAll()
    }

    func shutdown() {
        isShutdown = true
        networkGeneration &+= 1
        fetchSession?.invalidateAndCancel()
        fetchSession = nil
        fetchCache.removeAll()
        fetchBurstGuard.removeAll()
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
        if !next.darkens {
            networkGeneration &+= 1
            fetchSession?.invalidateAndCancel()
            fetchSession = nil
            fetchCache = BrowserDarkFetchCache(mode: currentMode)
            fetchBurstGuard.removeAll()
        }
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

    func fetchCrossOriginResource(_ body: Any, pageURL: URL?, isMainFrame: Bool) async -> [String: Any] {
        guard !isShutdown else {
            return ["ok": false, "error": "closed"]
        }
        guard isMainFrame else {
            return ["ok": false, "error": "blocked frame"]
        }
        guard configuration.darkens else {
            return ["ok": false, "error": "dark mode disabled"]
        }
        guard let pageURL, configuration.forces(pageURL) else {
            return ["ok": false, "error": "dark mode disabled"]
        }
        guard let dict = body as? [String: Any],
              let rawURL = dict["url"] as? String else {
            return ["ok": false, "error": "invalid request"]
        }
        let responseType: String
        if let rawType = dict["responseType"] as? String {
            guard rawType == "text" else {
                return ["ok": false, "error": "unsupported responseType"]
            }
            responseType = rawType
        } else {
            responseType = "text"
        }
        guard let socksPort else {
            return ["ok": false, "error": "network setup error"]
        }
        let remote = remoteHost
        let viaDev = viaDevMachine
        guard let url = BrowserDarkFetchPolicy.validatedURL(
            rawURL,
            remote: remote,
            viaDevMachine: viaDev,
            pageURL: pageURL,
            isMainFrame: isMainFrame
        ) else {
            return ["ok": false, "error": "blocked url"]
        }
        let now = DispatchTime.now().uptimeNanoseconds
        guard fetchBurstGuard.allow(pageURL: pageURL, url: url, now: now) else {
            return ["ok": false, "error": "fetch throttled"]
        }
        let cacheKey = BrowserDarkFetchPolicy.cacheKey(url: url, responseType: responseType, pageURL: pageURL)
        if let cached = fetchCache.get(cacheKey, now: now) {
            return cached
        }
        let generation = networkGeneration
        guard let session = activeFetchSession(socksPort: socksPort) else {
            return ["ok": false, "error": "network setup error"]
        }
        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.timeoutInterval = 8
        request.cachePolicy = .reloadIgnoringLocalCacheData
        request.httpShouldHandleCookies = false
        let fetcher = DarkFetchTask(
            remote: remote,
            viaDevMachine: viaDev,
            pageURL: pageURL,
            isMainFrame: isMainFrame,
            responseType: responseType
        )
        // Create, bind delegate, and resume synchronously on @MainActor before
        // suspending so configureNetwork()/shutdown() cannot invalidate `session`
        // across an actor hop before task creation.
        let task = fetcher.start(request: request, on: session)
        do {
            let fetched = try await fetcher.wait(for: task)
            let payload = fetched.payload()
            if !isShutdown && generation == networkGeneration {
                storeCache(cacheKey, payload: payload, byteCount: fetched.byteCount, now: DispatchTime.now().uptimeNanoseconds)
            }
            return payload
        } catch {
            return ["ok": false, "error": error.localizedDescription]
        }
    }

    private func storeCache(_ key: String, payload: [String: Any], byteCount: Int, now: UInt64) {
        fetchCache.store(key, value: payload, byteCount: byteCount, now: now)
    }

    private func activeFetchSession(socksPort: Int) -> URLSession? {
        if let fetchSession { return fetchSession }
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        config.httpCookieAcceptPolicy = .never
        config.urlCache = nil
        config.timeoutIntervalForRequest = 8
        config.timeoutIntervalForResource = 12
        if socksPort > 0 {
            guard let rawPort = UInt16(exactly: socksPort),
                  let port = NWEndpoint.Port(rawValue: rawPort) else {
                return nil
            }
            var proxy = ProxyConfiguration(socksv5Proxy: .hostPort(host: "127.0.0.1", port: port))
            proxy.allowFailover = false
            config.proxyConfigurations = [proxy]
            config.connectionProxyDictionary = nil
        } else if socksPort == 0 {
            config.proxyConfigurations = []
            config.connectionProxyDictionary = nil
        } else {
            return nil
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
                applied = (try await view.evaluateJavaScript(setJS, in: nil, contentWorld: Self.world, timeout: 5.0)) as? Bool == true
            } catch {
                return
            }
            guard !applied,
                  self.configuration.darkens,
                  let latestJSON = Self.json(self.configuration.json),
                  let library = Self.librarySource else { return }
            let bootstrap = "if (globalThis.__argoDarkMode) { globalThis.__argoDarkMode.set(\(latestJSON)); } else { globalThis.__argoDarkConfig=\(latestJSON);\n\(library)\n } 0"
            _ = try? await view.evaluateJavaScript(bootstrap, in: nil, contentWorld: Self.world, timeout: 5.0)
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
        guard message.name == BrowserDarkModeController.fetchHandlerName else {
            replyHandler(["ok": false, "error": "invalid request"], nil)
            return
        }
        let body = message.body
        let frameInfo = message.frameInfo
        let isMainFrame = frameInfo.isMainFrame
        let origin = frameInfo.securityOrigin
        let pageURL = BrowserDarkFetchPolicy.resolvePageURL(
            frameURL: frameInfo.request.url,
            originScheme: origin.protocol,
            originHost: origin.host,
            originPort: origin.port,
            webViewURL: message.webView?.url
        )
        Task { @MainActor [weak controller] in
            guard let controller else {
                replyHandler(["ok": false, "error": "closed"], nil)
                return
            }
            let result = await controller.fetchCrossOriginResource(
                body,
                pageURL: pageURL,
                isMainFrame: isMainFrame
            )
            replyHandler(result, nil)
        }
    }
}

private struct DarkFetchResult: Sendable {
    let statusCode: Int
    let contentType: String
    let text: String
    let byteCount: Int

    func payload() -> [String: Any] {
        [
            "ok": true,
            "status": statusCode,
            "contentType": contentType,
            "text": text,
        ]
    }
}

private struct DarkFetchError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

/// Executes one bounded, cookie-less cross-origin resource fetch with all
/// delegate callbacks and payload encoding off the main actor, validating every
/// redirect and aborting immediately if status, content-type, or size exceeds
/// `BrowserDarkFetchPolicy`.
private final class DarkFetchTask: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let remote: Bool
    private let viaDevMachine: Bool
    private let pageURL: URL
    private let isMainFrame: Bool
    private let responseType: String
    private let lock = NSLock()
    private var redirects = 0
    private var statusCode = 0
    private var contentType: String?
    private var data = Data()
    private var failure: Error?
    private var cancelled = false
    private var completedResult: Result<DarkFetchResult, Error>?
    private var continuation: CheckedContinuation<DarkFetchResult, Error>?

    init(remote: Bool, viaDevMachine: Bool, pageURL: URL, isMainFrame: Bool, responseType: String) {
        self.remote = remote
        self.viaDevMachine = viaDevMachine
        self.pageURL = pageURL
        self.isMainFrame = isMainFrame
        self.responseType = responseType
    }

    /// Creates, attaches delegate to, and resumes the task synchronously on
    /// the caller's executor so session invalidation cannot interleave before
    /// task creation.
    func start(request: URLRequest, on session: URLSession) -> URLSessionDataTask {
        let task = session.dataTask(with: request)
        task.delegate = self
        task.resume()
        return task
    }

    func wait(for task: URLSessionDataTask) async throws -> DarkFetchResult {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { cont in
                lock.lock()
                if let done = completedResult {
                    lock.unlock()
                    cont.resume(with: done)
                    return
                }
                if cancelled {
                    lock.unlock()
                    cont.resume(throwing: CancellationError())
                    return
                }
                continuation = cont
                lock.unlock()
            }
        } onCancel: {
            lock.lock()
            cancelled = true
            let cont = continuation
            continuation = nil
            if completedResult == nil {
                completedResult = .failure(CancellationError())
            }
            lock.unlock()
            task.cancel()
            cont?.resume(throwing: CancellationError())
        }
    }

    private func recordFailure(_ message: String) {
        lock.lock()
        if failure == nil {
            failure = DarkFetchError(message: message)
        }
        lock.unlock()
    }

    private func finish(_ result: Result<DarkFetchResult, Error>) {
        lock.lock()
        guard completedResult == nil else {
            lock.unlock()
            return
        }
        completedResult = result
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
              BrowserDarkFetchPolicy.validatedURL(
                  target,
                  remote: remote,
                  viaDevMachine: viaDevMachine,
                  pageURL: pageURL,
                  isMainFrame: isMainFrame
              ) != nil else {
            recordFailure("blocked redirect")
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
        lock.lock()
        let hasFailure = failure != nil
        lock.unlock()
        if hasFailure {
            completionHandler(.cancel)
            return
        }
        guard let http = response as? HTTPURLResponse else {
            recordFailure("non-http response")
            completionHandler(.cancel)
            return
        }
        guard (200...299).contains(http.statusCode) else {
            recordFailure("http \(http.statusCode)")
            completionHandler(.cancel)
            return
        }
        let ct = http.value(forHTTPHeaderField: "Content-Type")
        guard BrowserDarkFetchPolicy.isAllowedContentType(ct, responseType: responseType) else {
            recordFailure("unsupported content-type")
            completionHandler(.cancel)
            return
        }
        if http.expectedContentLength > Int64(BrowserDarkFetchPolicy.maxResponseBytes) {
            recordFailure("response too large")
            completionHandler(.cancel)
            return
        }
        lock.lock()
        if failure != nil {
            lock.unlock()
            completionHandler(.cancel)
            return
        }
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
        if failure != nil {
            lock.unlock()
            dataTask.cancel()
            return
        }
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
        data = Data()
        lock.unlock()
        if let explicit {
            finish(.failure(explicit))
        } else if let error {
            finish(.failure(error))
        } else if (200...299).contains(status) {
            let mime = BrowserDarkFetchPolicy.normalizedMimeType(ct)
            guard responseType == "text",
                  BrowserDarkFetchPolicy.isAllowedContentType(ct, responseType: responseType), !mime.isEmpty else {
                finish(.failure(DarkFetchError(message: "unsupported content-type")))
                return
            }
            let text = String(data: bytes, encoding: .utf8) ?? String(decoding: bytes, as: UTF8.self)
            finish(.success(DarkFetchResult(
                statusCode: status,
                contentType: mime,
                text: text,
                byteCount: text.utf8.count
            )))
        } else {
            finish(.failure(DarkFetchError(message: "http \(status)")))
        }
    }
}
