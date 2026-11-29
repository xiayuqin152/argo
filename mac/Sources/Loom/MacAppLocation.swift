import AppKit

/// Where a user-installed Mac App lives, shared by the Mac capability bridge
/// (`loomd mac open <app>`) and 「在 Mac 上打开」: the same standard folders and
/// the same bundle-id lookup, so both find the same app.
enum MacAppLocation {
    /// An app by bundle id, or by name in the standard Applications folders.
    static func applicationURL(_ name: String) -> URL? {
        if name.contains("."), let url = NSWorkspace.shared.urlForApplication(withBundleIdentifier: name) { return url }
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        for dir in ["/Applications", "/System/Applications", "/System/Applications/Utilities", "/Applications/Utilities", home + "/Applications"] {
            let path = "\(dir)/\(name).app"
            if FileManager.default.fileExists(atPath: path) { return URL(fileURLWithPath: path) }
        }
        return nil
    }

    static func applicationURL(bundleIdentifiers: [String], names: [String]) -> URL? {
        for id in bundleIdentifiers {
            if let url = NSWorkspace.shared.urlForApplication(withBundleIdentifier: id) { return url }
        }
        for name in names {
            if let url = applicationURL(name) { return url }
        }
        return nil
    }

    /// A command the user installed (or an app bundle's own CLI, which the
    /// caller checks first). GUI apps inherit no login shell PATH, so the
    /// usual install locations are searched explicitly.
    static func commandURL(_ names: [String]) -> URL? {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let dirs = ["/usr/local/bin", "/opt/homebrew/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin", home + "/bin"]
        for name in names where !name.isEmpty {
            for dir in dirs {
                let path = "\(dir)/\(name)"
                if FileManager.default.isExecutableFile(atPath: path) { return URL(fileURLWithPath: path) }
            }
        }
        return nil
    }
}
