import Foundation

/// What the AppKit shell read from Security about one code object. Keeping the
/// numbers here lets the decision run in `swift test` on Linux, where the
/// Security framework does not exist.
public struct AppUpdateCodeSignature: Equatable, Sendable {
    /// `kSecCodeInfoFlags` (a `SecCodeSignatureFlags` bit set).
    public var flags: UInt32
    /// Number of certificates in the signature's chain (`kSecCodeInfoCertificates`).
    public var certificateCount: Int

    public init(flags: UInt32, certificateCount: Int) {
        self.flags = flags
        self.certificateCount = certificateCount
    }
}

/// D50 Q2: an ad-hoc-signed Argo cannot prove who signed a new package, so
/// in-app updates are refused until the user installs a locally signed build.
public enum AppUpdateSigningPolicy {
    /// `kSecCodeSignatureAdhoc` (CSCommon.h).
    public static let adHocFlag: UInt32 = 0x0002

    /// IN-03: ad-hoc packages (such as manual unsigned validation builds) cannot
    /// prove their signer; direct users to install a signed GitHub Release once.
    public static let adHocMessage =
        "当前 Argo 是临时签名（ad-hoc）的安装包，不能应用内更新。请从 GitHub Releases 下载正式签名的安装包手动安装，之后即可应用内更新。"
    public static let missingCertificateMessage =
        "当前 Argo 没有可用的签名证书，不能应用内更新。请从 GitHub Releases 下载正式签名的 Argo 安装包手动安装，之后即可应用内更新。"

    /// IN-03: the signing line in 「关于 Argo」, so a user can tell which kind
    /// of package is installed before an update fails. nil: unreadable.
    public static func aboutLine(_ signature: AppUpdateCodeSignature?) -> String {
        guard let signature else { return "签名：无法读取，不能应用内更新。" }
        if signature.flags & adHocFlag != 0 {
            return "签名：临时签名（ad-hoc）。不能应用内更新；每次手动换包后，macOS 可能要求重新授权辅助功能、屏幕录制等隐私权限。"
        }
        if signature.certificateCount == 0 { return "签名：没有证书链，不能应用内更新。" }
        return "签名：正式签名，可以应用内更新。"
    }

    public static func isAdHoc(_ signature: AppUpdateCodeSignature) -> Bool {
        signature.flags & adHocFlag != 0 || signature.certificateCount == 0
    }

    /// K-6: an ad-hoc flag and a missing/broken certificate chain are both
    /// refusals, but the user-facing reason differs.
    public static func refusal(_ signature: AppUpdateCodeSignature) -> String? {
        if signature.flags & adHocFlag != 0 { return adHocMessage }
        if signature.certificateCount == 0 { return missingCertificateMessage }
        return nil
    }
}

/// The three Security statuses the app collected while validating a downloaded
/// bundle against the running app's designated requirement (D50 Q2). Zero is
/// `errSecSuccess`.
public struct AppUpdateSignatureCheck: Equatable, Sendable {
    /// `SecCodeCopySelf` → `SecCodeCopyStaticCode` → `SecCodeCopyDesignatedRequirement`.
    public var requirementStatus: Int32
    /// `SecStaticCodeCreateWithPath` for the downloaded app.
    public var staticCodeStatus: Int32
    /// `SecStaticCodeCheckValidity(downloaded, flags, currentRequirement)`.
    public var validityStatus: Int32
    /// `SecCopyErrorMessageString` for the first failing status, when readable.
    public var detail: String?

    public init(requirementStatus: Int32, staticCodeStatus: Int32, validityStatus: Int32,
                detail: String? = nil) {
        self.requirementStatus = requirementStatus
        self.staticCodeStatus = staticCodeStatus
        self.validityStatus = validityStatus
        self.detail = detail
    }
}

public enum AppUpdateSignaturePolicy {
    // CSCommon.h statuses, kept here so the pure policy can name the reason
    // without importing Security on Linux.
    public static let requirementFailed: Int32 = -67050 // errSecCSReqFailed
    public static let unsigned: Int32 = -67062        // errSecCSUnsigned
    public static let badResource: Int32 = -67054     // errSecCSBadResource

    /// nil when the downloaded bundle satisfies the running app's designated
    /// requirement; otherwise the Chinese reason shown instead of installing.
    /// K-6: only `errSecCSReqFailed` means "different signer"; an unsigned or
    /// damaged bundle gets its own reason.
    public static func failure(_ check: AppUpdateSignatureCheck) -> String? {
        let status: Int32
        let message: String
        if check.requirementStatus != 0 {
            status = check.requirementStatus
            message = "无法读取当前 Argo 的签名要求，已拒绝更新。旧版本保持不变。"
        } else if check.staticCodeStatus != 0 {
            status = check.staticCodeStatus
            message = "无法读取新版本的代码签名，已拒绝。旧版本保持不变。"
        } else if check.validityStatus == requirementFailed {
            status = check.validityStatus
            message = "新版本的签名者与当前 Argo 不同，已拒绝。旧版本保持不变。"
        } else if check.validityStatus == unsigned {
            status = check.validityStatus
            message = "新版本没有代码签名，已拒绝。旧版本保持不变。"
        } else if check.validityStatus != 0 {
            status = check.validityStatus
            message = "新版本的代码签名不完整或不合规，已拒绝。旧版本保持不变。"
        } else {
            return nil
        }
        let detail = check.detail?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let suffix = detail.isEmpty ? "OSStatus \(status)" : "\(detail)（OSStatus \(status)）"
        return "\(message)（\(suffix)）"
    }
}

/// A downloaded package whose signature does not satisfy the running app's
/// designated requirement. Typed so the controller can remember the exact
/// `(host, sha256)` and try another source (K-2).
public struct AppUpdateSignatureRejected: Error, Equatable, LocalizedError, Sendable {
    public let reason: String

    public init(reason: String) {
        self.reason = reason
    }

    public var errorDescription: String? { reason }
}
