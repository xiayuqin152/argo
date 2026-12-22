import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// Direct GitHub Releases updater for Argo.app.
///
/// Manifest checks hit `/releases/latest/download/Argo-macos-<arch>.json` and
/// pin the concrete release tag URL (`/releases/download/<tag>/<file>`) from
/// redirect hop 1 so a newer release published between check and confirmation
/// cannot race the download. Downloads use ephemeral sessions while keeping the
/// macOS system proxy enabled, strictly bound redirects, and hand off to the
/// existing SHA-256 + ZIP inspection + Security signature trust chain.
public enum AppUpdateGitHub {
    public static let defaultBaseURL = URL(string: "https://github.com/xiayuqin152/argo/releases/latest/download")!
    public static let environmentKey = "ARGO_UPDATE_GITHUB_URL"
    public static let sourceID = UUID(uuidString: "00000000-0000-4000-8000-676974687562")!
    public static let sourceName = "GitHub Releases"
    public static let maxRedirects = 5
    public static let maxManifestBytes = 256 * 1024
    public static let manifestTimeout: TimeInterval = 15

    public static let allowedHosts: Set<String> = [
        "github.com",
        "objects.githubusercontent.com",
        "release-assets.githubusercontent.com",
        "github-releases.githubusercontent.com",
    ]

    /// Resolves the release base URL, honoring `ARGO_UPDATE_GITHUB_URL` when
    /// set to a valid HTTPS URL (or loopback HTTP URL for local testing).
    public static func baseURL(environment: [String: String] = ProcessInfo.processInfo.environment) -> URL {
        guard let raw = environment[environmentKey]?.trimmingCharacters(in: .whitespacesAndNewlines),
              !raw.isEmpty,
              let url = URL(string: raw),
              let scheme = url.scheme?.lowercased(),
              let host = url.host, !host.isEmpty else {
            return defaultBaseURL
        }
        if scheme == "https" || (scheme == "http" && isLoopbackHost(host)) {
            return url
        }
        return defaultBaseURL
    }

    public static func isLoopbackHost(_ host: String?) -> Bool {
        guard let host = host?.lowercased() else { return false }
        return host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]"
    }

    /// Validates a redirect target against the hop limit, scheme rule, and host
    /// allowlist. Returns nil when allowed, or a Chinese reason when rejected.
    public static func redirectRejection(target: URL, redirectCount: Int,
                                         allowedHosts: Set<String>,
                                         allowLoopbackHTTP: Bool) -> String? {
        if redirectCount > maxRedirects {
            return "GitHub 更新重定向次数过多（超过 \(maxRedirects) 次）"
        }
        guard let scheme = target.scheme?.lowercased(),
              let host = target.host?.lowercased(), !host.isEmpty else {
            return "GitHub 更新重定向地址无效"
        }
        if scheme == "https" {
            // Allowed only for hosts on the allowlist.
        } else if scheme == "http", allowLoopbackHTTP, isLoopbackHost(host) {
            // Loopback HTTP is permitted only when the caller explicitly started
            // against a loopback test URL.
        } else {
            return "GitHub 更新拒绝非 HTTPS 重定向（\(scheme)://\(host)）"
        }
        guard allowedHosts.contains(host) else {
            return "GitHub 更新拒绝跳转到未允许的主机（\(host)）"
        }
        return nil
    }

    /// Strips credential headers before following a redirect.
    public static func sanitizedRedirectRequest(_ request: URLRequest) -> URLRequest {
        var copy = request
        if let headers = copy.allHTTPHeaderFields {
            for key in headers.keys {
                let lower = key.lowercased()
                if lower == "authorization" || lower == "cookie" {
                    copy.setValue(nil, forHTTPHeaderField: key)
                }
            }
        }
        copy.setValue(nil, forHTTPHeaderField: "Authorization")
        copy.setValue(nil, forHTTPHeaderField: "Cookie")
        return copy
    }

    /// Extracts the concrete `.../releases/download/<tag>` directory URL from a
    /// GitHub redirect URL such as
    /// `https://github.com/xiayuqin152/argo/releases/download/v1.0.44/Argo-macos-arm64.json`.
    public static func pinnedReleaseBase(from url: URL) -> URL? {
        let parts = url.pathComponents
        guard parts.count >= 5, parts.first == "/" else { return nil }
        for index in 1..<(parts.count - 3) {
            guard parts[index] == "releases", parts[index + 1] == "download" else { continue }
            let tag = parts[index + 2]
            guard !tag.isEmpty, tag != ".", tag != ".." else { return nil }
            let dirParts = parts[1..<(parts.count - 1)]
            var components = URLComponents()
            components.scheme = url.scheme
            components.host = url.host
            components.port = url.port
            components.path = "/" + dirParts.joined(separator: "/")
            return components.url
        }
        return nil
    }

    private static func policy(for startURL: URL) throws -> (allowedHosts: Set<String>, allowLoopbackHTTP: Bool) {
        guard let scheme = startURL.scheme?.lowercased(),
              let host = startURL.host?.lowercased(), !host.isEmpty else {
            throw LoomError.message("GitHub 更新地址无效")
        }
        let allowLoopbackHTTP: Bool
        if scheme == "https" {
            allowLoopbackHTTP = false
        } else if scheme == "http", isLoopbackHost(host) {
            allowLoopbackHTTP = true
        } else {
            throw LoomError.message("GitHub 更新地址必须使用 HTTPS")
        }
        var hosts = allowedHosts
        hosts.insert(host)
        return (hosts, allowLoopbackHTTP)
    }

    /// Fetches and validates `Argo-macos-<arch>.json` from GitHub Releases.
    /// Returns nil on HTTP 404 (no release published for this architecture yet).
    public static func latestOffer(arch: String = AppUpdateManifest.currentArch,
                                   baseURL: URL = AppUpdateGitHub.baseURL(),
                                   timeout: TimeInterval = manifestTimeout) async throws -> AppUpdateOffer? {
        let policy = try policy(for: baseURL)
        let manifestURL = baseURL.appendingPathComponent("Argo-macos-\(arch).json")
        var request = URLRequest(url: manifestURL, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        request.httpMethod = "GET"
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.setValue("Argo", forHTTPHeaderField: "User-Agent")

        let fetcher = GitHubManifestFetch(allowedHosts: policy.allowedHosts,
                                          allowLoopbackHTTP: policy.allowLoopbackHTTP,
                                          timeout: timeout)
        let fetched = try await fetcher.run(request)
        if fetched.statusCode == 404 {
            return nil
        }
        guard fetched.statusCode == 200 else {
            throw LoomError.message("无法从 GitHub Releases 获取更新信息（HTTP \(fetched.statusCode)）")
        }
        let manifest: AppUpdateManifest
        do {
            manifest = try JSONDecoder().decode(AppUpdateManifest.self, from: fetched.data)
        } catch {
            throw LoomError.message("GitHub Releases 返回的更新信息无法解析")
        }
        if let reason = manifest.validate(arch: arch) {
            throw LoomError.message("GitHub Releases 返回的更新信息无效：\(reason)")
        }

        let downloadBase = fetched.pinnedReleaseBase ?? baseURL
        let downloadURL = downloadBase.appendingPathComponent(manifest.file)
        if let rejection = redirectRejection(target: downloadURL, redirectCount: 0,
                                             allowedHosts: policy.allowedHosts,
                                             allowLoopbackHTTP: policy.allowLoopbackHTTP) {
            throw LoomError.message(rejection)
        }
        return AppUpdateOffer(hostID: sourceID,
                              hostName: sourceName,
                              manifest: manifest,
                              explicitlyRequested: false,
                              source: .github(downloadURL: downloadURL))
    }

    /// Streams the release ZIP to `destination`, verifying HTTP status (404/410
    /// maps to `AppUpdateStalePackage`) and exact byte size against `manifest.size`.
    public static func download(from url: URL, manifest: AppUpdateManifest, to destination: URL,
                                progress: @escaping @Sendable (Int64, Int64) -> Void = { _, _ in }) async throws {
        guard manifest.size > 0, manifest.size <= AppUpdateManifest.maxBytes else {
            throw LoomError.message("更新包大小无效：\(manifest.size) 字节")
        }
        let policy = try policy(for: url)
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 60)
        request.httpMethod = "GET"
        request.setValue("Argo", forHTTPHeaderField: "User-Agent")

        let downloader = GitHubAssetDownload(destination: destination,
                                             expectedSize: manifest.size,
                                             allowedHosts: policy.allowedHosts,
                                             allowLoopbackHTTP: policy.allowLoopbackHTTP,
                                             progress: progress)
        try await downloader.run(request)
    }
}

private struct GitHubManifestFetchResult: Sendable {
    let statusCode: Int
    let data: Data
    let pinnedReleaseBase: URL?
}

/// Ephemeral manifest fetcher that preserves the macOS system proxy, enforces
/// redirect rules + 256 KiB cap, and captures the concrete release tag URL from
/// redirect hop 1.
private final class GitHubManifestFetch: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let allowedHosts: Set<String>
    private let allowLoopbackHTTP: Bool
    private let timeout: TimeInterval
    private let lock = NSLock()
    private var continuation: CheckedContinuation<GitHubManifestFetchResult, Error>?
    private var task: URLSessionDataTask?
    private var cancelled = false
    private var redirectCount = 0
    private var pinnedBase: URL?
    private var body = Data()
    private var failure: Error?

    init(allowedHosts: Set<String>, allowLoopbackHTTP: Bool, timeout: TimeInterval) {
        self.allowedHosts = allowedHosts
        self.allowLoopbackHTTP = allowLoopbackHTTP
        self.timeout = timeout
    }

    func run(_ request: URLRequest) async throws -> GitHubManifestFetchResult {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<GitHubManifestFetchResult, Error>) in
                lock.lock()
                if cancelled {
                    lock.unlock()
                    continuation.resume(throwing: CancellationError())
                    return
                }
                self.continuation = continuation
                let config = URLSessionConfiguration.ephemeral
                // Keep macOS system proxy enabled: do NOT set connectionProxyDictionary = [:].
                config.httpCookieStorage = nil
                config.httpShouldSetCookies = false
                config.urlCache = nil
                config.timeoutIntervalForRequest = timeout
                config.timeoutIntervalForResource = timeout
                let queue = OperationQueue()
                queue.maxConcurrentOperationCount = 1
                let session = URLSession(configuration: config, delegate: self, delegateQueue: queue)
                let task = session.dataTask(with: request)
                self.task = task
                lock.unlock()
                task.resume()
            }
        } onCancel: {
            lock.lock()
            cancelled = true
            let task = self.task
            lock.unlock()
            task?.cancel()
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        redirectCount += 1
        guard let target = request.url else {
            failure = LoomError.message("GitHub 更新重定向地址缺失")
            completionHandler(nil)
            task.cancel()
            return
        }
        if let reason = AppUpdateGitHub.redirectRejection(target: target,
                                                          redirectCount: redirectCount,
                                                          allowedHosts: allowedHosts,
                                                          allowLoopbackHTTP: allowLoopbackHTTP) {
            failure = LoomError.message(reason)
            completionHandler(nil)
            task.cancel()
            return
        }
        if pinnedBase == nil, let base = AppUpdateGitHub.pinnedReleaseBase(from: target) {
            pinnedBase = base
        }
        completionHandler(AppUpdateGitHub.sanitizedRedirectRequest(request))
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask,
                    didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        if response.expectedContentLength > Int64(AppUpdateGitHub.maxManifestBytes) {
            failure = LoomError.message("GitHub 更新清单体积超过上限（最大 256 KiB）")
            completionHandler(.cancel)
            return
        }
        completionHandler(.allow)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        if body.count + data.count > AppUpdateGitHub.maxManifestBytes {
            failure = LoomError.message("GitHub 更新清单体积超过上限（最大 256 KiB）")
            dataTask.cancel()
            return
        }
        body.append(data)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        session.finishTasksAndInvalidate()
        lock.lock()
        let continuation = self.continuation
        self.continuation = nil
        let userCancelled = self.cancelled
        lock.unlock()
        guard let continuation else { return }
        if userCancelled {
            continuation.resume(throwing: CancellationError())
            return
        }
        if let failure {
            continuation.resume(throwing: failure)
            return
        }
        if let error {
            if (error as? URLError)?.code == .cancelled {
                continuation.resume(throwing: CancellationError())
            } else {
                continuation.resume(throwing: LoomError.message("连接 GitHub Releases 失败：\(error.localizedDescription)"))
            }
            return
        }
        guard let http = task.response as? HTTPURLResponse else {
            continuation.resume(throwing: LoomError.message("GitHub Releases 返回了无效的响应"))
            return
        }
        continuation.resume(returning: GitHubManifestFetchResult(statusCode: http.statusCode,
                                                                 data: body,
                                                                 pinnedReleaseBase: pinnedBase))
    }
}

/// Ephemeral streaming download delegate for GitHub Release assets. Preserves
/// the macOS system proxy, enforces redirect allowlist/hop-limit/header-stripping,
/// validates HTTP status (mapping 404/410 to `AppUpdateStalePackage`) and
/// `Content-Length` before accepting body bytes, streams to a private temporary
/// file with a strict byte ceiling, and atomically moves into `destination`
/// only after exact `size == manifest.size` verification.
private final class GitHubAssetDownload: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let destination: URL
    private let expectedSize: Int64
    private let allowedHosts: Set<String>
    private let allowLoopbackHTTP: Bool
    private let progress: @Sendable (Int64, Int64) -> Void
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Void, Error>?
    private var session: URLSession?
    private var dataTask: URLSessionDataTask?
    private var cancelled = false
    private var redirectCount = 0
    private var responseExpectedLength: Int64 = -1
    private var bytesWritten: Int64 = 0
    private var tempFile: URL?
    private var fileHandle: FileHandle?
    private var failure: Error?

    init(destination: URL, expectedSize: Int64, allowedHosts: Set<String>,
         allowLoopbackHTTP: Bool, progress: @escaping @Sendable (Int64, Int64) -> Void) {
        self.destination = destination
        self.expectedSize = expectedSize
        self.allowedHosts = allowedHosts
        self.allowLoopbackHTTP = allowLoopbackHTTP
        self.progress = progress
    }

    func run(_ request: URLRequest) async throws {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                lock.lock()
                if cancelled {
                    lock.unlock()
                    continuation.resume(throwing: CancellationError())
                    return
                }
                self.continuation = continuation
                let config = URLSessionConfiguration.ephemeral
                // Keep macOS system proxy enabled: do NOT set connectionProxyDictionary = [:].
                config.httpCookieStorage = nil
                config.httpShouldSetCookies = false
                config.urlCache = nil
                config.timeoutIntervalForResource = 30 * 60
                let queue = OperationQueue()
                queue.maxConcurrentOperationCount = 1
                let session = URLSession(configuration: config, delegate: self, delegateQueue: queue)
                self.session = session
                let task = session.dataTask(with: request)
                self.dataTask = task
                lock.unlock()
                task.resume()
            }
        } onCancel: {
            lock.lock()
            cancelled = true
            let task = dataTask
            lock.unlock()
            task?.cancel()
        }
    }

    private func cleanupTempFile() {
        try? fileHandle?.close()
        fileHandle = nil
        if let tempFile {
            try? FileManager.default.removeItem(at: tempFile)
            self.tempFile = nil
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        redirectCount += 1
        guard let target = request.url else {
            failure = LoomError.message("GitHub 下载重定向地址缺失")
            completionHandler(nil)
            task.cancel()
            return
        }
        if let reason = AppUpdateGitHub.redirectRejection(target: target,
                                                          redirectCount: redirectCount,
                                                          allowedHosts: allowedHosts,
                                                          allowLoopbackHTTP: allowLoopbackHTTP) {
            failure = LoomError.message(reason)
            completionHandler(nil)
            task.cancel()
            return
        }
        completionHandler(AppUpdateGitHub.sanitizedRedirectRequest(request))
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask,
                    didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        guard failure == nil else {
            completionHandler(.cancel)
            return
        }
        guard let http = response as? HTTPURLResponse else {
            failure = LoomError.message("GitHub Releases 返回了无效的响应")
            completionHandler(.cancel)
            return
        }
        if http.statusCode != 200 {
            if http.statusCode == 404 || http.statusCode == 410 {
                failure = AppUpdateStalePackage()
            } else {
                failure = LoomError.message("从 GitHub Releases 下载更新包失败（HTTP \(http.statusCode)）")
            }
            completionHandler(.cancel)
            return
        }
        if response.expectedContentLength > expectedSize {
            failure = LoomError.message("下载的更新包大小超过清单声明（期望 \(expectedSize) 字节）")
            completionHandler(.cancel)
            return
        }
        responseExpectedLength = response.expectedContentLength
        let parent = destination.deletingLastPathComponent()
        let tempURL = parent.appendingPathComponent(".argo-download-\(UUID().uuidString).tmp")
        guard FileManager.default.createFile(atPath: tempURL.path, contents: nil, attributes: [.posixPermissions: 0o600]) else {
            failure = LoomError.message("保存更新包失败：无法创建临时文件")
            completionHandler(.cancel)
            return
        }
        do {
            fileHandle = try FileHandle(forWritingTo: tempURL)
            tempFile = tempURL
        } catch {
            try? FileManager.default.removeItem(at: tempURL)
            failure = LoomError.message("保存更新包失败：\(error.localizedDescription)")
            completionHandler(.cancel)
            return
        }
        completionHandler(.allow)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        guard failure == nil else {
            dataTask.cancel()
            return
        }
        let nextTotal = bytesWritten + Int64(data.count)
        if nextTotal > expectedSize {
            failure = LoomError.message("下载的更新包大小超过清单声明（期望 \(expectedSize) 字节）")
            cleanupTempFile()
            dataTask.cancel()
            return
        }
        guard let handle = fileHandle else {
            failure = LoomError.message("保存更新包失败：临时文件未打开")
            cleanupTempFile()
            dataTask.cancel()
            return
        }
        do {
            try handle.write(contentsOf: data)
        } catch {
            failure = LoomError.message("保存更新包失败：\(error.localizedDescription)")
            cleanupTempFile()
            dataTask.cancel()
            return
        }
        bytesWritten = nextTotal
        let reportedExpected = responseExpectedLength > 0 ? min(responseExpectedLength, expectedSize) : expectedSize
        progress(bytesWritten, reportedExpected)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        session.finishTasksAndInvalidate()
        self.session = nil
        lock.lock()
        let continuation = self.continuation
        self.continuation = nil
        let userCancelled = self.cancelled
        lock.unlock()
        guard let continuation else {
            cleanupTempFile()
            return
        }
        if userCancelled {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            continuation.resume(throwing: CancellationError())
            return
        }
        if let failure {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            continuation.resume(throwing: failure)
            return
        }
        if let error {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            if (error as? URLError)?.code == .cancelled {
                continuation.resume(throwing: CancellationError())
            } else {
                continuation.resume(throwing: LoomError.message("从 GitHub Releases 下载更新包失败：\(error.localizedDescription)"))
            }
            return
        }
        do {
            try fileHandle?.close()
            fileHandle = nil
        } catch {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            continuation.resume(throwing: LoomError.message("保存更新包失败：\(error.localizedDescription)"))
            return
        }
        guard let tempFile else {
            continuation.resume(throwing: LoomError.message("下载的更新包未保存"))
            return
        }
        let actualSize = (try? FileManager.default.attributesOfItem(atPath: tempFile.path)[.size] as? NSNumber)?.int64Value ?? 0
        guard actualSize > 0 else {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            continuation.resume(throwing: LoomError.message("下载的更新包为空"))
            return
        }
        guard actualSize == expectedSize else {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            continuation.resume(throwing: LoomError.message("下载的更新包大小（\(actualSize) 字节）与清单（\(expectedSize) 字节）不一致"))
            return
        }
        do {
            if FileManager.default.fileExists(atPath: destination.path) {
                try FileManager.default.removeItem(at: destination)
            }
            try FileManager.default.moveItem(at: tempFile, to: destination)
            self.tempFile = nil
        } catch {
            cleanupTempFile()
            try? FileManager.default.removeItem(at: destination)
            continuation.resume(throwing: LoomError.message("保存更新包失败：\(error.localizedDescription)"))
            return
        }
        continuation.resume()
    }
}
