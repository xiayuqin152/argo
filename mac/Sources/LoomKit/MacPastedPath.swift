import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// FT59-07: a Mac path pasted as text (Finder's 拷贝为路径名) into a remote
/// host's terminal names a file that host cannot read. The shell offers to
/// upload it, but only for the exact path that is on the Mac's own clipboard
/// right now, so a page can neither probe nor send any other Mac file.
public enum MacPastedPath {
    /// The dev machine's POST /api/upload limit per file (uploadMaxFile).
    public static let maxFileBytes: Int64 = 50 * 1024 * 1024

    public struct Stat: Equatable, Sendable {
        public var name: String
        public var size: Int64
    }

    /// The file `asked` names when it is the clipboard's text (one trailing
    /// newline allowed), shaped like a Mac path (/Users/, /Volumes/, ~/), one
    /// line without control characters and without `.` or `..` components.
    public static func resolve(_ asked: String, clipboard: String?, home: URL) -> URL? {
        guard var clip = clipboard else { return nil }
        if clip.hasSuffix("\r\n") || clip.hasSuffix("\n") { clip.removeLast() } // "\r\n" is one Character
        guard clip == asked, asked.utf8.count <= 4096,
              !asked.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }),
              asked.hasPrefix("/Users/") || asked.hasPrefix("/Volumes/") || asked.hasPrefix("~/"),
              !asked.split(separator: "/", omittingEmptySubsequences: false).contains(where: { $0 == "." || $0 == ".." }) else { return nil }
        if asked.hasPrefix("~/") { return home.appendingPathComponent(String(asked.dropFirst(2))) }
        return URL(fileURLWithPath: asked)
    }

    /// A regular file (through symlinks): its name and size; nil otherwise.
    public static func stat(_ file: URL) -> Stat? {
        guard let attrs = try? FileManager.default.attributesOfItem(atPath: file.resolvingSymlinksInPath().path),
              attrs[.type] as? FileAttributeType == .typeRegular,
              let size = (attrs[.size] as? NSNumber)?.int64Value else { return nil }
        return Stat(name: file.lastPathComponent, size: size)
    }

    /// Uploads the file through the host's ordinary POST /api/upload (its
    /// 50 MiB limit, not a cross-host transfer's). The staging directory under
    /// `stagingRoot` is removed on success and failure.
    public static func upload(_ file: URL, to host: FileTransferEndpoint,
                              stagingRoot: URL = FileManager.default.temporaryDirectory) async throws -> TransferredFile {
        guard let s = stat(file) else { throw LoomError.message("Mac 上找不到这个文件") }
        guard s.size <= maxFileBytes else { throw LoomError.message("「\(s.name)」超过 50 MiB，没有上传") }
        return try await FileTransferRelay.uploadLocal(file, name: s.name, to: host, transfer: false, maxBytes: maxFileBytes, stagingRoot: stagingRoot)
    }
}
