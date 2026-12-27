import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(CryptoKit)
import CryptoKit
#endif

/// The published package of one Mac architecture, as served by
/// GET /api/app/latest?arch=. The Mac re-validates it: the dev machine is a
/// paired host, but a manifest is still untrusted input for path and size.
public struct AppUpdateManifest: Codable, Equatable, Sendable {
    public let arch: String
    public let build: String
    public let version: String
    public let commit: String?
    public let size: Int64
    public let sha256: String
    public let publishedAt: String
    public let file: String
    /// What changed, in the LD's words (FT45-01); nil when none was written.
    public let notes: String?
    /// SHA-256 of the certificate that signed the package (BG97-02); nil for
    /// ad-hoc, unsigned, or a loomd that predates the field.
    public let signer: String?
    /// The Darwin runtime bundled for this Mac; absent in older manifests.
    public let localLoomd: LoomdVersion?

    public init(arch: String, build: String, version: String, commit: String? = nil,
                size: Int64, sha256: String, publishedAt: String, file: String, notes: String? = nil,
                signer: String? = nil, localLoomd: LoomdVersion? = nil) {
        self.arch = arch
        self.build = build
        self.version = version
        self.commit = commit
        self.size = size
        self.sha256 = sha256
        self.publishedAt = publishedAt
        self.file = file
        self.notes = notes
        self.signer = signer
        self.localLoomd = localLoomd
    }

    /// The architecture this build runs as. Rosetta reports x86_64, which is
    /// the amd64 package the dev machine publishes.
    public static var currentArch: String {
        #if arch(arm64)
        return "arm64"
        #else
        return "amd64"
        #endif
    }

    /// Validation failures are user-facing Chinese text; nil means usable.
    public func validate(arch expectedArch: String = AppUpdateManifest.currentArch) -> String? {
        guard arch == expectedArch else { return "更新包是 \(arch) 版本，当前 Mac 需要 \(expectedArch)" }
        guard AppUpdateVersion.valid(build) else { return "更新包的 build 号无效：\(build)" }
        guard !version.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, version.utf8.count <= 128,
              !version.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            return "更新包的版本号无效"
        }
        if let commit, !AppUpdateVersion.validCommit(commit) { return "更新包的提交标识无效" }
        guard sha256.utf8.count == 64,
              sha256.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }) else {
            return "更新包的 sha256 无效"
        }
        guard size > 0, size <= AppUpdateManifest.maxBytes else { return "更新包大小无效：\(size) 字节" }
        guard AppUpdateVersion.validDate(publishedAt) else { return "更新包的发布时间无效" }
        let name = file as NSString
        guard name.lastPathComponent == file, file.hasSuffix(".zip"), file.utf8.count <= 200,
              !file.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            return "更新包的文件名无效"
        }
        if let notes, let reason = AppUpdateNotes.invalid(notes) { return reason }
        if let signer, !AppUpdateSigner.valid(signer) { return "更新包的签名者无效" }
        if let localLoomd, (localLoomd.ptyd ?? 0) < 1 || localLoomd.buildNumber < 0 { return "更新包记录的 Argo 无效" }
        return nil
    }

    public static let maxBytes: Int64 = 1024 * 1024 * 1024

    /// Human-readable size for the confirmation sheet.
    public var sizeText: String {
        ByteCountFormatter.string(fromByteCount: size, countStyle: .file)
    }
}

/// CFBundleVersion comparison and manifest field formats. CFBundleVersion is
/// one to three period-separated integers; a non-numeric string is rejected
/// rather than compared lexicographically.
public enum AppUpdateVersion {
    public static func shortCommit(_ commit: String?) -> String {
        guard let commit, !commit.isEmpty else { return "未知" }
        return String(commit.prefix(7))
    }

    public static func components(_ value: String) -> [Int]? {
        let parts = value.split(separator: ".", omittingEmptySubsequences: false)
        guard (1...3).contains(parts.count) else { return nil }
        var out: [Int] = []
        for part in parts {
            guard !part.isEmpty, part.allSatisfy(\.isNumber), let number = Int(part) else { return nil }
            out.append(number)
        }
        return out
    }

    public static func valid(_ build: String) -> Bool { components(build) != nil }

    public static func isNewer(_ candidate: String, than current: String) -> Bool {
        guard let a = components(candidate), let b = components(current) else { return false }
        return compare(a, b) > 0
    }

    /// CFBundleShortVersionString is also normally dotted numbers. Use the
    /// same numeric order when both sides are, and fall back to the plain
    /// string order only for unusual versions.
    public static func isNewerVersion(_ candidate: String, than current: String) -> Bool {
        if let a = components(candidate), let b = components(current) { return compare(a, b) > 0 }
        return candidate > current
    }

    private static func compare(_ a: [Int], _ b: [Int]) -> Int {
        let count = max(a.count, b.count)
        for i in 0..<count {
            let x = i < a.count ? a[i] : 0
            let y = i < b.count ? b[i] : 0
            if x != y { return x < y ? -1 : 1 }
        }
        return 0
    }

    public static func validCommit(_ commit: String) -> Bool {
        !commit.isEmpty && commit.utf8.count <= 64 && commit.unicodeScalars.allSatisfy {
            CharacterSet.alphanumerics.contains($0) || "._+-".unicodeScalars.contains($0)
        }
    }

    public static func validDate(_ value: String) -> Bool {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if formatter.date(from: value) != nil { return true }
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: value) != nil
    }
}

/// File digest used by the update path. CryptoKit is used on macOS; the
/// Linux test build uses the small SHA-256 below, so `digestMatches` is
/// exercised by the same tests on both platforms.
public enum AppUpdateDigest {
    public static func digest(file: URL) throws -> String {
        let handle = try FileHandle(forReadingFrom: file)
        defer { try? handle.close() }
        #if canImport(CryptoKit)
        var hasher = SHA256()
        while let chunk = try handle.read(upToCount: 1 << 20), !chunk.isEmpty {
            hasher.update(data: chunk)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
        #else
        var hasher = AppSHA256()
        while let chunk = try handle.read(upToCount: 1 << 20), !chunk.isEmpty {
            hasher.update([UInt8](chunk))
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
        #endif
    }

    /// A case-insensitive comparison against the manifest's lowercase hex.
    /// A malformed expected value is a mismatch, never a throw.
    public static func matches(file: URL, expected: String) throws -> Bool {
        let want = expected.lowercased()
        guard want.utf8.count == 64,
              want.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }) else {
            return false
        }
        return try digest(file: file) == want
    }
}

#if !canImport(CryptoKit)
/// Minimal streaming SHA-256 for platforms without CryptoKit (the Linux test
/// build). It is not used by the Mac app.
struct AppSHA256 {
    private static let k: [UInt32] = [
        0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
        0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
        0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
        0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
        0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
        0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
        0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
        0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
    ]
    private var h: [UInt32] = [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
                               0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]
    private var buffer: [UInt8] = []
    private var total: UInt64 = 0

    mutating func update(_ bytes: [UInt8]) {
        total &+= UInt64(bytes.count)
        buffer.append(contentsOf: bytes)
        var offset = 0
        while buffer.count - offset >= 64 {
            process(Array(buffer[offset..<(offset + 64)]))
            offset += 64
        }
        if offset > 0 { buffer.removeFirst(offset) }
    }

    mutating func finalize() -> [UInt8] {
        let bits = total &* 8
        buffer.append(0x80)
        while buffer.count % 64 != 56 { buffer.append(0) }
        for shift in stride(from: 56, through: 0, by: -8) {
            buffer.append(UInt8((bits >> UInt64(shift)) & 0xff))
        }
        var offset = 0
        while offset < buffer.count {
            process(Array(buffer[offset..<(offset + 64)]))
            offset += 64
        }
        var out: [UInt8] = []
        out.reserveCapacity(32)
        for word in h {
            out.append(UInt8((word >> 24) & 0xff))
            out.append(UInt8((word >> 16) & 0xff))
            out.append(UInt8((word >> 8) & 0xff))
            out.append(UInt8(word & 0xff))
        }
        return out
    }

    private mutating func process(_ block: [UInt8]) {
        var w = [UInt32](repeating: 0, count: 64)
        for i in 0..<16 {
            let j = i * 4
            w[i] = UInt32(block[j]) << 24 | UInt32(block[j + 1]) << 16 | UInt32(block[j + 2]) << 8 | UInt32(block[j + 3])
        }
        for i in 16..<64 {
            let s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >> 3)
            let s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >> 10)
            w[i] = w[i - 16] &+ s0 &+ w[i - 7] &+ s1
        }
        var a = h[0], b = h[1], c = h[2], d = h[3], e = h[4], f = h[5], g = h[6], hh = h[7]
        for i in 0..<64 {
            let s1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25)
            let ch = (e & f) ^ (~e & g)
            let t1 = hh &+ s1 &+ ch &+ AppSHA256.k[i] &+ w[i]
            let s0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22)
            let maj = (a & b) ^ (a & c) ^ (b & c)
            let t2 = s0 &+ maj
            hh = g; g = f; f = e; e = d &+ t1
            d = c; c = b; b = a; a = t1 &+ t2
        }
        h[0] &+= a; h[1] &+= b; h[2] &+= c; h[3] &+= d
        h[4] &+= e; h[5] &+= f; h[6] &+= g; h[7] &+= hh
    }

    private func rotr(_ value: UInt32, _ n: UInt32) -> UInt32 {
        (value >> n) | (value << (32 - n))
    }
}
#endif

/// Exponential retry for a check where every host failed. The first retry is
/// one tick later (30 s); the delay doubles up to 30 minutes.
public struct AppUpdateRetryPolicy: Equatable, Sendable {
    public private(set) var failures: Int = 0
    public private(set) var retryAt: Date?

    public init() {}

    @discardableResult
    public mutating func failed(now: Date) -> TimeInterval {
        failures += 1
        let exponent = min(failures - 1, 10)
        let delay = min(30 * pow(2, Double(exponent)), 1800)
        retryAt = now.addingTimeInterval(delay)
        return delay
    }

    public mutating func succeeded() {
        failures = 0
        retryAt = nil
    }

    public func ready(at now: Date) -> Bool {
        retryAt.map { now >= $0 } ?? true
    }
}

/// Where an update offer came from and where its package will be downloaded.
public enum AppUpdateSource: Equatable, Sendable {
    case host(UUID)
    case github(downloadURL: URL)
}

/// A newer build one connected development machine or GitHub Releases offers.
public struct AppUpdateOffer: Equatable, Sendable {
    public let hostID: UUID
    public let hostName: String
    public let manifest: AppUpdateManifest
    public let explicitlyRequested: Bool
    public let source: AppUpdateSource

    public init(hostID: UUID, hostName: String, manifest: AppUpdateManifest,
                explicitlyRequested: Bool = false, source: AppUpdateSource? = nil) {
        self.hostID = hostID
        self.hostName = hostName
        self.manifest = manifest
        self.explicitlyRequested = explicitlyRequested
        self.source = source ?? .host(hostID)
    }

    public func allowsDownload(providerEnabled: Bool) -> Bool {
        switch source {
        case .github:
            return true
        case .host:
            return providerEnabled || explicitlyRequested
        }
    }

    /// The five facts the user must see before any download starts. Keeping
    /// the text in LoomKit lets Linux tests lock all five down.
    /// FT45-01: the LD's notes come first (at most eight lines here, the
    /// rest behind 「查看全部」); without notes only the version facts.
    public var confirmationText: String {
        let facts = """
        版本：\(manifest.version)（build \(manifest.build)）
        提交：\(manifest.commit ?? "未知")
        来自：\(hostName)
        包大小：\(manifest.sizeText)
        """
        let lines = AppUpdateNotes.lines(manifest.notes)
        guard !lines.isEmpty else { return facts }
        var head = ["本版更新："] + lines.prefix(AppUpdateNotes.previewLines)
        if hiddenNotes > 0 { head.append("还有 \(hiddenNotes) 条，点「查看全部」") }
        return head.joined(separator: "\n") + "\n\n" + facts
    }

    /// Note lines the confirmation leaves for 「查看全部」.
    public var hiddenNotes: Int {
        max(0, AppUpdateNotes.lines(manifest.notes).count - AppUpdateNotes.previewLines)
    }
}

/// A delivered package identity. K-2 remembers a signature rejection for this
/// process only; the same host republishing different bytes is a new key.
public struct AppUpdatePackageKey: Hashable, Sendable {
    public let hostID: UUID
    public let sha256: String

    public init(hostID: UUID, sha256: String) {
        self.hostID = hostID
        self.sha256 = sha256
    }
}

/// What the check may do with the offers of the answering hosts.
public enum AppUpdateDecision: Equatable, Sendable {
    case none
    case offer(AppUpdateOffer)
    /// The highest build is offered by several hosts with different commits.
    /// Choosing one would install an unreviewed variant over the other.
    case conflict([AppUpdateOffer])
    /// Every offer of the highest build was already rejected by the running
    /// app's designated requirement. There is nothing left to download (K-2).
    case allRejected([AppUpdateOffer])
}

/// One check invocation's intent. `reconfirm` belongs to the call that the
/// stale-package path issued; it is never stored on the controller (C1-03: a
/// dropped check must not make a later automatic check open the sheet).
public struct AppUpdateCheckIntent: Equatable, Sendable {
    public var manual: Bool
    public var reconfirm: Bool

    public static let automatic = AppUpdateCheckIntent(manual: false)

    public init(manual: Bool, reconfirm: Bool = false) {
        self.manual = manual
        self.reconfirm = reconfirm
    }
}

/// Whether a finished check opens a sheet. Only this invocation's intent
/// counts: an automatic check never opens the install confirmation, and a
/// manual check only opens the conflict explanation.
public enum AppUpdateConfirmationPolicy {
    public static func opensSheet(for intent: AppUpdateCheckIntent, decision: AppUpdateDecision) -> Bool {
        switch decision {
        case .offer: return intent.reconfirm
        case .conflict, .allRejected: return intent.manual || intent.reconfirm
        case .none: return false
        }
    }
}

/// One finished install attempt, as the controller must present it. Cancelling
/// is not a failure: it closes the progress panel silently (C1-04).
public enum AppUpdateFailure: Equatable, Sendable {
    case cancelled
    case stalePackage
    case signatureRejected(String)
    case relaunchFailed(String)
    case failed(String)
}

public enum AppUpdateErrorClassifier {
    public static func classify(_ error: Error) -> AppUpdateFailure {
        if error is CancellationError { return .cancelled }
        if error is AppUpdateStalePackage { return .stalePackage }
        if let rejected = error as? AppUpdateSignatureRejected {
            return .signatureRejected(rejected.reason)
        }
        if let failure = error as? AppUpdateRelaunchFailure {
            return .relaunchFailed(failure.errorDescription ?? "自动重启失败")
        }
        let message = (error as? LocalizedError)?.errorDescription ?? error.localizedDescription
        return .failed(message)
    }
}

public enum AppUpdatePick {
    /// The highest build among the offers that are newer than the current
    /// app. `installedBuild` is a build already installed by an update whose
    /// relaunch failed: that same package is never offered twice (S-13).
    ///
    /// D50 Q2: several hosts publishing the same highest build must also agree
    /// on the commit. Different commits on one build are a conflict, not a
    /// reason to pick a host; equal commits fall back to the old tie-break
    /// (higher short version, then host order).
    public static func decide(_ offers: [AppUpdateOffer], currentBuild: String,
                              installedBuild: String? = nil,
                              rejected: Set<AppUpdatePackageKey> = []) -> AppUpdateDecision {
        let newer = offers.filter {
            guard AppUpdateVersion.isNewer($0.manifest.build, than: currentBuild) else { return false }
            if let installedBuild, !AppUpdateVersion.isNewer($0.manifest.build, than: installedBuild) { return false }
            return true
        }
        guard let top = newer.max(by: { isLesserBuild($0, $1) }) else { return .none }
        let highest = newer.filter { sameBuild($0.manifest.build, top.manifest.build) }
        // K-2: a package this process already proved cannot satisfy the
        // running app's requirement is not offered again. A lower build is not
        // considered: the hosts of this build are the ones to republish.
        let candidates = highest.filter {
            !rejected.contains(AppUpdatePackageKey(hostID: $0.hostID, sha256: $0.manifest.sha256))
        }
        if candidates.isEmpty { return .allRejected(highest) }
        let commits = Set(candidates.map { ($0.manifest.commit ?? "").lowercased() })
        if commits.count > 1 {
            return .conflict(candidates.sorted {
                if $0.hostName != $1.hostName { return $0.hostName < $1.hostName }
                if ($0.manifest.commit ?? "") != ($1.manifest.commit ?? "") {
                    return ($0.manifest.commit ?? "") < ($1.manifest.commit ?? "")
                }
                return $0.hostID.uuidString < $1.hostID.uuidString
            })
        }
        let chosen = candidates.max { a, b in
            if a.manifest.version != b.manifest.version {
                return !AppUpdateVersion.isNewerVersion(a.manifest.version, than: b.manifest.version)
            }
            if a.hostName != b.hostName { return a.hostName > b.hostName }
            // Same build/commit/source version but different bytes: pick a
            // stable first candidate so a rejection can fall through to the
            // other one on the next check.
            return a.manifest.sha256 > b.manifest.sha256
        }
        return chosen.map { .offer($0) } ?? .none
    }

    /// The highest published build across all answering hosts, regardless of
    /// whether it is newer than this app. S-5 needs it to say 「发布的包比当前旧」
    /// rather than claim 「已是最新」 when a CI package went out with a lower
    /// build (the two build sources were not monotonic).
    public static func latestPublished(_ offers: [AppUpdateOffer]) -> AppUpdateOffer? {
        offers.max { a, b in
            if AppUpdateVersion.isNewer(a.manifest.build, than: b.manifest.build) { return false }
            if AppUpdateVersion.isNewer(b.manifest.build, than: a.manifest.build) { return true }
            if a.manifest.version != b.manifest.version {
                return !AppUpdateVersion.isNewerVersion(a.manifest.version, than: b.manifest.version)
            }
            return a.hostName < b.hostName
        }
    }

    /// Exact numeric component equality, so "1264" and "1264.0" are one build.
    private static func sameBuild(_ a: String, _ b: String) -> Bool {
        !AppUpdateVersion.isNewer(a, than: b) && !AppUpdateVersion.isNewer(b, than: a)
    }

    /// The ordering `max(by:)` needs: true when `a` is the lower build.
    private static func isLesserBuild(_ a: AppUpdateOffer, _ b: AppUpdateOffer) -> Bool {
        AppUpdateVersion.isNewer(b.manifest.build, than: a.manifest.build)
    }
}

/// The text of the conflict sheet. No install button is offered: the user must
/// republish one of the hosts so the same build has one commit again.
public enum AppUpdateConflict {
    public static func message(_ offers: [AppUpdateOffer]) -> String {
        let lines = offers.map { offer in
            "\(offer.hostName)：build \(offer.manifest.build)，提交 \(AppUpdateVersion.shortCommit(offer.manifest.commit))"
        }
        return (["这几台远程发布了同一个 build 但提交不同，请在其中一台重新发布后再更新。", ""] + lines)
            .joined(separator: "\n")
    }
}

/// K-2: every source of the highest build failed the running app's signature
/// requirement. The user must republish on a host whose signing identity
/// matches this Mac; the list names every host.
public enum AppUpdateRejection {
    public static func message(_ offers: [AppUpdateOffer]) -> String {
        let build = offers.first?.manifest.build ?? "?"
        let lines = offers.map { offer in
            "\(offer.hostName)：build \(offer.manifest.build)，提交 \(AppUpdateVersion.shortCommit(offer.manifest.commit))"
        }
        let head = "这几台远程提供的 build \(build) 都不是由当前 Argo 的签名者签名的，请在签名一致的远程上重新发布。"
        return ([head, ""] + lines).joined(separator: "\n")
    }
}

/// What one check learned from every host. Only a 200 or a 404 counts as an
/// answer; a timeout or protocol error leaves the host out of `answeredHosts`,
/// so the caller keeps its previous offer and retries with backoff.
public struct AppUpdateCheckResult: Equatable, Sendable {
    public var answeredHosts: Set<UUID>
    public var offers: [AppUpdateOffer]
    public var failures: [String]
    public var publishedPackages: Int

    public init(answeredHosts: Set<UUID> = [], offers: [AppUpdateOffer] = [],
                failures: [String] = [], publishedPackages: Int = 0) {
        self.answeredHosts = answeredHosts
        self.offers = offers
        self.failures = failures
        self.publishedPackages = publishedPackages
    }

    public var definitive: Bool { !answeredHosts.isEmpty }

    /// An unanswered provider has not withdrawn its previous published offer.
    public mutating func retainUnanswered(_ previous: AppUpdateOffer?, queriedHosts: Set<UUID>) {
        guard let previous, queriedHosts.contains(previous.hostID),
              !answeredHosts.contains(previous.hostID), !offers.contains(where: { $0.hostID == previous.hostID }) else { return }
        offers.append(previous)
    }

    public func decide(currentBuild: String, installedBuild: String? = nil,
                       rejected: Set<AppUpdatePackageKey> = []) -> AppUpdateDecision {
        AppUpdatePick.decide(offers, currentBuild: currentBuild,
                             installedBuild: installedBuild, rejected: rejected)
    }
}

/// The steps the Mac shows while an update runs. Every transition is explicit
/// so a late network callback cannot move a finished update backwards.
public enum AppUpdatePhase: Equatable, Sendable {
    case idle
    case checking
    case upToDate(checkedAt: Date)
    case available(AppUpdateOffer)
    /// Hosts disagree about the commit of one build (D50 Q2). There is
    /// nothing to install until one of them republishes.
    case conflict([AppUpdateOffer])
    /// Every source of the highest build failed the signature requirement
    /// (K-2). Nothing installable remains until a host republishes.
    case rejected([AppUpdateOffer])
    case confirming(AppUpdateOffer)
    case confirmed(AppUpdateOffer)
    case downloading(manifest: AppUpdateManifest, progress: Double)
    case verifying(manifest: AppUpdateManifest)
    case installing(manifest: AppUpdateManifest)
    case relaunching(manifest: AppUpdateManifest)
    /// The new bundle is in place but the automatic relaunch failed (S-13).
    /// Distinct from `failed`: installing again would download the same build.
    case installed(manifest: AppUpdateManifest, reason: String)
    case failed(String)
}

public enum AppUpdateEvent: Equatable, Sendable {
    case checkStarted
    case checkedUpToDate(Date)
    case found(AppUpdateOffer)
    case foundConflict([AppUpdateOffer])
    case foundRejected([AppUpdateOffer])
    case checkFailed(String)
    case confirmationStarted
    case confirmed
    case cancelled
    case downloadStarted
    case downloadProgress(Double)
    case downloadFinished
    case verifySucceeded
    case installSucceeded
    case relaunchFailed(String)
    /// The user cancelled while downloading or verifying. Nothing was
    /// replaced; the menu returns to idle without a failure alert (C1-04).
    case installCancelled
    case failed(String)
    case reset
}

public struct AppUpdateFlow: Equatable, Sendable {
    public private(set) var phase: AppUpdatePhase = .idle
    /// The last offer found. A failed check keeps it, so the menu entry does
    /// not disappear while the development machine is unreachable.
    public private(set) var lastOffer: AppUpdateOffer?
    /// A build whose install completed but whose relaunch failed. It is still
    /// not the running build, so a later check must not offer it again.
    public private(set) var installedBuild: String?

    public init() {}

    /// Applies one event and reports whether it was legal. Illegal events are
    /// ignored: a stale check reply must not overwrite "downloading", and a
    /// second install click must not start a second update.
    @discardableResult
    public mutating func apply(_ event: AppUpdateEvent) -> Bool {
        switch event {
        case .checkStarted:
            if case .checking = phase { return false }
            switch phase {
            case .idle, .upToDate, .available, .conflict, .rejected, .failed:
                phase = .checking
                return true
            default: return false
            }
        case .checkedUpToDate(let date):
            guard case .checking = phase else { return false }
            lastOffer = nil
            phase = .upToDate(checkedAt: date)
            return true
        case .found(let offer):
            guard case .checking = phase else { return false }
            lastOffer = offer
            phase = .available(offer)
            return true
        case .foundConflict(let offers):
            guard case .checking = phase, !offers.isEmpty else { return false }
            lastOffer = nil
            phase = .conflict(offers)
            return true
        case .foundRejected(let offers):
            guard case .checking = phase, !offers.isEmpty else { return false }
            lastOffer = nil
            phase = .rejected(offers)
            return true
        case .checkFailed(let reason):
            guard case .checking = phase else { return false }
            phase = .failed(reason)
            return true
        case .confirmationStarted:
            switch phase {
            case .available(let offer):
                phase = .confirming(offer)
                return true
            case .failed:
                // A failed check kept the last offer; the user may still ask
                // to install exactly that one.
                guard let offer = lastOffer else { return false }
                phase = .confirming(offer)
                return true
            default:
                return false
            }
        case .confirmed:
            guard case .confirming(let offer) = phase else { return false }
            phase = .confirmed(offer)
            return true
        case .cancelled:
            guard case .confirming(let offer) = phase else { return false }
            phase = .available(offer)
            return true
        case .downloadStarted:
            guard case .confirmed(let offer) = phase else { return false }
            phase = .downloading(manifest: offer.manifest, progress: 0)
            return true
        case .downloadProgress(let value):
            guard case .downloading(let manifest, _) = phase else { return false }
            phase = .downloading(manifest: manifest, progress: min(max(value, 0), 1))
            return true
        case .downloadFinished:
            guard case .downloading(let manifest, _) = phase else { return false }
            phase = .verifying(manifest: manifest)
            return true
        case .verifySucceeded:
            guard case .verifying(let manifest) = phase else { return false }
            phase = .installing(manifest: manifest)
            return true
        case .installSucceeded:
            guard case .installing(let manifest) = phase else { return false }
            installedBuild = manifest.build
            phase = .relaunching(manifest: manifest)
            return true
        case .relaunchFailed(let reason):
            guard case .relaunching(let manifest) = phase else { return false }
            lastOffer = nil
            phase = .installed(manifest: manifest, reason: reason)
            return true
        case .installCancelled:
            // Only before the replacement starts. Once `installing`, the
            // button is gone and a cancellation cannot undo the swap.
            switch phase {
            case .downloading, .verifying:
                lastOffer = nil
                phase = .idle
                return true
            default:
                return false
            }
        case .failed(let reason):
            switch phase {
            case .checking, .downloading, .verifying, .installing, .relaunching:
                phase = .failed(reason)
                return true
            case .available, .confirming, .confirmed:
                phase = .failed(reason)
                return true
            default:
                return false
            }
        case .reset:
            lastOffer = nil
            phase = .idle
            return true
        }
    }

    /// A confirmation sheet is required for every install, even when the
    /// check was automatic. A failed check keeps the offer the menu showed.
    public var pendingOffer: AppUpdateOffer? {
        switch phase {
        case .available(let offer), .confirming(let offer), .confirmed(let offer):
            return offer
        case .failed:
            return lastOffer
        default:
            return nil
        }
    }

    public var busy: Bool {
        switch phase {
        case .checking, .confirming, .confirmed, .downloading, .verifying, .installing, .relaunching:
            return true
        default:
            return false
        }
    }

    /// The bundle is being moved to the Trash and replaced. Quitting now could
    /// leave no app in the install location, so the shell refuses to terminate
    /// until the move has succeeded or been rolled back.
    public var blocksTermination: Bool {
        if case .installing = phase { return true }
        return false
    }

    /// The replacement bundle is already on disk and waiting for this process
    /// to exit (either relaunching now or after an automatic relaunch failure).
    /// Cmd+Q must terminate immediately rather than offering 「只关闭窗口」.
    public var hasInstalledUpdate: Bool {
        switch phase {
        case .relaunching, .installed:
            return true
        default:
            return false
        }
    }
}

/// Facts gathered after extracting the new bundle; the AppKit shell fills
/// them and this pure check decides whether the replacement may proceed.
public struct AppUpdateBundleFacts: Equatable, Sendable {
    public let expectedBundleID: String
    public let actualBundleID: String?
    public let expectedVersion: String
    public let actualVersion: String?
    public let expectedBuild: String
    public let actualBuild: String?
    /// The signature was checked against the running app's designated
    /// requirement before these facts were gathered; nothing here can weaken it.
    public let expectedArch: String
    public let executableArchitectures: [String]

    public init(expectedBundleID: String, actualBundleID: String?,
                expectedVersion: String, actualVersion: String?,
                expectedBuild: String, actualBuild: String?,
                expectedArch: String = AppUpdateManifest.currentArch,
                executableArchitectures: [String] = [AppUpdateManifest.currentArch]) {
        self.expectedBundleID = expectedBundleID
        self.actualBundleID = actualBundleID
        self.expectedVersion = expectedVersion
        self.actualVersion = actualVersion
        self.expectedBuild = expectedBuild
        self.actualBuild = actualBuild
        self.expectedArch = expectedArch
        self.executableArchitectures = executableArchitectures
    }
}

public enum AppUpdateBundleValidator {
    /// nil when the new bundle may replace the current one; otherwise a
    /// Chinese reason the user sees and the old bundle stays untouched.
    public static func failure(_ facts: AppUpdateBundleFacts) -> String? {
        guard facts.actualBundleID == facts.expectedBundleID else {
            return "新版本的标识（\(facts.actualBundleID ?? "无")）与当前 Argo（\(facts.expectedBundleID)）不一致"
        }
        guard facts.executableArchitectures.contains(facts.expectedArch) else {
            let found = facts.executableArchitectures.isEmpty ? "无法读取" : facts.executableArchitectures.joined(separator: "、")
            return "新版本的可执行文件架构（\(found)）与当前 Mac（\(facts.expectedArch)）不一致"
        }
        guard facts.actualBuild == facts.expectedBuild else {
            return "新版本的 build 号（\(facts.actualBuild ?? "无")）与更新包说明（\(facts.expectedBuild)）不一致"
        }
        guard facts.actualVersion == facts.expectedVersion else {
            return "新版本的版本号（\(facts.actualVersion ?? "无")）与更新包说明（\(facts.expectedVersion)）不一致"
        }
        return nil
    }
}

/// The two macOS file operations the replacement depends on, injected so the
/// ordering can be tested on Linux (which has neither `replaceItemAt` nor
/// `trashItem`). The app fills them from `FileManager`; tests simulate them.
public struct AppUpdateReplacementHooks: Sendable {
    /// Runs on the staged copy immediately before the swap. K-7: the bundle
    /// that is checked and the bundle that replaces the app are the same bytes.
    public var verify: @Sendable (_ staged: URL) throws -> Void
    /// Atomically replaces `current` with `staged`, leaving the old bundle at
    /// `parent/<backupName>`. It must never remove `current` first: a kill
    /// between the two steps used to leave no Argo in /Applications (S-6).
    public var replace: @Sendable (_ current: URL, _ staged: URL, _ backupName: String) throws -> Void
    /// Moves the replacement backup to the user's Trash.
    public var trash: @Sendable (_ url: URL) throws -> Void

    public init(verify: @escaping @Sendable (URL) throws -> Void,
                replace: @escaping @Sendable (URL, URL, String) throws -> Void,
                trash: @escaping @Sendable (URL) throws -> Void) {
        self.verify = verify
        self.replace = replace
        self.trash = trash
    }
}

#if canImport(Darwin)
public extension AppUpdateReplacementHooks {
    /// `verify` is supplied by the app target because the Security framework
    /// call lives there; LoomKit only sequences it.
    static func fileManager(verify: @escaping @Sendable (URL) throws -> Void) -> AppUpdateReplacementHooks {
        AppUpdateReplacementHooks(
            verify: verify,
            replace: { current, staged, backupName in
                _ = try FileManager.default.replaceItemAt(current, withItemAt: staged,
                                                          backupItemName: backupName,
                                                          options: AppUpdateInstaller.replaceOptions)
            },
            trash: { url in
                var resulting: NSURL?
                try FileManager.default.trashItem(at: url, resultingItemURL: &resulting)
            })
    }
}
#endif

/// What the replacement left behind. A backup that could not be moved to the
/// Trash stays next to the app; the update itself succeeded, so this is a
/// warning for the caller to log rather than a reason to roll back.
public struct AppUpdateInstallResult: Equatable, Sendable {
    public var backupNotTrashed: String?

    public init(backupNotTrashed: String? = nil) {
        self.backupNotTrashed = backupNotTrashed
    }
}

public enum AppUpdateInstaller {
    private static let stagingPrefix = ".argo-update-"

    /// K-1: `replaceItemAt` deletes its backup on success unless this option
    /// is present. The backup is then moved to the Trash below.
    public static let replaceOptions: FileManager.ItemReplacementOptions = [
        .usingNewMetadataOnly, .withoutDeletingBackupItem,
    ]

    /// Copies the downloaded bundle next to the running one and swaps it in
    /// with one atomic replacement, then moves the old bundle to the Trash.
    public static func install(newApp: URL, over current: URL,
                               fileManager: FileManager = .default,
                               hooks: AppUpdateReplacementHooks) throws -> AppUpdateInstallResult {
        let parent = current.deletingLastPathComponent()
        if current.path.contains("/AppTranslocation/") {
            throw LoomError.message("Argo 正从 macOS 的临时目录运行，无法原地更新。请先把 Argo 拖进「应用程序」再更新。")
        }
        try ensureWritable(parent, fileManager: fileManager)
        let staging = parent.appendingPathComponent(stagingPrefix + UUID().uuidString, isDirectory: true)
        try fileManager.createDirectory(at: staging, withIntermediateDirectories: false,
                                        attributes: [.posixPermissions: 0o700])
        defer { try? fileManager.removeItem(at: staging) }
        let stagedApp = staging.appendingPathComponent("Argo.app", isDirectory: true)
        do {
            try fileManager.copyItem(at: newApp, to: stagedApp)
        } catch {
            throw LoomError.message("无法准备新版本：\(error.localizedDescription)。旧版本保持不变。")
        }
        // K-7: validate the exact bytes that will replace the app, not the
        // extraction copy that a same-user process could have changed since.
        try hooks.verify(stagedApp)

        // A readable, non-dot name: after the swap Finder must show this in
        // the Trash with a working "put back".
        let backupName = "Argo-旧版本-" + String(UUID().uuidString.prefix(8)) + ".app"
        do {
            try hooks.replace(current, stagedApp, backupName)
        } catch {
            throw LoomError.message("替换 Argo 失败：\(error.localizedDescription)。旧版本保持不变。")
        }
        let backup = parent.appendingPathComponent(backupName, isDirectory: true)
        guard fileManager.fileExists(atPath: backup.path) else { return AppUpdateInstallResult() }
        do {
            try hooks.trash(backup)
            return AppUpdateInstallResult()
        } catch {
            return AppUpdateInstallResult(backupNotTrashed: backup.path)
        }
    }

    /// Removes staging directories left by interrupted updates at launch.
    /// A staging directory can be empty if the update stopped before copying.
    /// Returns the paths that could not be removed.
    public static func removeResidualStaging(in directory: URL,
                                             fileManager: FileManager = .default) -> [String] {
        guard let entries = try? fileManager.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil) else {
            return []
        }
        var failed: [String] = []
        for entry in entries {
            let name = entry.lastPathComponent
            guard name.hasPrefix(stagingPrefix),
                  UUID(uuidString: String(name.dropFirst(stagingPrefix.count))) != nil,
                  let attributes = try? fileManager.attributesOfItem(atPath: entry.path),
                  attributes[.type] as? FileAttributeType == .typeDirectory else { continue }
            do { try fileManager.removeItem(at: entry) }
            catch { failed.append(entry.path) }
        }
        return failed
    }

    static func ensureWritable(_ dir: URL, fileManager: FileManager = .default) throws {
        let probe = dir.appendingPathComponent(".argo-update-write-" + UUID().uuidString)
        do {
            try Data().write(to: probe)
            try fileManager.removeItem(at: probe)
        } catch {
            throw LoomError.message("""
            没有权限写入 \(dir.path)。请把 Argo 移到有写权限的位置（例如用户的「应用程序」目录），或由管理员把该目录的写权限授予当前用户后再更新。当前版本保持不变。
            """)
        }
    }
}

/// One HTTP request against the tunnel of the host that offered the update.
/// Redirects, cookies, caches and the system proxy are all disabled: the
/// download must go to the paired development machine, not somewhere a
/// response header points at.
public struct AppUpdateEndpoint: Sendable {
    public let port: Int
    public let token: String

    public init(port: Int, token: String) throws {
        guard (1...65535).contains(port), !token.isEmpty,
              !token.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            throw LoomError.message("更新连接无效")
        }
        self.port = port
        self.token = token
    }

    func request(_ path: String, query: [URLQueryItem]) -> URLRequest {
        var components = URLComponents()
        components.scheme = "http"
        components.host = "127.0.0.1"
        components.port = port
        components.path = path
        components.queryItems = query
        var request = URLRequest(url: components.url!, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        return request
    }

    /// The download is pinned to the manifest the user confirmed. If the
    /// development machine published again in the meantime, the server's
    /// ETag no longer matches and it answers 412 instead of sending a
    /// different zip under an old confirmation.
    func downloadRequest(_ manifest: AppUpdateManifest) -> URLRequest {
        var request = request("/api/app/download", query: [URLQueryItem(name: "arch", value: manifest.arch)])
        request.httpMethod = "GET"
        request.setValue("\"\(manifest.sha256)\"", forHTTPHeaderField: "If-Match")
        return request
    }
}

/// The development machine no longer has the package the user confirmed.
public struct AppUpdateStalePackage: Error, Equatable, LocalizedError {
    public init() {}
    public var errorDescription: String? { "远程上的包已更新" }
}

/// The new bundle was installed but the app could not start it again (S-13).
/// This is not a failed update: the on-disk app is already the new build.
public struct AppUpdateRelaunchFailure: Error, Equatable, LocalizedError, Sendable {
    public let reason: String

    public init(reason: String) {
        self.reason = reason
    }

    public var errorDescription: String? {
        "新版本已安装，但自动重启失败：\(reason)。请手动打开 Argo。"
    }
}

public enum AppUpdateClient {
    /// The latest manifest of this Mac's architecture, or nil when the host
    /// has published none (404 from an older loomd is the same answer).
    public static func latest(from endpoint: AppUpdateEndpoint, arch: String = AppUpdateManifest.currentArch) async throws -> AppUpdateManifest? {
        var request = endpoint.request("/api/app/latest", query: [URLQueryItem(name: "arch", value: arch)])
        request.httpMethod = "GET"
        let (data, response) = try await AppUpdateHTTP.shared.send(request)
        guard let http = response as? HTTPURLResponse else { throw LoomError.message("远程返回了无效的更新响应") }
        if http.statusCode == 404 { return nil }
        guard http.statusCode == 200 else { throw LoomError.message(errorMessage(data, fallback: "远程无法提供更新信息（HTTP \(http.statusCode)）")) }
        let manifest: AppUpdateManifest
        do { manifest = try JSONDecoder().decode(AppUpdateManifest.self, from: data) }
        catch { throw LoomError.message("远程返回的更新信息无法解析") }
        if let reason = manifest.validate(arch: arch) {
            throw LoomError.message("远程返回的更新信息无效：\(reason)")
        }
        return manifest
    }

    /// Streams the zip to destination, reporting bytes written against the
    /// expected total. The caller verifies sha256 before using the file.
    public static func download(from endpoint: AppUpdateEndpoint, manifest: AppUpdateManifest, to destination: URL,
                                progress: @escaping @Sendable (Int64, Int64) -> Void = { _, _ in }) async throws {
        guard manifest.size > 0, manifest.size <= AppUpdateManifest.maxBytes else {
            throw LoomError.message("更新包大小无效：\(manifest.size) 字节")
        }
        let request = endpoint.downloadRequest(manifest)
        let download = AppUpdateHTTPDownload(destination: destination, expectedSize: manifest.size, progress: progress)
        try await download.run(request)
    }

    static func errorMessage(_ data: Data, fallback: String) -> String {
        LoomError.responseMessage(data, fallback: fallback)
    }
}

private final class AppUpdateHTTP: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    static let shared = AppUpdateHTTP()
    private let session: URLSession
    private override init() {
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCache = nil
        config.timeoutIntervalForRequest = 30
        session = URLSession(configuration: config, delegate: AppUpdateRedirectGuard(), delegateQueue: nil)
        super.init()
    }

    func send(_ request: URLRequest) async throws -> (Data, URLResponse) {
        try await session.data(for: request)
    }
}

private final class AppUpdateRedirectGuard: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

/// Download delegate with a checked continuation. Writes happen on the
/// session's serial delegate queue; the app reads progress on the main actor.
private final class AppUpdateHTTPDownload: NSObject, URLSessionDownloadDelegate, @unchecked Sendable {
    private static let maxErrorBodyBytes: Int64 = 64 * 1024

    private let destination: URL
    private let expectedSize: Int64
    private let progress: @Sendable (Int64, Int64) -> Void
    private var session: URLSession?
    private var continuation: CheckedContinuation<Void, Error>?
    private var failure: Error?
    private var moved = false
    /// Cancellation reaches the URLSession task, not only the caller's `Task`:
    /// otherwise the button would wait for the download to finish (C1-04).
    private let cancelLock = NSLock()
    private var downloadTask: URLSessionDownloadTask?
    private var cancelled = false

    init(destination: URL, expectedSize: Int64, progress: @escaping @Sendable (Int64, Int64) -> Void) {
        self.destination = destination
        self.expectedSize = expectedSize
        self.progress = progress
    }

    func run(_ request: URLRequest) async throws {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                let config = URLSessionConfiguration.ephemeral
                config.connectionProxyDictionary = [:]
                config.httpCookieStorage = nil
                config.urlCache = nil
                config.timeoutIntervalForResource = 30 * 60
                let queue = OperationQueue()
                queue.maxConcurrentOperationCount = 1
                let session = URLSession(configuration: config, delegate: self, delegateQueue: queue)
                let task = session.downloadTask(with: request)
                cancelLock.lock()
                if cancelled {
                    cancelLock.unlock()
                    session.invalidateAndCancel()
                    continuation.resume(throwing: CancellationError())
                    return
                }
                self.session = session
                self.continuation = continuation
                self.downloadTask = task
                cancelLock.unlock()
                task.resume()
            }
        } onCancel: {
            cancelLock.lock()
            cancelled = true
            let task = downloadTask
            cancelLock.unlock()
            task?.cancel()
        }
    }

    func urlSession(_ session: URLSession, downloadTask: URLSessionDownloadTask,
                    didWriteData bytesWritten: Int64, totalBytesWritten: Int64,
                    totalBytesExpectedToWrite: Int64) {
        guard failure == nil else {
            downloadTask.cancel()
            return
        }
        if let response = downloadTask.response {
            guard let http = response as? HTTPURLResponse else {
                failure = LoomError.message("远程返回了无效的更新响应")
                downloadTask.cancel()
                return
            }
            if http.statusCode == 412 {
                failure = AppUpdateStalePackage()
                downloadTask.cancel()
                return
            }
            if http.statusCode != 200 {
                if totalBytesWritten > Self.maxErrorBodyBytes {
                    failure = LoomError.message("下载更新包失败（HTTP \(http.statusCode)）")
                    downloadTask.cancel()
                }
                return
            }
            if totalBytesWritten > expectedSize || totalBytesExpectedToWrite > expectedSize {
                failure = LoomError.message("下载的更新包大小超过清单声明（预期 \(expectedSize) 字节）")
                downloadTask.cancel()
                return
            }
        } else if totalBytesWritten > max(expectedSize, Self.maxErrorBodyBytes) {
            failure = LoomError.message("下载的更新包大小超过清单声明（预期 \(expectedSize) 字节）")
            downloadTask.cancel()
            return
        }
        let reportedExpected = totalBytesExpectedToWrite > 0 ? min(totalBytesExpectedToWrite, expectedSize) : expectedSize
        progress(totalBytesWritten, reportedExpected)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        // The zip must come from the paired host's own tunnel listener; a
        // redirect would move the download to an address the user did not
        // confirm (the manifest sha256 would still gate the contents).
        if failure == nil {
            failure = LoomError.message("下载更新包被重定向（HTTP \(response.statusCode)），已拒绝")
        }
        completionHandler(nil)
        task.cancel()
    }

    func urlSession(_ session: URLSession, downloadTask: URLSessionDownloadTask,
                    didFinishDownloadingTo location: URL) {
        guard failure == nil else { return }
        guard let http = downloadTask.response as? HTTPURLResponse else {
            failure = LoomError.message("远程返回了无效的更新响应")
            return
        }
        if http.statusCode != 200 {
            if http.statusCode == 412 {
                failure = AppUpdateStalePackage()
                return
            }
            let data = Self.readPrefix(from: location, maxBytes: Int(Self.maxErrorBodyBytes))
            failure = LoomError.message(AppUpdateClient.errorMessage(data, fallback: "下载更新包失败（HTTP \(http.statusCode)）"))
            return
        }
        if let size = (try? FileManager.default.attributesOfItem(atPath: location.path)[.size] as? NSNumber)?.int64Value,
           size > expectedSize {
            failure = LoomError.message("下载的更新包大小超过清单声明（预期 \(expectedSize) 字节）")
            return
        }
        do {
            if FileManager.default.fileExists(atPath: destination.path) {
                try FileManager.default.removeItem(at: destination)
            }
            try FileManager.default.moveItem(at: location, to: destination)
            moved = true
        } catch {
            failure = LoomError.message("保存更新包失败：\(error.localizedDescription)")
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        session.finishTasksAndInvalidate()
        cancelLock.lock()
        let userCancelled = cancelled
        let continuation = self.continuation
        self.continuation = nil
        self.downloadTask = nil
        self.session = nil
        cancelLock.unlock()

        func fail(_ err: Error) {
            if moved {
                try? FileManager.default.removeItem(at: destination)
                moved = false
            }
            continuation?.resume(throwing: err)
        }

        if userCancelled {
            fail(CancellationError())
            return
        }
        if let failure {
            fail(failure)
            return
        }
        if let error {
            fail(LoomError.message("下载更新包失败：\(error.localizedDescription)"))
            return
        }
        guard moved else {
            fail(LoomError.message("下载更新包未完成"))
            return
        }
        let actualSize = (try? FileManager.default.attributesOfItem(atPath: destination.path)[.size] as? NSNumber)?.int64Value ?? -1
        guard actualSize > 0, actualSize == expectedSize else {
            if actualSize == 0 {
                fail(LoomError.message("下载的更新包为空"))
            } else {
                fail(LoomError.message("下载的更新包大小与清单不一致（实际 \(actualSize) 字节，预期 \(expectedSize) 字节）"))
            }
            return
        }
        continuation?.resume()
    }

    private static func readPrefix(from url: URL, maxBytes: Int) -> Data {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return Data() }
        defer { try? handle.close() }
        return (try? handle.read(upToCount: maxBytes)) ?? Data()
    }
}
