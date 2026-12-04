import AppKit
import Foundation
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
            let key = UUID()
            tasks[key] = Task { @MainActor [weak self] in
                guard let self else { return }
                defer { self.tasks[key] = nil }
                do {
                    if op == "preview" {
                        guard source.request != nil else { throw ArtifactError("产物预览需要文件路径") }
                        // Fetch once with a header credential. MIME, including a
                        // disguised SVG, determines the isolated display path.
                        let (data, kind) = try await source.content()
                        try Task.checkCancellation()
                        guard !self.closed else { return }
                        let preview = ArtifactPreviewWindow(name: source.name)
                        try preview.load(data, kind: kind)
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
                            guard let image = NSImage(data: data) else { throw ArtifactError("无法复制这个图片") }
                            NSPasteboard.general.clearContents()
                            guard NSPasteboard.general.writeObjects([image]) else { throw ArtifactError("写入剪贴板失败") }
                        } else if op == "quickLook" {
                            let directory = FileManager.default.temporaryDirectory.appendingPathComponent("loom-artifact-" + UUID().uuidString, isDirectory: true)
                            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
                            self.temporary.append(directory)
                            let file = directory.appendingPathComponent(source.name)
                            try data.write(to: file, options: .atomic)
                            self.previewURL = file
                            guard let panel = QLPreviewPanel.shared() else { throw ArtifactError("Quick Look 不可用") }
                            panel.dataSource = self
                            panel.delegate = self
                            panel.reloadData()
                            panel.makeKeyAndOrderFront(nil)
                        } else { throw ArtifactError("未知的产物操作") }
                    }
                    self.reply(id, error: nil)
                } catch { self.reply(id, error: error.localizedDescription) }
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
        for task in tasks.values { task.cancel() }
        tasks.removeAll()
        if QLPreviewPanel.sharedPreviewPanelExists(), let panel = QLPreviewPanel.shared(), panel.dataSource === self {
            panel.orderOut(nil); panel.dataSource = nil; panel.delegate = nil
        }
        for directory in temporary { try? FileManager.default.removeItem(at: directory) }
        temporary.removeAll()
        previewURL = nil
    }
}

private struct ArtifactError: LocalizedError {
    let message: String
    init(_ message: String) { self.message = message }
    var errorDescription: String? { message }
}

struct ArtifactSource: @unchecked Sendable {
    let name: String
    let request: URLRequest?
    let inline: Data?
    let inlineType: String?

    init(body: [String: Any], port: Int, token: String) throws {
        let proposed = (body["name"] as? String) ?? "Argo-image.png"
        let safe = (proposed as NSString).lastPathComponent.unicodeScalars.filter { !CharacterSet.controlCharacters.contains($0) && $0.value != 0x2f && $0.value != 0x5c }
        let cleaned = String(String.UnicodeScalarView(safe)).prefix(180)
        name = cleaned.isEmpty || cleaned == "." || cleaned == ".." ? "Argo-artifact" : String(cleaned)
        if let uri = body["image"] as? String {
            guard uri.utf8.count <= 28 * 1024 * 1024, let comma = uri.firstIndex(of: ","),
                  ["data:image/png;base64", "data:image/jpeg;base64", "data:image/gif;base64", "data:image/webp;base64"].contains(String(uri[..<comma])),
                  let data = Data(base64Encoded: String(uri[uri.index(after: comma)...])), data.count <= 20 * 1024 * 1024 else { throw ArtifactError("无效的图片") }
            inline = data; request = nil
            inlineType = String(uri[..<comma]).replacingOccurrences(of: "data:", with: "").replacingOccurrences(of: ";base64", with: "")
        } else {
            guard let path = body["url"] as? String, let relative = URLComponents(string: path),
                  relative.scheme == nil, relative.host == nil, relative.fragment == nil,
                  ["/api/image", "/api/artifact"].contains(relative.path),
                  let url = URL(string: "http://127.0.0.1:\(port)" + path), url.host == "127.0.0.1", url.port == port else { throw ArtifactError("只允许读取 Argo 产物接口") }
            var r = URLRequest(url: url)
            r.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            r.timeoutInterval = 30
            request = r; inline = nil
            inlineType = nil
        }
    }

    func download() async throws -> Data {
        let (data, _) = try await content()
        return data
    }

    func content() async throws -> (Data, String) {
        if let inline { return (inline, inlineType ?? "application/octet-stream") }
        guard let request else { throw ArtifactError("缺少产物") }
        let config = URLSessionConfiguration.ephemeral
        // Straight to the local port, never through a system proxy.
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCache = nil
        config.httpShouldSetCookies = false
        let delegate = ArtifactDownloadDelegate()
        let session = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
        defer { session.invalidateAndCancel() }
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else { throw ArtifactError("产物读取失败或授权已过期") }
        guard data.count <= 20 * 1024 * 1024 else { throw ArtifactError("产物超过 20 MiB") }
        return (data, http.value(forHTTPHeaderField: "Content-Type")?.components(separatedBy: ";").first ?? "application/octet-stream")
    }
}

private final class ArtifactDownloadDelegate: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    // Never forward an Authorization header through a redirect.
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) { completionHandler(nil) }
}

private final class ArtifactPromise: NSObject, NSFilePromiseProviderDelegate {
    let source: ArtifactSource
    var started = false
    var finished: (() -> Void)?
    init(source: ArtifactSource) { self.source = source }
    func filePromiseProvider(_ filePromiseProvider: NSFilePromiseProvider, fileNameForType fileType: String) -> String { source.name }
    func operationQueue(for filePromiseProvider: NSFilePromiseProvider) -> OperationQueue { .main }
    func filePromiseProvider(_ filePromiseProvider: NSFilePromiseProvider, writePromiseTo url: URL, completionHandler: @escaping (Error?) -> Void) {
        started = true
        // AppKit invokes this only when Finder/Feishu accepts the promise.
        Task {
            do {
                let data = try await source.download()
                try data.write(to: url, options: .withoutOverwriting)
                completionHandler(nil)
            } catch { completionHandler(error) }
            finished?()
        }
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
    func load(_ data: Data, kind: String) throws {
        let policy = "<meta http-equiv=\"Content-Security-Policy\" content=\"default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'\">"
        switch kind {
        case "image/png", "image/jpeg", "image/gif", "image/webp", "image/svg+xml":
            // SVG is always image content, never a navigated SVG document.
            view.loadHTMLString("<!doctype html>" + policy + "<title>Argo 图片</title><body style=\"margin:0;background:#18191c;display:grid;place-items:center;min-height:100vh\"><img alt=\"Argo 图片\" style=\"max-width:100%;max-height:100vh\" src=\"data:\(kind);base64,\(data.base64EncodedString())\">", baseURL: nil)
        case "application/pdf":
            guard data.starts(with: Array("%PDF-".utf8)) else { throw ArtifactError("产物不是有效的 PDF") }
            view.load(data, mimeType: kind, characterEncodingName: "UTF-8", baseURL: URL(string: "about:blank")!)
        case "text/html":
            guard let html = String(data: data, encoding: .utf8) else { throw ArtifactError("HTML 不是 UTF-8") }
            view.loadHTMLString("<!doctype html>" + policy + html, baseURL: nil)
        case "text/markdown", "text/plain":
            guard let text = String(data: data, encoding: .utf8) else { throw ArtifactError("文本不是 UTF-8") }
            let escaped = text.replacingOccurrences(of: "&", with: "&amp;").replacingOccurrences(of: "<", with: "&lt;").replacingOccurrences(of: ">", with: "&gt;")
            view.loadHTMLString("<!doctype html>" + policy + "<pre style=\"white-space:pre-wrap\">" + escaped + "</pre>", baseURL: nil)
        default: throw ArtifactError("不支持这个产物类型：\(kind)")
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
        onClose?()
    }
}
