import AppKit
import CoreFoundation
import Darwin
import Foundation
import LoomKit

/// Owns the app's own update: the periodic check, the menu-bar offer, the
/// confirmation sheet and the file replacement. Every install is a user click
/// followed by a confirmation that names the build, commit, host and size.
@MainActor
final class AppUpdateCenter {
    static let shared = AppUpdateCenter()

    var onChange: (() -> Void)?

    private var flow = AppUpdateFlow()
    private var retry = AppUpdateRetryPolicy()
    private var timer: Timer?
    private var lastCheck: Date?
    private var checkedHosts: Set<UUID> = []
    private var checkTask: Task<Void, Never>?
    private var installTask: Task<Void, Never>?
    /// IN-04: this Mac uploading its own package to dev machines.
    private var publishTask: Task<Void, Never>?
    /// FT45-03: 「等 Agent 都空闲时提醒我」 is armed; `idleReady` once it fired.
    /// Both belong to the exact offer on the menu (`idleWatchOffer`) and end
    /// when that offer changes, clears, or the user acts on it.
    private struct IdleWatchOfferKey: Equatable {
        let hostID: UUID
        let build: String
        let sha256: String
        let remoteLoomd: LoomdVersion?

        init(_ offer: AppUpdateOffer) {
            self.hostID = offer.hostID
            self.build = offer.manifest.build
            self.sha256 = offer.manifest.sha256
            self.remoteLoomd = offer.manifest.remoteLoomd
        }
    }
    private var idleWatch: AppUpdateIdleWatch?
    private var idleReady = false
    private var idleWatchOffer: IdleWatchOfferKey?
    /// K-2: packages this process already proved cannot satisfy the running
    /// app's signature. A republish with new bytes has a different sha256 and
    /// is therefore a new candidate.
    private var rejectedPackages: Set<AppUpdatePackageKey> = []
    private var signingTask: Task<Void, Never>?
    private var signingResolved = false
    private var signingReason: String?
    private let panel = AppUpdateProgressPanel()
    private let checkInterval: TimeInterval = 6 * 60 * 60
    private var terminationWatchdogArmed = false

    private init() {}

    /// AppDelegate asks before quitting: replacing the bundle is the one
    /// window where a quit could leave the install location empty.
    var blocksTermination: Bool { flow.blocksTermination }

    /// True once the replacement bundle is already on disk (`.relaunching` /
    /// `.installed`) so Cmd+Q terminates immediately without asking to hide.
    var hasInstalledUpdate: Bool { flow.hasInstalledUpdate }

    /// A running build must always say which build it is. Missing metadata
    /// disables the feature rather than pretending every package is newer
    /// (F13: errors are not replaced by a default of "0").
    private var buildUnavailableReason: String? {
        guard let build = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String,
              !build.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return "当前 Argo 缺少 build 号"
        }
        return nil
    }

    /// D50 Q2: an ad-hoc (or unreadable) current signature cannot prove who
    /// signed a downloaded package, so in-app updates are refused before any
    /// download. Resolved off the main thread in `start()`; non-blocking here.
    private var signingUnavailableReason: String? {
        signingResolved ? signingReason : nil
    }

    /// Synchronous fallback used only by manual `check(...)` if the startup
    /// code-signing check has not finished yet.
    private func ensureSigningResolved() -> String? {
        if !signingResolved {
            signingReason = AppUpdateSigning.unavailableReason()
            signingResolved = true
            if signingReason != nil { onChange?() }
        }
        return signingReason
    }

    /// SHA-256 of this app's signing certificate (BG97-02), read once.
    private var signerResolved = false
    private var signerDigest: String?
    private var ownSigner: String? {
        if !signerResolved {
            signerDigest = AppUpdateSigning.currentSigner()
            signerResolved = true
        }
        return signerDigest
    }

    private var unavailableReason: String? {
        buildUnavailableReason ?? signingUnavailableReason
    }

    private var currentBuild: String? {
        buildUnavailableReason == nil
            ? (Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String)
            : nil
    }

    private var currentVersion: String {
        (Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String) ?? "未知"
    }

    var menuStatus: MenuBarUpdate? {
        if let reason = unavailableReason { return .unavailable(reason: reason) }
        switch flow.phase {
        case .checking:
            return .checking
        case .available(let offer):
            if idleWatchOffer == IdleWatchOfferKey(offer) {
                if idleReady { return .idleReady(build: offer.manifest.build, host: offer.hostName) }
                if let idleWatch {
                    return .awaitingIdle(build: offer.manifest.build, host: offer.hostName,
                                         remaining: idleWatch.remaining(agentHosts(next: offer.manifest.remoteLoomd)))
                }
            }
            return .available(build: offer.manifest.build, host: offer.hostName)
        case .confirming(let offer), .confirmed(let offer):
            return .available(build: offer.manifest.build, host: offer.hostName)
        case .conflict(let offers):
            return .conflict(build: offers.first?.manifest.build ?? "?")
        case .rejected(let offers):
            return .rejected(build: offers.first?.manifest.build ?? "?")
        case .downloading(_, let progress):
            return .downloading(progress: progress)
        case .verifying, .installing, .relaunching:
            return .installing
        case .installed(let manifest, _):
            return .installed(build: manifest.build)
        case .failed:
            if let offer = flow.pendingOffer {
                return .available(build: offer.manifest.build, host: offer.hostName)
            }
            return nil
        case .idle, .upToDate:
            return nil
        }
    }

    // MARK: Lifecycle

    func start() {
        guard timer == nil else { return }
        // A killed update could leave `.argo-update-<uuid>` next to the app, and
        // SecCode verification can block launch. Run both off the main actor.
        let appParent = Bundle.main.bundleURL.deletingLastPathComponent()
        let resolvedAlready = signingResolved
        let signerAlready = signerResolved
        signingTask?.cancel()
        signingTask = Task { [weak self] in
            let (leftovers, reason, signer) = await Task.detached(priority: .utility) { () -> ([String], String?, String?) in
                let leftovers = AppUpdateInstaller.removeResidualStaging(in: appParent)
                let reason = resolvedAlready ? nil : AppUpdateSigning.unavailableReason()
                let signer = signerAlready ? nil : AppUpdateSigning.currentSigner()
                return (leftovers, reason, signer)
            }.value
            for path in leftovers { NSLog("Argo: 无法清理残留的更新目录 %@", path) }
            guard !Task.isCancelled, let self else { return }
            self.signingTask = nil
            if !self.signerResolved {
                self.signerDigest = signer
                self.signerResolved = true
            }
            if !self.signingResolved {
                self.signingReason = reason
                self.signingResolved = true
                self.onChange?()
            }
        }
        let timer = Timer(timeInterval: 30, repeats: true) { [weak self] _ in
            Task { @MainActor in self?.tick() }
        }
        timer.tolerance = 3 // MAC-12: batch this wakeup with others
        RunLoop.main.add(timer, forMode: .common)
        self.timer = timer
    }

    func stop() {
        timer?.invalidate()
        timer = nil
        signingTask?.cancel()
        signingTask = nil
        checkTask?.cancel()
        installTask?.cancel()
        publishTask?.cancel()
        checkTask = nil
        installTask = nil
        publishTask = nil
        panel.close()
    }

    /// Called when any host session changes: a host that just came online is
    /// checked once immediately, without waiting for the next 30 s tick.
    func connectionStateChanged() {
        guard signingResolved, unavailableReason == nil, timer != nil, checkTask == nil, installTask == nil,
              !flow.busy, retry.ready(at: Date()) else { return }
        guard onlineSessions().contains(where: { !checkedHosts.contains($0.host.hostID) }) else { return }
        check(manual: false)
    }

    /// Runs on launch and periodically even when 0 remote hosts are connected
    /// (GitHub Releases is always queried), and also whenever a new host comes online.
    private func tick() {
        agentsChanged()
        guard signingResolved, unavailableReason == nil, checkTask == nil, installTask == nil, !flow.busy else { return }
        let now = Date()
        guard retry.ready(at: now) else { return }
        let due = lastCheck.map { now.timeIntervalSince($0) >= checkInterval } ?? true
        if !due {
            let unseen = HostSessionCenter.shared.remoteSessions.contains {
                $0.host.offersAppUpdates && $0.isOnline && $0.resourceRequest != nil && !checkedHosts.contains($0.hostID)
            }
            guard unseen else { return }
        }
        check(manual: false)
    }

    /// The connected hosts the user allowed to offer updates (D50 Q2).
    private func onlineSessions(requestedHost: UUID? = nil) -> [(host: HostSession, endpoint: AppUpdateEndpoint)] {
        HostSessionCenter.shared.remoteSessions.compactMap { session in
            // Clicking a host's update button authorizes that one check.
            // Background checks still use only the saved update providers.
            guard session.host.offersAppUpdates || session.hostID == requestedHost,
                  session.isOnline, let request = session.resourceRequest else { return nil }
            guard let endpoint = try? AppUpdateEndpoint(port: request.port, token: request.token) else { return nil }
            return (session, endpoint)
        }
    }

    // MARK: Check

    /// Automatic checks are silent on failure. A manual check always ends in
    /// either the menu row, "已是最新", "还没有发布包" or a Chinese reason.
    /// `reconfirm` belongs to this invocation only: the stale-package path
    /// passes it here, so an early return cannot leave it behind for a later
    /// automatic check (C1-03).
    func check(manual: Bool, reconfirm: Bool = false, requestedHost: UUID? = nil) {
        if let reason = buildUnavailableReason {
            if manual { alert("无法检查更新：\(reason)。") }
            return
        }
        // D50 Q2: refuse before downloading anything when this Argo cannot
        // prove the signer. The menu already shows this sentence; a manual
        // check shows the same text without a wrapper.
        if let reason = ensureSigningResolved() {
            if manual { alert(reason) }
            return
        }
        guard checkTask == nil, installTask == nil, publishTask == nil else { return }
        let sessions = onlineSessions(requestedHost: requestedHost)
        // S-7: an old loomd answers 404 for /api/app/*, which must not be
        // reported as 「还没有发布更新包」. Ask a real capability first.
        // GitHub Releases is always queried concurrently, so checks work even
        // when 0 remote hosts are connected.
        let capable = sessions.filter { $0.host.capabilities.contains(ShellCapability.appUpdate) }
        guard flow.apply(.checkStarted) else { return }
        onChange?()
        let intent = AppUpdateCheckIntent(manual: manual, reconfirm: reconfirm)
        let hosts = capable.map { ($0.host.hostID, $0.host.host.labeledName, $0.endpoint) }
        let seedHosts = capable.map {
            AppUpdateSeedHost(id: $0.host.hostID, name: $0.host.host.labeledName,
                              canPublish: $0.host.capabilities.contains(AppUpdateSeed.capability))
        }
        checkTask = Task { [weak self] in
            await self?.runCheck(hosts: hosts, seedHosts: seedHosts, intent: intent, requestedHost: requestedHost)
        }
    }

    private enum ProbeOutcome: Sendable {
        case answered(id: UUID, offer: AppUpdateOffer?)
        case failed(id: UUID, message: String)
    }

    private func runCheck(hosts: [(UUID, String, AppUpdateEndpoint)], seedHosts: [AppUpdateSeedHost],
                          intent: AppUpdateCheckIntent, requestedHost: UUID?) async {
        defer { checkTask = nil }
        guard let build = currentBuild else { return }
        let arch = AppUpdateManifest.currentArch
        var result = AppUpdateCheckResult()
        await withTaskGroup(of: ProbeOutcome.self) { group in
            group.addTask {
                do {
                    let offer = try await AppUpdateGitHub.latestOffer(arch: arch)
                    return .answered(id: AppUpdateGitHub.sourceID, offer: offer)
                } catch {
                    return .failed(id: AppUpdateGitHub.sourceID,
                                   message: "\(AppUpdateGitHub.sourceName)：\(error.localizedDescription)")
                }
            }
            for (id, name, endpoint) in hosts {
                group.addTask {
                    do {
                        guard let manifest = try await AppUpdateClient.latest(from: endpoint, arch: arch) else {
                            // 404 is a definitive answer: this loomd has no package.
                            return .answered(id: id, offer: nil)
                        }
                        let offer = AppUpdateOffer(hostID: id, hostName: name, manifest: manifest,
                                                   explicitlyRequested: id == requestedHost)
                        return .answered(id: id, offer: offer)
                    } catch {
                        return .failed(id: id, message: "\(name)：\(error.localizedDescription)")
                    }
                }
            }
            for await outcome in group {
                switch outcome {
                case .answered(let id, let offer):
                    result.answeredHosts.insert(id)
                    if let offer {
                        result.publishedPackages += 1
                        result.offers.append(offer)
                    }
                case .failed(_, let message):
                    result.failures.append(message)
                }
            }
        }
        if Task.isCancelled { return }
        let now = Date()
        checkedHosts.formUnion(result.answeredHosts)
        if !result.definitive {
            // Every source failed. Keep the offer the menu already shows, do not
            // move lastCheck (so the next tick may retry) and back off.
            retry.failed(now: now)
            flow.apply(.checkFailed(result.failures.joined(separator: "\n")))
            onChange?()
            if intent.manual { alert("检查更新失败：\n" + result.failures.joined(separator: "\n")) }
            return
        }
        if result.failures.isEmpty {
            lastCheck = now
            retry.succeeded()
        } else {
            lastCheck = nil
            retry.failed(now: now)
        }
        var queried = Set(hosts.map { $0.0 })
        queried.insert(AppUpdateGitHub.sourceID)
        result.retainUnanswered(flow.lastOffer, queriedHosts: queried)
        // BG97-02: a package another certificate signed cannot satisfy this
        // app's designated requirement; it is not an update for this Mac.
        let split = AppUpdateSigner.split(result.offers, own: ownSigner)
        var usable = result
        usable.offers = split.usable
        let decision = usable.decide(currentBuild: build, installedBuild: flow.installedBuild,
                                     rejected: rejectedPackages)
        let opensSheet = AppUpdateConfirmationPolicy.opensSheet(for: intent, decision: decision)
        switch decision {
        case .offer(let best):
            if idleWatchOffer != IdleWatchOfferKey(best) { clearIdleWatch() }
            flow.apply(.found(best))
            onChange?()
            if idleWatch != nil { agentsChanged() }
            if opensSheet {
                AppDelegate.performOnMainRunLoop { [weak self] in
                    self?.confirmAndInstall()
                }
            }
            return
        case .conflict(let offers):
            // D50 Q2: never pick one host's variant. The menu row opens the
            // explanation; a user-requested check shows it right away.
            clearIdleWatch()
            flow.apply(.foundConflict(offers))
            onChange?()
            if opensSheet { showConflict(offers) }
            return
        case .allRejected(let offers):
            // K-2: every source of this build failed the running app's
            // signature. The menu must stop offering it; say why and list the
            // hosts. The re-check after a rejection carries `reconfirm`.
            clearIdleWatch()
            flow.apply(.foundRejected(offers))
            onChange?()
            if intent.manual || intent.reconfirm {
                alert(title: "更新包签名不一致", message: AppUpdateRejection.message(offers))
            }
            return
        case .none:
            break
        }
        clearIdleWatch()
        flow.apply(.checkedUpToDate(now))
        onChange?()
        guard intent.manual else { return }
        var text = ""
        if result.publishedPackages > 0 {
            // S-5: a published package can carry a lower build than this Mac's
            // build. Say that, never 「已是最新」.
            if let newest = AppUpdatePick.latestPublished(usable.offers) {
                if AppUpdateVersion.isNewer(build, than: newest.manifest.build) {
                    text = "已发布的包（来自 \(newest.hostName)，build \(newest.manifest.build)）比当前（build \(build)）旧。"
                } else {
                    text = "已是最新版本（build \(build)，版本 \(currentVersion)）。"
                }
            } else if split.foreign.isEmpty {
                text = "还没有发布 Argo 更新包。" + AppUpdateSeed.whereFrom
            }
        } else {
            text = "还没有发布 Argo 更新包。" + AppUpdateSeed.whereFrom
        }
        if !split.foreign.isEmpty {
            let note = AppUpdateSigner.foreignNote(split.foreign)
            text = text.isEmpty ? note : text + "\n" + note
        }
        if !result.failures.isEmpty {
            text += "\n部分更新源检查失败：\n" + result.failures.joined(separator: "\n")
        }
        // IN-04: this Mac can seed the hosts that have nothing newer. The
        // same dialog asks; nothing is uploaded without the click.
        let targets = AppUpdateSeed.targets(currentBuild: build, hosts: seedHosts, result: result, ownSigner: ownSigner)
        guard !targets.isEmpty else {
            alert(text)
            return
        }
        let app = Bundle.main.bundleURL
        let prompt = AppUpdateSeed.prompt(version: currentVersion, build: build, targets: targets)
        let endpoints = Dictionary(uniqueKeysWithValues: hosts.map { ($0.0, $0.2) })
        let fullMessage = text + "\n\n" + prompt
        let shouldPublish = await withCheckedContinuation { (continuation: CheckedContinuation<Bool, Never>) in
            AppDelegate.performOnMainRunLoop { [weak self] in
                guard let self, AppDelegate.shared?.isTerminating != true else {
                    continuation.resume(returning: false)
                    return
                }
                guard ask(title: "Argo 更新", message: fullMessage, confirm: "发布到远程", cancel: "不发布") else {
                    continuation.resume(returning: false)
                    return
                }
                continuation.resume(returning: true)
            }
        }
        guard !Task.isCancelled, shouldPublish else { return }
        publishTask = Task { [weak self] in
            await self?.runPublish(app: app, build: build, targets: targets, endpoints: endpoints)
        }
    }

    // MARK: Publish (IN-04)

    /// Zips the running bundle the way `mac/build.sh` does, without resource
    /// forks or extended attributes (a quarantine flag would otherwise ride
    /// along as an AppleDouble entry), then uploads it to every target.
    private func runPublish(app: URL, build: String, targets: [AppUpdateSeedTarget],
                            endpoints: [UUID: AppUpdateEndpoint]) async {
        var tempDir: URL?
        defer {
            publishTask = nil
            if let tempDir { try? FileManager.default.removeItem(at: tempDir) }
        }
        var published: [(name: String, build: String)] = []
        var failures: [String] = []
        do {
            let dir = FileManager.default.temporaryDirectory
                .appendingPathComponent("argo-publish-" + UUID().uuidString, isDirectory: true)
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false,
                                                    attributes: [.posixPermissions: 0o700])
            tempDir = dir
            let zip = dir.appendingPathComponent("Argo-macos-\(AppUpdateManifest.currentArch).zip")
            panel.show("正在打包这台 Mac 上的 Argo…", progress: nil, cancellable: true) { [weak self] in
                self?.publishTask?.cancel()
            }
            let log = dir.appendingPathComponent("ditto.log")
            let (ok, detail) = await Task.detached(priority: .userInitiated) {
                Self.runDitto(["-c", "-k", "--norsrc", "--noextattr", "--noqtn", "--noacl", "--keepParent", app.path, zip.path], log: log)
            }.value
            guard ok else { throw LoomError.message("打包失败：\(detail)") }
            for target in targets {
                try Task.checkCancellation()
                guard let endpoint = endpoints[target.hostID] else { continue }
                let name = target.hostName
                panel.update("正在发布到「\(name)」…", progress: 0)
                do {
                    let manifest = try await AppUpdateClient.publish(to: endpoint, zip: zip) { [weak self] sent, total in
                        Task { @MainActor in
                            let fraction = Double(sent) / Double(max(total, 1))
                            self?.panel.update("正在发布到「\(name)」… \(Int((fraction * 100).rounded()))%", progress: fraction)
                        }
                    }
                    published.append((name, manifest.build))
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    failures.append("「\(name)」没有发布：\(error.localizedDescription)")
                }
            }
        } catch is CancellationError {
            panel.close()
            if !published.isEmpty { alert(AppUpdateSeed.summary(published: published, failures: ["其余已取消"])) }
            return
        } catch {
            failures.append(error.localizedDescription)
        }
        panel.close()
        // The hosts now publish this build; the next check sees it as current.
        checkedHosts.subtract(targets.map(\.hostID))
        alert(AppUpdateSeed.summary(published: published, failures: failures))
    }

    // MARK: Install

    /// The menu row asks here. The confirmation is a state-machine step: while
    /// it is open (`confirming`) checks cannot start, and the download is only
    /// legal after `confirmed` (F4/F5).
    func confirmAndInstall() {
        guard AppDelegate.shared?.isTerminating != true else { return }
        guard installTask == nil, publishTask == nil else { return }
        // The conflict row explains the disagreement; it never offers install.
        if case .conflict(let offers) = flow.phase {
            showConflict(offers)
            return
        }
        guard flow.apply(.confirmationStarted), let offer = flow.pendingOffer else { return }
        // FT146-02: while waiting, the row lists who is still waited for;
        // 「现在更新」 goes on to the confirmation, 「取消提醒」 ends the wait.
        // Transitioning to `.confirming` before running the blocking modal keeps
        // `.common`-mode timer ticks, connection changes, and duplicate menu
        // clicks from re-entering or replacing the offer while waiting.
        if let watch = idleWatch, idleWatchOffer == IdleWatchOfferKey(offer) {
            switch askWhileWaiting(watch.remaining(agentHosts(next: offer.manifest.remoteLoomd))) {
            case .now:
                break
            case .cancelReminder:
                idleWatch = nil
                idleReady = false
                idleWatchOffer = nil
                flow.apply(.cancelled)
                onChange?()
                return
            case .keepWaiting:
                flow.apply(.cancelled)
                onChange?()
                agentsChanged()
                return
            }
        }
        // Acting on the offer ends a pending reminder; 「提醒我」 arms a new one.
        idleWatch = nil
        idleReady = false
        idleWatchOffer = nil
        onChange?()
        let next = offer.manifest.remoteLoomd
        let hosts = agentHosts(next: next)
        let upgraded = hosts.filter { !$0.isLocal && ($0.loomd?.replaces ?? false) }
        let choice = confirm(offer, impact: AppUpdateImpact.text(hosts), remind: AppUpdateIdleWatch(hosts: hosts) != nil,
                             skipRemote: upgraded.map(\.name))
        let skipRemoteIDs = choice.skipRemote ? upgraded.map(\.id) : []
        switch choice.action {
        case .install:
            break
        case .cancel:
            flow.apply(.cancelled)
            onChange?()
            return
        case .remindWhenIdle:
            // Taken from the snapshot at click time: the Agents still working now.
            idleWatchOffer = IdleWatchOfferKey(offer)
            idleWatch = AppUpdateIdleWatch(hosts: agentHosts(next: next))
            idleReady = idleWatch == nil
            flow.apply(.cancelled)
            onChange?()
            if idleReady { announceIdle(offer) }
            return
        }
        let target: DownloadTarget
        switch offer.source {
        case .github(let downloadURL):
            guard offer.allowsDownload(providerEnabled: false) else {
                flow.apply(.cancelled)
                onChange?()
                return
            }
            target = .github(downloadURL)
        case .host:
            guard let session = HostSessionCenter.shared.all.first(where: { $0.hostID == offer.hostID }),
                  session.isOnline, let request = session.resourceRequest,
                  let endpoint = try? AppUpdateEndpoint(port: request.port, token: request.token) else {
                flow.apply(.cancelled)
                onChange?()
                alert("远程「\(offer.hostName)」当前未连接，无法下载更新。")
                return
            }
            // Background offers still require the saved provider switch. An
            // explicit host check authorizes that offer through confirmation.
            guard offer.allowsDownload(providerEnabled: session.host.offersAppUpdates) else {
                flow.apply(.cancelled)
                onChange?()
                alert("「\(offer.hostName)」已不再允许提供 Argo 更新，没有下载。需要时在 设置 › 远程 里重新打开这个开关。")
                return
            }
            target = .host(endpoint)
        }
        guard flow.apply(.confirmed), flow.apply(.downloadStarted) else {
            flow.apply(.cancelled)
            onChange?()
            return
        }
        onChange?()
        panel.show("正在下载 Argo \(offer.manifest.version)（build \(offer.manifest.build)）…",
                   progress: 0, cancellable: true) { [weak self] in self?.cancelInstall() }
        installTask = Task { [weak self] in
            await self?.runInstall(offer: offer, target: target, skipRemote: skipRemoteIDs)
        }
    }

    private enum DownloadTarget: Sendable {
        case host(AppUpdateEndpoint)
        case github(URL)
    }

    private func runInstall(offer: AppUpdateOffer, target: DownloadTarget, skipRemote: [UUID] = []) async {
        let manifest = offer.manifest
        let currentApp = Bundle.main.bundleURL
        let currentBundleID = Bundle.main.bundleIdentifier ?? ""
        var tempDir: URL?
        defer {
            installTask = nil
            if let tempDir { try? FileManager.default.removeItem(at: tempDir) }
        }
        do {
            let dir = FileManager.default.temporaryDirectory
                .appendingPathComponent("argo-update-" + UUID().uuidString, isDirectory: true)
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false,
                                                    attributes: [.posixPermissions: 0o700])
            tempDir = dir
            let zip = dir.appendingPathComponent("Argo-update.zip")
            final class PercentGate: @unchecked Sendable {
                private let lock = NSLock()
                private var lastBucket = -1
                func shouldReport(written: Int64, total: Int64) -> Double? {
                    let denom = max(total, 1)
                    let pct = min(max(Double(written) / Double(denom), 0), 1)
                    let bucket = Int((pct * 100).rounded())
                    lock.lock()
                    let report = bucket != lastBucket || written >= denom
                    if report { lastBucket = bucket }
                    lock.unlock()
                    return report ? pct : nil
                }
            }
            let gate = PercentGate()
            switch target {
            case .host(let endpoint):
                try await AppUpdateClient.download(from: endpoint, manifest: manifest, to: zip) { [weak self] written, total in
                    let total = total > 0 ? total : manifest.size
                    guard let pct = gate.shouldReport(written: written, total: total) else { return }
                    Task { @MainActor in
                        self?.setProgress(pct)
                    }
                }
            case .github(let downloadURL):
                try await AppUpdateGitHub.download(from: downloadURL, manifest: manifest, to: zip) { [weak self] written, total in
                    let total = total > 0 ? total : manifest.size
                    guard let pct = gate.shouldReport(written: written, total: total) else { return }
                    Task { @MainActor in
                        self?.setProgress(pct)
                    }
                }
            }
            try Task.checkCancellation()
            setProgress(1)
            flow.apply(.downloadFinished)
            onChange?()

            panel.update("正在校验更新包…", progress: nil)
            let digestOK = try await Task.detached(priority: .userInitiated) {
                try AppUpdateDigest.matches(file: zip, expected: manifest.sha256)
            }.value
            guard digestOK else {
                throw LoomError.message("更新包的 sha256 与远程给出的不一致，旧版本保持不变。")
            }
            try Task.checkCancellation()

            // K-8: inspect the untrusted central directory before ditto sees
            // any entry. Traversal, absolute paths, symlinks, duplicate names,
            // ZIP64 and too-large totals are refused here.
            panel.update("正在检查更新包…", progress: nil)
            let summary = try await Task.detached(priority: .userInitiated) {
                try AppUpdateZipInspector.inspect(file: zip)
            }.value
            try Task.checkCancellation()

            panel.update("正在解压更新包…", progress: nil)
            let extract = dir.appendingPathComponent("extract", isDirectory: true)
            // BG116-01: what ditto wrote is exactly what was inspected (no
            // extra or bigger file, no symlink) before any signature check
            // reads it. The private temp dir goes with the defer either way.
            let newApp = try await Task.detached(priority: .userInitiated) {
                let app = try Self.extractAndFind(zip, into: extract)
                try AppUpdateExtractedTree.verify(extract, against: summary)
                return app
            }.value
            try Task.checkCancellation()

            panel.update("正在校验新版本…", progress: nil)
            let facts = try await Task.detached(priority: .userInitiated) {
                try Self.bundleFacts(newApp, manifest: manifest, expectedBundleID: currentBundleID)
            }.value
            if let failure = AppUpdateBundleValidator.failure(facts) {
                throw LoomError.message(failure + "，旧版本保持不变。")
            }
            // Last cancellation point: from here the replacement may start.
            try Task.checkCancellation()
            flow.apply(.verifySucceeded)
            onChange?()
            panel.setCancellable(false)

            panel.update("正在替换 Argo…", progress: nil)
            let installed = try await Task.detached(priority: .userInitiated) {
                try AppUpdateInstaller.install(
                    newApp: newApp, over: currentApp,
                    hooks: .fileManager(verify: { try AppUpdateSigning.verifyForInstall($0) }))
            }.value
            if let leftover = installed.backupNotTrashed {
                // The replacement succeeded; only the old copy is still next
                // to the app. Keep the install, leave a log line.
                NSLog("Argo: 旧版本备份没能移入废纸篓 %@", leftover)
            }
            flow.apply(.installSucceeded)
            onChange?()
            // Persist host autoInstall suppression and installed notes only
            // after the replacement bundle is on disk.
            if !skipRemote.isEmpty { keepRemoteLoomd(skipRemote) }
            AppUpdateInstalledNotes.save(manifest)

            panel.update("正在重启 Argo…", progress: nil)
            try scheduleRelaunch(currentApp)
            armTerminationWatchdog()
            panel.close()
            await AppDelegate.shared?.prepareForUpdateTermination()
            AppDelegate.shared?.scheduleCleanTermination()
        } catch {
            switch AppUpdateErrorClassifier.classify(error) {
            case .cancelled:
                // C1-04: a user cancel is not a failure. Nothing was
                // replaced; the temp download/extract dir goes with `defer`.
                flow.apply(.installCancelled)
                onChange?()
                panel.close()
            case .stalePackage:
                // The user confirmed a package that is no longer the published
                // one. Nothing was installed; ask again with the new manifest.
                flow.apply(.reset)
                onChange?()
                panel.close()
                await presentAlert("远程上的包已更新，将重新检查并请你确认新版本。")
                guard !Task.isCancelled else { return }
                // The requeue travels with this one call; an early return
                // cannot leave it for a later automatic check (C1-03).
                installTask = nil
                check(manual: true, reconfirm: true, requestedHost: offer.explicitlyRequested ? offer.hostID : nil)
            case .signatureRejected:
                // K-2: remember exactly this (host, sha256) and try another
                // source of the same build. A different host or republished
                // bytes are a new candidate.
                rejectedPackages.insert(AppUpdatePackageKey(hostID: offer.hostID,
                                                            sha256: offer.manifest.sha256))
                flow.apply(.reset)
                onChange?()
                panel.close()
                installTask = nil
                check(manual: false, reconfirm: true, requestedHost: offer.explicitlyRequested ? offer.hostID : nil)
            case .relaunchFailed(let message):
                // S-13: the new bundle is installed; only the relaunch failed.
                // Keep it a separate state so the menu stops offering that build.
                flow.apply(.relaunchFailed(message))
                onChange?()
                panel.close()
                alert(title: "新版本已安装", message: message)
            case .failed(let message):
                flow.apply(.failed(message))
                onChange?()
                panel.close()
                alert("更新没有完成：\(message)")
            }
        }
    }

    /// The progress panel's 「取消」 during download/verification. Once the
    /// replacement starts the button is gone and this is a no-op.
    private func cancelInstall() {
        switch flow.phase {
        case .downloading, .verifying:
            installTask?.cancel()
        default:
            break
        }
    }

    private func setProgress(_ value: Double) {
        let progress = min(max(value, 0), 1)
        flow.apply(.downloadProgress(progress))
        onChange?()
        panel.update("正在下载更新… \(Int((progress * 100).rounded()))%", progress: progress)
    }

    /// D50 Q2: the same build with different commits is not installable.
    /// There is one button and no install action; the list names every host.
    private func showConflict(_ offers: [AppUpdateOffer]) {
        alert(title: "更新冲突", message: AppUpdateConflict.message(offers))
    }

    private enum ConfirmAction { case install, cancel, remindWhenIdle }
    private struct ConfirmChoice {
        var action: ConfirmAction
        /// FT138-01 「这次不升级」: the hosts named in the checkbox keep their
        /// loomd (automatic upgrade off for them), so the reconnect asks
        /// nothing a second time.
        var skipRemote: Bool
    }

    /// FT45-01: 「查看全部」 shows every note line and comes back here. FT45-03:
    /// the text says what the restart does to running Agents, and while an
    /// Agent it would interrupt is working the user can ask to be reminded
    /// instead (FT146-02). FT138-01: when the reconnect would replace remote
    /// loomds, a checkbox keeps them. Only the first button installs.
    private func confirm(_ offer: AppUpdateOffer, impact: String, remind: Bool, skipRemote hosts: [String]) -> ConfirmChoice {
        enum Button { case install, cancel, viewAll, remind }
        var buttons: [(String, Button)] = [("更新并重启", .install), ("取消", .cancel)]
        if offer.hiddenNotes > 0 { buttons.append(("查看全部", .viewAll)) }
        if remind { buttons.append(("等 Agent 都空闲时提醒我", .remind)) }
        panel.close()
        NSApp.activate(ignoringOtherApps: true)
        while true {
            let alert = NSAlert()
            alert.alertStyle = .informational
            alert.messageText = "安装 Argo 新版本？"
            alert.informativeText = offer.confirmationText + "\n\n" + impact
            for (title, _) in buttons { alert.addButton(withTitle: title) }
            if !hosts.isEmpty {
                alert.showsSuppressionButton = true
                alert.suppressionButton?.title = AppUpdateImpact.keepRemoteLabel(hosts)
                alert.suppressionButton?.state = .off
            }
            let index = alert.runModal().rawValue - NSApplication.ModalResponse.alertFirstButtonReturn.rawValue
            let skip = !hosts.isEmpty && alert.suppressionButton?.state == .on
            switch buttons.indices.contains(index) ? buttons[index].1 : .cancel {
            case .install:
                return ConfirmChoice(action: .install, skipRemote: skip)
            case .cancel:
                return ConfirmChoice(action: .cancel, skipRemote: false)
            case .remind:
                return ConfirmChoice(action: .remindWhenIdle, skipRemote: false)
            case .viewAll:
                let all = NSAlert()
                all.alertStyle = .informational
                all.messageText = "Argo \(offer.manifest.version)（build \(offer.manifest.build)）更新说明"
                all.informativeText = offer.manifest.notes ?? ""
                all.addButton(withTitle: "返回")
                all.runModal()
            }
        }
    }

    // MARK: Idle reminder (FT45-03)

    /// Every saved host with the Agents its attention stream reports (nil
    /// when not connected or no snapshot yet) and what the update does to its
    /// loomd: remote from the session's hello against the package's loomd,
    /// local from the loomd this app carries.
    private func agentHosts(next: LoomdVersion?) -> [AppUpdateAgentHost] {
        let current = RemoteBundle.main?.manifest.loomd
        return HostStore.shared.hosts.map { host in
            let attention = AttentionCenter.shared.hosts[host.id]
            let agents = attention?.online == true ? attention?.snapshot?.agents?.map(AppUpdateAgent.init) : nil
            let loomd: AppUpdateLoomdChange?
            if host.isLocal {
                loomd = .local(current: current, next: next)
            } else if let session = HostSessionCenter.shared.all.first(where: { $0.hostID == host.id }),
                      session.isOnline, let hello = session.gatewayHello {
                loomd = .remote(hello: hello, next: next, autoInstall: host.autoInstall)
            } else {
                loomd = nil
            }
            return AppUpdateAgentHost(id: host.id, name: host.displayName, isLocal: host.isLocal, agents: agents, loomd: loomd)
        }
    }

    private enum WaitingChoice { case now, cancelReminder, keepWaiting }

    private func askWhileWaiting(_ remaining: [String]) -> WaitingChoice {
        panel.close()
        let alert = NSAlert()
        alert.alertStyle = .informational
        alert.messageText = "等 Agent 空闲后更新"
        alert.informativeText = AppUpdateIdleWatch.waitingText(remaining)
        alert.addButton(withTitle: "现在更新")
        alert.addButton(withTitle: "取消提醒")
        alert.addButton(withTitle: "继续等")
        NSApp.activate(ignoringOtherApps: true)
        switch alert.runModal() {
        case .alertFirstButtonReturn: return .now
        case .alertSecondButtonReturn: return .cancelReminder
        default: return .keepWaiting
        }
    }

    /// FT138-01: 「这次不升级」 turns automatic loomd upgrade off for these
    /// hosts, the setting the reconnect already honours and the user can turn
    /// back on in 「管理远程… → 编辑…」.
    private func keepRemoteLoomd(_ ids: [UUID]) {
        for id in ids {
            guard var host = HostStore.shared.host(id) else { continue }
            host.autoInstall = false
            do { try HostStore.shared.save(host) } catch {
                NSLog("Argo: 无法关闭 %@ 的自动升级：%@", host.displayName, error.localizedDescription)
            }
        }
    }

    private func clearIdleWatch() {
        idleWatch = nil
        idleReady = false
        idleWatchOffer = nil
    }

    /// The menu bar calls this on every Agent or connection change. The
    /// reminder fires once: menu row and one toast in the open pages.
    func agentsChanged() {
        guard let watch = idleWatch, case .available(let offer) = flow.phase else { return }
        guard idleWatchOffer == IdleWatchOfferKey(offer) else {
            clearIdleWatch()
            onChange?()
            return
        }
        guard watch.isDue(agentHosts(next: offer.manifest.remoteLoomd)) else { return }
        idleWatch = nil
        idleReady = true
        onChange?()
        announceIdle(offer)
    }

    private func announceIdle(_ offer: AppUpdateOffer) {
        let js = NativeBridge.appUpdateIdle(AppUpdateIdleWatch.message(build: offer.manifest.build))
        LoomWindowController.current?.pushAppUpdateIdle(js)
    }

    private func alert(_ message: String) {
        alert(title: "Argo 更新", message: message)
    }

    private func ask(title: String, message: String, confirm: String, cancel: String) -> Bool {
        panel.close()
        let alert = NSAlert()
        alert.alertStyle = .informational
        alert.messageText = title
        alert.informativeText = message
        alert.addButton(withTitle: confirm)
        alert.addButton(withTitle: cancel)
        NSApp.activate(ignoringOtherApps: true)
        return alert.runModal() == .alertFirstButtonReturn
    }

    private func alert(title: String, message: String) {
        panel.close()
        let mainRunLoop = CFRunLoopGetMain()
        CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue) {
            MainActor.assumeIsolated {
                guard AppDelegate.shared?.isTerminating != true else { return }
                let alert = NSAlert()
                alert.alertStyle = .warning
                alert.messageText = title
                alert.informativeText = message
                alert.addButton(withTitle: "好")
                NSApp.activate(ignoringOtherApps: true)
                alert.runModal()
            }
        }
        CFRunLoopWakeUp(mainRunLoop)
    }

    private func presentAlert(_ message: String, title: String = "Argo 更新") async {
        panel.close()
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            let mainRunLoop = CFRunLoopGetMain()
            CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue) {
                MainActor.assumeIsolated {
                    defer { continuation.resume() }
                    guard AppDelegate.shared?.isTerminating != true else { return }
                    let alert = NSAlert()
                    alert.alertStyle = .warning
                    alert.messageText = title
                    alert.informativeText = message
                    alert.addButton(withTitle: "好")
                    NSApp.activate(ignoringOtherApps: true)
                    alert.runModal()
                }
            }
            CFRunLoopWakeUp(mainRunLoop)
        }
    }

    // MARK: Bundle checks (run off the main actor)

    nonisolated private static func bundleFacts(_ app: URL, manifest: AppUpdateManifest,
                                                expectedBundleID: String) throws -> AppUpdateBundleFacts {
        guard let bundle = Bundle(url: app) else {
            throw LoomError.message("新版本不是有效的 App bundle，旧版本保持不变。")
        }
        // D50 Q2: a valid signature is not enough; the new bundle must satisfy
        // the running app's designated requirement (same signer, same id).
        // K-6 turns the OSStatus into the correct reason.
        try AppUpdateSigning.verifyForInstall(app)
        let archs = bundle.executableArchitectures?.compactMap { number -> String? in
            switch number.intValue {
            case 0x0100_000c: return "arm64" // CPU_TYPE_ARM64
            case 0x0100_0007: return "amd64" // CPU_TYPE_X86_64
            default: return nil
            }
        } ?? []
        return AppUpdateBundleFacts(
            expectedBundleID: expectedBundleID,
            actualBundleID: bundle.bundleIdentifier,
            expectedVersion: manifest.version,
            actualVersion: bundle.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String,
            expectedBuild: manifest.build,
            actualBuild: bundle.object(forInfoDictionaryKey: "CFBundleVersion") as? String,
            expectedArch: manifest.arch,
            executableArchitectures: archs)
    }

    nonisolated private static func extractAndFind(_ zip: URL, into dir: URL) throws -> URL {
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let log = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-ditto-" + UUID().uuidString + ".log")
        defer { try? FileManager.default.removeItem(at: log) }
        let (ok, detail) = runDitto(["-x", "-k", zip.path, dir.path], log: log)
        guard ok else { throw LoomError.message("解压更新包失败：\(detail)旧版本保持不变。") }
        let apps = (try? FileManager.default.contentsOfDirectory(
            at: dir, includingPropertiesForKeys: [.isDirectoryKey, .isSymbolicLinkKey]))?
            .filter { $0.pathExtension == "app" } ?? []
        guard apps.count == 1 else {
            throw LoomError.message("更新包里应当只有一个 App，实际找到 \(apps.count) 个。旧版本保持不变。")
        }
        let values = try apps[0].resourceValues(forKeys: [.isDirectoryKey, .isSymbolicLinkKey])
        guard values.isSymbolicLink != true, values.isDirectory == true else {
            throw LoomError.message("更新包里的 App 不是普通目录。旧版本保持不变。")
        }
        return apps[0]
    }

    /// Extracts an update, or packs this app for publishing (IN-04), with
    /// the one fixed tool. The arguments are the two call sites' own paths,
    /// never a page's or a manifest's, so the Mac-shell process allowlist
    /// keeps listing exact paths. The log file keeps a full pipe from
    /// blocking `waitUntilExit`.
    nonisolated private static func runDitto(_ arguments: [String], log: URL) -> (Bool, String) {
        guard FileManager.default.createFile(atPath: log.path, contents: nil, attributes: [.posixPermissions: 0o600]),
              let handle = try? FileHandle(forWritingTo: log) else {
            return (false, "无法创建 ditto 日志。")
        }
        defer { try? handle.close() }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/ditto")
        process.arguments = arguments
        process.standardOutput = handle
        process.standardError = handle
        do {
            try process.run()
            process.waitUntilExit()
        } catch {
            return (false, "无法运行 ditto：\(error.localizedDescription)。")
        }
        let text = (try? String(contentsOf: log, encoding: .utf8)) ?? ""
        let first = text.split(separator: "\n").first.map(String.init) ?? ""
        if process.terminationStatus == 0 { return (true, "") }
        return (false, (first.isEmpty ? "ditto 退出码 \(process.terminationStatus)" : first) + "。")
    }

    // MARK: Relaunch

    /// Hard-exit watchdog armed only after `scheduleRelaunch` has succeeded and
    /// the replacement bundle is already on disk. Runs on a background queue so
    /// neither a stalled `DispatchQueue.main` nor a hung main thread can trap
    /// the old process past the detached relauncher's 30 s wait loop.
    private func armTerminationWatchdog() {
        guard !terminationWatchdogArmed else { return }
        terminationWatchdogArmed = true
        let queue = DispatchQueue.global(qos: .userInitiated)
        queue.asyncAfter(deadline: .now() + 4.0) {
            let mainRunLoop = CFRunLoopGetMain()
            CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue) {
                MainActor.assumeIsolated {
                    NSLog("Argo: 更新后 4.0s 仍未退出，执行兜底清理并 exit(0)")
                    AppDelegate.shared?.dismissBlockingUIForTermination()
                    AppDelegate.shared?.shutdownForTerminationOnce()
                    Darwin.exit(0)
                }
            }
            CFRunLoopWakeUp(mainRunLoop)
        }
        queue.asyncAfter(deadline: .now() + 6.5) {
            NSLog("Argo: 更新后 6.5s 主线程仍未退出，强制 _exit(0)")
            Darwin._exit(0)
        }
    }

    /// A detached shell waits for this process to exit, then opens the new
    /// bundle. Spawned in its own session with `/dev/null` stdio and
    /// `POSIX_SPAWN_CLOEXEC_DEFAULT` so parent exit or session teardown cannot
    /// kill it and it inherits no descriptors.
    private func scheduleRelaunch(_ app: URL) throws {
        let script = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-relaunch-" + UUID().uuidString + ".sh")
        let body = AppUpdateRelaunch.scriptBody()
        do {
            try body.write(to: script, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: script.path)
            let arguments = AppUpdateRelaunch.arguments(
                scriptPath: script.path,
                pid: ProcessInfo.processInfo.processIdentifier,
                appPath: app.path
            )
            _ = try AppUpdateRelaunch.spawnDetached(arguments: arguments)
        } catch let failure as AppUpdateRelaunchFailure {
            try? FileManager.default.removeItem(at: script)
            throw failure
        } catch {
            try? FileManager.default.removeItem(at: script)
            throw AppUpdateRelaunchFailure(reason: error.localizedDescription)
        }
    }
}
