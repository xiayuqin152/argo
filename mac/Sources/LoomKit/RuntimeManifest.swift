import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

public enum Arch: String, Sendable, Equatable {
    case amd64, arm64

    public init?(uname: String) {
        switch uname {
        case "x86_64", "amd64": self = .amd64
        case "aarch64", "arm64": self = .arm64
        default: return nil
        }
    }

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

/// Runtime identity reported by `argo version --json` and the local bundle.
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

/// local/manifest.json, written by mac/local.sh.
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
    /// Keyed by the path under local/, for example `darwin-arm64/argo`.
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
}

func isHex64(_ s: String) -> Bool {
    s.range(of: "^[0-9a-f]{64}\\z", options: .regularExpression) != nil
}
