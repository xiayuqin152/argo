import Foundation

/// Reading `~/.ssh/config` (and its `Include` files, relative to `~/.ssh`).
public enum SSHConfigFiles {
    static let maxFiles = 64
    static let maxDepth = 5
    static let maxBytes = 1 << 20

    public static func load(home: String = FileManager.default.homeDirectoryForCurrentUser.path) throws -> [SSHConfig.Entry] {
        let sshDirectory = home + "/.ssh"
        let main = sshDirectory + "/config"
        guard FileManager.default.fileExists(atPath: main) else { return [] }
        var seen = Set<String>()
        var files = 0
        var text = ""

        func add(_ file: String, depth: Int) {
            guard depth <= maxDepth, files < maxFiles, text.utf8.count < maxBytes else { return }
            let expanded = (file as NSString).expandingTildeInPath
            let full = expanded.hasPrefix("/") ? expanded : home + "/.ssh/" + expanded
            guard seen.insert(full).inserted else { return }
            guard let content = try? String(contentsOfFile: full, encoding: .utf8) else { return }
            files += 1
            for line in content.split(separator: "\n", omittingEmptySubsequences: false) {
                let patterns = includePatterns(line)
                if !patterns.isEmpty {
                    for pattern in patterns {
                        let matched = SSHConfigGlob.expand(pattern, relativeTo: sshDirectory, home: home) { dir in
                            (try? FileManager.default.contentsOfDirectory(atPath: dir)) ?? []
                        }
                        for included in matched { add(included, depth: depth + 1) }
                    }
                } else {
                    text += line + "\n"
                }
            }
        }

        add(main, depth: 0)
        guard files > 0 else {
            throw OpenInAppFailure(kind: .failed, message: "读不了 \(main)（检查文件权限）")
        }
        return SSHConfig.parse(text)
    }

    /// `Include path` / `Include=path`; comments and other keywords are not
    /// includes. ssh_config allows several patterns on one Include line.
    static func includePatterns(_ line: Substring) -> [String] {
        let trimmed = line.trimmingCharacters(in: .whitespaces)
        guard !trimmed.isEmpty, !trimmed.hasPrefix("#") else { return [] }
        let (key, value) = SSHConfig.keyword(trimmed)
        return key == "include" ? SSHConfig.fields(value) : []
    }
}
