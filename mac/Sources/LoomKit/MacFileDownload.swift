import Foundation
#if canImport(CoreServices)
import CoreServices
#endif

/// 「下载到 Mac」 (FT3-02): one dev-machine file through the window's own
/// managed /api/download path into a Mac folder (the user's 下载). The bytes
/// land in a hidden partial file first, are marked with com.apple.quarantine
/// there (BG75-01: a file from a dev machine opens through Gatekeeper's
/// check, like a browser download), and are then moved to a free name, so
/// an existing file is never overwritten and nothing unmarked or partial is
/// ever left visible. The caller asks the user on the Mac first (prompt) and
/// selects the result in Finder only when prompt says so.
public enum MacFileDownload {
    public enum Kind: Equatable, Sendable { case document, executable }

    /// The name to save under: the path's last component, or nil when it is
    /// not a usable file name. A leading dot would hide it in Finder and a
    /// control or bidi character could disguise it (BG75-02), so those are
    /// made visible: 「.env」 → 「_.env」, U+202E → 「_」.
    public static func fileName(_ remotePath: String) -> String? {
        var name = (remotePath as NSString).lastPathComponent
        guard !name.isEmpty, name != ".", name != "..", name != "/", !name.contains("/") else { return nil }
        name = String(String.UnicodeScalarView(name.unicodeScalars.map { disguising($0) ? "_" : $0 }))
        if name.hasPrefix(".") { name = "_" + name }
        return name
    }

    /// Cc and Cf: controls and invisible format characters, which include the
    /// bidi marks and overrides (U+200E/F, U+202A–E, U+2066–9).
    private static func disguising(_ c: Unicode.Scalar) -> Bool { CharacterSet.controlCharacters.contains(c) }

    /// Extensions macOS runs or installs on a double-click (scripts Terminal
    /// opens, bundles, installers, disk images, scripts and workflows).
    static let runnable: Set<String> = [
        "command", "tool", "sh", "bash", "zsh", "csh", "tcsh", "ksh", "fish", "terminal",
        "app", "pkg", "mpkg", "dmg", "iso", "jar", "scpt", "scptd", "applescript", "workflow", "action", "prefpane", "kext",
    ]
    static let archives: Set<String> = ["zip", "gz", "tgz", "tar", "xz", "bz2", "7z"]

    /// executable: what opens without an editor on a double-click, including
    /// an archive named after one (x.app.zip). Trailing dots and spaces,
    /// which Finder hides, do not change the answer.
    public static func kind(of name: String) -> Kind {
        var parts = name.lowercased().trimmingCharacters(in: CharacterSet(charactersIn: ". ")).split(separator: ".").map(String.init)
        guard parts.count > 1 else { return .document }
        let ext = parts.removeLast()
        if runnable.contains(ext) { return .executable }
        while archives.contains(parts.last ?? "") { parts.removeLast() }
        if archives.contains(ext), parts.count > 1, runnable.contains(parts.last ?? "") { return .executable }
        return .document
    }

    /// What the Mac asks before anything is written, and whether the saved
    /// file is selected in Finder afterwards.
    public struct Prompt: Equatable, Sendable {
        public let title: String
        public let message: String
        public let confirm: String
        public let reveal: Bool
    }

    public static func prompt(for name: String, host: String) -> Prompt {
        if kind(of: name) == .executable {
            return Prompt(title: "保存可执行文件「\(name)」？",
                          message: "这是可执行文件，来自远程 \(host)：双击会直接运行或安装。只有确认是你要的文件时再保存；保存后不会在 Finder 中选中，打开时 macOS 会先确认它的来源。",
                          confirm: "仍然保存", reveal: false)
        }
        return Prompt(title: "保存「\(name)」到「下载」？", message: "这个文件来自远程 \(host)。", confirm: "保存", reveal: true)
    }

    /// FT131-03: a directory is saved as 「<name>.zip」; its sheet names the
    /// folder and what the zip holds (the numbers loomd planned).
    public static func archiveName(_ remotePath: String) -> String? { fileName(remotePath).map { $0 + ".zip" } }

    public static func directoryPrompt(for folder: String, host: String, limits: RemoteDirectoryLimits) -> Prompt {
        let archive = folder + ".zip"
        let holds = "打包成「\(archive)」：\(limits.files) 个文件，共 \(sizeText(limits.bytes))。"
        if kind(of: archive) == .executable {
            return Prompt(title: "保存文件夹「\(folder)」？",
                          message: "来自远程 \(host)，\(holds)名字像可执行文件：解压后双击会直接运行或安装。只有确认是你要的文件夹时再保存；保存后不会在 Finder 中选中。",
                          confirm: "仍然保存", reveal: false)
        }
        return Prompt(title: "保存文件夹「\(folder)」到「下载」？", message: "来自远程 \(host)，\(holds)", confirm: "保存", reveal: true)
    }

    /// The page's sizeText (checkpoints-model.js): 512 B, 3.4 KB, 12 MB, 1.2 GB.
    static func sizeText(_ n: Int64) -> String {
        let v = Double(n)
        if n < 1024 { return "\(n) B" }
        if n < 1 << 20 { return String(format: n < 10240 ? "%.1f KB" : "%.0f KB", v / 1024) }
        if n < 1 << 30 { return String(format: n < 10 << 20 ? "%.1f MB" : "%.0f MB", v / 1048576) }
        return String(format: "%.1f GB", v / 1073741824)
    }

    /// Finder's naming for a taken name: 「报告.csv」, 「报告 2.csv」, 「报告 3.csv」….
    public static func freeName(_ name: String, in dir: URL, taken: (URL) -> Bool = { FileManager.default.fileExists(atPath: $0.path) }) -> URL {
        let ext = (name as NSString).pathExtension
        let stem = ext.isEmpty ? name : (name as NSString).deletingPathExtension
        let tail = ext.isEmpty ? "" : "." + ext
        var url = dir.appendingPathComponent(name)
        var n = 2
        while taken(url) {
            url = dir.appendingPathComponent("\(stem) \(n)\(tail)")
            n += 1
        }
        return url
    }

    /// Where a download is written before it is kept: hidden, and with an
    /// extension nothing runs on a double-click, so a crash leaves nothing
    /// in sight (BG109-01). Shared by 「下载到 Mac」 and browser downloads.
    public static func partialFile(in dir: URL) -> URL {
        dir.appendingPathComponent(".argo-\(UUID().uuidString).download")
    }

    /// Downloads file into dir and returns where it was saved. quarantine
    /// marks the partial file; when it fails nothing is kept.
    public static func save(_ file: RemoteTransferFile, from source: FileTransferEndpoint, into dir: URL,
                            quarantine: (URL) throws -> Void = MacQuarantine.mark) async throws -> URL {
        guard file.valid, let name = fileName(file.path) else { throw LoomError.message("文件路径无效") }
        return try await store(name, into: dir, quarantine: quarantine) { partial in
            _ = try await FileTransferRelay.download(file, from: source, to: partial)
        }
    }

    /// A directory as 「<name>.zip」 (FT131-03), stored like a file. Returns
    /// where it was saved and how many entries loomd skipped.
    public static func saveDirectory(_ file: RemoteTransferFile, limits: RemoteDirectoryLimits, from source: FileTransferEndpoint, into dir: URL,
                                     quarantine: (URL) throws -> Void = MacQuarantine.mark) async throws -> (url: URL, skipped: Int) {
        guard file.valid, let name = archiveName(file.path) else { throw LoomError.message("文件路径无效") }
        var skipped = 0
        let url = try await store(name, into: dir, quarantine: quarantine) { partial in
            skipped = try await FileTransferRelay.downloadDirectory(file, limits: limits, from: source, to: partial)
        }
        return (url, skipped)
    }

    /// Fetches into a hidden partial file (BG109-01), then publishes it with
    /// keep; a failed fetch keeps nothing.
    private static func store(_ name: String, into dir: URL, quarantine: (URL) throws -> Void,
                              fetch: (URL) async throws -> Void) async throws -> URL {
        let partial = partialFile(in: dir)
        do {
            try await fetch(partial)
        } catch {
            try? FileManager.default.removeItem(at: partial)
            throw error
        }
        return try keep(partial, as: name, in: dir, quarantine: quarantine)
    }

    /// Publishes a finished partial file as name in dir: quarantined first
    /// (BG75-01), then moved to a free name, or, with replacing (the save
    /// panel's 「替换」), onto the existing file. On any failure the partial
    /// file is removed and nothing else changes.
    public static func keep(_ partial: URL, as name: String, in dir: URL, replacing: Bool = false,
                            quarantine: (URL) throws -> Void = MacQuarantine.mark) throws -> URL {
        do {
            try quarantine(partial)
            let dest = dir.appendingPathComponent(name)
            if replacing, FileManager.default.fileExists(atPath: dest.path) {
                // rename(2) swaps it in atomically: the old file stays until then.
                guard rename(partial.path, dest.path) == 0 else {
                    throw LoomError.message("没能替换 \(name)：\(String(cString: strerror(errno)))")
                }
                return dest
            }
        } catch {
            try? FileManager.default.removeItem(at: partial)
            throw error
        }
        // moveItem never replaces: a name taken in between moves on to the next.
        for _ in 0..<100 {
            let dest = freeName(name, in: dir)
            do {
                try FileManager.default.moveItem(at: partial, to: dest)
                return dest
            } catch where FileManager.default.fileExists(atPath: dest.path) {
                continue
            } catch {
                try? FileManager.default.removeItem(at: partial)
                throw error
            }
        }
        try? FileManager.default.removeItem(at: partial)
        throw LoomError.message("「下载」里同名文件太多，没能存下 \(name)")
    }
}

/// com.apple.quarantine through Launch Services' properties (the attribute
/// Safari sets): Gatekeeper checks the file on its first open.
public enum MacQuarantine {
    public static func mark(_ url: URL) throws {
#if os(macOS)
        var values = URLResourceValues()
        values.quarantineProperties = [
            kLSQuarantineAgentNameKey as String: "Argo",
            kLSQuarantineTypeKey as String: kLSQuarantineTypeOtherDownload as String,
        ]
        var target = url
        try target.setResourceValues(values)
#else
        throw LoomError.message("这台机器不支持 macOS 的隔离属性")
#endif
    }
}
