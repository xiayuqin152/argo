import CryptoKit
import Foundation
import LoomKit
import Security

/// D50 Q2: the Security calls for the in-app update's trust boundary. The
/// decisions themselves live in LoomKit (`AppUpdateSigningPolicy` and
/// `AppUpdateSignaturePolicy`) so Linux `swift test` covers them; this file
/// only reads numbers from the framework.
enum AppUpdateSigning {
    /// The running app's static code object, once.
    private static func selfStaticCode() -> SecStaticCode? {
        var code: SecCode?
        guard SecCodeCopySelf([], &code) == errSecSuccess, let code else { return nil }
        var staticCode: SecStaticCode?
        guard SecCodeCopyStaticCode(code, [], &staticCode) == errSecSuccess, let staticCode else { return nil }
        return staticCode
    }

    /// The flags and certificate chain of the running app.
    static func currentSignature() -> AppUpdateCodeSignature? {
        guard let staticCode = selfStaticCode() else { return nil }
        var information: CFDictionary?
        let status = SecCodeCopySigningInformation(
            staticCode, SecCSFlags(rawValue: kSecCSSigningInformation), &information)
        guard status == errSecSuccess, let dictionary = information as? [String: Any] else { return nil }
        let flags = (dictionary[kSecCodeInfoFlags as String] as? NSNumber)?.uint32Value ?? 0
        let certificates = dictionary[kSecCodeInfoCertificates as String] as? [Any] ?? []
        return AppUpdateCodeSignature(flags: flags, certificateCount: certificates.count)
    }

    /// BG97-02: SHA-256 (lowercase hex) of the leaf certificate that signed
    /// this app, the same digest loomd puts in a manifest's `signer`; nil
    /// for ad-hoc or unreadable. Security lists the leaf first.
    static func currentSigner() -> String? {
        guard let staticCode = selfStaticCode() else { return nil }
        var information: CFDictionary?
        guard SecCodeCopySigningInformation(staticCode, SecCSFlags(rawValue: kSecCSSigningInformation), &information) == errSecSuccess,
              let dictionary = information as? [String: Any],
              let certificates = dictionary[kSecCodeInfoCertificates as String] as? [SecCertificate],
              let leaf = certificates.first else { return nil }
        let der = SecCertificateCopyData(leaf) as Data
        return SHA256.hash(data: der).map { String(format: "%02x", $0) }.joined()
    }

    /// Validates the downloaded bundle against the running app's designated
    /// requirement. Zero statuses mean it is the same signer; a nonzero one is
    /// reported with `SecCopyErrorMessageString` by `AppUpdateSignaturePolicy`.
    static func check(_ app: URL) -> AppUpdateSignatureCheck {
        var requirement: SecRequirement?
        var requirementStatus = errSecParam
        if let staticCode = selfStaticCode() {
            requirementStatus = SecCodeCopyDesignatedRequirement(staticCode, [], &requirement)
        }

        var staticCode: SecStaticCode?
        let staticCodeStatus = SecStaticCodeCreateWithPath(app as CFURL, [], &staticCode)

        var validityStatus = errSecParam
        if requirementStatus == errSecSuccess, staticCodeStatus == errSecSuccess,
           let staticCode, let requirement {
            // `.strictValidate` and `.checkAllArchitectures` cover what the old
            // `codesign --verify --strict` did; `.checkNestedCode` validates
            // the helpers and frameworks inside the bundle. `RestrictSymlinks`
            // is the zero-cost defense the reviewer asked for; network access
            // is off by default (`kSecCSAllowNetworkAccess` is not set).
            let flags = SecCSFlags(rawValue: kSecCSCheckAllArchitectures
                | kSecCSCheckNestedCode
                | kSecCSStrictValidate
                | kSecCSRestrictSymlinks)
            validityStatus = SecStaticCodeCheckValidity(staticCode, flags, requirement)
        }

        let failing = requirementStatus != errSecSuccess ? requirementStatus
            : (staticCodeStatus != errSecSuccess ? staticCodeStatus : validityStatus)
        let detail = failing == errSecSuccess ? nil
            : SecCopyErrorMessageString(failing, nil) as String?
        return AppUpdateSignatureCheck(requirementStatus: requirementStatus,
                                       staticCodeStatus: staticCodeStatus,
                                       validityStatus: validityStatus,
                                       detail: detail)
    }

    /// The reason the running app cannot use in-app updates, or nil. An
    /// unreadable signature is treated like a refusal: it cannot prove a signer.
    static func unavailableReason() -> String? {
        guard let signature = currentSignature() else {
            return "无法读取当前 Argo 的签名信息，不能应用内更新。请手动安装一次本地签名的 Argo 安装包，之后即可应用内更新。"
        }
        return AppUpdateSigningPolicy.refusal(signature)
    }

    /// Used for both the first check after extraction and the re-check of the
    /// staged copy that will actually be swapped in (K-7).
    static func verifyForInstall(_ app: URL) throws {
        if let failure = AppUpdateSignaturePolicy.failure(check(app)) {
            throw AppUpdateSignatureRejected(reason: failure)
        }
    }
}
