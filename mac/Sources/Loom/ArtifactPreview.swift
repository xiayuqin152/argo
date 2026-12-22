import AppKit
import Foundation
import ImageIO
import LoomKit
import Quartz
import UniformTypeIdentifiers
import WebKit

/// Only the authenticated Loom page can call this controller (the window's
/// existing main-frame/origin check runs before handle). Remote URLs are built
/// from a strict API path allowlist, with the token in a header, never a URL.
@MainActor
final class ArtifactPreviewController: NSObject, @preconcurrency QLPreviewPanelDataSource, QLPreviewPanelDelegate, NSDraggingSource {
    private weak var page: WKWebView?
    private var previewURL: URL?
    private var temporary: [URL] = []
    private var quickLookGeneration: UInt64 = 0
    private var quickLookTaskKey: UUID?
    private var promises: [ArtifactPromise] = []
    private var mouseEvent: NSEvent?
    private var monitor: Any?
    private var tasks: [UUID: Task<Void, Never>] = [:]
    private var closed = false
    private var previews: [UUID: ArtifactPreviewWindow] = [:]

    init(page: WKWebView) {
        self.page = page
        super.init()
        monitor = NSEvent.addLocalMonitorForEvents(matching: [.leftMouseDown, .leftMouseDragged]) { [weak self] event in
            MainActor.assumeIsolated { if event.window === self?.page?.window { self?.mouseEvent = event } }
            return event
        }
    }

    func handle(_ body: [String: Any], port: Int, token: String) {
        guard !closed, let op = body["op"] as? String else { return }
        let id = body["id"] as? String
        do {
            let source = try ArtifactSource(body: body, port: port, token: token)
            if op == "drag" { try drag(source); return }
            let quickLookGen: UInt64
            if op == "quickLook" {
                if let prior = quickLookTaskKey {
                    tasks.removeValue(forKey: prior)?.cancel()
                    quickLookTaskKey = nil
                }
                quickLookGeneration &+= 1
                quickLookGen = quickLookGeneration
            } else {
                quickLookGen = 0
            }
            let key = UUID()
            if op == "quickLook" {
                quickLookTaskKey = key
            }
            tasks[key] = Task { @MainActor [weak self] in
                guard let self else { return }
                defer {
                    self.tasks[key] = nil
                    if self.quickLookTaskKey == key { self.quickLookTaskKey = nil }
                }
                do {
                    if op == "preview" {
                        guard source.request != nil else { throw ArtifactError("产物预览需要文件路径") }
                        // Fetch once with a header credential. MIME, including a
                        // disguised SVG, determines the isolated display path.
                        let (data, kind) = try await source.content()
                        try Task.checkCancellation()
                        guard !self.closed else { return }
                        let prepared = try await Task.detached(priority: .userInitiated) {
                            try ArtifactPreviewWindow.prepare(data, kind: kind)
                        }.value
                        try Task.checkCancellation()
                        guard !self.closed else { return }
                        let preview = ArtifactPreviewWindow(name: source.name)
                        preview.apply(prepared)
                        let previewID = UUID()
                        preview.onClose = { [weak self] in self?.previews[previewID] = nil }
                        self.previews[previewID] = preview
                        preview.showWindow(nil)
                        preview.window?.makeKeyAndOrderFront(nil)
                    } else {
                        let data = try await source.download()
                        try Task.checkCancellation()
                        guard !self.closed else { return }
                        if op == "copy" {
                            let png = try await Task.detached(priority: .userInitiated) {
                                try Self.encodeClipboardPNG(data)
                            }.value
                            try Task.checkCancellation()
                            guard !self.closed else { return }
                            let item = NSPasteboardItem()
                            guard item.setData(png, forType: .png) else { throw ArtifactError("写入剪贴板失败") }
                            NSPasteboard.general.clearContents()
                            guard NSPasteboard.general.writeObjects([item]) else { throw ArtifactError("写入剪贴板失败") }
                        } else if op == "quickLook" {
                            if self.quickLookGeneration != quickLookGen {
                                self.reply(id, error: nil)
                                return
                            }
                            let name = source.name
                            let (directory, file) = try await Task.detached(priority: .userInitiated) { () throws -> (URL, URL) in
                                let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-artifact-" + UUID().uuidString, isDirectory: true)
                                try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
                                do {
                                    let f = dir.appendingPathComponent(name)
                                    try data.write(to: f, options: .atomic)
                                    return (dir, f)
                                } catch {
                                    try? FileManager.default.removeItem(at: dir)
                                    throw error
                                }
                            }.value
                            if Task.isCancelled || self.closed || self.quickLookGeneration != quickLookGen {
                                Task.detached(priority: .utility) { try? FileManager.default.removeItem(at: directory) }
                                try Task.checkCancellation()
                                if !self.closed { self.reply(id, error: nil) }
                                return
                            }
                            guard let panel = QLPreviewPanel.shared() else {
                                Task.detached(priority: .utility) { try? FileManager.default.removeItem(at: directory) }
                                throw ArtifactError("Quick Look 不可用")
                            }
                            let superseded = self.temporary
                            self.temporary = [directory]
                            self.previewURL = file
                            panel.dataSource = self
                            panel.delegate = self
                            panel.reloadData()
                            panel.makeKeyAndOrderFront(nil)
                            if !superseded.isEmpty {
                                Task.detached(priority: .utility) {
                                    for old in superseded { try? FileManager.default.removeItem(at: old) }
                                }
                            }
                        } else { throw ArtifactError("未知的产物操作") }
                    }
                    self.reply(id, error: nil)
                } catch {
                    if op == "quickLook", !self.closed, self.quickLookGeneration != quickLookGen {
                        self.reply(id, error: nil)
                    } else if !Task.isCancelled {
                        self.reply(id, error: error.localizedDescription)
                    }
                }
            }
        } catch { reply(id, error: error.localizedDescription) }
    }

    private func reply(_ id: String?, error: String?) {
        guard !closed, let page else { return }
        let result: [String: Any] = ["id": id ?? "", "ok": error == nil, "error": error ?? ""]
        guard let json = try? JSONSerialization.data(withJSONObject: result), let text = String(data: json, encoding: .utf8) else { return }
        page.evaluateJavaScript("window.dispatchEvent(new CustomEvent('loom:artifact-result',{detail:\(text)}))", completionHandler: nil)
    }

    private func drag(_ source: ArtifactSource) throws {
        guard let page, let event = mouseEvent, event.window === page.window,
              ProcessInfo.processInfo.systemUptime - event.timestamp < 2 else { throw ArtifactError("请重新拖动产物") }
        let promise = ArtifactPromise(source: source)
        let provider = NSFilePromiseProvider(fileType: UTType(filenameExtension: (source.name as NSString).pathExtension)?.identifier ?? UTType.data.identifier, delegate: promise)
        promise.finished = { [weak self, weak promise] in
            Task { @MainActor in self?.promises.removeAll { $0 === promise } }
        }
        promises.append(promise)
        let item = NSDraggingItem(pasteboardWriter: provider)
        let point = page.convert(event.locationInWindow, from: nil)
        let icon = NSWorkspace.shared.icon(for: UTType(filenameExtension: (source.name as NSString).pathExtension) ?? .data)
        item.setDraggingFrame(NSRect(x: point.x, y: point.y, width: 48, height: 48), contents: icon)
        page.beginDraggingSession(with: [item], event: event, source: self)
    }

    func draggingSession(_ session: NSDraggingSession, sourceOperationMaskFor context: NSDraggingContext) -> NSDragOperation { .copy }
    func draggingSession(_ session: NSDraggingSession, endedAt screenPoint: NSPoint, operation: NSDragOperation) {
        if operation.isEmpty { promises.removeAll { !$0.started } }
    }
    func numberOfPreviewItems(in panel: QLPreviewPanel!) -> Int { previewURL == nil ? 0 : 1 }
    func previewPanel(_ panel: QLPreviewPanel!, previewItemAt index: Int) -> (any QLPreviewItem)! { previewURL as NSURL? }

    func close() {
        closed = true
        let windows = Array(previews.values)
        previews.removeAll()
        for preview in windows { preview.close() }
        if let monitor { NSEvent.removeMonitor(monitor) }
        monitor = nil
        mouseEvent = nil
        quickLookTaskKey = nil
        for task in tasks.values { task.cancel() }
        tasks.removeAll()
        let pendingPromises = promises
        promises.removeAll()
        for promise in pendingPromises { promise.cancel() }
        if QLPreviewPanel.sharedPreviewPanelExists(), let panel = QLPreviewPanel.shared(), panel.dataSource === self {
            panel.orderOut(nil); panel.dataSource = nil; panel.delegate = nil
        }
        let dirs = temporary
        temporary.removeAll()
        previewURL = nil
        if !dirs.isEmpty {
            Task.detached(priority: .utility) {
                for directory in dirs { try? FileManager.default.removeItem(at: directory) }
            }
        }
    }

    nonisolated private static func encodeClipboardPNG(_ data: Data) throws -> Data {
        guard let src = CGImageSourceCreateWithData(data as CFData, [kCGImageSourceShouldCache: false] as CFDictionary),
              CGImageSourceGetCount(src) > 0,
              let props = CGImageSourceCopyPropertiesAtIndex(src, 0, nil) as? [CFString: Any],
              let w = (props[kCGImagePropertyPixelWidth] as? NSNumber)?.intValue,
              let h = (props[kCGImagePropertyPixelHeight] as? NSNumber)?.intValue,
              w > 0, h > 0, Int64(w) * Int64(h) <= 40_000_000 else {
            throw ArtifactError("无法复制这个图片")
        }
        if let uti = CGImageSourceGetType(src) as String?,
           uti == UTType.png.identifier,
           data.starts(with: [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]),
           CGImageSourceCreateImageAtIndex(src, 0, nil) != nil {
            return data
        }
        let thumbOpts: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceShouldCacheImmediately: true,
            kCGImageSourceThumbnailMaxPixelSize: max(w, h),
        ]
        guard let cg = CGImageSourceCreateThumbnailAtIndex(src, 0, thumbOpts as CFDictionary)
                ?? CGImageSourceCreateImageAtIndex(src, 0, nil) else {
            throw ArtifactError("无法复制这个图片")
        }
        let out = NSMutableData()
        guard let dest = CGImageDestinationCreateWithData(out, UTType.png.identifier as CFString, 1, nil) else {
            throw ArtifactError("无法复制这个图片")
        }
        CGImageDestinationAddImage(dest, cg, nil)
        guard CGImageDestinationFinalize(dest) else {
            throw ArtifactError("无法复制这个图片")
        }
        return out as Data
    }
}

private struct ArtifactError: LocalizedError {
    let message: String
    init(_ message: String) { self.message = message }
    var errorDescription: String? { message }
}

struct ArtifactSource: @unchecked Sendable {
    private static let inlinePrefixes: [(prefix: String, mime: String)] = [
        ("data:image/png;base64,", "image/png"),
        ("data:image/jpeg;base64,", "image/jpeg"),
        ("data:image/gif;base64,", "image/gif"),
        ("data:image/webp;base64,", "image/webp"),
    ]
    let name: String
    let request: URLRequest?
    let inlineURI: String?
    let inlinePrefixLen: Int
    let inlineType: String?

    init(body: [String: Any], port: Int, token: String) throws {
        let proposed = (body["name"] as? String) ?? "Argo-image.png"
        let safe = (proposed as NSString).lastPathComponent.unicodeScalars.filter { !CharacterSet.controlCharacters.contains($0) && $0.value != 0x2f && $0.value != 0x5c }
        let cleaned = String(String.UnicodeScalarView(safe)).prefix(180)
        name = cleaned.isEmpty || cleaned == "." || cleaned == ".." ? "Argo-artifact" : String(cleaned)
        if let uri = body["image"] as? String {
            guard uri.utf8.count <= 28 * 1024 * 1024,
                  let matched = Self.inlinePrefixes.first(where: { uri.hasPrefix($0.prefix) }),
                  uri.utf8.count > matched.prefix.utf8.count else { throw ArtifactError("无效的图片") }
            request = nil
            inlineURI = uri
            inlinePrefixLen = matched.prefix.utf8.count
            inlineType = matched.mime
        } else {
            guard let path = body["url"] as? String,
                  let url = ArtifactURLPolicy.validatedURL(for: path, port: port) else { throw ArtifactError("只允许读取 Argo 产物接口") }
            var r = URLRequest(url: url)
            r.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            r.timeoutInterval = 30
            request = r
            inlineURI = nil
            inlinePrefixLen = 0
            inlineType = nil
        }
    }

    func download() async throws -> Data {
        let (data, _) = try await content()
        return data
    }

    static let maxBytes = 20 * 1024 * 1024

    func content() async throws -> (Data, String) {
        if let rawURI = inlineURI {
            let prefixLen = inlinePrefixLen
            let mime = inlineType ?? "application/octet-stream"
            let limit = Self.maxBytes
            let decoded = try await Task.detached(priority: .userInitiated) { () throws -> Data in
                var raw = rawURI
                let data: Data? = raw.withUTF8 { buf in
                    guard buf.count > prefixLen, let base = buf.baseAddress else { return nil }
                    let payload = Data(bytesNoCopy: UnsafeMutableRawPointer(mutating: base.advanced(by: prefixLen)),
                                       count: buf.count - prefixLen, deallocator: .none)
                    return Data(base64Encoded: payload)
                }
                guard let data, !data.isEmpty, data.count <= limit else {
                    throw ArtifactError("无效的图片")
                }
                return data
            }.value
            return (decoded, mime)
        }
        guard let request else { throw ArtifactError("缺少产物") }
        let config = URLSessionConfiguration.ephemeral
        // Straight to the local port, never through a system proxy.
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCache = nil
        config.httpShouldSetCookies = false
        let delegate = ArtifactDownloadDelegate(maxBytes: Self.maxBytes)
        let session = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
        defer { session.invalidateAndCancel() }
        return try await delegate.run(request: request, on: session)
    }
}

private final class ArtifactDownloadDelegate: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let maxBytes: Int
    private let lock = NSLock()
    private var gotResponse = false
    private var contentType = "application/octet-stream"
    private var data = Data()
    private var failure: Error?
    private var cancelled = false
    private var completedResult: Result<(Data, String), Error>?
    private var continuation: CheckedContinuation<(Data, String), Error>?

    init(maxBytes: Int) {
        self.maxBytes = maxBytes
    }

    func run(request: URLRequest, on session: URLSession) async throws -> (Data, String) {
        let task = session.dataTask(with: request)
        return try await withTaskCancellationHandler {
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
                task.resume()
            }
        } onCancel: {
            lock.lock()
            cancelled = true
            data = Data()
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

    private func recordFailure(_ error: Error) {
        lock.lock()
        if failure == nil {
            failure = error
        }
        data = Data()
        lock.unlock()
    }

    private func finish(_ result: Result<(Data, String), Error>) {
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

    // Never forward an Authorization header through a redirect.
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) { completionHandler(nil) }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask,
                    didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else {
            recordFailure(ArtifactError("产物读取失败或授权已过期"))
            completionHandler(.cancel)
            return
        }
        if http.expectedContentLength > Int64(maxBytes) {
            recordFailure(ArtifactError("产物超过 20 MiB"))
            completionHandler(.cancel)
            return
        }
        let mime = http.value(forHTTPHeaderField: "Content-Type")?.components(separatedBy: ";").first ?? "application/octet-stream"
        lock.lock()
        if failure != nil || cancelled {
            lock.unlock()
            completionHandler(.cancel)
            return
        }
        gotResponse = true
        contentType = mime
        if http.expectedContentLength > 0 {
            data.reserveCapacity(min(Int(http.expectedContentLength), maxBytes))
        }
        lock.unlock()
        completionHandler(.allow)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive chunk: Data) {
        lock.lock()
        if failure != nil || cancelled {
            lock.unlock()
            dataTask.cancel()
            return
        }
        if data.count + chunk.count > maxBytes {
            failure = ArtifactError("产物超过 20 MiB")
            data = Data()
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
        let okResponse = gotResponse
        let mime = contentType
        let bytes = data
        data = Data()
        lock.unlock()
        if let explicit {
            finish(.failure(explicit))
        } else if let error {
            finish(.failure(error))
        } else if !okResponse {
            finish(.failure(ArtifactError("产物读取失败或授权已过期")))
        } else {
            finish(.success((bytes, mime)))
        }
    }
}

private final class ArtifactPromise: NSObject, NSFilePromiseProviderDelegate, @unchecked Sendable {
    let source: ArtifactSource
    private let lock = NSLock()
    private var _started = false
    private var cancelled = false
    private var task: Task<Void, Never>?
    var finished: (() -> Void)?

    var started: Bool {
        lock.lock(); defer { lock.unlock() }
        return _started
    }

    init(source: ArtifactSource) { self.source = source }

    func cancel() {
        lock.lock()
        cancelled = true
        let running = task
        task = nil
        lock.unlock()
        running?.cancel()
    }

    func filePromiseProvider(_ filePromiseProvider: NSFilePromiseProvider, fileNameForType fileType: String) -> String { source.name }
    func operationQueue(for filePromiseProvider: NSFilePromiseProvider) -> OperationQueue { .main }
    func filePromiseProvider(_ filePromiseProvider: NSFilePromiseProvider, writePromiseTo url: URL, completionHandler: @escaping (Error?) -> Void) {
        lock.lock()
        _started = true
        if cancelled {
            lock.unlock()
            completionHandler(CancellationError())
            finished?()
            return
        }
        let source = self.source
        let running = Task { [weak self] in
            do {
                let data = try await source.download()
                try Task.checkCancellation()
                try data.write(to: url, options: .withoutOverwriting)
                completionHandler(nil)
            } catch {
                completionHandler(error)
            }
            if let self {
                self.lock.withLock { self.task = nil }
                self.finished?()
            }
        }
        task = running
        lock.unlock()
    }
}


/// A safe artifact viewer, deliberately independent of ordinary server tabs.
/// No persisted store, bridge, automation, profile, or network proxy is used.
@MainActor
private final class ArtifactPreviewWindow: NSWindowController, NSWindowDelegate, WKNavigationDelegate {
    let view: WKWebView
    var onClose: (() -> Void)?

    init(name: String) {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.defaultWebpagePreferences.allowsContentJavaScript = false
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        view = WKWebView(frame: .zero, configuration: config)
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 960, height: 720),
                              styleMask: [.titled, .closable, .miniaturizable, .resizable], backing: .buffered, defer: false)
        window.title = name
        window.isReleasedWhenClosed = false
        super.init(window: window)
        view.navigationDelegate = self
        window.delegate = self
        window.contentView = view
        window.center()
    }
    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) is not supported") }
    enum PreparedPayload: Sendable {
        case html(String)
        case pdf(Data, String)
    }

    nonisolated static func prepare(_ data: Data, kind: String) throws -> PreparedPayload {
        let policy = "<meta http-equiv=\"Content-Security-Policy\" content=\"default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'\">"
        switch kind {
        case "image/png", "image/jpeg", "image/gif", "image/webp", "image/svg+xml":
            // SVG is always image content, never a navigated SVG document.
            return .html("<!doctype html>" + policy + "<title>Argo 图片</title><body style=\"margin:0;background:#18191c;display:grid;place-items:center;min-height:100vh\"><img alt=\"Argo 图片\" style=\"max-width:100%;max-height:100vh\" src=\"data:\(kind);base64,\(data.base64EncodedString())\">")
        case "application/pdf":
            guard data.starts(with: "%PDF-".utf8) else { throw ArtifactError("产物不是有效的 PDF") }
            return .pdf(data, kind)
        case "text/html":
            guard let html = String(data: data, encoding: .utf8) else { throw ArtifactError("HTML 不是 UTF-8") }
            return .html("<!doctype html>" + policy + html)
        case "text/markdown", "text/plain":
            guard String(data: data, encoding: .utf8) != nil else { throw ArtifactError("文本不是 UTF-8") }
            let prefix = Array(("<!doctype html>" + policy + "<pre style=\"white-space:pre-wrap\">").utf8)
            let suffix = Array("</pre>".utf8)
            var out: [UInt8] = []
            out.reserveCapacity(prefix.count + data.count + data.count / 16 + suffix.count)
            out.append(contentsOf: prefix)
            for b in data {
                switch b {
                case 0x26: out.append(contentsOf: "&amp;".utf8)
                case 0x3C: out.append(contentsOf: "&lt;".utf8)
                case 0x3E: out.append(contentsOf: "&gt;".utf8)
                default: out.append(b)
                }
            }
            out.append(contentsOf: suffix)
            return .html(String(decoding: out, as: UTF8.self))
        default: throw ArtifactError("不支持这个产物类型：\(kind)")
        }
    }

    func apply(_ prepared: PreparedPayload) {
        switch prepared {
        case .html(let doc):
            view.loadHTMLString(doc, baseURL: nil)
        case .pdf(let data, let kind):
            view.load(data, mimeType: kind, characterEncodingName: "UTF-8", baseURL: URL(string: "about:blank")!)
        }
    }
    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        // The view contains credential-free bytes and cannot leave its local
        // document. Downloads/Quick Look continue through ArtifactSource.
        action.request.url?.absoluteString == "about:blank" ? .allow : .cancel
    }
    func windowWillClose(_ notification: Notification) {
        view.stopLoading()
        view.navigationDelegate = nil
        view.uiDelegate = nil
        let content = view.configuration.userContentController
        content.removeAllScriptMessageHandlers()
        content.removeAllUserScripts()
        if !view.closeWebPage() {
            view.loadHTMLString("", baseURL: nil)
        }
        view.removeFromSuperview()
        window?.contentView = nil
        window?.delegate = nil
        onClose?()
    }
}
