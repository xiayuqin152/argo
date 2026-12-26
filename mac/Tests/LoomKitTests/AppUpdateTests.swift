import Foundation
#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif
import XCTest
@testable import LoomKit

final class AppUpdateTests: XCTestCase {
    private let sha = String(repeating: "a", count: 64)

    private func manifest(arch: String = "amd64", build: String = "101", version: String = "0.1.0",
                          commit: String? = "abc123def456", size: Int64 = 1024,
                          sha256: String? = nil,
                          file: String = "Argo-macos-amd64-x.zip") -> AppUpdateManifest {
        AppUpdateManifest(arch: arch, build: build, version: version, commit: commit,
                          size: size, sha256: sha256 ?? sha, publishedAt: "2026-11-04T12:00:00Z", file: file)
    }

    private let offerHost = UUID(uuidString: "33333333-3333-3333-3333-333333333333")!

    private func offer(_ build: String, host: String = "SG", version: String = "0.1.0") -> AppUpdateOffer {
        AppUpdateOffer(hostID: offerHost, hostName: host,
                       manifest: manifest(build: build, version: version))
    }

    // MARK: Manifest

    func testExplicitHostOfferCanDownloadWithoutBecomingABackgroundProvider() {
        let automatic = offer("101")
        XCTAssertTrue(automatic.allowsDownload(providerEnabled: true))
        XCTAssertFalse(automatic.allowsDownload(providerEnabled: false), "turning a provider off revokes background offers")
        let selected = AppUpdateOffer(hostID: offerHost, hostName: "SG", manifest: manifest(), explicitlyRequested: true)
        XCTAssertTrue(selected.allowsDownload(providerEnabled: false), "the user chose this remote and confirms this download")
        XCTAssertFalse(offer("102", host: "other").allowsDownload(providerEnabled: false), "a manual choice does not authorize another offer")
    }

    func testManifestAcceptsThePublishedShape() {
        XCTAssertNil(manifest().validate(arch: "amd64"))
        XCTAssertNil(manifest(arch: "arm64", commit: nil, file: "Argo-macos-arm64.zip").validate(arch: "arm64"))
    }

    func testManifestRejectsUntrustedFields() {
        let cases: [(String, AppUpdateManifest)] = [
            ("arch", manifest(arch: "arm64")),
            ("build", manifest(build: "101.a")),
            ("empty build", manifest(build: "")),
            ("four components", manifest(build: "1.2.3.4")),
            ("version", manifest(version: " ")),
            ("control in version", manifest(version: "0.1\u{0007}")),
            ("commit", manifest(commit: "abc def")),
            ("sha short", AppUpdateManifest(arch: "amd64", build: "1", version: "0.1", commit: nil,
                                            size: 1, sha256: "abc", publishedAt: "2026-11-04T12:00:00Z",
                                            file: "a.zip")),
            ("sha upper", AppUpdateManifest(arch: "amd64", build: "1", version: "0.1", commit: nil,
                                            size: 1, sha256: String(repeating: "A", count: 64),
                                            publishedAt: "2026-11-04T12:00:00Z", file: "a.zip")),
            ("size", manifest(size: 0)),
            ("oversize", manifest(size: AppUpdateManifest.maxBytes + 1)),
            ("date", AppUpdateManifest(arch: "amd64", build: "1", version: "0.1", commit: nil,
                                       size: 1, sha256: sha, publishedAt: "yesterday", file: "a.zip")),
            ("path", manifest(file: "../escape.zip")),
            ("not zip", manifest(file: "Argo.dmg")),
            ("empty file", manifest(file: "")),
        ]
        for (name, value) in cases {
            XCTAssertNotNil(value.validate(arch: "amd64"), name)
        }
    }

    // MARK: Version comparison

    func testBuildComparisonIsNumericPerComponent() {
        XCTAssertTrue(AppUpdateVersion.isNewer("10", than: "9"))
        XCTAssertTrue(AppUpdateVersion.isNewer("1000", than: "999"))
        XCTAssertTrue(AppUpdateVersion.isNewer("2", than: "1.9"))
        XCTAssertTrue(AppUpdateVersion.isNewer("1.10", than: "1.9"))
        XCTAssertTrue(AppUpdateVersion.isNewer("1.2.10", than: "1.2.9"))
        XCTAssertFalse(AppUpdateVersion.isNewer("9", than: "10"))
        XCTAssertFalse(AppUpdateVersion.isNewer("1.0", than: "1"))
        XCTAssertFalse(AppUpdateVersion.isNewer("1.2", than: "1.2.0"))
        XCTAssertFalse(AppUpdateVersion.isNewer("abc", than: "1"))
        XCTAssertFalse(AppUpdateVersion.isNewer("2", than: "not a build"))
    }

    func testShortVersionComparisonIsNumeric() {
        XCTAssertTrue(AppUpdateVersion.isNewerVersion("0.10.0", than: "0.9.0"))
        XCTAssertTrue(AppUpdateVersion.isNewerVersion("1.0", than: "0.99.99"))
        XCTAssertFalse(AppUpdateVersion.isNewerVersion("0.9.0", than: "0.10.0"))
        XCTAssertTrue(AppUpdateVersion.isNewerVersion("beta", than: "alpha"))
    }

    func testValidBuildAndCommit() {
        XCTAssertTrue(AppUpdateVersion.valid("1"))
        XCTAssertTrue(AppUpdateVersion.valid("1.2.3"))
        XCTAssertFalse(AppUpdateVersion.valid("1."))
        XCTAssertFalse(AppUpdateVersion.valid(".1"))
        XCTAssertFalse(AppUpdateVersion.valid(""))
        XCTAssertTrue(AppUpdateVersion.validCommit("557ac640"))
        XCTAssertFalse(AppUpdateVersion.validCommit("has space"))
        XCTAssertFalse(AppUpdateVersion.validCommit(""))
    }

    // MARK: Offer choice

    func testNewestOfferWins() {
        let offers = [offer("110", host: "B"), offer("120", host: "A"), offer("105", host: "C")]
        guard case .offer(let best) = AppUpdatePick.decide(offers, currentBuild: "100") else {
            return XCTFail("expected one offer")
        }
        XCTAssertEqual(best.manifest.build, "120")
        XCTAssertEqual(best.hostName, "A")
    }

    func testOfferAtOrBelowCurrentBuildIsIgnored() {
        let offers = [offer("100"), offer("99")]
        XCTAssertEqual(AppUpdatePick.decide(offers, currentBuild: "100"), .none)
    }

    func testSameBuildPrefersHigherShortVersion() {
        let a = AppUpdateOffer(hostID: UUID(), hostName: "A", manifest: manifest(build: "120", version: "0.2.0"))
        let b = AppUpdateOffer(hostID: UUID(), hostName: "B", manifest: manifest(build: "120", version: "0.1.9"))
        guard case .offer(let best) = AppUpdatePick.decide([b, a], currentBuild: "100") else {
            return XCTFail("equal commits are not a conflict")
        }
        XCTAssertEqual(best.hostName, "A")
    }

    // MARK: D50 Q2: one build, different commits

    private func offer(_ build: String, host: String, commit: String?) -> AppUpdateOffer {
        AppUpdateOffer(hostID: UUID(), hostName: host,
                       manifest: manifest(build: build, commit: commit))
    }

    func testSameTopBuildWithDifferentCommitsIsAConflict() {
        let offers = [
            offer("150", host: "SG 远程", commit: "abc1234def"),
            offer("150", host: "S2 远程", commit: "def5678abc"),
            offer("140", host: "old", commit: "zzz9999"),
        ]
        guard case .conflict(let conflicted) = AppUpdatePick.decide(offers, currentBuild: "100") else {
            return XCTFail("expected a conflict")
        }
        XCTAssertEqual(conflicted.map(\.hostName), ["S2 远程", "SG 远程"], "deterministic host order")
        XCTAssertTrue(conflicted.allSatisfy { $0.manifest.build == "150" })
        if case .offer = AppUpdatePick.decide(offers, currentBuild: "100") {
            XCTFail("a conflict never yields an installable offer")
        }
    }

    func testSameBuildAndCommitIsStillAnOffer() {
        let offers = [
            offer("150", host: "B", commit: "abc1234"),
            offer("150", host: "A", commit: "ABC1234"),
        ]
        guard case .offer(let best) = AppUpdatePick.decide(offers, currentBuild: "100") else {
            return XCTFail("one commit (case-insensitive) is not a conflict")
        }
        XCTAssertEqual(best.hostName, "A")
    }

    func testConflictTextNamesEveryHostAndItsCommit() {
        let offers = [offer("150", host: "SG 远程", commit: "abc1234def"),
                      offer("150", host: "S2 远程", commit: "def5678abc")]
        let text = AppUpdateConflict.message(offers)
        XCTAssertTrue(text.contains("这几台远程发布了同一个 build 但提交不同，请在其中一台重新发布后再更新。"), text)
        XCTAssertTrue(text.contains("SG 远程：build 150，提交 abc1234"), text)
        XCTAssertTrue(text.contains("S2 远程：build 150，提交 def5678"), text)
    }

    func testConflictIsNotAnInstallablePhase() {
        var flow = AppUpdateFlow()
        XCTAssertTrue(flow.apply(.checkStarted))
        let offers = [offer("150", host: "A", commit: "aaa1111"), offer("150", host: "B", commit: "bbb2222")]
        XCTAssertTrue(flow.apply(.foundConflict(offers)))
        XCTAssertEqual(flow.phase, .conflict(offers))
        XCTAssertNil(flow.pendingOffer)
        XCTAssertFalse(flow.busy)
        XCTAssertFalse(flow.apply(.confirmationStarted), "there is nothing to confirm")
        XCTAssertTrue(flow.apply(.checkStarted), "a republish can be checked again")
    }

    // MARK: K-2: same build/commit, different sha256

    private func packagedOffer(_ build: String, host: String, commit: String, sha: String) -> AppUpdateOffer {
        AppUpdateOffer(hostID: UUID(), hostName: host,
                       manifest: manifest(build: build, commit: commit, sha256: String(repeating: sha, count: 64)))
    }

    func testSameBuildSameCommitDifferentShaFallsBackAfterARejection() {
        let a = packagedOffer("150", host: "A", commit: "abc1234", sha: "a")
        let b = packagedOffer("150", host: "B", commit: "abc1234", sha: "b")
        let offers = [b, a]
        guard case .offer(let first) = AppUpdatePick.decide(offers, currentBuild: "100") else {
            return XCTFail("same commit is not a conflict")
        }
        XCTAssertEqual(first.hostName, "A", "deterministic first source")
        let rejectedA = AppUpdatePackageKey(hostID: a.hostID, sha256: a.manifest.sha256)
        guard case .offer(let second) = AppUpdatePick.decide(offers, currentBuild: "100", rejected: [rejectedA]) else {
            return XCTFail("the other source of the same build must be tried")
        }
        XCTAssertEqual(second.hostName, "B")
        let rejectedB = AppUpdatePackageKey(hostID: b.hostID, sha256: b.manifest.sha256)
        guard case .allRejected(let left) = AppUpdatePick.decide(offers, currentBuild: "100", rejected: [rejectedA, rejectedB]) else {
            return XCTFail("all sources rejected must be reported")
        }
        XCTAssertEqual(Set(left.map(\.hostName)), ["A", "B"])
    }

    func testAllRejectedMessageNamesTheBuildAndHosts() {
        let offers = [packagedOffer("150", host: "A", commit: "abc1234", sha: "a"),
                      packagedOffer("150", host: "B", commit: "abc1234", sha: "b")]
        let text = AppUpdateRejection.message(offers)
        XCTAssertTrue(text.contains("这几台远程提供的 build 150 都不是由当前 Argo 的签名者签名的，请在签名一致的远程上重新发布。"), text)
        XCTAssertTrue(text.contains("A：build 150，提交 abc1234"), text)
        XCTAssertTrue(text.contains("B：build 150，提交 abc1234"), text)
    }

    func testRejectedPhaseIsNotInstallableAndStillAllowsRecheck() {
        let offers = [packagedOffer("150", host: "A", commit: "abc1234", sha: "a")]
        var flow = AppUpdateFlow()
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.foundRejected(offers)))
        XCTAssertEqual(flow.phase, .rejected(offers))
        XCTAssertNil(flow.pendingOffer)
        XCTAssertFalse(flow.busy)
        XCTAssertFalse(flow.apply(.confirmationStarted))
        XCTAssertTrue(flow.apply(.checkStarted), "a republish can be checked again")
    }

    /// K-2: a signature rejection is classified separately so the controller
    /// can remember the exact (host, sha256) and try the next source.
    func testSignatureRejectionIsClassifiedAndCarriesTheReason() {
        let wrong = AppUpdateSignatureRejected(reason: "新版本的签名者与当前 Argo 不同，已拒绝。旧版本保持不变。")
        XCTAssertEqual(AppUpdateErrorClassifier.classify(wrong),
                       .signatureRejected("新版本的签名者与当前 Argo 不同，已拒绝。旧版本保持不变。"))
    }

    // MARK: C1-03: the reconfirm flag belongs to one call

    private var someOffer: AppUpdateOffer { offer("150", host: "SG", commit: "abc1234") }

    /// A stale-package requeue carries `reconfirm` on its own intent. If that
    /// check returns early, the next automatic check is a fresh `.automatic`
    /// intent and must never open the install sheet.
    func testAutomaticCheckNeverReopensTheConfirmationSheet() {
        let requeued = AppUpdateCheckIntent(manual: true, reconfirm: true)
        XCTAssertTrue(AppUpdateConfirmationPolicy.opensSheet(
            for: requeued, decision: .offer(someOffer)))
        XCTAssertFalse(AppUpdateConfirmationPolicy.opensSheet(
            for: .automatic, decision: .offer(someOffer)),
            "a dropped requeue cannot leak into a later automatic check")
        XCTAssertFalse(AppUpdateConfirmationPolicy.opensSheet(
            for: AppUpdateCheckIntent(manual: true), decision: .offer(someOffer)),
            "a plain manual check only updates the menu row")
        XCTAssertTrue(AppUpdateConfirmationPolicy.opensSheet(
            for: AppUpdateCheckIntent(manual: true), decision: .conflict([someOffer, someOffer])))
        XCTAssertFalse(AppUpdateConfirmationPolicy.opensSheet(
            for: .automatic, decision: .none))
    }

    /// The controller must not keep the flag in instance state. This is the
    /// exact regression the reviewer found; the source check fails if a
    /// `reconfirmAfterCheck` variable comes back.
    func testTheControllerHasNoStickyReconfirmationState() throws {
        let mac = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let candidates = [
            mac.appendingPathComponent("Sources/Loom/AppUpdateCenter.swift"),
            URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
                .appendingPathComponent("Sources/Loom/AppUpdateCenter.swift"),
        ]
        guard let source = candidates.lazy.compactMap({ try? String(contentsOf: $0, encoding: .utf8) }).first else {
            throw XCTSkip("AppUpdateCenter.swift not found next to the test bundle")
        }
        XCTAssertFalse(source.contains("reconfirmAfterCheck"),
                       "reconfirm must travel as a check()/runCheck() parameter, not as instance state")
        XCTAssertTrue(source.contains("func check(manual: Bool, reconfirm: Bool = false, requestedHost: UUID? = nil)"), source)
        XCTAssertTrue(source.contains("AppUpdateConfirmationPolicy.opensSheet"), source)
    }

    // MARK: C1-04: cancel is not a failure

    func testCancellingADownloadReturnsToIdleWithoutFailure() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(someOffer))
        flow.apply(.confirmationStarted)
        flow.apply(.confirmed)
        flow.apply(.downloadStarted)
        XCTAssertTrue(flow.apply(.installCancelled))
        XCTAssertEqual(flow.phase, .idle)
        XCTAssertNil(flow.pendingOffer)
        XCTAssertFalse(flow.busy)
    }

    func testCancellingDuringVerificationAlsoReturnsToIdle() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(someOffer))
        flow.apply(.confirmationStarted)
        flow.apply(.confirmed)
        flow.apply(.downloadStarted)
        flow.apply(.downloadFinished)
        XCTAssertEqual(flow.phase, .verifying(manifest: someOffer.manifest))
        XCTAssertTrue(flow.apply(.installCancelled))
        XCTAssertEqual(flow.phase, .idle)
    }

    /// Once the replacement starts the button is gone; a late cancellation
    /// cannot move the state backwards.
    func testCancellationIsIgnoredOnceReplacing() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(someOffer))
        flow.apply(.confirmationStarted)
        flow.apply(.confirmed)
        flow.apply(.downloadStarted)
        flow.apply(.downloadFinished)
        flow.apply(.verifySucceeded)
        XCTAssertEqual(flow.phase, .installing(manifest: someOffer.manifest))
        XCTAssertFalse(flow.apply(.installCancelled))
        XCTAssertEqual(flow.phase, .installing(manifest: someOffer.manifest))
    }

    func testCancellationIsClassifiedSeparatelyFromFailure() {
        XCTAssertEqual(AppUpdateErrorClassifier.classify(CancellationError()), .cancelled)
        XCTAssertEqual(AppUpdateErrorClassifier.classify(AppUpdateStalePackage()), .stalePackage)
        let relaunch = AppUpdateRelaunchFailure(reason: "权限不足")
        XCTAssertEqual(AppUpdateErrorClassifier.classify(relaunch),
                       .relaunchFailed(relaunch.errorDescription ?? ""))
        XCTAssertEqual(AppUpdateErrorClassifier.classify(GatewayError.network("断开")),
                       .failed(GatewayError.network("断开").localizedDescription))
    }

    // MARK: Flow

    func testFlowRunsTheWholeInstallInOrder() {
        var flow = AppUpdateFlow()
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.found(offer("150"))))
        XCTAssertEqual(flow.pendingOffer?.manifest.build, "150")
        XCTAssertFalse(flow.apply(.downloadStarted), "found alone must never download")
        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertTrue(flow.busy, "checks are blocked while the confirmation is open")
        XCTAssertFalse(flow.apply(.downloadStarted), "only confirmed may download")
        XCTAssertTrue(flow.apply(.confirmed))
        XCTAssertTrue(flow.apply(.downloadStarted))
        XCTAssertTrue(flow.apply(.downloadProgress(0.5)))
        XCTAssertEqual(flow.phase, .downloading(manifest: offer("150").manifest, progress: 0.5))
        XCTAssertTrue(flow.apply(.downloadFinished))
        XCTAssertFalse(flow.blocksTermination)
        XCTAssertTrue(flow.apply(.verifySucceeded))
        XCTAssertTrue(flow.blocksTermination, "quitting while the bundle is being moved must be refused")
        XCTAssertTrue(flow.apply(.installSucceeded))
        guard case .relaunching = flow.phase else { return XCTFail("phase \(flow.phase)") }
        XCTAssertTrue(flow.busy)
        XCTAssertFalse(flow.blocksTermination, "after the move the app may quit and relaunch")
        XCTAssertTrue(flow.apply(.reset))
        XCTAssertEqual(flow.phase, .idle)
    }

    func testFlowIgnoresOutOfOrderEvents() {
        var flow = AppUpdateFlow()
        XCTAssertFalse(flow.apply(.downloadStarted))
        XCTAssertFalse(flow.apply(.downloadProgress(0.4)))
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertFalse(flow.apply(.downloadStarted))
        XCTAssertFalse(flow.apply(.checkStarted), "a second check while one is running")
        XCTAssertTrue(flow.apply(.found(offer("150"))))
        XCTAssertTrue(flow.apply(.checkStarted), "a later check may refresh an offer")
        XCTAssertTrue(flow.apply(.found(offer("150"))))
        XCTAssertFalse(flow.apply(.downloadStarted))
        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertTrue(flow.apply(.confirmed))
        XCTAssertTrue(flow.apply(.downloadStarted))
        XCTAssertFalse(flow.apply(.checkedUpToDate(Date())), "a late check reply must not overwrite downloading")
        XCTAssertTrue(flow.apply(.downloadFinished))
        XCTAssertTrue(flow.apply(.failed("sha256 不一致")))
        XCTAssertEqual(flow.phase, .failed("sha256 不一致"))
        XCTAssertFalse(flow.apply(.verifySucceeded), "a finished update cannot advance from failed")
        XCTAssertTrue(flow.apply(.checkStarted), "a failed update can be retried")
    }

    func testProgressIsClamped() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(offer("150")))
        flow.apply(.confirmationStarted)
        flow.apply(.confirmed)
        flow.apply(.downloadStarted)
        flow.apply(.downloadProgress(-2))
        XCTAssertEqual(flow.phase, .downloading(manifest: offer("150").manifest, progress: 0))
        flow.apply(.downloadProgress(9))
        XCTAssertEqual(flow.phase, .downloading(manifest: offer("150").manifest, progress: 1))
    }

    // MARK: Bundle validation

    private func facts(actualID: String? = "dev.loom.Loom",
                       actualBuild: String? = "150", actualVersion: String? = "0.1.0") -> AppUpdateBundleFacts {
        AppUpdateBundleFacts(expectedBundleID: "dev.loom.Loom", actualBundleID: actualID,
                             expectedVersion: "0.1.0", actualVersion: actualVersion,
                             expectedBuild: "150", actualBuild: actualBuild)
    }

    func testFoundNeverStartsDownloadingUntilConfirmed() {
        var flow = AppUpdateFlow()
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.found(offer("150"))))
        XCTAssertEqual(flow.phase, .available(offer("150")))
        XCTAssertFalse(flow.apply(.downloadStarted))
        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertEqual(flow.phase, .confirming(offer("150")))
        XCTAssertTrue(flow.busy)
        XCTAssertTrue(flow.apply(.confirmed))
        XCTAssertEqual(flow.phase, .confirmed(offer("150")))
        XCTAssertTrue(flow.apply(.downloadStarted))
    }

    func testCancelReturnsToAvailableWithNoSideEffects() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(offer("150")))
        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertTrue(flow.apply(.cancelled))
        XCTAssertEqual(flow.phase, .available(offer("150")))
        XCTAssertEqual(flow.pendingOffer, offer("150"))
        XCTAssertFalse(flow.busy)
        XCTAssertFalse(flow.apply(.downloadStarted), "a cancelled confirmation cannot install")
    }

    func testFailedCheckKeepsTheExistingOffer() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(offer("150")))
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.checkFailed("SG：连接超时")))
        XCTAssertEqual(flow.phase, .failed("SG：连接超时"))
        XCTAssertEqual(flow.pendingOffer, offer("150"), "the menu entry must survive a failed check")
        XCTAssertFalse(flow.busy)
    }

    func testDefinitiveEmptyCheckClearsTheOffer() {
        var flow = AppUpdateFlow()
        flow.apply(.checkStarted)
        flow.apply(.found(offer("150")))
        flow.apply(.checkStarted)
        XCTAssertTrue(flow.apply(.checkedUpToDate(Date())))
        XCTAssertNil(flow.pendingOffer)
    }

    func testCheckResultOnlyCountsDefinitiveAnswers() {
        var result = AppUpdateCheckResult(failures: ["SG：连接超时"])
        XCTAssertFalse(result.definitive, "a timeout is not an answer")
        XCTAssertEqual(result.decide(currentBuild: "100"), .none)

        let host = UUID(uuidString: "44444444-4444-4444-4444-444444444444")!
        result.answeredHosts.insert(host) // a 404: definitive, no package
        XCTAssertTrue(result.definitive)
        XCTAssertEqual(result.publishedPackages, 0)
        XCTAssertEqual(result.decide(currentBuild: "100"), .none)

        result.publishedPackages += 1
        result.offers.append(AppUpdateOffer(hostID: host, hostName: "SG", manifest: manifest(build: "150")))
        guard case .offer(let best) = result.decide(currentBuild: "100") else {
            return XCTFail("expected an offer")
        }
        XCTAssertEqual(best.manifest.build, "150")
        XCTAssertEqual(result.decide(currentBuild: "150"), .none, "equal build is not newer")
    }

    func testRetryPolicyBacksOffAndResets() {
        var policy = AppUpdateRetryPolicy()
        let t0 = Date(timeIntervalSince1970: 1_000_000)
        XCTAssertEqual(policy.failed(now: t0), 30)
        XCTAssertFalse(policy.ready(at: t0.addingTimeInterval(29)))
        XCTAssertTrue(policy.ready(at: t0.addingTimeInterval(30)))
        XCTAssertEqual(policy.failed(now: t0), 60)
        XCTAssertEqual(policy.failed(now: t0), 120)
        XCTAssertEqual(policy.failures, 3)
        policy.succeeded()
        XCTAssertEqual(policy.failures, 0)
        XCTAssertTrue(policy.ready(at: t0))
    }

    func testPartialProviderFailureRetainsOnlyAnUnansweredQueriedOffer() {
        let previous = offer("150")
        let other = UUID()
        var partial = AppUpdateCheckResult(answeredHosts: [other], failures: ["SG：连接超时"])
        partial.retainUnanswered(previous, queriedHosts: [offerHost, other])
        XCTAssertEqual(partial.decide(currentBuild: "100"), .offer(previous))

        var withdrawn = AppUpdateCheckResult(answeredHosts: [offerHost, other])
        withdrawn.retainUnanswered(previous, queriedHosts: [offerHost, other])
        XCTAssertEqual(withdrawn.decide(currentBuild: "100"), .none, "a definitive 404 withdraws that provider's old offer")

        var removed = AppUpdateCheckResult(answeredHosts: [other])
        removed.retainUnanswered(previous, queriedHosts: [other])
        XCTAssertEqual(removed.decide(currentBuild: "100"), .none, "a disabled or removed source is not retained")

        let replacement = offer("160")
        var answered = AppUpdateCheckResult(answeredHosts: [offerHost], offers: [replacement])
        answered.retainUnanswered(previous, queriedHosts: [offerHost])
        XCTAssertEqual(answered.offers, [replacement])
    }

    func testSettingsCheckRequestsAnUpdateConfirmation() throws {
        let source = try LoomSource.read("LoomWindow.swift")
        let handler = try LoomSource.slice(source, from: "case \"checkAppUpdate\":", to: "case \"hostMetrics\":")
        XCTAssertTrue(handler.contains("check(manual: true, reconfirm: true, requestedHost:"), "the settings button must present the found update")
    }

    func testDigestMatchesAndRejects() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("app-update-digest-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let file = dir.appendingPathComponent("abc")
        try Data("abc".utf8).write(to: file)
        let abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        XCTAssertTrue(try AppUpdateDigest.matches(file: file, expected: abc))
        XCTAssertTrue(try AppUpdateDigest.matches(file: file, expected: abc.uppercased()))
        XCTAssertFalse(try AppUpdateDigest.matches(file: file, expected: String(repeating: "0", count: 64)))
        XCTAssertFalse(try AppUpdateDigest.matches(file: file, expected: "not-a-digest"))
        let other = dir.appendingPathComponent("other")
        try Data("abd".utf8).write(to: other)
        XCTAssertFalse(try AppUpdateDigest.matches(file: other, expected: abc))
        XCTAssertEqual(try AppUpdateDigest.digest(file: file), abc)
    }

    func testConfirmationTextNamesAllFiveFacts() {
        let offer = AppUpdateOffer(hostID: UUID(), hostName: "SG 远程",
                                   manifest: manifest(build: "150", version: "0.2.0"))
        let text = offer.confirmationText
        for want in ["版本：0.2.0", "build 150", "提交：abc123def456", "来自：SG 远程", "包大小："] {
            XCTAssertTrue(text.contains(want), "missing \(want) in \(text)")
        }
    }

    func testDownloadRequestPinsTheConfirmedManifest() throws {
        let endpoint = try AppUpdateEndpoint(port: 3430, token: "token")
        let m = manifest(build: "150")
        let request = endpoint.downloadRequest(m)
        XCTAssertEqual(request.httpMethod, "GET")
        XCTAssertEqual(request.value(forHTTPHeaderField: "If-Match"), "\"\(m.sha256)\"")
        let url = try XCTUnwrap(request.url?.absoluteString)
        XCTAssertTrue(url.contains("/api/app/download"))
        XCTAssertTrue(url.contains("arch=amd64"))
    }

    func testBundleValidationAcceptsTheMatchingBundle() {
        XCTAssertNil(AppUpdateBundleValidator.failure(facts()))
    }

    func testBundleValidationRejectsWrongFacts() {
        XCTAssertNotNil(AppUpdateBundleValidator.failure(facts(actualID: "com.evil.Argo")))
        XCTAssertNotNil(AppUpdateBundleValidator.failure(facts(actualID: nil)))
        XCTAssertNotNil(AppUpdateBundleValidator.failure(facts(actualBuild: "149")))
        XCTAssertNotNil(AppUpdateBundleValidator.failure(facts(actualBuild: nil)))
        XCTAssertNotNil(AppUpdateBundleValidator.failure(facts(actualVersion: "0.2.0")))
        var wrongArch = facts()
        wrongArch = AppUpdateBundleFacts(expectedBundleID: wrongArch.expectedBundleID,
                                         actualBundleID: wrongArch.actualBundleID,
                                         expectedVersion: wrongArch.expectedVersion,
                                         actualVersion: wrongArch.actualVersion,
                                         expectedBuild: wrongArch.expectedBuild,
                                         actualBuild: wrongArch.actualBuild,
                                         expectedArch: "arm64",
                                         executableArchitectures: ["amd64"])
        XCTAssertNotNil(AppUpdateBundleValidator.failure(wrongArch))
    }

    // MARK: Install decision

    private func makeBundle(_ dir: URL, _ marker: String) throws {
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        try Data(marker.utf8).write(to: dir.appendingPathComponent("version"))
    }

    private func marker(_ dir: URL) -> String? {
        (try? Data(contentsOf: dir.appendingPathComponent("version"))).map { String(decoding: $0, as: UTF8.self) }
    }

    /// S-6: the old and the new bundle are swapped by one atomic replacement.
    /// The old bundle is the backup, and only the backup is moved to the Trash.
    /// Reverting to `trash current` + `move staged` leaves the replace hook
    /// uncalled, which fails this test.
    func testReplacementIsOneAtomicCallAndOnlyTheBackupGoesToTheTrash() throws {
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-install-" + UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: base) }
        let current = base.appendingPathComponent("Argo.app", isDirectory: true)
        let newApp = base.appendingPathComponent("Downloaded.app", isDirectory: true)
        try makeBundle(current, "old")
        try makeBundle(newApp, "new")

        final class Calls: @unchecked Sendable {
            var verify: [URL] = []
            var replace: [(current: URL, staged: URL, backupName: String)] = []
            var trash: [URL] = []
            var order: [String] = []
        }
        let calls = Calls()
        let fm = FileManager.default
        let hooks = AppUpdateReplacementHooks(
            verify: { url in
                calls.verify.append(url)
                calls.order.append("verify")
            },
            replace: { currentURL, staged, backupName in
                calls.replace.append((currentURL, staged, backupName))
                calls.order.append("replace")
                let backup = currentURL.deletingLastPathComponent().appendingPathComponent(backupName)
                try fm.moveItem(at: currentURL, to: backup)
                try fm.moveItem(at: staged, to: currentURL)
                // Real FileManager semantics: without this option the backup
                // is deleted on success (K-1). Removing the option from
                // `replaceOptions` therefore fails the trash assertions below.
                if !AppUpdateInstaller.replaceOptions.contains(.withoutDeletingBackupItem) {
                    try fm.removeItem(at: backup)
                }
            },
            trash: { url in
                calls.trash.append(url)
                calls.order.append("trash")
                try fm.removeItem(at: url)
            })
        let result = try AppUpdateInstaller.install(newApp: newApp, over: current, hooks: hooks)

        XCTAssertTrue(AppUpdateInstaller.replaceOptions.contains(.withoutDeletingBackupItem),
                      "K-1: replaceItemAt must keep the backup for the Trash")
        XCTAssertEqual(calls.verify.count, 1, "the staged copy is validated before the swap (K-7)")
        XCTAssertTrue(calls.verify.first?.path.contains("/.argo-update-") ?? false)
        XCTAssertEqual(calls.order, ["verify", "replace", "trash"], "verify happens before the atomic swap")
        XCTAssertEqual(calls.replace.count, 1, "one replaceItemAt-style call swaps the bundles")
        XCTAssertEqual(marker(current), "new", "the install location holds the new bundle")
        XCTAssertEqual(calls.trash.count, 1)
        XCTAssertEqual(calls.trash.first?.lastPathComponent, calls.replace.first?.backupName,
                       "only the old bundle's backup is moved away; the running app was never trashed first")
        XCTAssertEqual(calls.trash.first?.lastPathComponent.hasPrefix("Argo-旧版本-"), true)
        XCTAssertEqual(calls.trash.first?.lastPathComponent.hasSuffix(".app"), true)
        XCTAssertNil(result.backupNotTrashed)
        guard let trashed = calls.trash.first else { return XCTFail("no backup reached the Trash") }
        XCTAssertFalse(fm.fileExists(atPath: trashed.path))
    }

    /// A Trash that refuses the old copy does not undo a completed install.
    func testBackupTrashFailureIsReportedWithoutFailingTheInstall() throws {
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-install-" + UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: base) }
        let current = base.appendingPathComponent("Argo.app", isDirectory: true)
        let newApp = base.appendingPathComponent("Downloaded.app", isDirectory: true)
        try makeBundle(current, "old")
        try makeBundle(newApp, "new")
        let fm = FileManager.default
        let hooks = AppUpdateReplacementHooks(
            verify: { _ in },
            replace: { currentURL, staged, backupName in
                let backup = currentURL.deletingLastPathComponent().appendingPathComponent(backupName)
                try fm.moveItem(at: currentURL, to: backup)
                try fm.moveItem(at: staged, to: currentURL)
            },
            trash: { _ in throw LoomError.message("Trash 不可写") })
        let result = try AppUpdateInstaller.install(newApp: newApp, over: current, hooks: hooks)
        XCTAssertEqual(marker(current), "new")
        guard let leftover = result.backupNotTrashed else { return XCTFail("the leftover backup must be reported") }
        XCTAssertTrue(leftover.contains("Argo-旧版本-"))
        XCTAssertTrue(fm.fileExists(atPath: leftover), "the old copy is kept when the Trash refuses it")
    }

    func testResidualStagingDirectoriesAreRemovedAtLaunch() throws {
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-residual-" + UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: base) }
        let fm = FileManager.default
        try fm.createDirectory(at: base, withIntermediateDirectories: true)
        let stagingName = ".argo-update-" + UUID().uuidString
        let staging = base.appendingPathComponent(stagingName, isDirectory: true)
        let backup = base.appendingPathComponent(stagingName + ".backup", isDirectory: true)
        let file = base.appendingPathComponent(".argo-update-" + UUID().uuidString)
        let link = base.appendingPathComponent(".argo-update-" + UUID().uuidString)
        let unrelated = base.appendingPathComponent(".keep-me", isDirectory: true)
        try fm.createDirectory(at: staging, withIntermediateDirectories: true)
        try fm.createDirectory(at: unrelated, withIntermediateDirectories: true)
        try makeBundle(backup, "backup")
        try Data().write(to: file)
        try fm.createSymbolicLink(at: link, withDestinationURL: unrelated)

        XCTAssertEqual(AppUpdateInstaller.removeResidualStaging(in: base), [])
        XCTAssertFalse(fm.fileExists(atPath: staging.path))
        XCTAssertEqual(marker(backup), "backup", "the same-prefix backup must survive")
        XCTAssertTrue(fm.fileExists(atPath: file.path), "a regular file with a staging name must survive")
        XCTAssertTrue(fm.fileExists(atPath: link.path), "a symlink with a staging name must survive")
        XCTAssertTrue(fm.fileExists(atPath: unrelated.path))
    }

    // MARK: S-5 / S-13

    /// The newest published build may still be older than this Mac; the check
    /// must be able to name it instead of claiming 「已是最新」.
    func testLatestPublishedFindsTheHighestBuildEvenWhenItIsOlder() {
        let offers = [offer("1206", host: "A"), offer("1264", host: "B"), offer("900", host: "C")]
        XCTAssertEqual(AppUpdatePick.latestPublished(offers)?.manifest.build, "1264")
        XCTAssertEqual(AppUpdatePick.decide(offers, currentBuild: "2000"), .none)
        XCTAssertNil(AppUpdatePick.latestPublished([]))
    }

    /// An installed build whose relaunch failed is not offered again, while a
    /// strictly newer published build still is.
    func testInstalledBuildIsNotOfferedAgain() {
        let same = [offer("1300")]
        XCTAssertEqual(AppUpdatePick.decide(same, currentBuild: "1200", installedBuild: "1300"), .none)
        let newer = [offer("1300"), offer("1400")]
        guard case .offer(let withInstalled) = AppUpdatePick.decide(newer, currentBuild: "1200", installedBuild: "1300"),
              case .offer(let without) = AppUpdatePick.decide(newer, currentBuild: "1200") else {
            return XCTFail("expected an offer")
        }
        XCTAssertEqual(withInstalled.manifest.build, "1400")
        XCTAssertEqual(without.manifest.build, "1400")
    }

    /// S-13: install succeeded, relaunch failed -> a separate terminal state.
    func testRelaunchFailureIsInstalledAndKeepsTheBuildOutOfTheMenu() {
        var flow = AppUpdateFlow()
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.found(offer("1300"))))
        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertTrue(flow.apply(.confirmed))
        XCTAssertTrue(flow.apply(.downloadStarted))
        XCTAssertTrue(flow.apply(.downloadFinished))
        XCTAssertTrue(flow.apply(.verifySucceeded))
        XCTAssertTrue(flow.apply(.installSucceeded))
        XCTAssertTrue(flow.apply(.relaunchFailed("权限不足")))
        guard case .installed(let manifest, let reason) = flow.phase else {
            return XCTFail("expected the separate installed state, got \(flow.phase)")
        }
        XCTAssertEqual(manifest.build, "1300")
        XCTAssertEqual(reason, "权限不足")
        XCTAssertEqual(flow.installedBuild, "1300")
        XCTAssertNil(flow.pendingOffer, "the same build is not offered again")
        XCTAssertFalse(flow.busy)
        // A check cannot move this back to an offer while the old process runs.
        XCTAssertFalse(flow.apply(.checkStarted))
        XCTAssertFalse(flow.apply(.found(offer("1300"))))
    }

    // MARK: Loopback HTTP Download Enforcement (LK-08)

    func testDownloadEnforcesExactSizeStreamingCapStatusPrecedenceRedirectsAndCancel() async throws {
        enum Mode {
            case reply(status: Int, headers: [(String, String)], body: Data, declareLength: Int?)
            case streamSlow(chunk: Data, totalDeclared: Int, holdSeconds: Double)
        }

        final class LoopbackServer: @unchecked Sendable {
            let port: Int
            private let listenFD: Int32
            private let lock = NSLock()
            private var stopped = false
            private var clients: Set<Int32> = []
            private let group = DispatchGroup()
            private var handler: (String) -> Mode

            init(handler: @escaping (String) -> Mode) throws {
                signal(SIGPIPE, SIG_IGN)
                self.handler = handler
                #if canImport(Darwin)
                let fd = socket(AF_INET, SOCK_STREAM, 0)
                #else
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                #endif
                guard fd >= 0 else { throw LoomError.message("socket failed") }
                var one: Int32 = 1
                setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, socklen_t(MemoryLayout<Int32>.size))
                var addr = sockaddr_in()
                #if canImport(Darwin)
                addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
                #endif
                addr.sin_family = sa_family_t(AF_INET)
                addr.sin_port = 0
                addr.sin_addr.s_addr = inet_addr("127.0.0.1")
                let size = socklen_t(MemoryLayout<sockaddr_in>.size)
                let bound = withUnsafePointer(to: &addr) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { sysBind(fd, $0, size) }
                }
                guard bound == 0 else { close(fd); throw LoomError.message("bind failed") }
                #if canImport(Darwin)
                guard Darwin.listen(fd, 16) == 0 else { close(fd); throw LoomError.message("listen failed") }
                #else
                guard Glibc.listen(fd, 16) == 0 else { close(fd); throw LoomError.message("listen failed") }
                #endif
                var out = sockaddr_in()
                var outSize = size
                _ = withUnsafeMutablePointer(to: &out) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &outSize) }
                }
                self.listenFD = fd
                self.port = Int(UInt16(bigEndian: out.sin_port))
                group.enter()
                Thread.detachNewThread { [self] in
                    defer { self.group.leave() }
                    self.acceptLoop()
                }
            }

            func setHandler(_ next: @escaping (String) -> Mode) {
                lock.lock(); handler = next; lock.unlock()
            }

            func stop() {
                lock.lock()
                if stopped { lock.unlock(); return }
                stopped = true
                for client in clients {
                    _ = shutdown(client, Int32(SHUT_RDWR))
                }
                lock.unlock()
                wakeAccept()
                group.wait()
            }

            private func isStopped() -> Bool {
                lock.lock(); defer { lock.unlock() }; return stopped
            }

            private func wakeAccept() {
                #if canImport(Darwin)
                let s = socket(AF_INET, SOCK_STREAM, 0)
                #else
                let s = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                #endif
                guard s >= 0 else { return }
                defer { close(s) }
                var addr = sockaddr_in()
                #if canImport(Darwin)
                addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
                #endif
                addr.sin_family = sa_family_t(AF_INET)
                addr.sin_addr.s_addr = inet_addr("127.0.0.1")
                addr.sin_port = UInt16(port).bigEndian
                _ = withUnsafePointer(to: &addr) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        connect(s, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
            }

            private func acceptLoop() {
                defer { close(listenFD) }
                while true {
                    let client = accept(listenFD, nil, nil)
                    if client < 0 {
                        if !isStopped() && (errno == EINTR || errno == ECONNABORTED) { continue }
                        break
                    }
                    #if canImport(Darwin)
                    var noSigPipe: Int32 = 1
                    setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))
                    #endif
                    lock.lock()
                    if stopped {
                        lock.unlock()
                        close(client)
                        break
                    }
                    clients.insert(client)
                    lock.unlock()
                    group.enter()
                    Thread.detachNewThread { [self] in
                        defer {
                            self.lock.lock()
                            self.clients.remove(client)
                            self.lock.unlock()
                            close(client)
                            self.group.leave()
                        }
                        self.serve(client)
                    }
                }
            }

            private func serve(_ client: Int32) {
                var reqBuf = Data()
                let sep = Data("\r\n\r\n".utf8)
                var tmp = [UInt8](repeating: 0, count: 4096)
                while reqBuf.count < 16384 {
                    let n = recv(client, &tmp, tmp.count, 0)
                    if n < 0 && errno == EINTR { continue }
                    if n <= 0 { break }
                    reqBuf.append(contentsOf: tmp[0..<n])
                    if reqBuf.range(of: sep) != nil { break }
                }
                guard reqBuf.range(of: sep) != nil else { return }
                let firstLine = String(decoding: reqBuf, as: UTF8.self).split(separator: "\r\n").first ?? ""
                let path = firstLine.split(separator: " ").dropFirst().first.map(String.init) ?? "/"
                lock.lock(); let h = handler; lock.unlock()
                switch h(path) {
                case .reply(let status, let extraHeaders, let body, let declareLength):
                    var head = "HTTP/1.1 \(status) Status\r\n"
                    if let len = declareLength {
                        head += "Content-Length: \(len)\r\n"
                    }
                    head += "Connection: close\r\n"
                    for (k, v) in extraHeaders { head += "\(k): \(v)\r\n" }
                    head += "\r\n"
                    _ = sendAll(client, Data(head.utf8))
                    if !body.isEmpty { _ = sendAll(client, body) }
                case .streamSlow(let chunk, let totalDeclared, let holdSeconds):
                    let head = "HTTP/1.1 200 OK\r\nContent-Length: \(totalDeclared)\r\nConnection: close\r\n\r\n"
                    guard sendAll(client, Data(head.utf8)) else { return }
                    _ = sendAll(client, chunk)
                    let deadline = Date().addingTimeInterval(holdSeconds)
                    while Date() < deadline && !isStopped() {
                        Thread.sleep(forTimeInterval: 0.02)
                    }
                }
            }

            private func sendAll(_ client: Int32, _ data: Data) -> Bool {
                data.withUnsafeBytes { raw in
                    guard let base = raw.baseAddress else { return true }
                    var sent = 0
                    while sent < data.count {
                        #if canImport(Darwin)
                        let n = Darwin.send(client, base.advanced(by: sent), data.count - sent, 0)
                        #else
                        let n = Glibc.send(client, base.advanced(by: sent), data.count - sent, Int32(MSG_NOSIGNAL))
                        #endif
                        if n < 0 && errno == EINTR { continue }
                        if n <= 0 { return false }
                        sent += n
                    }
                    return true
                }
            }
        }

        let tmpDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-appupdate-dl-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tmpDir) }

        let server = try LoopbackServer { _ in .reply(status: 200, headers: [], body: Data(), declareLength: 0) }
        defer { server.stop() }
        let endpoint = try AppUpdateEndpoint(port: server.port, token: "tok-test")

        // 0) Invalid manifest.size (0 or > maxBytes) rejected before HTTP.
        for badSize: Int64 in [0, -1, AppUpdateManifest.maxBytes + 1] {
            let dest = tmpDir.appendingPathComponent("badsize-\(badSize).zip")
            do {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: badSize), to: dest)
                XCTFail("size \(badSize) must throw")
            } catch {
                XCTAssertFalse(error is CancellationError)
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
            }
        }

        // 1) Exact HTTP 200 matching manifest.size succeeds and writes exact bytes.
        do {
            let payload = Data(repeating: 0x5A, count: 4096)
            server.setHandler { _ in .reply(status: 200, headers: [], body: payload, declareLength: payload.count) }
            let dest = tmpDir.appendingPathComponent("exact.zip")
            try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: Int64(payload.count)), to: dest)
            XCTAssertEqual(try Data(contentsOf: dest), payload)
        }

        // 2) Streaming oversize HTTP 200 aborts with non-CancellationError and leaves no destination file.
        do {
            let oversized = Data(repeating: 0x41, count: 128 * 1024)
            server.setHandler { _ in .reply(status: 200, headers: [], body: oversized, declareLength: nil) }
            let dest = tmpDir.appendingPathComponent("oversize.zip")
            do {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: 1024), to: dest)
                XCTFail("oversize 200 must throw")
            } catch {
                XCTAssertFalse(error is CancellationError, "internal oversize abort must NOT be misclassified as CancellationError")
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path), "oversize abort must leave no destination file")
            }
        }

        // 3) Undersize HTTP 200 mismatch fails and cleans up destination file.
        do {
            let shortBody = Data(repeating: 0x42, count: 512)
            server.setHandler { _ in .reply(status: 200, headers: [], body: shortBody, declareLength: shortBody.count) }
            let dest = tmpDir.appendingPathComponent("undersize.zip")
            do {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: 1024), to: dest)
                XCTFail("undersize 200 must throw")
            } catch {
                XCTAssertFalse(error is CancellationError)
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path), "undersize mismatch must remove destination")
            }
        }

        // 4) HTTP 412 with body larger than manifest.size yields AppUpdateStalePackage (not oversize or cancel).
        do {
            let big412 = Data(repeating: 0x34, count: 8192)
            server.setHandler { _ in .reply(status: 412, headers: [], body: big412, declareLength: big412.count) }
            let dest = tmpDir.appendingPathComponent("stale412.zip")
            do {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: 64), to: dest)
                XCTFail("HTTP 412 must throw")
            } catch {
                XCTAssertTrue(error is AppUpdateStalePackage, "expected AppUpdateStalePackage, got \(error)")
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
            }
        }

        // 5) HTTP 500 JSON error surfaces server message (bounded read).
        do {
            let jsonErr = Data(#"{"error":"release storage offline"}"#.utf8)
            server.setHandler { _ in .reply(status: 500, headers: [("Content-Type", "application/json")], body: jsonErr, declareLength: jsonErr.count) }
            let dest = tmpDir.appendingPathComponent("err500.zip")
            do {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: 1024), to: dest)
                XCTFail("HTTP 500 must throw")
            } catch {
                XCTAssertFalse(error is CancellationError)
                XCTAssertTrue(error.localizedDescription.contains("release storage offline"), error.localizedDescription)
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
            }
        }

        // 6) HTTP 302 redirect is rejected with non-CancellationError.
        do {
            server.setHandler { _ in
                .reply(status: 302, headers: [("Location", "http://127.0.0.1:\(server.port)/other")], body: Data(), declareLength: 0)
            }
            let dest = tmpDir.appendingPathComponent("redirect.zip")
            do {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: 1024), to: dest)
                XCTFail("HTTP 302 redirect must throw")
            } catch {
                XCTAssertFalse(error is CancellationError, "redirect rejection must not be misclassified as CancellationError")
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
            }
        }

        // 7) Task.cancel() cancels the download and throws CancellationError with no residual file.
        do {
            server.setHandler { _ in
                .streamSlow(chunk: Data(repeating: 0x33, count: 256), totalDeclared: 4096, holdSeconds: 5)
            }
            let dest = tmpDir.appendingPathComponent("cancelled.zip")
            let task = Task {
                try await AppUpdateClient.download(from: endpoint, manifest: manifest(size: 4096), to: dest)
            }
            try await Task.sleep(nanoseconds: 80_000_000)
            task.cancel()
            do {
                try await task.value
                XCTFail("cancelled download must throw")
            } catch {
                XCTAssertTrue(error is CancellationError, "user Task.cancel() must throw CancellationError, got \(error)")
                XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
            }
        }
    }

    // MARK: Post-update relaunch, Cmd+Q, and bounded termination (R32)

    func testHasInstalledUpdateIsTrueOnlyInRelaunchingAndInstalledPhases() {
        var flow = AppUpdateFlow()
        XCTAssertFalse(flow.hasInstalledUpdate, "idle")

        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertFalse(flow.hasInstalledUpdate, "checking")

        XCTAssertTrue(flow.apply(.checkedUpToDate(Date())))
        XCTAssertFalse(flow.hasInstalledUpdate, "upToDate")

        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.foundConflict([offer("150", host: "A", commit: "aaa1111"),
                                                 offer("150", host: "B", commit: "bbb2222")])))
        XCTAssertFalse(flow.hasInstalledUpdate, "conflict")

        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.foundRejected([offer("150")])))
        XCTAssertFalse(flow.hasInstalledUpdate, "rejected")

        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.checkFailed("timeout")))
        XCTAssertFalse(flow.hasInstalledUpdate, "failed")

        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.found(offer("150"))))
        XCTAssertFalse(flow.hasInstalledUpdate, "available")

        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertFalse(flow.hasInstalledUpdate, "confirming")

        XCTAssertTrue(flow.apply(.confirmed))
        XCTAssertFalse(flow.hasInstalledUpdate, "confirmed")

        XCTAssertTrue(flow.apply(.downloadStarted))
        XCTAssertFalse(flow.hasInstalledUpdate, "downloading")

        XCTAssertTrue(flow.apply(.downloadFinished))
        XCTAssertFalse(flow.hasInstalledUpdate, "verifying")
        XCTAssertFalse(flow.blocksTermination)

        XCTAssertTrue(flow.apply(.verifySucceeded))
        XCTAssertFalse(flow.hasInstalledUpdate, "installing")
        XCTAssertTrue(flow.blocksTermination, "blocksTermination remains true only in .installing")

        XCTAssertTrue(flow.apply(.installSucceeded))
        XCTAssertTrue(flow.hasInstalledUpdate, "relaunching")
        XCTAssertFalse(flow.blocksTermination)

        XCTAssertTrue(flow.apply(.relaunchFailed("spawn failed")))
        XCTAssertTrue(flow.hasInstalledUpdate, "installed")
        XCTAssertFalse(flow.blocksTermination)
    }

    func testRelaunchScriptBodyAndArguments() throws {
        let body = AppUpdateRelaunch.scriptBody()
        XCTAssertTrue(body.hasPrefix("#!/bin/sh\n"), body)
        XCTAssertTrue(body.contains("trap '' HUP INT TERM"), body)
        XCTAssertTrue(body.contains("trap '/bin/rm -f \"$0\"' EXIT"), body)
        XCTAssertTrue(body.contains("if [ \"$i\" -ge 150 ]; then exit 1; fi"), body)
        XCTAssertTrue(body.contains("/bin/sleep 0.2"), body)
        XCTAssertTrue(body.contains("/bin/sleep 0.4"), body)
        XCTAssertTrue(body.contains("/usr/bin/open -n \"$2\" || /usr/bin/open \"$2\""), body)

        XCTAssertTrue(AppUpdateRelaunch.scriptBody(maxIterations: 42).contains("-ge 42"))
        XCTAssertTrue(AppUpdateRelaunch.scriptBody(maxIterations: 0).contains("-ge 1"))

        XCTAssertEqual(
            AppUpdateRelaunch.arguments(scriptPath: "/tmp/relaunch.sh", pid: 4242, appPath: "/Applications/Argo.app"),
            ["/bin/sh", "/tmp/relaunch.sh", "4242", "/Applications/Argo.app"]
        )

        if FileManager.default.isExecutableFile(atPath: "/bin/sh") {
            let dir = FileManager.default.temporaryDirectory
                .appendingPathComponent("relaunch-syntax-\(UUID().uuidString)", isDirectory: true)
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            defer { try? FileManager.default.removeItem(at: dir) }
            let script = dir.appendingPathComponent("relaunch.sh")
            try body.write(to: script, atomically: true, encoding: .utf8)
            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: "/bin/sh")
            proc.arguments = ["-n", script.path]
            try proc.run()
            proc.waitUntilExit()
            XCTAssertEqual(proc.terminationStatus, 0, "relaunch script must pass /bin/sh -n")
        }
    }

    func testTunnelTerminationReturnsWithinTimeoutEvenWhenQueueIsBusy() {
        let busyQueue = DispatchQueue(label: "loom.test.termination.busy")
        let entered = DispatchSemaphore(value: 0)
        let release = DispatchSemaphore(value: 0)
        let ran = DispatchSemaphore(value: 0)

        busyQueue.async {
            entered.signal()
            _ = release.wait(timeout: .now() + 5)
        }
        XCTAssertEqual(entered.wait(timeout: .now() + 2), .success)

        let started = MonotonicClock.now()
        let completedWhileBusy = TunnelTermination.run(on: busyQueue, timeout: 0.05) {
            ran.signal()
        }
        let elapsed = MonotonicClock.now() - started
        XCTAssertFalse(completedWhileBusy, "blocked queue must time out instead of hanging caller")
        XCTAssertLessThan(elapsed, 0.5, "bounded termination wait took \(elapsed)s")

        let zeroStart = MonotonicClock.now()
        let completedZero = TunnelTermination.run(on: busyQueue, timeout: 0) {}
        XCTAssertFalse(completedZero)
        XCTAssertLessThan(MonotonicClock.now() - zeroStart, 0.2)

        #if canImport(Network)
        let host = LoomHost(name: "Busy", address: "127.0.0.1", gatewayPort: 1,
                            fingerprint: String(repeating: "a", count: 64), deviceID: "dev")
        let tunnel = Tunnel(host: host, localPort: 0, token: String(repeating: "b", count: 64), queue: busyQueue)
        let tunnelStart = MonotonicClock.now()
        let tunnelStopped = tunnel.stopForTermination(timeout: 0.05)
        let tunnelElapsed = MonotonicClock.now() - tunnelStart
        XCTAssertFalse(tunnelStopped, "Tunnel.stopForTermination must return within timeout while queue is busy")
        XCTAssertLessThan(tunnelElapsed, 0.5)
        #endif

        release.signal()
        XCTAssertEqual(ran.wait(timeout: .now() + 2), .success, "queued teardown still runs once queue drains")

        let idleDone = DispatchSemaphore(value: 0)
        XCTAssertTrue(TunnelTermination.run(on: busyQueue, timeout: 0.5) {
            idleDone.signal()
        })
        XCTAssertEqual(idleDone.wait(timeout: .now() + 1), .success)
    }

    func testPostUpdateTerminationDeadlockAndTeardownWiring() throws {
        let updateCenter = try LoomSource.read("AppUpdateCenter.swift")
        XCTAssertTrue(updateCenter.contains("var hasInstalledUpdate: Bool { flow.hasInstalledUpdate }"))

        let runInstall = try LoomSource.slice(updateCenter, from: "private func runInstall(", to: "} catch {")
        let relaunchRange = try XCTUnwrap(runInstall.range(of: "try scheduleRelaunch(currentApp)"))
        let watchdogRange = try XCTUnwrap(runInstall.range(of: "armTerminationWatchdog()"))
        let closeRange = try XCTUnwrap(runInstall.range(of: "panel.close()"))
        let prepareRange = try XCTUnwrap(runInstall.range(of: "await AppDelegate.shared?.prepareForUpdateTermination()"))
        let scheduleRange = try XCTUnwrap(runInstall.range(of: "AppDelegate.shared?.scheduleCleanTermination()"))
        XCTAssertLessThan(relaunchRange.upperBound, watchdogRange.lowerBound)
        XCTAssertLessThan(watchdogRange.upperBound, closeRange.lowerBound)
        XCTAssertLessThan(closeRange.upperBound, prepareRange.lowerBound)
        XCTAssertLessThan(prepareRange.upperBound, scheduleRange.lowerBound)
        XCTAssertFalse(runInstall.contains("NSApp.terminate(nil)"),
                       "runInstall must never call NSApp.terminate(nil) synchronously inside @MainActor Task")

        let watchdog = try LoomSource.slice(updateCenter, from: "private func armTerminationWatchdog()", to: "private func scheduleRelaunch(")
        XCTAssertTrue(watchdog.contains("DispatchQueue.global(qos: .userInitiated)"))
        XCTAssertTrue(watchdog.contains("+ 4.0"))
        XCTAssertTrue(watchdog.contains("CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue)"))
        XCTAssertTrue(watchdog.contains("shutdownForTerminationOnce()"))
        XCTAssertTrue(watchdog.contains("Darwin.exit(0)"))
        XCTAssertTrue(watchdog.contains("+ 6.5"))
        XCTAssertTrue(watchdog.contains("Darwin._exit(0)"))

        let scheduleRelaunch = try LoomSource.slice(updateCenter, from: "private func scheduleRelaunch(", to: "\n}\n")
        XCTAssertTrue(scheduleRelaunch.contains("AppUpdateRelaunch.scriptBody()"))
        XCTAssertTrue(scheduleRelaunch.contains("AppUpdateRelaunch.arguments("))
        XCTAssertTrue(scheduleRelaunch.contains("AppUpdateRelaunch.spawnDetached("))
        XCTAssertFalse(scheduleRelaunch.contains("Process()"), "scheduleRelaunch must use detached posix_spawn")

        let alertFn = try LoomSource.slice(updateCenter, from: "private func alert(title: String, message: String)", to: "private func presentAlert(")
        XCTAssertTrue(alertFn.contains("CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue)"))
        XCTAssertTrue(alertFn.contains("CFRunLoopWakeUp(mainRunLoop)"))

        let delegate = try LoomSource.read("AppDelegate.swift")
        let shouldTerminate = try LoomSource.slice(delegate, from: "func applicationShouldTerminate(", to: "func applicationWillTerminate(")
        XCTAssertTrue(shouldTerminate.contains("RunLoop.main.add(timer, forMode: .common)"))
        XCTAssertTrue(shouldTerminate.contains("CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue)"))
        XCTAssertTrue(shouldTerminate.contains("finishTerminationFlush()"))
        XCTAssertFalse(shouldTerminate.contains("Task { @MainActor"),
                       "applicationShouldTerminate flush reply must not hop through Task { @MainActor }")

        let finishFlush = try LoomSource.slice(delegate, from: "private func finishTerminationFlush()", to: "func dismissBlockingUIForTermination()")
        XCTAssertTrue(finishFlush.contains("NSApp.reply(toApplicationShouldTerminate: true)"))
        XCTAssertFalse(finishFlush.contains("Task { @MainActor"))

        let prepare = try LoomSource.slice(delegate, from: "func prepareForUpdateTermination() async", to: "func scheduleCleanTermination()")
        XCTAssertTrue(prepare.contains("dismissBlockingUIForTermination()"))
        XCTAssertTrue(prepare.contains("withCheckedContinuation"))
        XCTAssertTrue(prepare.contains("main?.forceClose()"))

        let cleanTerm = try LoomSource.slice(delegate, from: "func scheduleCleanTermination()", to: "func shutdownForTerminationOnce()")
        XCTAssertTrue(cleanTerm.contains("CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue)"))
        XCTAssertTrue(cleanTerm.contains("MainActor.assumeIsolated { NSApp.terminate(nil) }"))
        XCTAssertTrue(cleanTerm.contains("CFRunLoopWakeUp(mainRunLoop)"))

        let willTerm = try LoomSource.slice(delegate, from: "func applicationWillTerminate(", to: "nonisolated static func performOnMainRunLoop(")
        XCTAssertTrue(willTerm.contains("shutdownForTerminationOnce()"))

        let shutdownOnce = try LoomSource.slice(delegate, from: "func shutdownForTerminationOnce()", to: "@objc func quitFromMenu(")
        let closeMain = try XCTUnwrap(shutdownOnce.range(of: "main?.forceClose()"))
        let stopSessions = try XCTUnwrap(shutdownOnce.range(of: "HostSessionCenter.shared.shutdown(forTermination: true)"))
        XCTAssertLessThan(closeMain.upperBound, stopSessions.lowerBound, "main?.forceClose() must run before sockets close")
        XCTAssertTrue(shutdownOnce.contains("MacCapCenter.shared.stop(forTermination: true)"))

        let quitMenu = try LoomSource.slice(delegate, from: "@objc func quitFromMenu(", to: "/// MAC-11:")
        let installedGuard = try XCTUnwrap(quitMenu.range(of: "if AppUpdateCenter.shared.hasInstalledUpdate"))
        let promptDecide = try XCTUnwrap(quitMenu.range(of: "QuitPrompt.decide(states: states, defaults: .standard)"))
        XCTAssertLessThan(installedGuard.lowerBound, promptDecide.lowerBound)
        XCTAssertTrue(quitMenu.contains("if visible.isEmpty {\n                NSApp.terminate(sender)"))

        let tunnel = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        XCTAssertTrue(tunnel.contains("public func stopForTermination(timeout: TimeInterval = 0.25)"))
        XCTAssertTrue(tunnel.contains("TunnelTermination.run(on: queue, timeout: timeout)"))
        XCTAssertTrue(tunnel.contains("DispatchSemaphore(value: 0)"))

        let sessionCenter = try LoomSource.read("HostSessionCenter.swift")
        XCTAssertTrue(sessionCenter.contains("func shutdown(forTermination: Bool = false, totalBudget: TimeInterval = 0.5)"))
        XCTAssertTrue(sessionCenter.contains("session.shutdown(forTermination: true, timeout: remaining)"))

        let session = try LoomSource.read("HostSession.swift")
        XCTAssertTrue(session.contains("func shutdown(forTermination: Bool = false, timeout: TimeInterval = 0.25)"))
        XCTAssertTrue(session.contains("tunnel?.stopForTermination(timeout: timeout)"))
        XCTAssertTrue(session.contains("MacCapCenter.shared.disconnect(hostID, forTermination: forTermination)"))

        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        XCTAssertTrue(bridge.contains("func stop(forTermination: Bool = false)"))
        XCTAssertTrue(bridge.contains("abortAll(\"Argo 与远程的连接已断开\", closeChannels: !forTermination)"))
        XCTAssertTrue(bridge.contains("channels.suspend(closeTransport: closeChannels)"))
    }

    func testTerminationDismissalUsesNonThrowingStopModalAndGuardsSyncFlushAndShutdown() throws {
        let delegate = try LoomSource.read("AppDelegate.swift")

        let dismiss = try LoomSource.slice(delegate, from: "func dismissBlockingUIForTermination()", to: "func prepareForUpdateTermination() async")
        XCTAssertFalse(dismiss.contains("abortModal("),
                       "NSApp.abortModal() raises NSAbortModalException across Swift frames and skips remaining cleanup/exit")
        XCTAssertTrue(dismiss.contains("NSApp.stopModal(withCode: .abort)"))
        XCTAssertTrue(dismiss.contains(".applicationDefined"))
        XCTAssertTrue(dismiss.contains("NSApp.postEvent(wakeup, atStart: true)"))
        XCTAssertTrue(dismiss.contains("NSApp.mainMenu?.cancelTrackingWithoutAnimation()"))
        XCTAssertTrue(dismiss.contains("MenuBarCenter.shared.cancelTracking()"))
        XCTAssertTrue(dismiss.contains("for sheet in window.sheets"))

        let prepare = try LoomSource.slice(delegate, from: "func prepareForUpdateTermination() async", to: "func scheduleCleanTermination()")
        XCTAssertTrue(prepare.contains("let hadModal = NSApp.modalWindow != nil"))
        XCTAssertTrue(prepare.contains("CFRunLoopMode.defaultMode.rawValue"),
                      "prepareForUpdateTermination must let a stopped modal unwind to defaultMode before scheduling terminate")
        let flushRange = try XCTUnwrap(prepare.range(of: "pending.flushLayout"))
        let secondDismiss = try XCTUnwrap(prepare[flushRange.upperBound...].range(of: "dismissBlockingUIForTermination()"))
        let forceCloseRange = try XCTUnwrap(prepare[flushRange.upperBound...].range(of: "main?.forceClose()"))
        XCTAssertLessThan(secondDismiss.upperBound, forceCloseRange.lowerBound,
                          "must re-dismiss blocking UI opened during the layout flush before forceClose")

        let shouldTerminate = try LoomSource.slice(delegate, from: "func applicationShouldTerminate(", to: "func applicationWillTerminate(")
        XCTAssertTrue(shouldTerminate.contains("terminationFlushStarting = true"))
        XCTAssertTrue(shouldTerminate.contains("terminationFlushStarting = false"))
        XCTAssertTrue(shouldTerminate.contains("if !terminationFlushPending {\n            return .terminateNow"))

        let finishFlush = try LoomSource.slice(delegate, from: "private func finishTerminationFlush()", to: "func dismissBlockingUIForTermination()")
        XCTAssertTrue(finishFlush.contains("if !terminationFlushStarting {\n            NSApp.reply(toApplicationShouldTerminate: true)"),
                      "must never call NSApp.reply(toApplicationShouldTerminate:) synchronously before returning .terminateLater")

        let quitMenu = try LoomSource.slice(delegate, from: "@objc func quitFromMenu(", to: "/// MAC-11:")
        let installedGuard = try XCTUnwrap(quitMenu.range(of: "if AppUpdateCenter.shared.hasInstalledUpdate"))
        let installedBranch = quitMenu[installedGuard.lowerBound...]
        let dismissRange = try XCTUnwrap(installedBranch.range(of: "dismissBlockingUIForTermination()"))
        let terminateRange = try XCTUnwrap(installedBranch.range(of: "NSApp.terminate(sender)"))
        XCTAssertLessThan(dismissRange.upperBound, terminateRange.lowerBound,
                          "Cmd+Q after an installed update must dismiss open sheets/popovers before NSApp.terminate")

        let updateCenter = try LoomSource.read("AppUpdateCenter.swift")
        let alertFn = try LoomSource.slice(updateCenter, from: "private func alert(title: String, message: String)", to: "private func presentAlert(")
        XCTAssertTrue(alertFn.contains("guard AppDelegate.shared?.isTerminating != true else { return }"))

        let presentAlertFn = try LoomSource.slice(updateCenter, from: "private func presentAlert(", to: "// MARK: Bundle checks")
        XCTAssertTrue(presentAlertFn.contains("defer { continuation.resume() }"))
        XCTAssertTrue(presentAlertFn.contains("guard AppDelegate.shared?.isTerminating != true else { return }"))

        let runCheck = try LoomSource.slice(updateCenter, from: "private func runCheck(", to: "// MARK: Install")
        XCTAssertTrue(runCheck.contains("if Task.isCancelled { return }"))

        let staleBranch = try LoomSource.slice(updateCenter, from: "case .stalePackage:", to: "case .signatureRejected:")
        XCTAssertTrue(staleBranch.contains("guard !Task.isCancelled else { return }"))
    }
}
