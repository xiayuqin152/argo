import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif
import XCTest
@testable import LoomKit

final class AppUpdateGitHubTests: XCTestCase {
    private let validSHA = String(repeating: "a", count: 64)
    private let validSigner = "8b9c67d335824a3e44ea5406449d47fae54a232d4860bbbcbfba52bdd3d4fba5"

    private func manifestJSON(arch: String = "arm64", build: String = "5201", version: String = "1.0.44",
                              commit: String? = "abc123def456", size: Int64 = 1024, sha256: String? = nil,
                              file: String = "Argo-macos-arm64.zip", signer: String? = nil) throws -> Data {
        let m = AppUpdateManifest(arch: arch, build: build, version: version, commit: commit,
                                  size: size, sha256: sha256 ?? validSHA,
                                  publishedAt: "2026-11-30T12:00:00Z", file: file,
                                  signer: signer ?? validSigner)
        return try JSONEncoder().encode(m)
    }

    // MARK: Policy & URL helpers

    func testDefaultBaseURLAndEnvironmentOverride() {
        XCTAssertEqual(AppUpdateGitHub.defaultBaseURL.absoluteString,
                       "https://github.com/xiayuqin152/argo/releases/latest/download")
        XCTAssertEqual(AppUpdateGitHub.baseURL(environment: [:]), AppUpdateGitHub.defaultBaseURL)
        XCTAssertEqual(AppUpdateGitHub.baseURL(environment: [AppUpdateGitHub.environmentKey: "https://mirror.example.com/argo"]).absoluteString,
                       "https://mirror.example.com/argo")
        XCTAssertEqual(AppUpdateGitHub.baseURL(environment: [AppUpdateGitHub.environmentKey: "http://127.0.0.1:9999/releases/latest/download"]).absoluteString,
                       "http://127.0.0.1:9999/releases/latest/download")
        // Non-loopback HTTP override is rejected and falls back to default HTTPS URL.
        XCTAssertEqual(AppUpdateGitHub.baseURL(environment: [AppUpdateGitHub.environmentKey: "http://example.com/argo"]),
                       AppUpdateGitHub.defaultBaseURL)
        XCTAssertEqual(AppUpdateGitHub.baseURL(environment: [AppUpdateGitHub.environmentKey: "file:///tmp/argo"]),
                       AppUpdateGitHub.defaultBaseURL)
    }

    func testSanitizedRedirectRequestStripsCredentials() {
        var req = URLRequest(url: URL(string: "https://objects.githubusercontent.com/asset")!)
        req.setValue("Bearer secret-token", forHTTPHeaderField: "Authorization")
        req.setValue("session=xyz", forHTTPHeaderField: "Cookie")
        req.setValue("Argo", forHTTPHeaderField: "User-Agent")
        let sanitized = AppUpdateGitHub.sanitizedRedirectRequest(req)
        XCTAssertNil(sanitized.value(forHTTPHeaderField: "Authorization"))
        XCTAssertNil(sanitized.value(forHTTPHeaderField: "Cookie"))
        XCTAssertEqual(sanitized.value(forHTTPHeaderField: "User-Agent"), "Argo")
    }

    func testRedirectPolicyEnforcesAllowlistHTTPSAndMaxHops() {
        let allowed = AppUpdateGitHub.allowedHosts
        for host in allowed {
            XCTAssertNil(AppUpdateGitHub.redirectRejection(
                target: URL(string: "https://\(host)/path")!,
                redirectCount: 1, allowedHosts: allowed, allowLoopbackHTTP: false), host)
        }
        XCTAssertNotNil(AppUpdateGitHub.redirectRejection(
            target: URL(string: "https://evil.example.com/path")!,
            redirectCount: 1, allowedHosts: allowed, allowLoopbackHTTP: false))
        XCTAssertNotNil(AppUpdateGitHub.redirectRejection(
            target: URL(string: "http://github.com/path")!,
            redirectCount: 1, allowedHosts: allowed, allowLoopbackHTTP: true),
            "non-loopback HTTP is rejected even when loopback HTTP is allowed")
        XCTAssertNil(AppUpdateGitHub.redirectRejection(
            target: URL(string: "https://github.com/path")!,
            redirectCount: AppUpdateGitHub.maxRedirects, allowedHosts: allowed, allowLoopbackHTTP: false))
        XCTAssertNotNil(AppUpdateGitHub.redirectRejection(
            target: URL(string: "https://github.com/path")!,
            redirectCount: AppUpdateGitHub.maxRedirects + 1, allowedHosts: allowed, allowLoopbackHTTP: false))
    }

    func testPinnedReleaseBaseExtractsConcreteTagDirectory() {
        let hop1 = URL(string: "https://github.com/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.json")!
        XCTAssertEqual(AppUpdateGitHub.pinnedReleaseBase(from: hop1)?.absoluteString,
                       "https://github.com/xiayuqin152/argo/releases/download/v1.0.44")
        let cdn = URL(string: "https://objects.githubusercontent.com/github-production-release-asset/123?sig=abc")!
        XCTAssertNil(AppUpdateGitHub.pinnedReleaseBase(from: cdn))
        let latest = URL(string: "https://github.com/xiayuqin152/argo/releases/latest/download/Argo-macos-arm64.json")!
        XCTAssertNil(AppUpdateGitHub.pinnedReleaseBase(from: latest))
    }

    // MARK: Live loopback HTTP server tests

    func testManifestFetchDirect200() async throws {
        let body = try manifestJSON(build: "5201", version: "1.0.44", size: 2048)
        let server = try GitHubLoopbackServer { path, _ in
            if path == "/xiayuqin152/argo/releases/latest/download/Argo-macos-arm64.json" {
                return .reply(200, headers: ["Content-Type": "application/json"], body: body)
            }
            return .reply(404)
        }
        defer { server.stop() }

        let base = URL(string: "http://127.0.0.1:\(server.port)/xiayuqin152/argo/releases/latest/download")!
        let offer = try await XCTUnwrapAsync(await AppUpdateGitHub.latestOffer(arch: "arm64", baseURL: base))
        XCTAssertEqual(offer.hostID, AppUpdateGitHub.sourceID)
        XCTAssertEqual(offer.hostName, AppUpdateGitHub.sourceName)
        XCTAssertEqual(offer.manifest.build, "5201")
        XCTAssertEqual(offer.manifest.version, "1.0.44")
        XCTAssertTrue(offer.allowsDownload(providerEnabled: false))
        guard case .github(let downloadURL) = offer.source else {
            return XCTFail("expected .github source, got \(offer.source)")
        }
        XCTAssertEqual(downloadURL.absoluteString,
                       "http://127.0.0.1:\(server.port)/xiayuqin152/argo/releases/latest/download/Argo-macos-arm64.zip")
    }

    func testManifestFetchPinsConcreteTagURLFromRedirectHop1AndDownloadsPinnedAsset() async throws {
        let zipPayload = Data("PK\u{03}\u{04}pinned-release-v1.0.44-bytes".utf8)
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-test-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }
        let expectedFile = tempDir.appendingPathComponent("expected.zip")
        try zipPayload.write(to: expectedFile)
        let zipSHA = try AppUpdateDigest.digest(file: expectedFile)
        let manifestData = try manifestJSON(build: "5201", version: "1.0.44",
                                            size: Int64(zipPayload.count), sha256: zipSHA)

        var portRef = 0
        let server = try GitHubLoopbackServer { path, _ in
            switch path {
            case "/xiayuqin152/argo/releases/latest/download/Argo-macos-arm64.json":
                // Hop 1: GitHub redirects /releases/latest/download -> /releases/download/<tag>/...
                return .reply(302, headers: [
                    "Location": "http://127.0.0.1:\(portRef)/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.json",
                ])
            case "/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.json":
                // Hop 2: GitHub redirects concrete tag URL -> CDN asset URL.
                return .reply(302, headers: [
                    "Location": "http://127.0.0.1:\(portRef)/cdn/manifest-blob",
                ])
            case "/cdn/manifest-blob":
                return .reply(200, headers: ["Content-Type": "application/json"], body: manifestData)
            case "/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.zip":
                return .reply(302, headers: [
                    "Location": "http://127.0.0.1:\(portRef)/cdn/zip-v1.0.44",
                ])
            case "/cdn/zip-v1.0.44":
                return .reply(200, headers: ["Content-Type": "application/zip"], body: zipPayload)
            case "/xiayuqin152/argo/releases/latest/download/Argo-macos-arm64.zip":
                // Simulate a newer release overwriting /latest/ between check & download:
                // pinned download must NOT hit this path.
                return .reply(200, body: Data("wrong-newer-release-bytes".utf8))
            default:
                return .reply(404)
            }
        }
        portRef = server.port
        defer { server.stop() }

        let base = URL(string: "http://127.0.0.1:\(server.port)/xiayuqin152/argo/releases/latest/download")!
        let offer = try await XCTUnwrapAsync(await AppUpdateGitHub.latestOffer(arch: "arm64", baseURL: base))
        guard case .github(let downloadURL) = offer.source else {
            return XCTFail("expected .github source")
        }
        XCTAssertEqual(downloadURL.absoluteString,
                       "http://127.0.0.1:\(server.port)/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.zip")

        let dest = tempDir.appendingPathComponent("downloaded.zip")
        try await AppUpdateGitHub.download(from: downloadURL, manifest: offer.manifest, to: dest)
        XCTAssertEqual(try Data(contentsOf: dest), zipPayload)
        XCTAssertTrue(try AppUpdateDigest.matches(file: dest, expected: offer.manifest.sha256))
    }

    func testForeignHostRedirectIsRejected() async throws {
        let server = try GitHubLoopbackServer { _, _ in
            .reply(302, headers: ["Location": "https://evil.example.com/Argo-macos-arm64.json"])
        }
        defer { server.stop() }

        let base = URL(string: "http://127.0.0.1:\(server.port)/releases/latest/download")!
        do {
            _ = try await AppUpdateGitHub.latestOffer(arch: "arm64", baseURL: base)
            XCTFail("expected foreign-host redirect to be rejected")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("未允许的主机"), error.localizedDescription)
        }
    }

    func testMoreThanFiveRedirectsIsRejected() async throws {
        var portRef = 0
        let manifestData = try manifestJSON(build: "5201", version: "1.0.44")
        let server = try GitHubLoopbackServer { path, _ in
            if path.hasSuffix("/Argo-macos-arm64.json") {
                return .reply(302, headers: ["Location": "http://127.0.0.1:\(portRef)/hop/1"])
            }
            if path.hasPrefix("/hop/"), let n = Int(path.dropFirst("/hop/".count)) {
                if n <= 5 {
                    return .reply(302, headers: ["Location": "http://127.0.0.1:\(portRef)/hop/\(n + 1)"])
                }
                return .reply(200, body: manifestData)
            }
            return .reply(404)
        }
        portRef = server.port
        defer { server.stop() }

        let base = URL(string: "http://127.0.0.1:\(server.port)/releases/latest/download")!
        do {
            _ = try await AppUpdateGitHub.latestOffer(arch: "arm64", baseURL: base)
            XCTFail("expected >5 redirects to be rejected")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("重定向次数过多"), error.localizedDescription)
        }
    }

    func testOversizeManifestOver256KiBIsRejected() async throws {
        let oversized = Data(repeating: UInt8(ascii: " "), count: AppUpdateGitHub.maxManifestBytes + 1024)
        let server = try GitHubLoopbackServer { _, _ in
            .reply(200, headers: ["Content-Type": "application/json"], body: oversized)
        }
        defer { server.stop() }

        let base = URL(string: "http://127.0.0.1:\(server.port)/releases/latest/download")!
        do {
            _ = try await AppUpdateGitHub.latestOffer(arch: "arm64", baseURL: base)
            XCTFail("expected >256KiB manifest to be rejected")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("256 KiB"), error.localizedDescription)
        }
    }

    func testManifest404ReturnsNilOffer() async throws {
        let server = try GitHubLoopbackServer { _, _ in .reply(404) }
        defer { server.stop() }

        let base = URL(string: "http://127.0.0.1:\(server.port)/releases/latest/download")!
        let offer = try await AppUpdateGitHub.latestOffer(arch: "arm64", baseURL: base)
        XCTAssertNil(offer)
    }

    func testDownload404And410MapToStalePackage() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-stale-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 100, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")

        for status in [404, 410] {
            let server = try GitHubLoopbackServer { _, _ in .reply(status) }
            defer { server.stop() }
            let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
            let dest = tempDir.appendingPathComponent("out-\(status).zip")
            do {
                try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest)
                XCTFail("expected AppUpdateStalePackage for HTTP \(status)")
            } catch is AppUpdateStalePackage {
                // expected
            } catch {
                XCTFail("expected AppUpdateStalePackage for HTTP \(status), got \(error)")
            }
        }
    }

    func testDownloadSizeMismatchFailsAndRemovesDestination() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-size-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let server = try GitHubLoopbackServer { _, _ in
            .reply(200, body: Data("short".utf8))
        }
        defer { server.stop() }

        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 500, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")
        let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
        let dest = tempDir.appendingPathComponent("badsize.zip")
        do {
            try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest)
            XCTFail("expected size mismatch error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("大小"), error.localizedDescription)
            XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
        }
    }

    func testDownloadCancellationThrowsCancellationError() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-cancel-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let started = DispatchSemaphore(value: 0)
        let server = try GitHubLoopbackServer { _, _ in
            started.signal()
            return .slowStream(declaredLength: 1024 * 1024, chunk: Data(repeating: 0x41, count: 1024), delaySeconds: 10)
        }
        defer { server.stop() }

        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 1024 * 1024, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")
        let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
        let dest = tempDir.appendingPathComponent("cancelled.zip")

        let task = Task {
            try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest)
        }
        _ = started.wait(timeout: .now() + 5)
        try await Task.sleep(nanoseconds: 50_000_000)
        task.cancel()

        do {
            try await task.value
            XCTFail("expected CancellationError")
        } catch is CancellationError {
            // expected
        } catch {
            XCTFail("expected CancellationError, got \(error)")
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
    }

    func testDownload404And410WithOversizedBodyMapToStalePackageAndEmitNoProgress() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-stale-big-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let largeErrorBody = Data(repeating: UInt8(ascii: "x"), count: 4096)
        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 16, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")

        for status in [404, 410] {
            let server = try GitHubLoopbackServer { _, _ in
                .reply(status, headers: ["Content-Type": "text/plain"], body: largeErrorBody)
            }
            defer { server.stop() }
            let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
            let dest = tempDir.appendingPathComponent("stale-\(status).zip")
            let counter = AtomicCounter()
            do {
                try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest) { _, _ in
                    counter.increment()
                }
                XCTFail("expected AppUpdateStalePackage for HTTP \(status)")
            } catch is AppUpdateStalePackage {
                // expected
            } catch {
                XCTFail("expected AppUpdateStalePackage for HTTP \(status) with oversized body, got \(error)")
            }
            XCTAssertEqual(counter.value, 0, "HTTP \(status) must emit no progress callbacks")
            XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
        }
    }

    func testDownload500WithSmallBodyFailsWithHTTP500AndEmitsNoProgress() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-500-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let server = try GitHubLoopbackServer { _, _ in
            .reply(500, headers: ["Content-Type": "text/plain"], body: Data("boom".utf8))
        }
        defer { server.stop() }

        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 500, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")
        let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
        let dest = tempDir.appendingPathComponent("err500.zip")
        let counter = AtomicCounter()
        do {
            try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest) { _, _ in
                counter.increment()
            }
            XCTFail("expected HTTP 500 error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("HTTP 500"), error.localizedDescription)
        }
        XCTAssertEqual(counter.value, 0, "HTTP 500 must emit no progress callbacks")
        XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
    }

    func testDownload200WithOversizedContentLengthAbortsImmediatelyAndLeavesNoDestination() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-overcl-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let server = try GitHubLoopbackServer { _, _ in
            .slowStream(declaredLength: 1024 * 1024, chunk: Data(repeating: 0x41, count: 1024), delaySeconds: 10)
        }
        defer { server.stop() }

        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 2048, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")
        let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
        let dest = tempDir.appendingPathComponent("overcl.zip")
        let counter = AtomicCounter()
        let started = Date()
        do {
            try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest) { _, _ in
                counter.increment()
            }
            XCTFail("expected oversized Content-Length error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("超过清单声明"), error.localizedDescription)
        }
        XCTAssertLessThan(Date().timeIntervalSince(started), 5, "must abort immediately when Content-Length exceeds manifest.size")
        XCTAssertEqual(counter.value, 0, "oversized Content-Length must abort before emitting progress")
        XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: tempDir.path), [])
    }

    func testDownload200StreamingOversizeWithoutContentLengthAbortsAndLeavesNoFiles() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-stream-over-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let oversized = Data(repeating: 0x42, count: 64 * 1024)
        let server = try GitHubLoopbackServer { _, _ in
            .replyWithoutContentLength(200, body: oversized)
        }
        defer { server.stop() }

        let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                         size: 1024, sha256: validSHA,
                                         publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")
        let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
        let dest = tempDir.appendingPathComponent("stream-over.zip")
        do {
            try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest)
            XCTFail("expected streaming oversize error")
        } catch {
            XCTAssertFalse(error is CancellationError)
            XCTAssertTrue(error.localizedDescription.contains("超过清单声明"), error.localizedDescription)
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: tempDir.path), [])
    }

    func testDownloadRejectsInvalidManifestSizeBeforeIssuingRequest() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-gh-badsize-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let requests = AtomicCounter()
        let server = try GitHubLoopbackServer { _, _ in
            requests.increment()
            return .reply(200, body: Data("ok".utf8))
        }
        defer { server.stop() }

        let url = URL(string: "http://127.0.0.1:\(server.port)/releases/download/v1.0.44/Argo-macos-arm64.zip")!
        for badSize: Int64 in [0, -1, AppUpdateManifest.maxBytes + 1] {
            let manifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44",
                                             size: badSize, sha256: validSHA,
                                             publishedAt: "2026-11-30T12:00:00Z", file: "Argo-macos-arm64.zip")
            let dest = tempDir.appendingPathComponent("bad-\(badSize).zip")
            do {
                try await AppUpdateGitHub.download(from: url, manifest: manifest, to: dest)
                XCTFail("expected invalid size error for manifest.size=\(badSize)")
            } catch {
                XCTAssertTrue(error.localizedDescription.contains("更新包大小无效"), error.localizedDescription)
            }
            XCTAssertFalse(FileManager.default.fileExists(atPath: dest.path))
        }
        XCTAssertEqual(requests.value, 0, "invalid manifest.size must fail before issuing any HTTP request")
    }

    // MARK: Multi-source decide composition

    func testMultiSourceDecidePicksHighestBuildBetweenGitHubAndRemoteHost() {
        let hostID = UUID(uuidString: "11111111-2222-3333-4444-555555555555")!
        let ghURL = URL(string: "https://github.com/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.zip")!

        let ghManifest = AppUpdateManifest(arch: "arm64", build: "5201", version: "1.0.44", commit: "aaaa1111",
                                           size: 1000, sha256: validSHA, publishedAt: "2026-11-30T12:00:00Z",
                                           file: "Argo-macos-arm64.zip", signer: validSigner)
        let ghOffer = AppUpdateOffer(hostID: AppUpdateGitHub.sourceID, hostName: AppUpdateGitHub.sourceName,
                                     manifest: ghManifest, source: .github(downloadURL: ghURL))
        let olderHostManifest = AppUpdateManifest(arch: "arm64", build: "5150", version: "1.0.43", commit: "bbbb2222",
                                                  size: 1000, sha256: String(repeating: "b", count: 64),
                                                  publishedAt: "2026-11-29T12:00:00Z",
                                                  file: "Argo-macos-arm64.zip", signer: validSigner)
        let olderHostOffer = AppUpdateOffer(hostID: hostID, hostName: "SG 远程", manifest: olderHostManifest)

        let split1 = AppUpdateSigner.split([olderHostOffer, ghOffer], own: validSigner)
        XCTAssertEqual(split1.foreign, [])
        guard case .offer(let winner1) = AppUpdatePick.decide(split1.usable, currentBuild: "5128") else {
            return XCTFail("expected GitHub offer to win")
        }
        XCTAssertEqual(winner1, ghOffer)
        XCTAssertTrue(winner1.allowsDownload(providerEnabled: false))

        // When a dev host publishes an even newer build (e.g. intranet hotfix), the host wins.
        let newerHostManifest = AppUpdateManifest(arch: "arm64", build: "5205", version: "1.0.45", commit: "cccc3333",
                                                  size: 1000, sha256: String(repeating: "c", count: 64),
                                                  publishedAt: "2026-11-30T13:00:00Z",
                                                  file: "Argo-macos-arm64.zip", signer: validSigner)
        let newerHostOffer = AppUpdateOffer(hostID: hostID, hostName: "SG 远程", manifest: newerHostManifest)
        guard case .offer(let winner2) = AppUpdatePick.decide([ghOffer, newerHostOffer], currentBuild: "5128") else {
            return XCTFail("expected newer dev host offer to win")
        }
        XCTAssertEqual(winner2, newerHostOffer)
        XCTAssertEqual(winner2.source, .host(hostID))

        // When GitHub fails (intranet Mac), the remote host answer is still definitive.
        var intranet = AppUpdateCheckResult(answeredHosts: [hostID],
                                            offers: [olderHostOffer],
                                            failures: ["GitHub Releases：连接超时"],
                                            publishedPackages: 1)
        XCTAssertTrue(intranet.definitive)
        intranet.retainUnanswered(nil, queriedHosts: [hostID, AppUpdateGitHub.sourceID])
        XCTAssertEqual(intranet.decide(currentBuild: "5128"), .offer(olderHostOffer))
    }

    func testGitHubWiringInAppUpdateCenter() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let tick = try LoomSource.slice(source, from: "private func tick()", to: "private func onlineSessions")
        XCTAssertFalse(tick.contains("guard !online.isEmpty else { return }"),
                       "background tick must run even with 0 connected remote hosts")
        XCTAssertTrue(tick.contains("onlineSessions().contains"),
                      "background tick must reuse onlineSessions() for unseen-host detection")
        XCTAssertFalse(tick.contains("remoteSessions.contains"),
                       "background tick must not duplicate remoteSessions filtering without appUpdate capability")
        let onlineSessions = try LoomSource.slice(source, from: "private func onlineSessions", to: "// MARK: Check")
        XCTAssertTrue(onlineSessions.contains("session.capabilities.contains(ShellCapability.appUpdate)"),
                      "onlineSessions must exclude hosts lacking app.update capability to prevent 30 s poll storms")
        let check = try LoomSource.slice(source, from: "func check(manual:", to: "private func runCheck(")
        XCTAssertFalse(check.contains("guard !sessions.isEmpty else"),
                       "manual check must run even with 0 connected remote hosts")
        XCTAssertTrue(check.contains("let capable = onlineSessions(requestedHost: requestedHost)"))
        XCTAssertFalse(check.contains(".filter { $0.host.capabilities.contains(ShellCapability.appUpdate) }"),
                       "capability filtering lives solely in onlineSessions")
        let runCheck = try LoomSource.slice(source, from: "private func runCheck(", to: "// MARK: Install")
        XCTAssertTrue(runCheck.contains("withTaskGroup"), "GitHub and remote hosts must be probed concurrently")
        XCTAssertTrue(runCheck.contains("AppUpdateGitHub.latestOffer(arch: arch)"))
        let runInstall = try LoomSource.slice(source, from: "private func runInstall(", to: "private func cancelInstall()")
        XCTAssertTrue(runInstall.contains("AppUpdateGitHub.download(from: downloadURL, manifest: manifest, to: zip)"))
    }

    private func XCTUnwrapAsync<T>(_ value: T?) throws -> T {
        try XCTUnwrap(value)
    }
}

// MARK: - Pure-Swift loopback HTTP server for deterministic tests (0 child processes)

private final class AtomicCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    func increment() { lock.lock(); count += 1; lock.unlock() }
    var value: Int { lock.lock(); defer { lock.unlock() }; return count }
}

private enum GitHubTestReply: Sendable {
    case reply(Int, headers: [String: String] = [:], body: Data = Data())
    case replyWithoutContentLength(Int, headers: [String: String] = [:], body: Data = Data())
    case slowStream(declaredLength: Int, chunk: Data, delaySeconds: TimeInterval)
}

private final class GitHubLoopbackServer: @unchecked Sendable {
    let port: Int
    private let fd: Int32
    private let lock = NSLock()
    private var stopped = false
    private var clients: Set<Int32> = []
    private let finished = DispatchSemaphore(value: 0)
    private let handle: (String, [String: String]) -> GitHubTestReply

    init(handle: @escaping (String, [String: String]) -> GitHubTestReply) throws {
        signal(SIGPIPE, SIG_IGN)
        self.handle = handle
        #if canImport(Darwin)
        fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        var reuse: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &reuse, socklen_t(MemoryLayout<Int32>.size))
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        let size = socklen_t(MemoryLayout<sockaddr_in>.size)
        let listener = fd
        let bound = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                #if canImport(Darwin)
                Darwin.bind(listener, $0, size)
                #else
                Glibc.bind(listener, $0, size)
                #endif
            }
        }
        #if canImport(Darwin)
        let listening = Darwin.listen(fd, 16)
        #else
        let listening = Glibc.listen(fd, 16)
        #endif
        guard bound == 0, listening == 0 else {
            close(fd)
            throw LoomError.message("test loopback listen failed")
        }
        var outSize = size
        _ = withUnsafeMutablePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(listener, $0, &outSize) }
        }
        port = Int(UInt16(bigEndian: addr.sin_port))
        DispatchQueue.global().async { [self] in
            while true {
                let client = accept(fd, nil, nil)
                if client < 0 {
                    if errno == EINTR || errno == ECONNABORTED { continue }
                    break
                }
                #if canImport(Darwin)
                var noSigPipe: Int32 = 1
                setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))
                #endif
                lock.lock()
                if stopped { lock.unlock(); close(client); break }
                clients.insert(client)
                lock.unlock()
                DispatchQueue.global().async { [self] in
                    self.serve(client)
                    self.lock.lock()
                    self.clients.remove(client)
                    self.lock.unlock()
                    close(client)
                }
            }
            close(fd)
            finished.signal()
        }
    }

    func stop() {
        lock.lock()
        guard !stopped else { lock.unlock(); return }
        stopped = true
        let active = clients
        lock.unlock()
        for client in active {
            _ = shutdown(client, Int32(SHUT_RDWR))
        }
        wakeAccept()
        finished.wait()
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

    private func serve(_ client: Int32) {
        var req = Data()
        let sep = Data("\r\n\r\n".utf8)
        while req.range(of: sep) == nil {
            var buf = [UInt8](repeating: 0, count: 4096)
            let n = recv(client, &buf, buf.count, 0)
            if n <= 0 { return }
            req.append(contentsOf: buf.prefix(n))
            if req.count > 65536 { return }
        }
        guard let headRange = req.range(of: sep),
              let headerText = String(data: req[..<headRange.lowerBound], encoding: .utf8) else { return }
        let lines = headerText.components(separatedBy: "\r\n")
        guard let first = lines.first else { return }
        let parts = first.split(separator: " ")
        guard parts.count >= 2 else { return }
        let path = String(parts[1])
        var headers: [String: String] = [:]
        for line in lines.dropFirst() {
            if let colon = line.firstIndex(of: ":") {
                let k = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
                let v = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
                headers[k] = v
            }
        }

        let reply = handle(path, headers)
        switch reply {
        case .reply(let status, let extraHeaders, let body):
            var response = "HTTP/1.1 \(status) \(reasonPhrase(status))\r\n"
            response += "Content-Length: \(body.count)\r\n"
            response += "Connection: close\r\n"
            for (k, v) in extraHeaders {
                response += "\(k): \(v)\r\n"
            }
            response += "\r\n"
            sendAll(client, Data(response.utf8))
            if !body.isEmpty {
                sendAll(client, body)
            }
        case .replyWithoutContentLength(let status, let extraHeaders, let body):
            var response = "HTTP/1.1 \(status) \(reasonPhrase(status))\r\n"
            response += "Connection: close\r\n"
            for (k, v) in extraHeaders {
                response += "\(k): \(v)\r\n"
            }
            response += "\r\n"
            sendAll(client, Data(response.utf8))
            if !body.isEmpty {
                sendAll(client, body)
            }
        case .slowStream(let declaredLength, let chunk, let delaySeconds):
            let response = "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: \(declaredLength)\r\nConnection: close\r\n\r\n"
            guard sendAll(client, Data(response.utf8)) else { return }
            _ = sendAll(client, chunk)
            let deadline = Date().addingTimeInterval(delaySeconds)
            while Date() < deadline {
                lock.lock()
                let done = stopped
                lock.unlock()
                if done { return }
                Thread.sleep(forTimeInterval: 0.02)
            }
        }
    }

    @discardableResult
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
                if n <= 0 { return false }
                sent += n
            }
            return true
        }
    }

    private func reasonPhrase(_ status: Int) -> String {
        switch status {
        case 200: return "OK"
        case 302: return "Found"
        case 404: return "Not Found"
        case 410: return "Gone"
        case 500: return "Internal Server Error"
        default: return "Status"
        }
    }
}
