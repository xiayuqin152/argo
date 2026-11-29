import Foundation

/// Opening a workspace or file in an App on the user's Mac (the page's
/// 「在 Mac 上打开」 menu). The shell only launches apps the user already has
/// and only through the destinations in the user's own `~/.ssh/config`: a
/// remote host's gateway address is matched to an SSH alias there, and the
/// alias — never a composed shell command — is what VS Code/Cursor
/// (`--remote ssh-remote+<alias>`) or Zed (`ssh://<alias>/<path>`) receive.
///
/// The parsing and argument construction here are pure, so LoomKitTests can
/// pin them; the AppKit side (app lookup, Process/NSWorkspace, UserDefaults)
/// is in Loom/OpenInAppService.swift.
public struct OpenInApp: Equatable, Sendable {
    /// How an app reaches a path on a dev machine. `nil` in `remote` means
    /// local-only (Finder, most custom apps).
    public enum Remote: String, Equatable, Sendable {
        /// `code --remote ssh-remote+<alias> <path>` (VS Code and its forks).
        case vscode
        /// `zed ssh://<alias>/<path>` (Zed uses the local ssh config).
        case zed
    }

    public var id: String
    public var label: String
    /// The executable to launch; nil for Finder, which the shell handles itself.
    public var command: String?
    /// Whether the app (or its command) is present on this Mac.
    public var installed: Bool
    public var remote: Remote?
    /// A user-added app (settings › 外部 App) rather than a built-in preset.
    public var custom: Bool

    public init(id: String, label: String, command: String? = nil, installed: Bool,
                remote: Remote? = nil, custom: Bool = false) {
        self.id = id
        self.label = label
        self.command = command
        self.installed = installed
        self.remote = remote
        self.custom = custom
    }

    /// The catalog entry the page reads (`openInApps` bridge message).
    var json: [String: Any] {
        var fields: [String: Any] = ["id": id, "label": label, "installed": installed]
        if let command { fields["command"] = command }
        if let remote { fields["remote"] = remote.rawValue }
        if custom { fields["custom"] = true }
        return fields
    }
}

/// The built-in apps every menu offers when they are installed. A preset's
/// command is preferred from inside its own bundle (so it works without
/// 「Install 'code' command in PATH」); the PATH name is the fallback.
public struct OpenInAppPreset: Equatable, Sendable {
    public let id: String
    public let label: String
    public let bundleIdentifiers: [String]
    public let bundleNames: [String]
    /// Path inside the .app that talks to the running app's CLI.
    public let bundleCLI: String?
    public let cliNames: [String]
    public let remote: OpenInApp.Remote?

    public init(id: String, label: String, bundleIdentifiers: [String] = [], bundleNames: [String],
                bundleCLI: String? = nil, cliNames: [String] = [], remote: OpenInApp.Remote?) {
        self.id = id
        self.label = label
        self.bundleIdentifiers = bundleIdentifiers
        self.bundleNames = bundleNames
        self.bundleCLI = bundleCLI
        self.cliNames = cliNames
        self.remote = remote
    }

    public static let all: [OpenInAppPreset] = [
        OpenInAppPreset(id: "vscode", label: "VS Code", bundleIdentifiers: ["com.microsoft.VSCode"],
                        bundleNames: ["Visual Studio Code"], bundleCLI: "Contents/Resources/app/bin/code",
                        cliNames: ["code"], remote: .vscode),
        OpenInAppPreset(id: "cursor", label: "Cursor", bundleIdentifiers: ["com.todesktop.230313mzl4w4u92"],
                        bundleNames: ["Cursor"], bundleCLI: "Contents/Resources/app/bin/cursor",
                        cliNames: ["cursor"], remote: .vscode),
        OpenInAppPreset(id: "zed", label: "Zed", bundleIdentifiers: ["dev.zed.Zed"],
                        bundleNames: ["Zed"], bundleCLI: "Contents/MacOS/cli",
                        cliNames: ["zed"], remote: .zed),
    ]
}

/// Finder is not an app bundle with a command: the shell opens the path (or
/// reveals the file) itself, and only for the local host.
public enum OpenInAppFinder {
    public static let id = "finder"
    public static let label = "Finder"
    public static var entry: OpenInApp { OpenInApp(id: id, label: label, installed: true) }

    /// Opening a runnable bundle directory launches it. Reveal it as a file
    /// instead; only ordinary folders are safe to open in Finder. The caller
    /// resolves symlinks before making this decision.
    public static func shouldReveal(path: String, isDirectory: Bool) -> Bool {
        !isDirectory || MacCapOpenTarget.runsCode(path: path, mode: 0, isDirectory: true)
    }
}

/// A custom app the user added in settings. Persisted on this Mac (all hosts,
/// all windows share it), never in a host's page storage.
public struct OpenInAppCustom: Codable, Equatable, Sendable {
    public var id: String
    public var label: String
    public var command: String

    public init(id: String, label: String, command: String) {
        self.id = id
        self.label = label
        self.command = command
    }
}

/// One custom app as the settings page posts it (no id yet: the shell keeps
/// the id of an unchanged command so an open request in flight still lands).
public struct OpenInAppCustomDraft: Equatable, Sendable {
    public var label: String
    public var command: String

    public init(label: String, command: String) {
        self.label = label
        self.command = command
    }
}

public enum OpenInAppCustomRules {
    public static let maxApps = 20
    public static let maxLabel = 60
    public static let maxCommand = 300

    /// A command is one executable (a name or an absolute path), never a
    /// shell line: it is launched with an argument array, not through a shell.
    public static func normalize(_ drafts: [OpenInAppCustomDraft], keeping previous: [OpenInAppCustom]) throws -> [OpenInAppCustom] {
        guard drafts.count <= maxApps else { throw failure("最多添加 \(maxApps) 个外部 App") }
        var out: [OpenInAppCustom] = []
        var seen = Set<String>()
        for draft in drafts {
            let label = draft.label.trimmingCharacters(in: .whitespacesAndNewlines)
            let command = draft.command.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !label.isEmpty else { throw failure("App 名称不能为空") }
            guard label.count <= maxLabel else { throw failure("App 名称最多 \(maxLabel) 个字：\(label.prefix(20))…") }
            guard !hasControl(label) else { throw failure("App 名称不能包含换行或控制字符") }
            guard !command.isEmpty else { throw failure("「\(label)」的命令不能为空") }
            guard command.count <= maxCommand else { throw failure("「\(label)」的命令最多 \(maxCommand) 个字符") }
            guard !hasControl(command) else { throw failure("「\(label)」的命令不能包含换行或控制字符") }
            guard !command.contains(where: { $0.isWhitespace }) else {
                throw failure("「\(label)」的命令只能填可执行文件本身（如 code、/usr/local/bin/subl），不能带参数或空格")
            }
            guard seen.insert(command).inserted else { throw failure("命令重复：\(command)") }
            let id = previous.first(where: { $0.command == command })?.id ?? Self.newID(avoiding: Set(out.map(\.id)).union(previous.map(\.id)))
            out.append(OpenInAppCustom(id: id, label: label, command: command))
        }
        return out
    }

    /// How a custom command reaches a dev machine. The same rule the language
    /// servers use: only VS Code's launcher family understands
    /// `--remote ssh-remote+`, and Zed understands `ssh://`.
    public static func remoteStyle(command: String) -> OpenInApp.Remote? {
        switch (command as NSString).lastPathComponent.lowercased() {
        case "code", "code-insiders", "cursor", "codium", "windsurf": return .vscode
        case "zed": return .zed
        default: return nil
        }
    }

    private static func newID(avoiding used: Set<String>) -> String {
        for _ in 0..<8 {
            let id = "custom-" + UUID().uuidString.prefix(8).lowercased()
            if !used.contains(id) { return id }
        }
        return "custom-" + UUID().uuidString.lowercased()
    }

    private static func hasControl(_ text: String) -> Bool {
        text.unicodeScalars.contains { $0.value < 0x20 || $0.value == 0x7f }
    }

    private static func failure(_ message: String) -> OpenInAppFailure {
        OpenInAppFailure(kind: .usage, message: message)
    }
}

public struct OpenInAppFailure: Error, Equatable, LocalizedError, Sendable {
    public enum Kind: String, Equatable, Sendable {
        case usage, notFound, denied, failed
    }
    public let kind: Kind
    public let message: String

    public init(kind: Kind, message: String) {
        self.kind = kind
        self.message = message
    }

    public var errorDescription: String? { message }
}

/// `ssh -G`-style reading of `~/.ssh/config`, enough to answer one question:
/// which concrete alias points at this host? Wildcard Host patterns are never
/// offered as an alias (`ssh-remote+*` is not a destination), and an entry
/// whose HostName is computed (`%h`) cannot be matched statically.
public enum SSHConfig {
    public struct Entry: Equatable, Sendable {
        public var patterns: [String]
        public var hostName: String?
        public var user: String?
        public var port: Int?

        public init(patterns: [String], hostName: String? = nil, user: String? = nil, port: Int? = nil) {
            self.patterns = patterns
            self.hostName = hostName
            self.user = user
            self.port = port
        }
    }

    public static func parse(_ text: String) -> [Entry] {
        var entries: [Entry] = []
        var current: Entry?
        for raw in text.split(separator: "\n", omittingEmptySubsequences: false) {
            let line = raw.trimmingCharacters(in: .whitespaces)
            if line.isEmpty || line.hasPrefix("#") { continue }
            let (key, value) = keyword(line)
            switch key {
            case "host":
                if let current { entries.append(current) }
                current = Entry(patterns: fields(value))
            case "match":
                // A Match block's options depend on values this parser does not
                // evaluate (user, exec, originalhost); it cannot name an alias.
                if let current { entries.append(current) }
                current = nil
            case "hostname":
                if var entry = current, entry.hostName == nil { entry.hostName = fields(value).first; current = entry }
            case "user":
                if var entry = current, entry.user == nil { entry.user = fields(value).first; current = entry }
            case "port":
                if var entry = current, entry.port == nil { entry.port = fields(value).first.flatMap(Int.init); current = entry }
            default:
                break
            }
        }
        if let current { entries.append(current) }
        return entries
    }

    /// The alias for a host name/IP, preferring a named alias over the
    /// address itself so the user's IdentityFile/ProxyJump/User apply.
    public static func alias(for host: String, entries: [Entry]) -> String? {
        let want = host.trimmingCharacters(in: .whitespaces).lowercased()
        guard !want.isEmpty else { return nil }
        var named: String?
        var direct: String?
        for entry in entries {
            for pattern in entry.patterns where isConcrete(pattern) {
                let alias = pattern.lowercased()
                if alias == want {
                    if direct == nil { direct = pattern }
                    continue
                }
                let hostName = (entry.hostName?.isEmpty == false ? entry.hostName! : pattern)
                guard !hostName.contains("%"), hostName.lowercased() == want, named == nil else { continue }
                named = pattern
            }
        }
        return named ?? direct
    }

    /// A concrete destination: no wildcards, no negation, no `%` expansion, and
    /// only characters an ssh destination (and ssh-remote+) accepts.
    public static func isConcrete(_ pattern: String) -> Bool {
        guard !pattern.isEmpty, pattern.count <= 253 else { return false }
        for scalar in pattern.unicodeScalars {
            if scalar == "*" || scalar == "?" || scalar == "!" || scalar == "%" { return false }
            if CharacterSet.alphanumerics.contains(scalar) { continue }
            if scalar == "." || scalar == "-" || scalar == "_" { continue }
            return false
        }
        return true
    }

    /// `Keyword value` and `Keyword=value` are both valid ssh_config syntax.
    static func keyword(_ line: String) -> (String, Substring) {
        var key = "", value = line[line.startIndex...]
        var index = line.startIndex
        while index < line.endIndex, !line[index].isWhitespace, line[index] != "=" {
            key.append(line[index])
            index = line.index(after: index)
        }
        while index < line.endIndex, line[index].isWhitespace || line[index] == "=" {
            index = line.index(after: index)
        }
        value = line[index...]
        return (key.lowercased(), value)
    }

    static func fields(_ value: Substring) -> [String] {
        // ssh treats a comment token as the end of the line. A # inside a
        // token (e.g. in a path or HostName) remains part of that token.
        value.split(whereSeparator: { $0.isWhitespace }).prefix { !$0.hasPrefix("#") }.map(String.init)
    }
}

/// The command line for one open request. The executable is launched with an
/// argument array (never a shell), so a path with spaces or a shell character
/// stays one argument.
public struct OpenInAppLaunch: Equatable, Sendable {
    public let executable: String
    public let arguments: [String]

    public init(executable: String, arguments: [String]) {
        self.executable = executable
        self.arguments = arguments
    }
}

/// `Include` patterns in ssh_config: `*` and `?`, `~`, relative to `~/.ssh`.
/// Pure so LoomKitTests can pin the expansion; file reading is in
/// LoomKit/SSHConfigFiles.swift.
public enum SSHConfigGlob {
    public static let maxResults = 64

    public static func matches(_ pattern: String, _ name: String) -> Bool {
        // glob(3)'s leading-dot rule applies to every path component.
        if name.hasPrefix("."), !pattern.hasPrefix(".") { return false }
        let p = Array(pattern), n = Array(name)
        var pi = 0, ni = 0, star = -1, mark = 0
        while ni < n.count {
            if pi < p.count, p[pi] == "?" || p[pi] == n[ni] {
                pi += 1; ni += 1
            } else if pi < p.count, p[pi] == "*" {
                star = pi; mark = ni; pi += 1
            } else if star >= 0 {
                pi = star + 1; mark += 1; ni = mark
            } else {
                return false
            }
        }
        while pi < p.count, p[pi] == "*" { pi += 1 }
        return pi == p.count
    }

    /// Every existing path the pattern names, in stable order. A component
    /// with no wildcard is appended without asking the file system (the
    /// caller's read decides whether it exists).
    public static func expand(_ pattern: String, relativeTo dir: String, home: String,
                              list: (String) -> [String] = { _ in [] }) -> [String] {
        var text = pattern.trimmingCharacters(in: .whitespaces)
        guard !text.isEmpty, !text.contains("\0") else { return [] }
        if text.hasPrefix("~/") { text = home + String(text.dropFirst(1)) }
        let absolute = text.hasPrefix("/")
        var current = [absolute ? "" : dir]
        for component in text.split(separator: "/", omittingEmptySubsequences: true) {
            let part = String(component)
            if part == "." { continue }
            if part == ".." { current = current.map { ($0 as NSString).deletingLastPathComponent }; continue }
            if part.contains("*") || part.contains("?") {
                var next: [String] = []
                for base in current {
                    for name in list(base.isEmpty ? "/" : base).sorted() where matches(part, name) {
                        next.append(base + "/" + name)
                        if next.count >= maxResults { break }
                    }
                    if next.count >= maxResults { break }
                }
                current = next
            } else {
                current = current.map { $0 + "/" + part }
            }
            if current.isEmpty { return [] }
        }
        return Array(current.prefix(maxResults))
    }
}

public enum OpenInAppPlanner {
    /// `alias` is non-nil only for a remote host; `line` only for a file.
    /// VS Code and its forks take every folder in one window; Zed takes one.
    public static func launch(command: String, paths: [String], line: Int?, remote: OpenInApp.Remote?, alias: String?) -> OpenInAppLaunch {
        OpenInAppLaunch(executable: command, arguments: arguments(paths: paths, line: line, remote: remote, alias: alias))
    }

    public static func arguments(paths: [String], line: Int?, remote: OpenInApp.Remote?, alias: String?) -> [String] {
        guard let first = paths.first else { return [] }
        if let alias, !alias.isEmpty {
            switch remote {
            case .vscode:
                var out = ["--remote", "ssh-remote+\(alias)"]
                if let line { out += ["--goto", "\(first):\(line)"] } else { out += paths }
                return out
            case .zed:
                // Zed reads the local ssh config, so the alias works as the
                // URL's host. It opens one project, not a multi-root window.
                return [zedURL(alias: alias, path: first)]
            case nil:
                // The caller refuses this earlier (remote unsupported); the
                // planning rule still says: never pass a dev-machine path to a
                // local-only app as if it were on this Mac.
                return []
            }
        }
        if remote == .vscode, let line {
            return ["--goto", "\(first):\(line)"]
        }
        return paths
    }

    /// `zed ssh://<alias>/<absolute path>`; the alias may carry `user@`.
    public static func zedURL(alias: String, path: String) -> String {
        let suffix = path.hasPrefix("/") ? path : "/" + path
        // Preserve path separators, encode URL syntax and literal percent
        // signs so #/? cannot become a fragment/query or %2F become a slash.
        let allowed = CharacterSet.urlPathAllowed.subtracting(CharacterSet(charactersIn: "?#%"))
        let encoded = suffix.addingPercentEncoding(withAllowedCharacters: allowed)!
        return "ssh://\(alias)\(encoded)"
    }
}
