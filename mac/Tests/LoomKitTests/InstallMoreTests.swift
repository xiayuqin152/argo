import Foundation
import XCTest
@testable import LoomKit

/// install_more: IN-03 (signing kind), IN-04 (where updates come from, a Mac
/// seeding its own package), IN-10 (auto upgrade off), IN-11 (pairing timeout).
final class InstallMoreTests: XCTestCase {
    private let sha = String(repeating: "a", count: 64)

    private func bundled(build: Int) -> Manifest {
        Manifest(loomd: LoomdVersion(version: "0.3.0", commit: "new", ptyd: 2, build: build),
                 files: ["linux-amd64/argo": Manifest.File(sha256: sha, size: 10)])
    }

    private func hello(build: Int, commit: String = "old") -> GatewayHello {
        GatewayHello(version: "0.3.0", commit: commit, ptyd: 2, arch: "amd64", build: build)
    }

    // MARK: IN-10

    func testOlderLoomdWithAutoUpgradeOffNamesTheSwitchNotAReconnect() {
        guard let off = LoomdSkew.notice(hello: hello(build: 10), manifest: bundled(build: 20), autoInstall: false),
              let on = LoomdSkew.notice(hello: hello(build: 10), manifest: bundled(build: 20)) else {
            return XCTFail("a skew has a notice")
        }
        XCTAssertEqual(off.short, "远程上的 Argo 较旧")
        XCTAssertFalse(off.title.contains("请重新连接，让 Argo"), off.title)
        XCTAssertTrue(off.title.contains("关闭了自动升级"), off.title)
        XCTAssertTrue(off.title.contains("「自动升级远程上的 Argo」"), off.title)
        XCTAssertTrue(off.title.contains("管理远程…"), off.title)
        XCTAssertTrue(on.title.contains("请重新连接，让 Argo 把自带的版本推送到远程"), on.title)
    }

    func testSameBuildOtherCommitWithAutoUpgradeOffAlsoNamesTheSwitch() {
        let notice = LoomdSkew.notice(hello: hello(build: 20, commit: "other"), manifest: bundled(build: 20), autoInstall: false)
        XCTAssertEqual(notice?.short, "Argo 来自另一个提交")
        XCTAssertTrue(notice?.title.contains("关闭了自动升级") ?? false, notice?.title ?? "")
        let on = LoomdSkew.notice(hello: hello(build: 20, commit: "other"), manifest: bundled(build: 20))
        XCTAssertFalse(on?.title.contains("关闭了自动升级") ?? true)
    }

    // MARK: IN-04 copy

    func testDowngradeNoticeSaysWhereANewerArgoComesFrom() {
        let notice = LoomdSkew.notice(hello: hello(build: 30), manifest: bundled(build: 20), autoInstall: false)
        XCTAssertTrue(notice?.isDowngrade ?? false)
        XCTAssertTrue(notice?.title.contains("请把这台 Mac 上的 Argo 升级到新版本") ?? false)
        XCTAssertTrue(notice?.title.contains("检查更新…") ?? false, notice?.title ?? "")
        XCTAssertTrue(notice?.title.contains("覆盖到「应用程序」") ?? false, notice?.title ?? "")
        XCTAssertTrue(AppUpdateSeed.whereFrom.contains("argo app publish"))
    }

    // MARK: IN-11

    func testPairingTimeoutPointsAtHostAndTailcat() {
        let code = Fixtures.code(host: "198.51.100.7", port: "6779")
        for error in [GatewayError.timeout("连接开发机网关 198.51.100.7:6779 超时（15 秒）"),
                      GatewayError.network(PairingReachability.connectTimedOut),
                      GatewayError.network(PairingReachability.networkUnreachable)] {
            let text = PairingReachability.message(for: error, code: code)
            XCTAssertTrue(text.hasPrefix(error.localizedDescription), text)
            XCTAssertTrue(text.contains("确认这台 Mac 能访问 198.51.100.7:6779"), text)
            XCTAssertTrue(text.contains("argo pair --host <Mac 能访问的地址>"), text)
            XCTAssertTrue(text.contains("--transport tailcat"), text)
        }
    }

    func testOtherPairingFailuresKeepTheirOwnText() {
        let code = Fixtures.code()
        for error in [GatewayError.pairingRejected(""), GatewayError.network("TLS 握手失败（-9806）"),
                      GatewayError.network("开发机拒绝连接（Argo 没在运行？）"), GatewayError.fingerprintChanged] {
            XCTAssertEqual(PairingReachability.message(for: error, code: code), error.localizedDescription)
        }
        // Tailcat pairs through a local forward: --host does not apply.
        XCTAssertEqual(PairingReachability.message(for: GatewayError.timeout("超时"), code: TailcatCode.prefix + "x"), "超时")
    }

    // MARK: IN-03

    func testAboutLineNamesTheSigningKind() {
        let adHocLine = AppUpdateSigningPolicy.aboutLine(AppUpdateCodeSignature(flags: 0x0002, certificateCount: 0))
        XCTAssertTrue(adHocLine.hasPrefix("签名：临时签名（ad-hoc）。不能应用内更新"), adHocLine)
        XCTAssertFalse(adHocLine.contains("CI 安装包"), adHocLine)
        XCTAssertEqual(AppUpdateSigningPolicy.aboutLine(AppUpdateCodeSignature(flags: 0, certificateCount: 2)),
                       "签名：正式签名，可以应用内更新。")
        XCTAssertEqual(AppUpdateSigningPolicy.aboutLine(AppUpdateCodeSignature(flags: 0, certificateCount: 0)),
                       "签名：没有证书链，不能应用内更新。")
        XCTAssertEqual(AppUpdateSigningPolicy.aboutLine(nil), "签名：无法读取，不能应用内更新。")
        XCTAssertTrue(AppUpdateSigningPolicy.adHocMessage.contains("GitHub Releases"))
        XCTAssertFalse(AppUpdateSigningPolicy.adHocMessage.contains("CI 构建的都是"))
    }

    // MARK: IN-04 seeding

    private let a = UUID(uuidString: "aaaaaaaa-0000-0000-0000-000000000001")!
    private let b = UUID(uuidString: "bbbbbbbb-0000-0000-0000-000000000002")!
    private let c = UUID(uuidString: "cccccccc-0000-0000-0000-000000000003")!
    private let d = UUID(uuidString: "dddddddd-0000-0000-0000-000000000004")!

    private func offer(_ host: UUID, _ build: String) -> AppUpdateOffer {
        AppUpdateOffer(hostID: host, hostName: "h", manifest: AppUpdateManifest(
            arch: "arm64", build: build, version: "0.1.0", commit: nil, size: 10, sha256: sha,
            publishedAt: "2026-11-05T12:00:00Z", file: "Argo-macos-arm64-x.zip"))
    }

    func testSeedTargetsAreAnsweringPublishCapableHostsWithNothingNewer() {
        let hosts = [AppUpdateSeedHost(id: a, name: "无包", canPublish: true),
                     AppUpdateSeedHost(id: b, name: "旧包", canPublish: true),
                     AppUpdateSeedHost(id: c, name: "同 build", canPublish: true),
                     AppUpdateSeedHost(id: d, name: "旧 Argo", canPublish: false)]
        let result = AppUpdateCheckResult(answeredHosts: [a, b, c, d],
                                          offers: [offer(b, "99"), offer(c, "100"), offer(d, "1")],
                                          publishedPackages: 3)
        let targets = AppUpdateSeed.targets(currentBuild: "100", hosts: hosts, result: result)
        XCTAssertEqual(targets, [AppUpdateSeedTarget(hostID: a, hostName: "无包", publishedBuild: nil),
                                 AppUpdateSeedTarget(hostID: b, hostName: "旧包", publishedBuild: "99")])
        // A host that did not answer has an unknown package: never a target.
        let partial = AppUpdateCheckResult(answeredHosts: [b], offers: [offer(b, "99")], publishedPackages: 1)
        XCTAssertEqual(AppUpdateSeed.targets(currentBuild: "100", hosts: hosts, result: partial).map(\.hostID), [b])
        XCTAssertEqual(AppUpdateSeed.targets(currentBuild: "not-a-build", hosts: hosts, result: result), [])
    }

    func testSeedPromptNamesBuildAndEveryHost() {
        let text = AppUpdateSeed.prompt(version: "0.2.0", build: "100", targets: [
            AppUpdateSeedTarget(hostID: a, hostName: "SG", publishedBuild: nil),
            AppUpdateSeedTarget(hostID: b, hostName: "CN", publishedBuild: "99")])
        XCTAssertTrue(text.contains("版本 0.2.0，build 100"), text)
        XCTAssertTrue(text.contains("「SG」（还没有发布包）"), text)
        XCTAssertTrue(text.contains("「CN」（现在发布的是 build 99）"), text)
        XCTAssertEqual(AppUpdateSeed.summary(published: [("SG", "100")], failures: ["「CN」没有发布：x"]),
                       "已发布到「SG」：build 100\n「CN」没有发布：x")
    }

    func testPublishRequestIsAnAuthenticatedPostOfTheExactSize() throws {
        let endpoint = try AppUpdateEndpoint(port: 4321, token: "tok")
        let request = endpoint.publishRequest(arch: "arm64", size: 12345)
        XCTAssertEqual(request.httpMethod, "POST")
        XCTAssertEqual(request.url?.absoluteString, "http://127.0.0.1:4321/api/app/publish?arch=arm64")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer tok")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Content-Length"), "12345")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Content-Type"), "application/zip")
        XCTAssertEqual(AppUpdateSeed.capability, "app.publish")
    }
}

/// The AppKit call sites of install_more, read as text (they do not build on
/// Linux). Each pins the one line the behaviour depends on.
final class InstallMoreWiringTests: XCTestCase {
    func testStatusBarNoticeFollowsTheHostsAutoUpgradeSwitch() throws {
        let body = try LoomSource.slice(LoomSource.read("HostSession.swift"),
                                        from: "private func refreshLoomdSkew", to: "\n    }\n")
        XCTAssertTrue(body.contains("LoomdSkew.notice(hello: hello, manifest: bundle?.manifest, autoInstall: host.autoInstall)"), body)
    }

    func testPairingSheetShowsTheReachabilityHint() throws {
        let body = try LoomSource.slice(LoomSource.read("PairingView.swift"), from: "private func pair()", to: "enum PairingQR")
        XCTAssertTrue(body.contains("self.error = PairingReachability.message(for: error, code: code)"), body)
    }

    func testAboutMenuShowsTheSigningLine() throws {
        XCTAssertTrue(try LoomSource.read("Commands.swift").contains("#selector(AppDelegate.showAbout(_:))"))
        let body = try LoomSource.slice(LoomSource.read("AppDelegate.swift"), from: "@objc func showAbout", to: "\n    }\n")
        XCTAssertTrue(body.contains("AppUpdateSigningPolicy.aboutLine(AppUpdateSigning.currentSignature())"), body)
        XCTAssertTrue(body.contains(".credits: credits"), body)
    }

    /// IN-04: a manual check that found nothing newer asks before uploading,
    /// and only to the computed targets; no other path starts a publish.
    func testSeedingIsAskedAfterAManualCheckAndNothingElseStartsIt() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let check = try LoomSource.slice(source, from: "private func runCheck", to: "// MARK: Publish")
        let targets = try XCTUnwrap(check.range(of: "AppUpdateSeed.targets(currentBuild: build, hosts: seedHosts, result: result, ownSigner: ownSigner)"))
        let ask = try XCTUnwrap(check.range(of: "guard ask(title:"))
        let start = try XCTUnwrap(check.range(of: "publishTask = Task"))
        let manual = try XCTUnwrap(check.range(of: "guard intent.manual else { return }"))
        XCTAssertTrue(manual.lowerBound < targets.lowerBound && targets.lowerBound < ask.lowerBound && ask.lowerBound < start.lowerBound)
        XCTAssertEqual(source.components(separatedBy: "publishTask = Task").count, 2, "one place starts a publish")
        XCTAssertTrue(source.contains("guard checkTask == nil, installTask == nil, publishTask == nil else { return }"))
        XCTAssertTrue(source.contains(#"Self.runDitto(["-c", "-k", "--norsrc", "--noextattr", "--noqtn", "--noacl", "--keepParent", app.path, zip.path], log: log)"#))
    }
}

/// The remote may still run Argo 1.0.9 (program loomd): every instruction to
/// run something there names both commands.
final class RemoteHintTests: XCTestCase {
    func testNamesTheNewAndTheOldCommand() {
        XCTAssertEqual(RemoteHint.command("pair"), "argo pair（旧版远程用 loomd pair）")
        XCTAssertEqual(RemoteHint.command("serve --daemon"), "argo serve --daemon（旧版远程用 loomd serve --daemon）")
    }

    func testTheHintsThatSendTheUserToTheRemoteNameBoth() {
        let texts = [
            PairingReachability.hint(host: "192.0.2.2", port: 6779),
            HostLaunch.missingTokenReason,
            GatewayError.unauthorized("").localizedDescription,
            GatewayError.pairingRejected("").localizedDescription,
        ]
        for text in texts {
            XCTAssertTrue(text.contains("argo pair") && text.contains("loomd pair"), text)
        }
    }
}

final class LegacyMigrationTests: XCTestCase {
    private let legacyCommit = "fe55065f217ec532c4a96b500cffcc9edc3f9f84"
    private let sha = String(repeating: "a", count: 64)

    private func legacy(commit: String? = "fe55065f217e") -> GatewayHello {
        GatewayHello(version: "1.0.15", commit: commit, ptyd: 1, arch: "amd64", build: 4251,
                     capabilities: ["http-warm", "upgrade-preflight"], api: 1)
    }

    private func manifest(version: String = "1.0.16", commit: String = "8ddda44123b9", build: Int = 5000) -> Manifest {
        Manifest(loomd: LoomdVersion(version: version, commit: commit, ptyd: 1, build: build),
                 files: ["linux-amd64/argo": Manifest.File(sha256: sha, size: 10)])
    }

    func testKnownLegacyReleaseKeepsTheServiceWithoutSelectingAnUpload() {
        for commit in ["fe55065f217e", String(legacyCommit.prefix(20)), legacyCommit, legacyCommit.uppercased()] {
            let hello = legacy(commit: commit)
            let plan = UpgradePlan(hello: hello, manifest: manifest(), autoInstall: true)
            XCTAssertNil(plan.key, commit)
            XCTAssertNil(plan.file, commit)
            XCTAssertNotNil(plan.skew, commit)
            XCTAssertFalse(plan.allowsPush(confirmed: false), commit)
            XCTAssertFalse(plan.allowsPush(confirmed: true), commit)
            XCTAssertEqual(UpgradeTiming.decide(plan: plan, hasWindow: true), .none, commit)
            XCTAssertEqual(UpgradeTiming.decide(plan: plan, hasWindow: false), .none, commit)
            XCTAssertNil(LoomdAPI.refusal(hello: hello, hostName: "SG"), commit)
        }
    }

    func testLegacyMigrationNoticeInstallsTheNewCLIBeforeRestarting() throws {
        for autoInstall in [false, true] {
            let hello = legacy()
            let plan = UpgradePlan(hello: hello, manifest: manifest(), autoInstall: autoInstall)
            let notice = try XCTUnwrap(LoomdSkew.notice(hello: hello, manifest: manifest(), autoInstall: autoInstall))
            let text = notice.title
            let compatible = try XCTUnwrap(text.range(of: "确认新旧终端协议兼容"))
            let install = try XCTUnwrap(text.range(of: "安装新版 Argo CLI"))
            let stop = try XCTUnwrap(text.range(of: "argo stop"))
            let serve = try XCTUnwrap(text.range(of: "argo serve --daemon"))
            XCTAssertTrue(compatible.lowerBound < install.lowerBound && install.lowerBound < stop.lowerBound && stop.lowerBound < serve.lowerBound, text)
            XCTAssertTrue(text.contains("服务端") && text.contains("现有构建或安装渠道"), text)
            XCTAssertTrue(text.contains("--port") && text.contains("--token-file") && text.contains("--link"), text)
            XCTAssertTrue(text.contains("无需 scp"), text)
            XCTAssertTrue(text.contains("同协议迁移会保留原终端和 Agent"), text)
            XCTAssertFalse(text.contains("请重新连接，让 Argo"), text)
            XCTAssertFalse(text.contains("打开「自动升级"), text)
            XCTAssertFalse(notice.isDowngrade)
            XCTAssertFalse(notice.isReplace)
            XCTAssertEqual(plan.notes, autoInstall ? [text] : [])
        }
    }

    func testOnlyTheMeasuredLegacyIdentityDefersItsFirstUpgrade() {
        var otherVersion = legacy(), otherBuild = legacy(), missingBuild = legacy(), fixed = legacy()
        otherVersion.version = "1.0.14"
        otherBuild.build = 4250
        missingBuild.build = nil
        fixed.version = "1.0.16"; fixed.commit = "8ddda44123b9"; fixed.build = 4383
        let others = [otherVersion, otherBuild, missingBuild, fixed, legacy(commit: nil), legacy(commit: ""),
                      legacy(commit: "fe550"), legacy(commit: "fe55065f217x"), legacy(commit: legacyCommit + "0"),
                      legacy(commit: "fe55065f217ec532c4a96b500cffcc9edc3f9f80")]
        for hello in others {
            let plan = UpgradePlan(hello: hello, manifest: manifest(), autoInstall: true)
            XCTAssertEqual(plan.key, "linux-amd64/argo", "\(hello)")
            XCTAssertNotNil(plan.file)
            XCTAssertTrue(plan.allowsPush(confirmed: false))
            XCTAssertEqual(UpgradeTiming.decide(plan: plan, hasWindow: true), .afterPage)
            XCTAssertEqual(UpgradeTiming.decide(plan: plan, hasWindow: false), .deferToWindow)
            XCTAssertTrue(plan.notes.isEmpty)
            XCTAssertTrue(LoomdSkew.notice(hello: hello, manifest: manifest())?.title.contains("请重新连接，让 Argo") == true)
        }
    }

    func testTheSameLegacyPackageNeedsNeitherAnUploadNorAMigrationNotice() {
        for running in ["fe55065f217e", legacyCommit] {
            for bundled in ["fe55065f217e", legacyCommit] {
                let hello = legacy(commit: running)
                let same = manifest(version: "1.0.15", commit: bundled, build: 4251)
                let plan = UpgradePlan(hello: hello, manifest: same, autoInstall: true)
                XCTAssertNil(plan.key)
                XCTAssertNil(plan.skew)
                XCTAssertTrue(plan.notes.isEmpty)
                XCTAssertNil(LoomdSkew.notice(hello: hello, manifest: same))
            }
        }
    }

    @MainActor
    func testCompatibleLegacyServiceRetainsTheOnlinePageAndCapabilities() async {
        let hello = legacy()
        let plan = UpgradePlan(hello: hello, manifest: manifest(), autoInstall: true)
        XCTAssertEqual(UpgradeTiming.decide(plan: plan, hasWindow: true), .none)
        XCTAssertNil(LoomdAPI.refusal(hello: hello, hostName: "SG"))
        let core = HostSessionCore(hostID: UUID(), kind: .remote, name: "SG")
        XCTAssertTrue(core.beginConnect(manual: true))
        core.transportOnline(port: 4321, token: "private-fixture", capabilities: hello.capabilities)
        XCTAssertEqual(core.state, .online)
        XCTAssertEqual(core.attachAction(), .loadPage)
        XCTAssertEqual(core.token, "private-fixture")
        XCTAssertEqual(core.capabilities, hello.capabilities)
        XCTAssertEqual(core.registration?.capabilities, hello.capabilities)
    }
}
