import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// Dev machine CPU architecture, as `uname -m` or Go's GOARCH reports it.
public enum Arch: String, Sendable, Equatable {
    case amd64, arm64

    public init?(uname: String) {
        switch uname {
        case "x86_64", "amd64": self = .amd64
        case "aarch64", "arm64": self = .arm64
        default: return nil
        }
    }

    /// Directory in the bundle: remote/linux-<dir>/.
    public var dir: String { "linux-\(rawValue)" }

    /// Directory in the bundle: local/darwin-<dir>/.
    public var darwinDir: String { "darwin-\(rawValue)" }

    /// Current process architecture, nil for an unknown/malformed `uname`.
    public static var current: Arch? {
        var info = utsname()
        guard uname(&info) == 0 else { return nil }
        let machine = withUnsafeBytes(of: &info.machine) { raw -> String in
            let bytes = raw.prefix { $0 != 0 }
            return String(decoding: bytes, as: UTF8.self)
        }
        return Arch(uname: machine)
    }
}

/// `loomd version --json`, also what the manifest records for the bundled loomd.
public struct LoomdVersion: Codable, Equatable, Sendable {
    public var version: String?
    public var commit: String?
    public var ptyd: Int?
    /// Monotonic build number injected at compile time (LOOM_BUILD). A package
    /// built before the field existed has nil here; every comparison treats
    /// that as 0 (the same rule `loomd version --json` uses).
    public var build: Int?

    public init(version: String?, commit: String?, ptyd: Int?, build: Int? = nil) {
        self.version = version
        self.commit = commit
        self.ptyd = ptyd
        self.build = build
    }

    public var buildNumber: Int { build ?? 0 }
}

/// remote/manifest.json, written by mac/remote.sh.
public struct Manifest: Codable, Equatable, Sendable {
    public struct File: Codable, Equatable, Sendable {
        public var sha256: String
        public var size: Int64?

        public init(sha256: String, size: Int64?) {
            self.sha256 = sha256
            self.size = size
        }
    }

    public var loomd: LoomdVersion?
    /// Keyed by the path under remote/, e.g. `linux-amd64/loomd`.
    public var files: [String: File]

    public init(loomd: LoomdVersion?, files: [String: File]) {
        self.loomd = loomd
        self.files = files
    }

    /// The entry for `key` when its sha256 is well formed.
    public func file(_ key: String) -> File? {
        guard let f = files[key], isHex64(f.sha256) else { return nil }
        return f
    }

    public static func loomdKey(_ arch: Arch) -> String { "\(arch.dir)/argo" }
}

func isHex64(_ s: String) -> Bool {
    s.range(of: "^[0-9a-f]{64}\\z", options: .regularExpression) != nil
}

/// The loomd binaries shipped in Argo.app/Contents/Resources/remote/.
public struct RemoteBundle: Sendable {
    public static let main: RemoteBundle? = RemoteBundle(resources: Bundle.main.resourceURL)

    public let root: URL
    public let manifest: Manifest

    /// Loads remote/manifest.json under `resources`; nil when the app was
    /// built without remote components.
    public init?(resources: URL?) {
        guard let root = resources?.appendingPathComponent("remote", isDirectory: true),
              let data = try? Data(contentsOf: root.appendingPathComponent("manifest.json")),
              let manifest = try? JSONDecoder().decode(Manifest.self, from: data) else { return nil }
        self.root = root
        self.manifest = manifest
    }

    public init(root: URL, manifest: Manifest) {
        self.root = root
        self.manifest = manifest
    }

    /// The bundled file for a manifest key, if it exists and is a plain file.
    public func url(_ key: String) -> URL? {
        guard manifest.file(key) != nil, !key.contains(".."), !key.hasPrefix("/") else { return nil }
        let url = root.appendingPathComponent(key)
        var isDir: ObjCBool = false
        guard FileManager.default.fileExists(atPath: url.path, isDirectory: &isDir), !isDir.boolValue else { return nil }
        return url
    }
}

/// The measured 1.0.15 release cannot finish its first upgrade while an
/// upstream response remains open. Keep it online until the service host
/// installs the new CLI and uses the supported stop/start migration.
enum LoomdFirstMigration {
    static func matches(version: String?, build: Int?, commit: String?) -> Bool {
        guard version == "1.0.15", build == 4251, let commit else { return false }
        let released = "fe55065f217ec532c4a96b500cffcc9edc3f9f84"
        return (12...released.count).contains(commit.count) && released.hasPrefix(commit.lowercased())
    }

    static let notice = LoomdMismatchNotice(
        short: "首次升级需在服务端完成",
        title: "远程上的 Argo 1.0.15（build 4251）首次升级需要在服务端完成。Argo 暂不自动推送，继续使用当前远程服务，终端和 Agent 继续运行。"
            + "迁移前请确认新旧终端协议兼容，再在服务端通过现有构建或安装渠道安装新版 Argo CLI；确认安装后，执行 argo stop，再用新版 CLI 执行 argo serve --daemon，"
            + "并带上原有 --port、--token-file、--link 等启动参数。同协议迁移会保留原终端和 Agent；这一步无需 scp。完成后重新连接 Argo。",
        isDowngrade: false)
}

/// What the page's status bar shows. `short` is the compact bar text; `title`
/// is the full sentence in the hover/tooltip. `isDowngrade` points at the side
/// that is behind: the Mac (true) or the dev machine (false) (K-10).
/// `isReplace` is the same build from another commit, which is only pushed
/// after the user confirms (IN-05).
public struct LoomdMismatchNotice: Equatable, Sendable {
    public var short: String
    public var title: String
    public var isDowngrade: Bool
    public var isReplace: Bool

    public init(short: String, title: String, isDowngrade: Bool, isReplace: Bool = false) {
        self.short = short
        self.title = title
        self.isDowngrade = isDowngrade
        self.isReplace = isReplace
    }
}

/// The bundled loomd and the one running on the dev machine are different
/// builds. `notice` is what the status bar shows when the push does not happen;
/// `upgradeText` is what the progress status names while it does.
public struct LoomdSkew: Equatable, Sendable {
    public var runningBuild: Int
    public var bundledBuild: Int
    public var runningCommit: String?
    public var bundledCommit: String?
    /// The dev machine runs a strictly newer build than this Mac carries:
    /// pushing would take features away from it.
    public var isDowngrade: Bool
    /// IN-05: the same numbered build from another commit, typically pushed
    /// by another Mac built from another branch at the same depth. Pushing it
    /// automatically made two Macs replace each other's loomd on every
    /// connection, so it waits for the user like a downgrade does. Build 0
    /// carries no number and is an ordinary upgrade (the gateway's rule).
    public var isSameBuildConflict: Bool
    /// 「build N（abc1234）→ build M（def5678）」
    public var upgradeText: String

    /// nil when the hello and the bundled loomd are the same build (every
    /// field), so callers can use one comparison for both K-1 and K-4.
    public init?(hello: GatewayHello, bundled: LoomdVersion) {
        if LoomdFirstMigration.matches(version: hello.version, build: hello.build, commit: hello.commit),
           LoomdFirstMigration.matches(version: bundled.version, build: bundled.build, commit: bundled.commit) { return nil }
        guard hello.version != bundled.version || hello.commit != bundled.commit
            || (hello.build ?? 0) != bundled.buildNumber else { return nil }
        runningBuild = hello.build ?? 0
        bundledBuild = bundled.buildNumber
        runningCommit = hello.commit
        bundledCommit = bundled.commit
        isDowngrade = runningBuild > bundledBuild
        isSameBuildConflict = runningBuild == bundledBuild && runningBuild > 0 && hello.commit != bundled.commit
        let from = "build \(runningBuild)（\(Self.short(hello.commit))）"
        let to = "build \(bundledBuild)（\(Self.short(bundled.commit))）"
        upgradeText = "\(from)→ \(to)"
    }

    /// A push waits for the user's explicit confirmation.
    public var needsConfirmation: Bool { isDowngrade || isSameBuildConflict }

    /// Direction-specific text (K-10). The action names the side that must
    /// move, not just "versions differ".
    public var notice: LoomdMismatchNotice { notice(autoInstall: true) }

    /// IN-10: with the host's 「自动升级远程上的 loomd」 off, reconnecting
    /// pushes nothing, so the text names the switch instead. IN-04: the Mac
    /// side says where a newer Argo comes from.
    public func notice(autoInstall: Bool) -> LoomdMismatchNotice {
        if isSameBuildConflict {
            // With automatic upgrades off a reconnect pushes nothing, so
            // there is no 「替换…」 entry, only the switch to turn on.
            return LoomdMismatchNotice(
                short: "Argo 来自另一个提交",
                title: "远程上的 Argo 和这台 Argo 自带的 build 号相同（build \(runningBuild)），但提交不同（\(Self.short(runningCommit)) → \(Self.short(bundledCommit))），多半是另一台 Mac 推送的。Argo 不会自动覆盖；"
                    + (autoInstall ? "确实要换成这台 Mac 自带的版本，点「替换…」" : Self.autoInstallOff),
                isDowngrade: false, isReplace: autoInstall)
        }
        if isDowngrade {
            return LoomdMismatchNotice(
                short: "远程上的 Argo 较新",
                title: "远程上的 Argo（build \(runningBuild)）比这台 Argo 自带的（build \(bundledBuild)）新，请把这台 Mac 上的 Argo 升级到新版本"
                    + "（菜单栏「检查更新…」；远程上没有发布更新包时，向发 Argo 安装包的人要新版，覆盖到「应用程序」）",
                isDowngrade: true)
        }
        if runningBuild < bundledBuild {
            return LoomdMismatchNotice(
                short: "远程上的 Argo 较旧",
                title: "远程上的 Argo（build \(runningBuild)）比这台 Argo 自带的（build \(bundledBuild)）旧，"
                    + (autoInstall ? "请重新连接，让 Argo 把自带的版本推送到远程" : Self.autoInstallOff),
                isDowngrade: false)
        }
        return LoomdMismatchNotice(
            short: "Argo 版本不一致",
            title: "远程上的 Argo 不是这个 Argo 自带的版本，部分快捷键和浏览器功能可能不可用"
                + (autoInstall ? "" : "。" + Self.autoInstallOff),
            isDowngrade: false)
    }

    static let autoInstallOff = "这台远程关闭了自动升级，Argo 不会推送。要升级：菜单「Argo → 管理远程…」选中它点「编辑…」，打开「自动升级远程上的 Argo」后重新连接"

    /// The seven characters the review used in 「abc1234」; unknown when the
    /// gateway sent no commit at all.
    public static func short(_ commit: String?) -> String {
        guard let commit, !commit.isEmpty else { return "未知" }
        return String(commit.prefix(7))
    }

    /// K-4: one call for every hello, so a mid-session change (another Mac
    /// pushed, supervisor rolled back) appears and disappears with the hello.
    public static func notice(hello: GatewayHello, manifest: Manifest?, autoInstall: Bool = true) -> LoomdMismatchNotice? {
        guard let bundled = manifest?.loomd, let skew = LoomdSkew(hello: hello, bundled: bundled) else {
            return nil
        }
        if let rolledBack = rolledBack(hello: hello, manifest: manifest) {
            return LoomdMismatchNotice(
                short: "这个版本已回滚",
                title: "这台 Argo 自带的 Argo（build \(skew.bundledBuild)（\(short(skew.bundledCommit))））在远程上启动失败，已回滚：\(rolledBack.reason.isEmpty ? "原因未知" : rolledBack.reason)。"
                    + "继续使用远程上现有的 build \(skew.runningBuild)，不会再推送这个版本；详情见远程上的 \(RemoteHint.command("logs --component supervise"))，原因排除后执行 \(RemoteHint.command("rollbacks clear")) 再重新连接",
                isDowngrade: false)
        }
        if LoomdFirstMigration.matches(version: hello.version, build: hello.build, commit: hello.commit) {
            return LoomdFirstMigration.notice
        }
        return skew.notice(autoInstall: autoInstall)
    }

    /// IN-06: the dev machine's record for the binary this app would push to
    /// it (matched by sha256 for the hello's architecture), if its supervisor
    /// rolled that binary back.
    public static func rolledBack(hello: GatewayHello, manifest: Manifest?) -> RolledBackLoomd? {
        guard let manifest, let arch = hello.arch.flatMap(Arch.init(uname:)),
              let file = manifest.file(Manifest.loomdKey(arch)) else { return nil }
        return hello.rolledBack.first { $0.sha256 == file.sha256 }
    }
}

/// What the window shows when a push did not install anything. The gateway's
/// own refusal text (「拒绝降级：…」) is the useful part and is shown verbatim,
/// never replaced by a generic wrapper (S-1).
public enum LoomdUpgradeFailure {
    public static func note(_ error: Error, running: String) -> String {
        if let gateway = error as? GatewayError, case .rejected(let text) = gateway, !text.isEmpty {
            return text
        }
        return "Argo 升级失败，继续使用远程上现有的 \(running)：\(error.localizedDescription)"
    }
}

/// api.md v1.14 automatic upgrade: when the loomd behind the gateway is not
/// the one this app carries, push the bundled binary with the `upgrade` op.
public struct UpgradePlan: Equatable, Sendable {
    /// Manifest key of the binary to push (`linux-<arch>/loomd`); nil when
    /// nothing is to be pushed.
    public var key: String?
    public var file: Manifest.File?
    /// The bundled loomd speaks another ptyd protocol, so terminals held by
    /// the running ptyd would no longer be reachable after the upgrade.
    public var ptydConflict = false
    /// Running and bundled loomd differ. Present even when nothing will be
    /// pushed, so the window can keep the mismatch visible in its status bar
    /// instead of returning without a word (S-3).
    public var skew: LoomdSkew?
    /// Shown to the user; none of these stop the running loomd from being used.
    public var notes: [String] = []

    /// The dev machine's supervisor rolled back exactly the binary this app
    /// would push (IN-06): nothing is pushed and the status bar says why.
    public var rolledBack: RolledBackLoomd?

    /// The dev machine runs a newer build, or the same build from another
    /// commit, and the user has not confirmed yet; the caller must ask before
    /// pushing.
    public var needsConfirmation: Bool {
        key != nil && (skew?.needsConfirmation ?? false)
    }

    /// Whether a push may run. A downgrade and a same-build replacement
    /// require the user's explicit confirmation; without it nothing is pushed
    /// and the mismatch stays on the status bar (S-1/S-3, IN-05). The session
    /// calls this before every push, so a test can prove the confirmation is
    /// not skipped.
    public func allowsPush(confirmed: Bool) -> Bool {
        guard key != nil else { return false }
        if skew?.needsConfirmation == true { return confirmed }
        return true
    }

    public init(hello: GatewayHello, manifest: Manifest?, autoInstall: Bool) {
        if let bundled = manifest?.loomd {
            skew = LoomdSkew(hello: hello, bundled: bundled)
        }
        guard autoInstall else { return }
        guard let manifest, let bundled = manifest.loomd else {
            notes.append("这个 Argo 安装包没有自带远程的 Argo，不能自动升级。")
            return
        }
        if LoomdSkew(hello: hello, bundled: bundled) == nil { return }
        guard let arch = hello.arch.flatMap(Arch.init(uname:)) else {
            notes.append("远程架构是 \(hello.arch ?? "未知")，Argo 只自带 x86_64 和 aarch64 的 Argo，不能自动升级。")
            return
        }
        let key = Manifest.loomdKey(arch)
        guard let file = manifest.file(key) else {
            notes.append("安装包里没有 \(arch.dir) 的 Argo，不能自动升级。")
            return
        }
        if let record = hello.rolledBack.first(where: { $0.sha256 == file.sha256 }) {
            rolledBack = record
            return
        }
        if LoomdFirstMigration.matches(version: hello.version, build: hello.build, commit: hello.commit) {
            notes.append(LoomdFirstMigration.notice.title)
            return
        }
        self.key = key
        self.file = file
        if let running = hello.ptyd { ptydConflict = running != bundled.ptyd }
    }
}
