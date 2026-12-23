import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// Which Mac paths an agent may touch: inside one of the host's folders,
/// never inside a forced exclusion. Every path is resolved with realpath
/// before it is compared, so a symlink cannot lead out of a folder or into
/// `~/.ssh`. Comparisons ignore case (APFS is case-insensitive by default).
public struct MacCapFilePolicy: Sendable {
    public let home: String
    /// Resolved, existing folders.
    public let roots: [String]

    /// Folders under the home directory that are never readable or writable.
    public static let excludedHomeDirs = [
        "Library", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".password-store",
        ".config/gh", ".config/gcloud", ".local/share/keyrings", ".terraform.d",
        // Config folders of coding-agent CLIs (their OAuth/token files are
        // plain JSON there) and of password managers.
        ".codex", ".claude", ".config/op", ".config/1Password",
    ]
    /// Path components that are excluded wherever they appear.
    public static let excludedComponents: Set<String> = [".ssh", ".gnupg", "keychains", ".password-store", ".loom-credentials"]
    /// File names that are credentials wherever they appear.
    public static let excludedNames: Set<String> = [
        ".netrc", ".npmrc", ".pypirc", ".git-credentials", ".pgpass", ".my.cnf",
        "credentials", "credentials.json", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
        "known_hosts", "authorized_keys",
        // A coding agent's top-level config file holds MCP server env values,
        // which often include API tokens; the histories record what the user
        // typed.
        ".claude.json", ".zsh_history", ".bash_history", ".python_history",
        ".node_repl_history", ".lesshst", ".viminfo",
    ]
    public static let excludedExtensions: Set<String> = [
        "pem", "key", "p12", "pfx", "keychain", "keychain-db", "kdbx", "jks", "keystore", "gpg", "asc", "cred",
    ]

    /// `roots` may be absolute or start with `~`; missing ones are dropped.
    public init(home: String, roots: [String]) {
        let realHome = Self.realpath(home) ?? Self.standardize(home)
        self.home = realHome
        var resolved: [String] = []
        for raw in roots {
            guard let expanded = Self.expand(raw, home: realHome), let real = Self.realpath(expanded) else { continue }
            var isDir: ObjCBool = false
            guard FileManager.default.fileExists(atPath: real, isDirectory: &isDir), isDir.boolValue else { continue }
            if !resolved.contains(real) { resolved.append(real) }
        }
        self.roots = resolved
    }

    /// Resolves a path from the agent to the real path it names, or throws.
    /// For a path that does not exist yet (`mustExist == false`) the parent
    /// folder must exist; the new name is checked as it will be created.
    public func resolve(_ raw: String, mustExist: Bool = true) throws -> String {
        guard !raw.isEmpty, !raw.contains("\0"), raw.utf8.count <= 4096 else { throw MacCapError.usage("路径不合法") }
        guard let expanded = Self.expand(raw, home: home) else {
            throw MacCapError.usage("路径必须是绝对路径或以 ~ 开头：\(raw)")
        }
        // The path as written is checked too, so `~/.ssh/../.ssh/x` style
        // spellings are refused even before the file system is consulted.
        let lexical = Self.standardize(expanded)
        if let reason = excluded(lexical) { throw denied(raw, reason) }

        let real: String
        if let found = Self.realpath(expanded) {
            real = found
        } else if mustExist {
            throw MacCapError(.notFound, "不存在：\(raw)")
        } else {
            let name = (lexical as NSString).lastPathComponent
            guard !name.isEmpty, name != ".", name != "..", name != "/" else { throw MacCapError.usage("路径不合法：\(raw)") }
            let parent = (lexical as NSString).deletingLastPathComponent
            guard let realParent = Self.realpath(parent) else { throw MacCapError(.notFound, "上级目录不存在：\(parent)") }
            real = realParent == "/" ? "/" + name : realParent + "/" + name
        }
        if let reason = excluded(real) { throw denied(raw, reason) }
        guard inRoots(real) else {
            throw MacCapError(.denied, "不在已授权的文件夹里：\(raw)（已授权：\(roots.isEmpty ? "无" : roots.joined(separator: "、"))）")
        }
        return real
    }

    /// Both ordinary `mac open` and local `mac open --in` use this path:
    /// file-root/credential checks first, then the same no-code guard.
    public func resolveForOpen(_ raw: String) throws -> String {
        let path = try resolve(raw)
        var st = stat()
        guard lstat(path, &st) == 0 else { throw MacCapError(.notFound, "不存在：\(raw)") }
        let isDir = (st.st_mode & S_IFMT) == S_IFDIR
        if MacCapOpenTarget.runsCode(path: path, mode: UInt32(st.st_mode), isDirectory: isDir) {
            throw MacCapError(.denied, "不打开会运行代码的文件（脚本、App、安装包、可执行文件）：\(raw)")
        }
        return path
    }

    public func inRoots(_ real: String) -> Bool {
        let path = real.lowercased()
        return roots.contains { root in
            let r = root.lowercased()
            return path == r || path.hasPrefix(r == "/" ? "/" : r + "/")
        }
    }

    /// Why a resolved absolute path is off limits, or nil.
    public func excluded(_ path: String) -> String? {
        let lower = path.lowercased()
        let homeLower = home.lowercased()
        for dir in Self.excludedHomeDirs {
            let full = homeLower + "/" + dir.lowercased()
            if lower == full || lower.hasPrefix(full + "/") { return "~/\(dir) 始终不开放" }
        }
        let components = lower.split(separator: "/").map(String.init)
        for component in components {
            if Self.excludedComponents.contains(component) { return "\(component) 始终不开放" }
            if let reason = Self.excludedName(component) { return reason }
        }
        return nil
    }

    /// Whether a single file name is a credential file.
    public static func excludedName(_ name: String) -> String? {
        let lower = name.lowercased()
        if lower == ".env" || lower.hasPrefix(".env.") || lower.hasSuffix(".env") { return ".env 文件始终不开放" }
        if excludedNames.contains(lower) { return "凭据文件 \(name) 始终不开放" }
        let ext = (lower as NSString).pathExtension
        if !ext.isEmpty, excludedExtensions.contains(ext) { return "密钥类文件（.\(ext)）始终不开放" }
        return nil
    }

    private func denied(_ raw: String, _ reason: String) -> MacCapError {
        MacCapError(.denied, "拒绝访问 \(raw)：\(reason)")
    }

    // MARK: Path helpers

    /// `~` and `~/x` expand to the home directory; other paths must be absolute.
    static func expand(_ raw: String, home: String) -> String? {
        if raw == "~" { return home }
        if raw.hasPrefix("~/") { return home + String(raw.dropFirst(1)) }
        return raw.hasPrefix("/") ? raw : nil
    }

    /// Removes `.`, `..` and repeated slashes without touching the file system.
    static func standardize(_ path: String) -> String {
        var out: [Substring] = []
        for part in path.split(separator: "/", omittingEmptySubsequences: true) {
            if part == "." { continue }
            if part == ".." { if !out.isEmpty { out.removeLast() }; continue }
            out.append(part)
        }
        return "/" + out.joined(separator: "/")
    }

    static func realpath(_ path: String) -> String? {
        #if canImport(Darwin)
        guard let resolved = Darwin.realpath(path, nil) else { return nil }
        #else
        guard let resolved = Glibc.realpath(path, nil) else { return nil }
        #endif
        defer { free(resolved) }
        return String(cString: resolved)
    }
}
