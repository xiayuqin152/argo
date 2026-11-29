import Foundation
import XCTest
@testable import LoomKit

/// D50 Q2: ad-hoc detection and the designated-requirement verdict, as pure
/// inputs from the Security framework so they run on Linux.
final class AppUpdateTrustTests: XCTestCase {
    // MARK: Ad-hoc

    func testAdHocIsTheFlagOrAnEmptyCertificateChain() {
        XCTAssertTrue(AppUpdateSigningPolicy.isAdHoc(AppUpdateCodeSignature(flags: 0x0002, certificateCount: 1)),
                      "kSecCodeSignatureAdhoc wins even if a certificate is present")
        XCTAssertTrue(AppUpdateSigningPolicy.isAdHoc(AppUpdateCodeSignature(flags: 0, certificateCount: 0)),
                      "no certificate chain cannot prove a signer")
        XCTAssertFalse(AppUpdateSigningPolicy.isAdHoc(AppUpdateCodeSignature(flags: 0, certificateCount: 1)))
        XCTAssertFalse(AppUpdateSigningPolicy.isAdHoc(AppUpdateCodeSignature(flags: 0x1000, certificateCount: 3)))
    }

    func testAdHocMessageIsTheUserFacingInstruction() {
        XCTAssertEqual(AppUpdateSigningPolicy.adHocMessage,
                       "当前 Argo 是临时签名（ad-hoc）的安装包，不能应用内更新。请从 GitHub Releases 下载正式签名的安装包手动安装，之后即可应用内更新。")
        XCTAssertFalse(AppUpdateSigningPolicy.adHocMessage.contains("CI 构建的都是"))
    }

    /// K-6: an ad-hoc flag and a missing/broken chain are different reasons.
    func testAdHocAndMissingCertificateHaveDifferentReasons() {
        XCTAssertEqual(AppUpdateSigningPolicy.refusal(AppUpdateCodeSignature(flags: 0x0002, certificateCount: 0)),
                       AppUpdateSigningPolicy.adHocMessage)
        XCTAssertEqual(AppUpdateSigningPolicy.refusal(AppUpdateCodeSignature(flags: 0, certificateCount: 0)),
                       AppUpdateSigningPolicy.missingCertificateMessage)
        XCTAssertNil(AppUpdateSigningPolicy.refusal(AppUpdateCodeSignature(flags: 0, certificateCount: 1)))
    }

    // MARK: Designated requirement

    func testMatchingSignerPasses() {
        XCTAssertNil(AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: 0, validityStatus: 0)))
    }

    func testDifferentSignerIsRejectedWithTheReadableStatus() {
        let failure = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: 0, validityStatus: -67050,
                                    detail: "code failed to satisfy specified code requirement(s)"))
        guard let failure else { return XCTFail("a validity failure must be rejected") }
        XCTAssertTrue(failure.hasPrefix("新版本的签名者与当前 Argo 不同，已拒绝。旧版本保持不变。"), failure)
        XCTAssertTrue(failure.contains("code failed to satisfy specified code requirement(s)"), failure)
        XCTAssertTrue(failure.contains("OSStatus -67050"), failure)
    }

    func testUnreadableRequirementsAndBundlesFailClosed() {
        let noRequirement = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: -67062, staticCodeStatus: 0, validityStatus: 0,
                                    detail: "The specified item could not be found in the keychain."))
        XCTAssertTrue(noRequirement?.contains("无法读取当前 Argo 的签名要求") ?? false, noRequirement ?? "nil")

        let noBundle = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: -67062, validityStatus: 0))
        XCTAssertTrue(noBundle?.contains("无法读取新版本的代码签名") ?? false, noBundle ?? "nil")
        XCTAssertTrue(noBundle?.contains("OSStatus -67062") ?? false, noBundle ?? "nil")
    }

    /// Even if the framework returns no readable message, the numeric OSStatus
    /// is still named.
    func testMissingDetailStillNamesTheStatus() {
        let failure = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: 0, validityStatus: -1))
        XCTAssertTrue(failure?.contains("OSStatus -1") ?? false, failure ?? "nil")
    }

    /// K-6: only `errSecCSReqFailed` is the signer mismatch. An unsigned or
    /// damaged bundle must not send the user to look at signing identities.
    func testValidityStatusPicksTheRightReason() {
        let unsigned = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: 0,
                                    validityStatus: AppUpdateSignaturePolicy.unsigned))
        XCTAssertTrue(unsigned?.hasPrefix("新版本没有代码签名，已拒绝。") ?? false, unsigned ?? "nil")

        let damaged = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: 0,
                                    validityStatus: AppUpdateSignaturePolicy.badResource))
        XCTAssertTrue(damaged?.hasPrefix("新版本的代码签名不完整或不合规，已拒绝。") ?? false, damaged ?? "nil")
        XCTAssertFalse(damaged?.contains("签名者与当前 Argo 不同") ?? true)

        let other = AppUpdateSignaturePolicy.failure(
            AppUpdateSignatureCheck(requirementStatus: 0, staticCodeStatus: 0, validityStatus: -12345))
        XCTAssertTrue(other?.hasPrefix("新版本的代码签名不完整或不合规，已拒绝。") ?? false, other ?? "nil")
    }
}
