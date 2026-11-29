import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// IN-04: in-app updates only reach a dev machine where someone ran
/// `loomd app publish`. A Mac that already runs a newer, locally signed Argo
/// can seed that machine with its own package, so every other Mac paired with
/// it (the same person's second Mac, colleagues sharing the machine) can
/// update in-app. Offered only after a manual check found nothing newer, and
/// only after the user confirms; receiving Macs still check the signature
/// against their own designated requirement.
public struct AppUpdateSeedTarget: Equatable, Sendable {
    public let hostID: UUID
    public let hostName: String
    /// The build the host publishes now; nil when it has none.
    public let publishedBuild: String?

    public init(hostID: UUID, hostName: String, publishedBuild: String?) {
        self.hostID = hostID
        self.hostName = hostName
        self.publishedBuild = publishedBuild
    }
}

/// One host the manual check asked: whether its loomd accepts uploads
/// (capability `app.publish`).
public struct AppUpdateSeedHost: Equatable, Sendable {
    public let id: UUID
    public let name: String
    public let canPublish: Bool

    public init(id: UUID, name: String, canPublish: Bool) {
        self.id = id
        self.name = name
        self.canPublish = canPublish
    }
}

public enum AppUpdateSeed {
    /// Health capability of a loomd that serves POST /api/app/publish.
    public static let capability = "app.publish"

    /// Hosts that answered the check, accept uploads, and publish nothing or
    /// an older build than this Mac runs. A host that failed to answer is
    /// never a target: its published build is unknown.
    /// BG97-02: a host whose package another certificate signed is not a
    /// target either; loomd would refuse the upload, and replacing it would
    /// leave that signer's Macs without an update.
    public static func targets(currentBuild: String, hosts: [AppUpdateSeedHost],
                               result: AppUpdateCheckResult, ownSigner: String? = nil) -> [AppUpdateSeedTarget] {
        guard AppUpdateVersion.valid(currentBuild) else { return [] }
        return hosts.compactMap { host in
            guard host.canPublish, result.answeredHosts.contains(host.id) else { return nil }
            let manifest = result.offers.first { $0.hostID == host.id }?.manifest
            if let signer = manifest?.signer, signer != ownSigner { return nil }
            let published = manifest?.build
            if let published, !AppUpdateVersion.isNewer(currentBuild, than: published) { return nil }
            return AppUpdateSeedTarget(hostID: host.id, hostName: host.name, publishedBuild: published)
        }
    }

    /// Where a newer Argo comes from when neither GitHub Releases nor any dev
    /// machine publishes one yet.
    public static let whereFrom =
        "Argo 会优先从 GitHub Releases（https://github.com/xiayuqin152/argo/releases）检查签名更新；在无外网环境下，也可在远程上执行 argo app publish <Argo-macos-<arch>.zip> 发布，或直接把新版 Argo 覆盖到「应用程序」。"

    /// The confirmation that names this build and every target.
    public static func prompt(version: String, build: String, targets: [AppUpdateSeedTarget]) -> String {
        let names = targets.map { target in
            "「\(target.hostName)」" + (target.publishedBuild.map { "（现在发布的是 build \($0)）" } ?? "（还没有发布包）")
        }.joined(separator: "、")
        return "可以把这台 Mac 上的 Argo（版本 \(version)，build \(build)）发布到 \(names)。"
            + "之后连接这些远程、签名与这台相同的其它 Mac 检查更新时就能应用内更新到它。"
            + "包存在远程的 ~/.local/state/loom/app-updates 里，替换该架构原来的包。"
    }

    /// One line per host after the uploads.
    public static func summary(published: [(name: String, build: String)], failures: [String]) -> String {
        var lines = published.map { "已发布到「\($0.name)」：build \($0.build)" }
        lines += failures
        return lines.joined(separator: "\n")
    }
}

extension AppUpdateEndpoint {
    /// POST /api/app/publish?arch=…: the zip is the body, its exact length is
    /// the Content-Length the server bounds the read with.
    func publishRequest(arch: String, size: Int64) -> URLRequest {
        var request = request("/api/app/publish", query: [URLQueryItem(name: "arch", value: arch)])
        request.httpMethod = "POST"
        request.timeoutInterval = 30 * 60
        request.setValue("application/zip", forHTTPHeaderField: "Content-Type")
        request.setValue(String(size), forHTTPHeaderField: "Content-Length")
        return request
    }
}

extension AppUpdateClient {
    /// Uploads `zip` as this architecture's package and returns the manifest
    /// the dev machine now serves. Progress is bytes sent of the file size.
    public static func publish(to endpoint: AppUpdateEndpoint, zip: URL, arch: String = AppUpdateManifest.currentArch,
                               progress: @escaping @Sendable (Int64, Int64) -> Void = { _, _ in }) async throws -> AppUpdateManifest {
        let size = (try FileManager.default.attributesOfItem(atPath: zip.path)[.size] as? NSNumber)?.int64Value ?? 0
        guard size > 0 else { throw LoomError.message("打包出的 Argo 安装包为空") }
        let upload = AppUpdateHTTPUpload(progress: progress)
        let (data, status) = try await upload.run(endpoint.publishRequest(arch: arch, size: size), file: zip)
        guard status == 200 else {
            throw LoomError.message(errorMessage(data, fallback: "远程没有接受这个包（HTTP \(status)）"))
        }
        do { return try JSONDecoder().decode(AppUpdateManifest.self, from: data) }
        catch { throw LoomError.message("远程返回的发布结果无法解析") }
    }
}

/// Upload delegate: progress from didSendBodyData, the reply body collected
/// for the status and error text. Same session rules as the download: no
/// proxy, cookies, cache or redirects.
private final class AppUpdateHTTPUpload: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let progress: @Sendable (Int64, Int64) -> Void
    private var continuation: CheckedContinuation<(Data, Int), Error>?
    private var body = Data()
    private let lock = NSLock()
    private var task: URLSessionUploadTask?
    private var cancelled = false

    init(progress: @escaping @Sendable (Int64, Int64) -> Void) {
        self.progress = progress
    }

    func run(_ request: URLRequest, file: URL) async throws -> (Data, Int) {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<(Data, Int), Error>) in
                lock.lock()
                if cancelled {
                    lock.unlock()
                    continuation.resume(throwing: CancellationError())
                    return
                }
                self.continuation = continuation
                let config = URLSessionConfiguration.ephemeral
                config.connectionProxyDictionary = [:]
                config.httpCookieStorage = nil
                config.urlCache = nil
                config.timeoutIntervalForResource = 30 * 60
                let queue = OperationQueue()
                queue.maxConcurrentOperationCount = 1
                let session = URLSession(configuration: config, delegate: self, delegateQueue: queue)
                let task = session.uploadTask(with: request, fromFile: file)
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

    func urlSession(_ session: URLSession, task: URLSessionTask, didSendBodyData bytesSent: Int64,
                    totalBytesSent: Int64, totalBytesExpectedToSend: Int64) {
        progress(totalBytesSent, totalBytesExpectedToSend)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        body.append(data)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        session.finishTasksAndInvalidate()
        lock.lock()
        let continuation = self.continuation
        self.continuation = nil
        lock.unlock()
        if let error {
            if (error as? URLError)?.code == .cancelled {
                continuation?.resume(throwing: CancellationError())
            } else {
                continuation?.resume(throwing: LoomError.message("上传 Argo 安装包失败：\(error.localizedDescription)"))
            }
            return
        }
        let status = (task.response as? HTTPURLResponse)?.statusCode ?? 0
        continuation?.resume(returning: (body, status))
    }
}
