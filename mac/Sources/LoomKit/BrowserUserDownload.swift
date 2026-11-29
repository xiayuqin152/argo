import Foundation

/// B-07: the user's own downloads go straight to ~/Downloads, like Safari and
/// Chrome, unless Settings › 浏览器 「每次询问保存位置」 is on. One switch for
/// the Mac (it is about this Mac's disk, not about a host).
public struct BrowserDownloadSettings {
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = "loom.browser.downloadAsk") {
        self.defaults = defaults
        self.key = key
    }

    public var askLocation: Bool {
        get { defaults.object(forKey: key) as? Bool ?? false }
        nonmutating set { defaults.set(newValue, forKey: key) }
    }
}

/// Finished user downloads of one window, by the id the page shows, for the
/// row's actions (在 Finder 中显示, 打开, 发给 Agent). Bounded like the page's
/// list; only this Mac knows the paths, they never go on the wire.
public struct BrowserFinishedDownloads {
    public static let limit = 30
    private var order: [String] = []
    private var files: [String: URL] = [:]

    public init() {}

    public mutating func add(_ id: String, _ url: URL) {
        order.removeAll { $0 == id }
        order.append(id)
        files[id] = url
        while order.count > Self.limit { files[order.removeFirst()] = nil }
    }

    public func file(_ id: String) -> URL? { files[id] }

    public mutating func remove(_ id: String) {
        order.removeAll { $0 == id }
        files[id] = nil
    }
}

/// B-08 / FT42-01: a finished download handed to the dev machine. `agent`
/// puts `@<path>` into the Agent's draft; `path` uploads and copies the path.
public enum BrowserDownloadSend: String, Equatable, Sendable {
    case agent, path

    /// Why the file cannot go (the managed transfer's own limit), or nil.
    public static func refusal(size: Int64) -> String? {
        size > FileTransferRelay.maxFileBytes ? "超过 200 MiB，不能传到远程" : nil
    }
}

extension NativeBridge {
    /// Settings › 浏览器 「每次询问保存位置」 (`window.loomNative.browserDownloads`).
    public static func browserDownloads(askLocation: Bool) -> String {
        script(#"{"type":"browserDownloads","askLocation":\#(askLocation)}"#)
    }
}

/// B-12: the page's 「从远程选择…」 answer, checked like `upload` files
/// (1–10, absolute paths, 50 MiB each, 100 MiB together); nil for a cancel
/// or anything malformed.
public enum BrowserRemotePick {
    public static func files(_ raw: Any?) -> [BrowserUploadFile]? { try? BrowserUploadFile.parse(raw) }
}

/// BG75-01 for the browser's own downloads, on the shared Mac save rules of
/// agent-output's 「下载到 Mac」 (merged first): `MacFileDownload.kind` decides
/// what is executable, `MacQuarantine.mark` sets com.apple.quarantine.
public enum BrowserDownloadSafety {
    /// BG109-01: judged on the name the file gets on disk (cleaned and cut
    /// like every download name), not the page's suggestion.
    public static func needsConfirmation(_ suggested: String) -> Bool {
        MacFileDownload.kind(of: BrowserAgentDownload.fileName(suggested)) == .executable
    }

    /// The question before saving or opening an executable from a web page.
    public static func confirmation(_ name: String, source: String) -> (title: String, detail: String) {
        ("「\(name)」可能是可执行程序",
         "它来自\(source)：双击会直接运行或安装。只有确认来源可信时再继续；打开时 macOS 会先确认它的来源。")
    }
}
