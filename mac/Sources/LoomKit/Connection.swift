import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// GET /api/health through the gateway tunnel's local port.
public enum Health {
    public struct Info: Decodable, Sendable, Equatable {
        public var version: String?
        /// api.md v1.10: features the daemon has; switch on these, not on versions.
        public var capabilities: [String]?
        public var rg: Bool?
        public var vscode: Bool?

        public init(version: String? = nil, capabilities: [String]? = nil, rg: Bool? = nil, vscode: Bool? = nil) {
            self.version = version
            self.capabilities = capabilities
            self.rg = rg
            self.vscode = vscode
        }

        public func has(_ capability: String) -> Bool { capabilities?.contains(capability) ?? false }
    }

    /// A URL session that never goes through a proxy (the tunnel is on
    /// loopback), never follows redirects (which would leak the Bearer token
    /// or allow SSRF), and keeps no cookies or cache.
    public static let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.httpShouldSetCookies = false
        config.httpCookieStorage = nil
        config.urlCache = nil
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        return URLSession(configuration: config, delegate: HealthRedirectGuard(), delegateQueue: nil)
    }()

    /// Why one health request did not succeed, in words for a failure message.
    public struct Failure: Error, Equatable, Sendable {
        public var reason: String
        public init(reason: String) { self.reason = reason }
    }

    /// What `waitDetailed` found.
    public struct Wait: Sendable {
        public var info: Info?
        /// Probes made.
        public var attempts: Int
        /// Why the last failed probe failed; nil when none did.
        public var lastFailure: String?
    }

    /// One health request; returns the reply and its round trip in
    /// milliseconds, or nil when it failed or took longer than `timeout`.
    /// Only ever called on our own tunnel's port, after the port was checked
    /// free, so the token never goes to an unknown listener.
    public static func probe(port: Int, token: String, timeout: TimeInterval = 3) async -> (info: Info, ms: Int)? {
        try? await probeResult(port: port, token: token, timeout: timeout).get()
    }

    /// `probe`, with the reason when it fails: a refused token, a reset, a
    /// stall each look the same as nil otherwise.
    public static func probeResult(port: Int, token: String, timeout: TimeInterval = 3) async -> Result<(info: Info, ms: Int), Failure> {
        guard let url = URL(string: "http://127.0.0.1:\(port)/api/health") else { return .failure(Failure(reason: "本地端口不合法")) }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        let start = DispatchTime.now().uptimeNanoseconds
        // A hard deadline: timeoutInterval is an idle timeout, and a stalled
        // reply must count as a failed probe after `timeout` seconds.
        let timeoutReason = "\(Int(timeout.rounded(.up))) 秒内没有回应"
        let outcome = await fetchLoopback(request: request, timeout: timeout, timeoutFailure: Failure(reason: timeoutReason)) { error in
            Failure(reason: describe(error))
        }
        let body: Data, response: URLResponse
        switch outcome {
        case .success(let reply): (body, response) = reply
        case .failure(let failure): return .failure(failure)
        }
        guard let http = response as? HTTPURLResponse else { return .failure(Failure(reason: "回复不是 HTTP")) }
        guard http.statusCode == 200 else {
            return .failure(Failure(reason: http.statusCode == 401 ? "HTTP 401（Argo 拒绝了访问口令）" : "HTTP \(http.statusCode)"))
        }
        let ms = Int((DispatchTime.now().uptimeNanoseconds - start) / 1_000_000)
        return .success(((try? JSONDecoder().decode(Info.self, from: body)) ?? Info(), ms))
    }

    /// Runs one loopback GET with a cancellable hard deadline so completed
    /// probes cancel their timeout work item immediately and Swift Task
    /// cancellation aborts the underlying URLSessionDataTask at once.
    static func fetchLoopback<Failure: Error & Sendable>(
        request: URLRequest,
        timeout: TimeInterval,
        timeoutFailure: Failure,
        mapError: @escaping @Sendable (Error?) -> Failure
    ) async -> Result<(Data, URLResponse), Failure> {
        let once = Once<Result<(Data, URLResponse), Failure>>()
        let cancelBox = LoopbackCancelBox()
        return await withTaskCancellationHandler {
            await withCheckedContinuation { continuation in
                let timeoutWork = DispatchWorkItem {
                    once.resume(continuation, .failure(timeoutFailure))
                    cancelBox.cancelTask()
                }
                let task = session.dataTask(with: request) { data, response, error in
                    timeoutWork.cancel()
                    if let data, let response {
                        once.resume(continuation, .success((data, response)))
                    } else if (error as? URLError)?.code == .timedOut || (error as NSError?)?.code == NSURLErrorTimedOut {
                        once.resume(continuation, .failure(timeoutFailure))
                    } else {
                        once.resume(continuation, .failure(mapError(error)))
                    }
                }
                cancelBox.install(task: task, timeout: timeoutWork)
                DispatchQueue.global().asyncAfter(deadline: .now() + timeout, execute: timeoutWork)
                task.resume()
            }
        } onCancel: {
            cancelBox.cancelAll()
        }
    }

    private static func describe(_ error: Error?) -> String {
        guard let error else { return "没有收到回复" }
        let ns = error as NSError
        return "\(error.localizedDescription)（\(ns.domain) \(ns.code)）"
    }

    /// Polls until health answers 200 or the deadline passes.
    public static func wait(port: Int, token: String, timeout: TimeInterval = 20) async -> Info? {
        await waitDetailed(port: port, token: token, timeout: timeout).info
    }

    /// `wait`, keeping how many probes were made and why the last one failed.
    /// `onAttempt` hears each probe's number before it runs (FT63-02).
    public static func waitDetailed(port: Int, token: String, timeout: TimeInterval = 20,
                                    onAttempt: (@Sendable (Int) -> Void)? = nil) async -> Wait {
        let deadline = Date().addingTimeInterval(timeout)
        let delaysMs: [UInt64] = [25, 50, 100, 200, 300]
        var result = Wait(info: nil, attempts: 0, lastFailure: nil)
        while Date() < deadline, !Task.isCancelled {
            result.attempts += 1
            onAttempt?(result.attempts)
            switch await probeResult(port: port, token: token, timeout: min(3, max(0.5, deadline.timeIntervalSinceNow))) {
            case .success(let r):
                result.info = r.info
                return result
            case .failure(let failure):
                result.lastFailure = failure.reason
            }
            guard Date() < deadline, !Task.isCancelled else { break }
            let delayMs = delaysMs[min(result.attempts - 1, delaysMs.count - 1)]
            try? await Task.sleep(nanoseconds: delayMs * 1_000_000)
        }
        return result
    }
}

/// Refuses all HTTP redirects on `Health.session` so loopback Bearer tokens
/// are never forwarded to another port/host and remote peers cannot trigger SSRF.
private final class HealthRedirectGuard: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

/// Resumes a continuation at most once, from whichever side comes first.
final class Once<T>: @unchecked Sendable {
    private let lock = NSLock()
    private var done = false

    func resume(_ c: CheckedContinuation<T, Never>, _ value: T) {
        lock.lock()
        let first = !done
        done = true
        lock.unlock()
        if first { c.resume(returning: value) }
    }
}

/// Thread-safe handle letting task cancellation or deadline expiry cancel an
/// in-flight loopback URLSessionDataTask and its timeout work item.
final class LoopbackCancelBox: @unchecked Sendable {
    private let lock = NSLock()
    private var cancelled = false
    private var task: URLSessionDataTask?
    private var timeout: DispatchWorkItem?

    func install(task: URLSessionDataTask, timeout: DispatchWorkItem) {
        lock.lock()
        let alreadyCancelled = cancelled
        if !alreadyCancelled {
            self.task = task
            self.timeout = timeout
        }
        lock.unlock()
        if alreadyCancelled {
            timeout.cancel()
            task.cancel()
        }
    }

    func cancelTask() {
        lock.lock()
        let t = task
        task = nil
        timeout = nil
        lock.unlock()
        t?.cancel()
    }

    func cancelAll() {
        lock.lock()
        cancelled = true
        let t = task
        let w = timeout
        task = nil
        timeout = nil
        lock.unlock()
        w?.cancel()
        t?.cancel()
    }
}

/// What the page is told about the link (api.md v1.10, kept by v1.14).
public enum LinkState: String, Sendable {
    /// The gateway's control stream is up (its hello arrived).
    case live
    /// The control stream dropped or missed its heartbeat: terminals show
    /// 「状态未知」, never 「已退出」.
    case unknown
}

/// The link state from the gateway tunnel's events. Rebuilding is the
/// tunnel's job (heartbeat, wake, network change, window-to-front probe);
/// this only decides what the page is told.
public struct LinkMonitor: Sendable {
    public private(set) var state: LinkState = .unknown

    public init() {}

    /// The control stream said hello; returns whether the state changed.
    public mutating func controlUp() -> Bool { set(.live) }

    /// The control stream dropped (or a probe found it dead).
    public mutating func controlDown() -> Bool { set(.unknown) }

    private mutating func set(_ s: LinkState) -> Bool {
        defer { state = s }
        return state != s
    }
}

/// Messages the Mac shell pushes to the page. The page listens with
/// `window.addEventListener("loom:native", e => e.detail)`; the latest values
/// also stay in `window.loomNative` for code that starts later:
/// `links[hostID]` (connection, attempt, max, exhausted, message, rtt) per saved
/// host, `browserCookies[hostID]` (the third-party cookie policy of that host's
/// browser store) and `hosts` (the saved hosts with their states). One window shows every
/// host, so connection and rtt messages name the host they are about.
public enum NativeBridge {
    /// One host's link state plus the bounded-recovery detail the page uses for
    /// "waiting / retry n of 3 / stopped + manual reconnect".
    public static func connection(_ state: LinkState, hostID: UUID, attempt: Int? = nil, max: Int = 3,
                                  exhausted: Bool = false, message: String? = nil) -> String {
        var fields: [String: Any] = [
            "type": "connection",
            "hostID": hostID.uuidString.lowercased(),
            "state": state.rawValue,
            "max": Swift.max(1, max),
            "exhausted": exhausted,
        ]
        if let attempt { fields["attempt"] = Swift.max(0, attempt) }
        if let message, !message.isEmpty { fields["message"] = message }
        return script(object(fields))
    }

    /// MAC-04: the status the shell used to put on its full-window overlay,
    /// for a page it keeps on screen during a reconnect. The page shows it in
    /// its title-bar strip with 「重新连接」 when `retry`; `nil` clears it.
    public static func shellStatus(_ text: String?, busy: Bool = false, retry: Bool = false, hostID: UUID? = nil) -> String {
        var fields: [String: Any] = ["type": "shellStatus", "busy": busy, "retry": retry]
        fields["text"] = text ?? NSNull()
        if let hostID { fields["hostID"] = hostID.uuidString.lowercased() }
        guard let data = try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]) else {
            return script(#"{"type":"shellStatus","text":null}"#)
        }
        return script(String(decoding: data, as: UTF8.self))
    }

    public static func rtt(_ ms: Int, hostID: UUID) -> String {
        script(object(["type": "rtt", "hostID": hostID.uuidString.lowercased(), "ms": Swift.max(0, ms)]))
    }

    /// Every saved host in the user's saved order with its state, so the page can
    /// list them all and offer the one action that helps each.
    public static func hosts(_ rows: [NativeHostRow]) -> String {
        script(object(["type": "hosts", "hosts": rows.map(\.json)]))
    }

    /// Tell the page that a dev machine loopback navigation was refused. The
    /// page shows a non-modal notice and merges repeats of the same host+URL
    /// (N2); the host and URL are carried so it can do that grouping.
    public static func loopbackRefusal(_ message: String, hostID: UUID, url: String) -> String {
        script(object(["type": "loopbackRefusal", "message": message,
                       "hostID": hostID.uuidString.lowercased(), "url": url]))
    }

    /// Ask the page to show a host (its last workspace, or `ws`).
    public static func focusHost(_ hostID: UUID, ws: String? = nil) -> String {
        var fields: [String: Any] = ["type": "focusHost", "hostID": hostID.uuidString.lowercased()]
        if let ws, !ws.isEmpty { fields["ws"] = ws }
        return script(object(fields))
    }

    /// Ask the page to open a settings category (for example the dev machines).
    public static func openSettings(_ section: String) -> String {
        script(object(["type": "openSettings", "section": section]))
    }

    /// The hosts and links as JSON expressions for the document-start script, so a
    /// page that loads later starts with what the shell already knows.
    public static func hostsJSON(_ rows: [NativeHostRow]) -> String {
        HostLayoutSanitizer.javascriptJSON(object(rows.map(\.json)))
    }

    public static func linksJSON(_ links: [NativeLinkSnapshot]) -> String {
        var map: [String: Any] = [:]
        for link in links { map[link.hostID.uuidString.lowercased()] = link.json }
        return HostLayoutSanitizer.javascriptJSON(object(map))
    }

    private static func object(_ value: Any) -> String {
        guard JSONSerialization.isValidJSONObject(value),
              let data = try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]) else { return "null" }
        return String(decoding: data, as: UTF8.self)
    }

    /// Persistent status-bar warning that the dev machine's loomd is not the
    /// one this app carries (S-3/K-10). `nil` clears it. `short` is the bar
    /// text, `title` the full direction/action sentence, `downgrade` enables
    /// the page's 「降级…」 entry (K-3). `text` keeps the old A2 page readable.
    /// One window shows every host, so the warning names the host it is about
    /// and the page keeps one per host (`links[hostID].mismatch`).
    public static func loomdMismatch(_ notice: LoomdMismatchNotice?, hostID: UUID) -> String {
        var fields: [String: Any] = [
            "type": "loomdMismatch", "hostID": hostID.uuidString.lowercased(),
            "text": NSNull(), "short": NSNull(), "title": NSNull(), "downgrade": false, "replace": false,
        ]
        if let notice {
            fields["text"] = notice.short; fields["short"] = notice.short
            fields["title"] = notice.title; fields["downgrade"] = notice.isDowngrade; fields["replace"] = notice.isReplace
        }
        return script(object(fields))
    }

    /// FT45-03: the 「等 Agent 都空闲时提醒我」 reminder fired; the page shows
    /// `message` once as a toast.
    public static func appUpdateIdle(_ message: String) -> String {
        let fields: [String: Any] = ["type": "appUpdateIdle", "message": message]
        guard let data = try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]) else {
            return script(#"{"type":"appUpdateIdle","message":""}"#)
        }
        return script(object(fields))
    }

    /// Whether this window is the key window. The page treats it like
    /// `document.hasFocus()` for geometry ownership: inside a WKWebView a
    /// native browser pane can hold the first responder, which makes the
    /// page's `document.hasFocus()` false although this window is the one the
    /// user is working in. A background window reports false, so it still
    /// cannot resize a terminal another view owns.
    /// FT16-03: whether macOS lets Argo post notifications. The page shows
    /// 「macOS 未允许 Argo 发通知」 in 设置 › 通知 while it is `denied`.
    public static func notifyAuth(_ permission: NotificationPermission) -> String {
        script("{\"type\":\"notifyAuth\",\"state\":\"\(permission.rawValue)\"}")
    }

    /// FT16-03 ③: the first needs-you notification dropped because macOS
    /// does not allow notifications; the page says so once.
    public static func notifyDropped() -> String {
        script("{\"type\":\"notifyDropped\"}")
    }

    public static func windowFocus(_ key: Bool) -> String {
        script("{\"type\":\"windowFocus\",\"key\":\(key)}")
    }

    /// Answer to the page's 性能诊断 ping: how big this window and its web view
    /// are according to AppKit, next to the page's own `innerWidth/innerHeight`.
    /// The page also times the round trip, which shows whether this thread keeps
    /// up. Numbers only, built from fixed keys, so the result is valid script.
    /// `browserViews` is every native browser tab's page scale and size (omitted
    /// when there are none), so a page drawn larger than in Safari is a number.
    public static func perfSnapshot(id: Int, window: CGSize, content: CGSize, webView: CGSize,
                                    scale: Double, screen: CGSize?, key: Bool, occluded: Bool,
                                    browserViews: [BrowserViewMetrics] = [],
                                    diagnostics: [String] = []) -> String {
        func size(_ s: CGSize) -> [String: Int] { ["w": Int(s.width.rounded()), "h": Int(s.height.rounded())] }
        var fields: [String: Any] = [
            "type": "perfSnapshot", "id": id,
            "window": size(window), "content": size(content), "webView": size(webView),
            "scale": scale, "key": key, "occluded": occluded,
        ]
        if let screen { fields["screen"] = size(screen) }
        if !browserViews.isEmpty { fields["browserViews"] = browserViews.prefix(16).map(\.json) }
        if !diagnostics.isEmpty { fields["diagnostics"] = diagnostics.prefix(ShellDiagnostics.maxNotes).map { String($0.prefix(300)) } }
        let data = (try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys])) ?? Data("{}".utf8)
        return script(String(decoding: data, as: UTF8.self))
    }

    /// The page hangs the shell recorded and the page has not uploaded yet (freeze_s). The page posts
    /// each to `POST /api/diag/perf` and answers with `{type:"hangReportsAck", ids}` through the bridge.
    public static func hangReports(_ records: [PageHangStore.Record]) -> String {
        script("{\"type\":\"hangReports\",\"reports\":\(HostLayoutSanitizer.javascriptJSON(PageHangStore.reportsJSON(records)))}")
    }

    /// The ordered host-resource rows of every connected dev machine
    /// (api.md v1.26 item 6), plus the Mac shell's own read-only sample.
    /// `local` is always present in the message: null means the local reader
    /// failed, so the page can show "未知" instead of a fabricated zero.
    public static func hostResources(_ entries: [HostResourceEntry],
                                     local: LocalResourceSnapshot? = nil) -> String {
        let hostsData = (try? JSONEncoder().encode(entries)) ?? Data("[]".utf8)
        let hosts = String(decoding: hostsData, as: UTF8.self)
        let localJSON = local.flatMap { try? JSONEncoder().encode($0) }
            .map { String(decoding: $0, as: UTF8.self) } ?? "null"
        return script("{\"type\":\"hostResources\",\"hosts\":\(hosts),\"local\":\(localJSON)}")
    }

    /// 「演示中」 on or off (FT124-02), for the status bar and the palette.
    public static func presentation(on: Bool) -> String {
        script("{\"type\":\"presentation\",\"on\":\(on)}")
    }

    /// Another host's machine metrics for the page's monitor (U164): the
    /// JSON object that host's loomd answered, or null with a reason. `host`
    /// is the id the page asked for, so the page can match the answer.
    public static func hostMetrics(host: String, what: String = "metrics", requestID: String = "", json: Data?, error: String? = nil) -> String {
        let object = json.flatMap(HostMetrics.objectJSON)
        let metrics = object.map { String(decoding: $0, as: UTF8.self) } ?? "null"
        let fields: [String: Any] = ["host": host, "what": what, "requestID": requestID, "error": object == nil ? (error ?? "这台主机没有返回机器数据") : NSNull()]
        let head = (try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys])) ?? Data("{}".utf8)
        // Splice the loomd object in as "metrics" after the fixed keys.
        let prefix = String(decoding: head.dropLast(), as: UTF8.self)
        return script(HostLayoutSanitizer.javascriptJSON("\(prefix),\"type\":\"hostMetrics\",\"metrics\":\(metrics)}"))
    }

    /// A `loom:native` event can be meant for a listener the page registers
    /// during boot (`initHosts`), which runs after `didFinish` and only then
    /// sets `document.documentElement.dataset.ready`. This prefix holds the
    /// event until that marker appears; a page that is already booted runs it
    /// at once. Kept as one string so the Chromium e2e can run the exact script.
    public static let pageBootWait = """
    if (document.documentElement.dataset.ready !== '1') {
        await new Promise((resolve) => {
            const check = () => {
                if (document.documentElement.dataset.ready !== '1') return;
                observer.disconnect();
                resolve();
            };
            const observer = new MutationObserver(check);
            observer.observe(document.documentElement, { attributes: true, attributeFilter: ['data-ready'] });
            check();
        });
    }
    """

    /// Runs a `loom:native` event script (for example `focusHost(...)`) after
    /// the page boot, not merely after its document loaded.
    public static func afterBoot(_ event: String) -> String { pageBootWait + event }

    /// `message` is JSON built above from fixed keys and encoded values, so it is
    /// a valid JavaScript expression.
    static func script(_ message: String) -> String {
        """
        (function(m){var n=window.loomNative=window.loomNative||{};\
        if(m.type==="connection"){var l=n.links=n.links||{};var c=l[m.hostID]=l[m.hostID]||{};\
        c.connection=m.state;c.attempt=m.attempt;c.max=m.max;c.exhausted=m.exhausted;c.message=m.message;}\
        if(m.type==="rtt"){var k=n.links=n.links||{};var r=k[m.hostID]=k[m.hostID]||{};r.rtt=m.ms;}\
        if(m.type==="loomdMismatch"){var q=n.links=n.links||{};var d=q[m.hostID]=q[m.hostID]||{};\
        d.mismatch=m.short;d.mismatchTitle=m.title;d.mismatchDowngrade=!!m.downgrade;d.mismatchReplace=!!m.replace;}\
        if(m.type==="hosts")n.hosts=m.hosts;\
        if(m.type==="hostResources"){n.hostResources=m.hosts;n.localResources=m.local;}\
        if(m.type==="browserCookies"){var b=n.browserCookies=n.browserCookies||{};b[m.hostID]={allowThirdParty:m.allowThirdParty,status:m.status};}\
        if(m.type==="presentation")n.presentation=!!m.on;\
        if(m.type==="browserDownloads")n.browserDownloads={askLocation:m.askLocation};\
        if(m.type==="browserSleep")n.browserSleep={enabled:m.enabled};\
        if(m.type==="browserLockAccess")n.browserLockAccess={allowWhenLocked:m.allowWhenLocked};\
        if(m.type==="keepAwake")n.keepAwake={mode:m.mode,active:m.active,reason:m.reason};\
        if(m.type==="performanceMode")n.performanceMode={mode:m.mode};\
        window.dispatchEvent(new CustomEvent("loom:native",{detail:m}));})(\(HostLayoutSanitizer.javascriptJSON(message)));
        """
    }
}
