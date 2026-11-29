import Foundation

/// FT45-01: the plain-text notes `loomd app publish --notes` puts in the
/// manifest. The limits are loomd's (`appupdate.NormalizeNotes`), counted in
/// Unicode scalars like Go counts runes; the manifest is untrusted input, so
/// the Mac checks them again.
public enum AppUpdateNotes {
    public static let maxLines = 30
    public static let maxLineScalars = 80
    /// Lines the confirmation shows before 「查看全部」.
    public static let previewLines = 8

    public static func lines(_ notes: String?) -> [String] {
        guard let notes, !notes.isEmpty else { return [] }
        return notes.components(separatedBy: "\n")
    }

    /// The reason a manifest's notes are refused, nil when usable.
    public static func invalid(_ notes: String) -> String? {
        let lines = lines(notes)
        if lines.count > maxLines { return "更新说明超过 \(maxLines) 行" }
        for (index, line) in lines.enumerated() {
            if line.unicodeScalars.count > maxLineScalars { return "更新说明第 \(index + 1) 行超过 \(maxLineScalars) 个字" }
            if line.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) {
                return "更新说明第 \(index + 1) 行含控制字符"
            }
        }
        return nil
    }
}

/// The notes of the build an in-app update installed, kept in the shell's
/// UserDefaults so 「关于 Argo」 can show them after the relaunch. Keyed by
/// build: a later manual install of another build shows none.
public struct AppUpdateInstalledNotes: Codable, Equatable, Sendable {
    public static let key = "loom.appUpdate.installedNotes"

    public let build: String
    public let notes: String

    /// Called once the new bundle is in place. A package without notes
    /// removes the previous build's.
    public static func save(_ manifest: AppUpdateManifest, defaults: UserDefaults = .standard) {
        guard let notes = manifest.notes, !notes.isEmpty,
              let data = try? JSONEncoder().encode(AppUpdateInstalledNotes(build: manifest.build, notes: notes)) else {
            defaults.removeObject(forKey: key)
            return
        }
        defaults.set(data, forKey: key)
    }

    /// 「本版更新（build N）：」 and the notes, when they belong to `build`.
    public static func about(build: String?, defaults: UserDefaults = .standard) -> String? {
        guard let build,
              let stored = CorruptPreference.decode(AppUpdateInstalledNotes.self, raw: defaults.data(forKey: key),
                                                    key: key, defaults: defaults),
              stored.build == build, AppUpdateNotes.invalid(stored.notes) == nil else { return nil }
        return "本版更新（build \(build)）：\n" + stored.notes
    }
}
