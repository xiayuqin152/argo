import Foundation
import XCTest
@testable import LoomKit

/// The Loom (AppKit) target cannot run on Linux; these pin the maccap_ux call
/// sites (PM-01/02/03/05) by reading the source. Reverting a call site turns them red.
final class MacCapWiringTests: XCTestCase {
    func testAgentOpenNeverUsesTheForegroundOnlyUIOpener() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let inApp = try LoomSource.slice(bridge, from: "if r.string(\"in\") != nil", to: "guard let open else")
        XCTAssertTrue(inApp.contains("throw MacCapError(.denied"))
        XCTAssertFalse(bridge.contains("OpenInAppService.open("))
        let ordinary = try LoomSource.slice(bridge, from: "case .path(let raw):", to: "private static func open(")
        XCTAssertTrue(ordinary.contains("filePolicy().resolveForOpen(raw)"))
    }

    /// PM-01: the switch keeps the grants (D67); nothing resets them.
    func testSwitchGoesThroughThePolicyEngine() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let set = try LoomSource.slice(center, from: "func setEnabled(", to: "func disableAll(")
        XCTAssertTrue(set.contains("MacCapPolicyEngine.switched($0, on: on)"))
        XCTAssertNil(center.range(of: "grants = [:]"), "no path clears the grants")
        let all = try LoomSource.slice(center, from: "func disableAll(", to: "private func revoke(")
        XCTAssertTrue(all.contains("setEnabled(false, for: host)"), "⌃⌥⌘⎋ is the same switch")
    }

    /// PM-02: a grant that went to ask or off takes back what it allowed.
    func testNarrowedGrantsRevoke() throws {
        let update = try LoomSource.slice(try LoomSource.read("MacCap/MacCapCenter.swift"), from: "func update(", to: "func setEnabled(")
        XCTAssertTrue(update.contains("MacCapPolicyEngine.narrowed(cap, from: before, to: next)"))
        for call in ["narrowed(.tools)", "before.allowAllTools && !next.allowAllTools", "bridges[host]?.abortTools()", "if narrowed(.channels) {", "if narrowed(.phone) {",
                     "bridges[host]?.revokePhoneChannels()", "MacCapChannelService.revokeSavedPhone(host: host)",
                     "if narrowed(.control) { bridges[host]?.abortControl() }"] {
            XCTAssertTrue(update.contains(call), call)
        }
        let abort = try LoomSource.slice(try LoomSource.read("MacCap/MacCapHostBridge.swift"), from: "func abortControl()", to: "func abortTools()")
        XCTAssertTrue(abort.contains("capability == .control"))
        XCTAssertTrue(abort.contains("controlChain?.cancel()"))
    }

    /// SEC-L2: the card's 「本次会话允许」 is kept per caller in the bridge,
    /// both checks use it, and it ends with the connection or a narrowing.
    func testSessionAnswerStaysWithTheCaller() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        XCTAssertTrue(ask.contains("case \"session\": for cap in caps { sessionGrants.allow(cap, caller: r.grantee) }"))
        XCTAssertFalse(ask.contains("setGrant(.session"), "a card answer never widens the host's grant")
        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        XCTAssertTrue(execute.contains("for need in needs {\n                switch MacCapPolicyEngine.decide(need, policy: center.policy(hostID), session: sessionGrants, caller: r.grantee)"))
        XCTAssertNil(execute.range(of: "MacCapPolicyEngine.decide(cap,"), "no second, session-blind decide")
        XCTAssertTrue(try LoomSource.slice(bridge, from: "func abortAll(", to: "func abortFiles(").contains("sessionGrants.clear()"))
        let update = try LoomSource.slice(try LoomSource.read("MacCap/MacCapCenter.swift"), from: "func update(", to: "func setEnabled(")
        XCTAssertTrue(update.contains("where narrowed(cap) { bridges[host]?.revokeSession(cap) }"))
    }

    /// PM-06/07: one card for everything a call needs, the card text from
    /// MacCapAskText, and the first 「一直允许」 use of each capability announced.
    func testOneCardAndFirstUseNotice() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        XCTAssertTrue(execute.contains("if !asks.isEmpty { try await ask(r, caps: asks, target: target) }"))
        XCTAssertEqual(execute.components(separatedBy: "try await ask(").count - 1, 1, "never two cards for one call")
        XCTAssertTrue(execute.contains("firstUse.shouldNotify(need, grant: center.policy(hostID).grant(need))"))
        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        XCTAssertTrue(ask.contains("MacCapAskText.card("))
        XCTAssertTrue(try LoomSource.slice(bridge, from: "func abortAll(", to: "func abortFiles(").contains("firstUse.clear()"))
    }

    /// PM-11: the Mac 能力 menu lists every dev machine holding a phone channel
    /// on this Mac, and its row closes that machine's phone channel only.
    func testMenuListsPhoneChannelsPerHost() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let menu = try LoomSource.slice(center, from: "func menuNeedsUpdate(", to: "@objc private func toggleHost(")
        XCTAssertTrue(menu.contains("bridges[host.id]?.hasPhoneChannel == true"))
        XCTAssertTrue(menu.contains("#selector(closePhoneChannel(_:))"))
        let close = try LoomSource.slice(center, from: "@objc private func closePhoneChannel(", to: "@objc func showPermissions(")
        XCTAssertTrue(close.contains("bridges[id]?.revokePhoneChannels()"))
        let hasPhone = try LoomSource.slice(try LoomSource.read("MacCap/MacCapChannels.swift"), from: "var hasPhone: Bool {", to: "func revokePhone()")
        XCTAssertTrue(hasPhone.contains("try service.saved().contains { $0.needsPhone }"))
        XCTAssertFalse(hasPhone.contains("try?"), "BG72-04: a read error is not swallowed")
        XCTAssertTrue(hasPhone.contains("NSLog(") && hasPhone.contains("return true"), "logged, and the row stays so the channel can be closed")
        let a = UUID(), b = UUID()
        XCTAssertEqual(MacCapMenuText.phoneChannels([(a, "devbox"), (b, "gpu")]).map(\.title), ["关闭 devbox 的手机通道", "关闭 gpu 的手机通道"])
        XCTAssertEqual(MacCapMenuText.phoneChannels([(b, "gpu")]).first?.host, b)
    }

    /// PM-03: loomd's phone operations light the menu bar, and end with the connection.
    func testRemoteActivityDrivesTheMenuBar() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let handle = try LoomSource.slice(bridge, from: "private func handle(", to: "let request: MacCapRequest")
        let frame = try LoomSource.slice(handle, from: "== \"activity\"", to: "return\n")
        XCTAssertTrue(frame.contains("remote.apply(object)"))
        XCTAssertTrue(frame.contains("case 1:") && frame.contains("center.begin()"))
        XCTAssertTrue(frame.contains("case -1:") && frame.contains("center.end()"))
        XCTAssertTrue(frame.contains("KeepAwakeCenter.shared.control(.phone, active: true"))
        XCTAssertTrue(frame.contains("KeepAwakeCenter.shared.control(.phone, active: false"))
        XCTAssertTrue(handle.contains("== \"phoneControl\""), "user takeover reaches the same native control center")
        let abort = try LoomSource.slice(bridge, from: "func abortAll(", to: "func abortFiles(")
        XCTAssertTrue(abort.contains("for id in remote.reset()"))
        XCTAssertTrue(abort.contains("center.end()"))
        XCTAssertTrue(abort.contains("phoneActivityOwners.removeValue(forKey: id)"))
        XCTAssertTrue(abort.contains("owner: phoneControlOwner"))
    }

    /// 电脑操作不再升级到L3；后台输入出口集中检查用户使用状态。
    func testControlNeverTakesTheForeground() throws {
        let control = try LoomSource.read("MacCap/MacCapControl.swift")
        XCTAssertFalse(control.contains("MacCapForeground"))
        XCTAssertFalse(control.contains("establishFocus"))
        XCTAssertTrue(control.contains("MacCapBackgroundPolicy.authorizeRequest(r)"))
        XCTAssertTrue(control.contains("MacCapBackgroundInput.post("))
    }

    func testReplyEncodesOnceAndReusesISO8601Formatter() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        XCTAssertTrue(bridge.contains("private static let iso8601 = ISO8601DateFormatter()"))
        let send = try LoomSource.slice(bridge, from: "private func send(", to: "// MARK: Requests")
        XCTAssertTrue(send.contains("guard task != nil, let text = MacCapJSON.encode(object) else { return }"))
        XCTAssertTrue(send.contains("sendEncoded(text)"))
        XCTAssertTrue(send.contains("private func sendEncoded(_ text: String)"))
        let handle = try LoomSource.slice(bridge, from: "private func handle(", to: "private func execute(")
        XCTAssertTrue(handle.contains("if gen == self.generation, self.task != nil"))
        XCTAssertTrue(handle.contains("MacCapJSON.encode(reply)"))
        XCTAssertTrue(handle.contains("self.sendEncoded(text)"))
        XCTAssertFalse(handle.contains("self.send(reply)"), "reply must not be encoded twice")
        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        XCTAssertTrue(execute.contains("Self.iso8601.string(from: Date())"))
        XCTAssertFalse(execute.contains("ISO8601DateFormatter()"), "reuse shared @MainActor formatter")
    }

    func testSimulatorHIDInitUsesRawPointersAndTakeRetainedValue() throws {
        let sim = try LoomSource.read("MacCap/MacSimulatorInput.swift")
        let prepare = try LoomSource.slice(sim, from: "func prepare(", to: "func release(")
        XCTAssertTrue(prepare.contains("typealias Alloc = @convention(c) (AnyClass, Selector) -> UnsafeMutableRawPointer?"))
        XCTAssertTrue(prepare.contains("typealias Initialize = @convention(c) (UnsafeMutableRawPointer, Selector, AnyObject, AutoreleasingUnsafeMutablePointer<NSError?>) -> UnsafeMutableRawPointer?"))
        XCTAssertFalse(prepare.contains("hidClass.alloc()"), "must not bridge alloc() into ARC before raw-pointer initWithDevice:error:")
        let adopted = try XCTUnwrap(prepare.range(of: "Unmanaged<AnyObject>.fromOpaque(raw).takeRetainedValue() as? NSObject"))
        let errCheck = try XCTUnwrap(prepare.range(of: "if let error { throw error }"))
        XCTAssertLessThan(adopted.lowerBound, errCheck.lowerBound, "must adopt +1 raw pointer via takeRetainedValue() before throwing error")
    }

    func testPhoneChannelRevocationAbortsInFlightOpensAndPairRecords() throws {
        let channels = try LoomSource.read("MacCap/MacCapChannels.swift")
        XCTAssertTrue(channels.contains("private var active: [String: MacCapChannelSpec] = [:]"))
        let runBody = try LoomSource.slice(channels, from: "func run(", to: "private func open(")
        XCTAssertTrue(runBody.contains("active[name] = nil"), runBody)
        let openBody = try LoomSource.slice(channels, from: "private func open(", to: "func synchronize(")
        XCTAssertTrue(openBody.contains("current.grant(.channels) != .off"), openBody)
        XCTAssertTrue(openBody.contains("(!spec.needsPhone || current.grant(.phone) != .off)"), openBody)
        let serviceOpen = try XCTUnwrap(openBody.range(of: "let resolved = try await service.open(spec)"))
        let closeOnFail = try XCTUnwrap(openBody.range(of: "try? service.close(spec.name)"))
        let markActive = try XCTUnwrap(openBody.range(of: "active[resolved.name] = resolved"))
        XCTAssertLessThan(serviceOpen.lowerBound, closeOnFail.lowerBound, "must re-check and close after service.open")
        XCTAssertLessThan(closeOnFail.lowerBound, markActive.lowerBound, "must only mark active after post-open check succeeds")

        let syncBody = try LoomSource.slice(channels, from: "func synchronize(", to: "private func restore(")
        XCTAssertTrue(syncBody.contains("active[spec.name] = nil"), syncBody)
        let restoreBody = try LoomSource.slice(channels, from: "private func restore(", to: "func suspend(")
        XCTAssertTrue(restoreBody.contains("if active[spec.name] == spec { continue }"), restoreBody)
        let suspendBody = try LoomSource.slice(channels, from: "func suspend(", to: "func revoke()")
        XCTAssertTrue(suspendBody.contains("active.removeAll()"), suspendBody)

        let revokePhone = try LoomSource.slice(channels, from: "func revokePhone()", to: "\n}\n")
        XCTAssertTrue(revokePhone.contains("let pendingPhone = pending.compactMap"), revokePhone)
        let savedCatch = try LoomSource.slice(revokePhone, from: "savedPhone = try service.saved()", to: "for name in Set(pendingPhone)")
        XCTAssertTrue(savedCatch.contains("active.removeAll()"), savedCatch)
        XCTAssertTrue(savedCatch.contains("service.revoke()"), savedCatch)
        XCTAssertTrue(revokePhone.contains("Set(pendingPhone).union(savedPhone)"), revokePhone)
        XCTAssertTrue(revokePhone.contains("active[name] = nil"), revokePhone)
        XCTAssertTrue(revokePhone.contains("try service.close(name)"), revokePhone)
        XCTAssertTrue(revokePhone.contains("let pendingRestore = try service.saved().filter { active[$0.name] != $0 }"), revokePhone)
        XCTAssertTrue(revokePhone.contains("if !pendingRestore.isEmpty { restore(pendingRestore) }"), revokePhone)

        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let revokeBridgePhone = try LoomSource.slice(bridge, from: "func revokePhoneChannels()", to: "private func abortSimulators()")
        XCTAssertTrue(revokeBridgePhone.contains("for (id, opening) in openingChannels where opening.needsPhone { running[id]?.cancel() }"), revokeBridgePhone)
        XCTAssertTrue(revokeBridgePhone.contains("MacCapOp.named(name)?.capability == .phone"), revokeBridgePhone)

        let pair = try LoomSource.slice(bridge, from: "private func authorizePairRecord(", to: "private func filePolicy()")
        XCTAssertEqual(pair.components(separatedBy: "grant(.phone) != .off").count - 1, 2, "both pre-card and post-card guards must enforce .phone != .off")
        XCTAssertEqual(pair.components(separatedBy: "!stopped").count - 1, 2, "both pre-card and post-card guards must enforce !stopped")
    }

    func testPostAskRevalidationAndNarrowedCancellation() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let revokeSession = try LoomSource.slice(bridge, from: "func revokeSession(", to: "func abortTools()")
        XCTAssertTrue(revokeSession.contains("for (id, needs) in runningNeeds where needs.contains(cap)"), revokeSession)
        XCTAssertTrue(revokeSession.contains("running[id]?.cancel()"), revokeSession)

        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        let offGuard = try XCTUnwrap(ask.range(of: "caps.allSatisfy({ current.grant($0) != .off })"))
        let switchAnswer = try XCTUnwrap(ask.range(of: "switch answer {"))
        XCTAssertLessThan(offGuard.lowerBound, switchAnswer.lowerBound, "must reject narrowed/off cards before recording session grants")

        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        let askCall = try XCTUnwrap(execute.range(of: "if !asks.isEmpty { try await ask(r, caps: asks, target: target) }"))
        let revalidate = try XCTUnwrap(execute.range(of: "MacCapPolicyEngine.revalidateAfterAsk("))
        let firstUse = try XCTUnwrap(execute.range(of: "firstUse.shouldNotify("))
        XCTAssertLessThan(askCall.lowerBound, revalidate.lowerBound)
        XCTAssertLessThan(revalidate.lowerBound, firstUse.lowerBound)
    }

    func testGenerationScopedRequestTrackingAcrossReconnects() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let stop = try LoomSource.slice(bridge, from: "func stop(", to: "func abortAll(")
        XCTAssertTrue(stop.contains("clearRequestTracking()"), stop)
        let link = try LoomSource.slice(bridge, from: "func link(", to: "private func restartAfterExternalEvent()")
        XCTAssertTrue(link.contains("clearRequestTracking()"), link)
        let dropped = try LoomSource.slice(bridge, from: "private func dropped(", to: "private func send(")
        XCTAssertTrue(dropped.contains("clearRequestTracking()"), dropped)
        let connect = try LoomSource.slice(bridge, from: "private func connect()", to: "private func ping(")
        XCTAssertTrue(connect.contains("clearRequestTracking()"), connect)

        let handle = try LoomSource.slice(bridge, from: "private func handle(", to: "private func execute(")
        let cleanupGuard = try XCTUnwrap(handle.range(of: "if gen == self.generation {\n                self.running[id] = nil"))
        XCTAssertNotNil(cleanupGuard)
        XCTAssertTrue(handle.contains("self.runningNeeds[id] = nil"), handle)

        let perform = try LoomSource.slice(bridge, from: "private func perform(", to: "private func authorizePairRecord(")
        let genGuard = try XCTUnwrap(perform.range(of: "guard gen == generation, !Task.isCancelled else"))
        let relayWrite = try XCTUnwrap(perform.range(of: "runRelays[r.id] = relay"))
        XCTAssertLessThan(genGuard.lowerBound, relayWrite.lowerBound, "stale-generation task must not overwrite new generation's runRelays")
    }

    func testHostDeletionSuppressesLateBridgeAuditAndPolicyRepopulation() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let existing = try LoomSource.slice(center, from: "func existingPolicy(", to: "private func persist(")
        XCTAssertTrue(existing.contains("guard HostStore.shared.host(host) != nil else { return nil }"), existing)

        let endSession = try LoomSource.slice(center, from: "func endSession(", to: "// MARK: Bridges")
        XCTAssertTrue(endSession.contains("guard let current = existingPolicy(host) else { return }"), endSession)

        let forget = try LoomSource.slice(center, from: "func forget(", to: "func stateJSON(")
        XCTAssertTrue(forget.contains("unreadablePolicies.remove(host)"), forget)
        XCTAssertTrue(forget.contains("policyStore.remove(host)"), forget)

        let clipboardAudit = try LoomSource.slice(center, from: "func auditBrowserClipboard(", to: "// MARK: Activity")
        XCTAssertTrue(clipboardAudit.contains("guard let savedHost = HostStore.shared.host(host) else { return }"), clipboardAudit)
        XCTAssertTrue(clipboardAudit.contains("let expectedGeneration = log.generation(for: entry.host)"), clipboardAudit)
        XCTAssertTrue(clipboardAudit.contains("log.append(entry, expectedGeneration: expectedGeneration)"), clipboardAudit)

        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let channelsInit = try LoomSource.slice(bridge, from: "private lazy var channels =", to: "private let session:")
        XCTAssertFalse(channelsInit.contains("[unowned self]"), channelsInit)
        XCTAssertTrue(channelsInit.contains("guard let self, !self.stopped, let policy = self.center.existingPolicy(self.hostID)"), channelsInit)
        XCTAssertTrue(channelsInit.contains("guard let self, !self.stopped, let op = MacCapOp.named(action)"), channelsInit)

        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        XCTAssertTrue(ask.contains("guard !stopped, !Task.isCancelled, let current = center.existingPolicy(hostID)"), ask)
        XCTAssertFalse(ask.contains("center.policy(hostID)"), "ask must not repopulate policies after stop/forget")

        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        let firstCatch = try LoomSource.slice(execute, from: "} catch let error as MacCapError {", to: "center.begin()")
        XCTAssertTrue(firstCatch.contains("guard !stopped else"), firstCatch)
        XCTAssertTrue(firstCatch.contains("center.existingPolicy(hostID)"), firstCatch)
        XCTAssertFalse(firstCatch.contains("center.policy(hostID)"), firstCatch)

        let secondCatch = try LoomSource.slice(execute, from: "let (result, effect) = try await perform(", to: "\n    }\n")
        XCTAssertTrue(secondCatch.contains("guard !stopped else"), secondCatch)
        XCTAssertTrue(secondCatch.contains("center.existingPolicy(hostID)"), secondCatch)
        XCTAssertFalse(secondCatch.contains("center.policy(hostID)"), secondCatch)

        let record = try LoomSource.slice(bridge, from: "private func record(", to: "static func auditTarget(")
        XCTAssertTrue(record.contains("guard !stopped, let savedHost = HostStore.shared.host(hostID) else { return }"), record)
        XCTAssertTrue(record.contains("let expectedGeneration = log.generation(for: entry.host)"), record)
        XCTAssertTrue(record.contains("log.append(entry, expectedGeneration: expectedGeneration)"), record)

        let pair = try LoomSource.slice(bridge, from: "private func authorizePairRecord(", to: "private func filePolicy()")
        XCTAssertFalse(pair.contains("center.policy(hostID)"), "authorizePairRecord must use existingPolicy")

        let auto = try LoomSource.read("BrowserAutomation.swift")
        let clip = try LoomSource.slice(auto, from: "private func clipboardAllowed(", to: "private func visibleBoxes(")
        XCTAssertTrue(clip.contains("center.existingPolicy(tabs.hostID)"), clip)
    }

    func testDeviceToolsChangedRevokesOfflineSavedPhoneChannels() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let close = try LoomSource.slice(center, from: "@objc private func closePhoneChannel(", to: "func deviceToolsChanged()")
        XCTAssertTrue(close.contains("bridges[id]?.revokePhoneChannels()"), close)
        XCTAssertTrue(close.contains("MacCapChannelService.revokeSavedPhone(host: id)"), close)

        let changed = try LoomSource.slice(center, from: "func deviceToolsChanged()", to: "@objc func showPermissions(")
        let liveIdx = try XCTUnwrap(changed.range(of: "for bridge in bridges.values { bridge.revokePhoneChannels() }")).lowerBound
        let storedIdx = try XCTUnwrap(changed.range(of: "MacCapChannelService.storedHosts()")).lowerBound
        let revokeSavedIdx = try XCTUnwrap(changed.range(of: "MacCapChannelService.revokeSavedPhone(host: host)")).lowerBound
        XCTAssertLessThan(liveIdx, revokeSavedIdx)
        XCTAssertLessThan(storedIdx, revokeSavedIdx)
        XCTAssertTrue(changed.contains("HostStore.shared.hosts.map(\\.id)"), changed)
        XCTAssertTrue(changed.contains("policies.keys"), changed)
    }

    func testChannelSynchronizeEmitsRevokeScopeOnBridge() throws {
        let channels = try LoomSource.read("MacCap/MacCapChannels.swift")
        XCTAssertTrue(channels.contains("private var phoneRestoreErrors: Set<String> = []"), channels)
        let failSync = try LoomSource.slice(channels, from: "func failSynchronize(", to: "func run(")
        let suspendIdx = try XCTUnwrap(failSync.range(of: "suspend()")).lowerBound
        let errAssignIdx = try XCTUnwrap(failSync.range(of: "restoreErrors[spec.name] = message")).lowerBound
        let notifyIdx = try XCTUnwrap(failSync.range(of: "onRestoreErrorsChange()")).lowerBound
        XCTAssertLessThan(suspendIdx, errAssignIdx, "failSynchronize must suspend before populating restoreErrors")
        XCTAssertLessThan(errAssignIdx, notifyIdx, "failSynchronize must notify after populating restoreErrors")
        XCTAssertTrue(failSync.contains("MacCapChannelRestorePolicy.synchronizeErrorMessage(for: error)"), failSync)
        XCTAssertTrue(failSync.contains("if spec.needsPhone { phoneRestoreErrors.insert(spec.name) }"), failSync)

        let syncBody = try LoomSource.slice(channels, from: "func synchronize(", to: "private func restore(")
        XCTAssertTrue(syncBody.contains("-> MacCapChannelRevokeScope?"), syncBody)
        XCTAssertTrue(syncBody.contains("service.synchronize(current, policy: policy())"), syncBody)
        XCTAssertTrue(syncBody.contains("let previousErrors = restoreErrors"), syncBody)
        XCTAssertTrue(syncBody.contains("for spec in plan.unrestorable"), syncBody)
        XCTAssertTrue(syncBody.contains("MacCapChannelRestorePolicy.unrestorableErrorMessage"), syncBody)
        XCTAssertTrue(syncBody.contains("if spec.needsPhone { phoneRestoreErrors.insert(spec.name) }"), syncBody)
        XCTAssertTrue(syncBody.contains("if restoreErrors != previousErrors { onRestoreErrorsChange() }"), syncBody)
        XCTAssertTrue(syncBody.contains("restore(plan.restore)"), syncBody)
        XCTAssertTrue(syncBody.contains("return plan.revokeScope"), syncBody)

        let revokePhone = try LoomSource.slice(channels, from: "func revokePhone()", to: "\n}\n")
        XCTAssertTrue(revokePhone.contains("for name in phoneRestoreErrors"), revokePhone)
        XCTAssertTrue(revokePhone.contains("phoneRestoreErrors.removeAll()"), revokePhone)

        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let handle = try LoomSource.slice(bridge, from: "private func handle(", to: "let request: MacCapRequest")
        let channelsBranch = try LoomSource.slice(handle, from: "== \"channels\"", to: "== \"replaced\"")
        let parseIdx = try XCTUnwrap(channelsBranch.range(of: "let snapshot = try MacCapChannelSpec.snapshot(object[\"channels\"])")).lowerBound
        let syncIdx = try XCTUnwrap(channelsBranch.range(of: "if let revokeScope = try channels.synchronize(snapshot)")).lowerBound
        let clearStatsIdx = try XCTUnwrap(channelsBranch.range(of: "lastTransportStats = []")).lowerBound
        let failSyncIdx = try XCTUnwrap(channelsBranch.range(of: "channels.failSynchronize(snapshot, error: error)")).lowerBound
        XCTAssertLessThan(parseIdx, syncIdx)
        XCTAssertLessThan(syncIdx, clearStatsIdx)
        XCTAssertLessThan(clearStatsIdx, failSyncIdx, "must clear stale lastTransportStats before failSynchronize publishes error stats")
        XCTAssertTrue(channelsBranch.contains("send([\"type\": \"channels-revoked\", \"scope\": revokeScope.rawValue])"), channelsBranch)
        XCTAssertTrue(channelsBranch.contains("channels.suspend()"), channelsBranch)
    }

    /// Bug #4: MacCapHostBridge must attach a weak-owner URLSessionWebSocketDelegate
    /// relay, track socket ownership via BrowserSocketOwner, and treat close code 4000
    /// (replaced) as permanently terminal across delegate, receive, ping, send, and dropped.
    func testMacCapHostBridgeHandlesClose4000WithoutReplacementLoop() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        XCTAssertTrue(bridge.contains("private final class MacCapCloseRelay: NSObject, URLSessionWebSocketDelegate"))
        XCTAssertTrue(bridge.contains("weak var owner: MacCapHostBridge?"))
        XCTAssertTrue(bridge.contains("URLSession(configuration: config, delegate: relay, delegateQueue: nil)"))
        XCTAssertTrue(bridge.contains("private var sockets = BrowserSocketOwner()"))

        let stop = try LoomSource.slice(bridge, from: "func stop(", to: "func abortAll(")
        let guardStoppedIdx = try XCTUnwrap(stop.range(of: "guard !stopped else { return }")).lowerBound
        let clearSocketsIdx = try XCTUnwrap(stop.range(of: "sockets.clear()")).lowerBound
        let endSessionIdx = try XCTUnwrap(stop.range(of: "center.endSession(hostID)")).lowerBound
        XCTAssertLessThan(guardStoppedIdx, clearSocketsIdx, "stop must be idempotent for duplicate replaced/4000 callbacks")
        XCTAssertLessThan(clearSocketsIdx, endSessionIdx)

        let link = try LoomSource.slice(bridge, from: "func link(", to: "private func restartAfterExternalEvent()")
        XCTAssertTrue(link.contains("sockets.clear()"), link)

        let connect = try LoomSource.slice(bridge, from: "private func connect()", to: "private func ping(_ gen: Int)")
        XCTAssertTrue(connect.contains("sockets.begin(generation: gen, taskIdentifier: task.taskIdentifier)"), connect)

        let ping = try LoomSource.slice(bridge, from: "private func ping(_ gen: Int)", to: "private func receive(")
        XCTAssertTrue(ping.contains("task.closeCode == .invalid ? nil : task.closeCode.rawValue"), ping)
        XCTAssertTrue(ping.contains("self.dropped(gen, code: code)"), ping)

        let receive = try LoomSource.slice(bridge, from: "private func receive(", to: "fileprivate func socketClosed(")
        XCTAssertTrue(receive.contains("task.closeCode == .invalid ? nil : task.closeCode.rawValue"), receive)
        XCTAssertTrue(receive.contains("self.dropped(gen, code: code)"), receive)

        let closed = try LoomSource.slice(bridge, from: "fileprivate func socketClosed(", to: "private func dropped(")
        XCTAssertTrue(closed.contains("guard !stopped else { return }"), closed)
        XCTAssertTrue(closed.contains("BrowserReconnectPolicy.isPermanentClose(code)"), closed)
        XCTAssertTrue(closed.contains("sockets.ownsPermanentClose(taskIdentifier: taskIdentifier)"), closed)
        XCTAssertTrue(closed.contains("guard let owned = sockets.current, owned.taskIdentifier == taskIdentifier"), closed)

        let dropped = try LoomSource.slice(bridge, from: "private func dropped(", to: "private func send(")
        let permanentIdx = try XCTUnwrap(dropped.range(of: "if BrowserReconnectPolicy.isPermanentClose(code) || BrowserReconnectPolicy.isPermanentClose(taskCode)")).lowerBound
        let genBumpIdx = try XCTUnwrap(dropped.range(of: "generation += 1")).lowerBound
        let dropCurrentIdx = try XCTUnwrap(dropped.range(of: "sockets.dropCurrent()")).lowerBound
        let cancelIdx = try XCTUnwrap(dropped.range(of: "task?.cancel(with: .abnormalClosure, reason: nil)")).lowerBound
        let failedIdx = try XCTUnwrap(dropped.range(of: "let failure = recovery.failed()")).lowerBound
        XCTAssertLessThan(permanentIdx, genBumpIdx, "4000 must stop before bumping generation or spending recovery budget")
        XCTAssertLessThan(genBumpIdx, dropCurrentIdx)
        XCTAssertLessThan(dropCurrentIdx, cancelIdx)
        XCTAssertLessThan(cancelIdx, failedIdx)

        let send = try LoomSource.slice(bridge, from: "private func send(", to: "// MARK: Requests")
        XCTAssertTrue(send.contains("task.closeCode == .invalid ? nil : task.closeCode.rawValue"), send)
        XCTAssertTrue(send.contains("self?.dropped(gen, code: code)"), send)
    }

    /// Exercises BrowserSocketOwner + BrowserReconnectPolicy.isPermanentClose + HostStreamRecovery
    /// across all close-4000 races without double-counting ordinary disconnects.
    func testMacCapSocketOwnershipAndClose4000Races() {
        var sockets = BrowserSocketOwner()
        let recovery = HostStreamRecovery(queue: DispatchQueue(label: "maccap-close-4000"))

        // Race 1: send/ping fails before closeCode is populated, schedules retry,
        // then late didCloseWith(4000) arrives for the immediately dropped task.
        sockets.begin(generation: 1, taskIdentifier: 101)
        sockets.dropCurrent()
        let f1 = recovery.failed()
        XCTAssertEqual(f1.count, 1)
        XCTAssertNotNil(f1.delay)
        XCTAssertTrue(BrowserReconnectPolicy.isPermanentClose(4000))
        XCTAssertTrue(sockets.ownsPermanentClose(taskIdentifier: 101),
                      "late 4000 on immediately dropped task must still cancel retry and stop")
        recovery.pause()
        sockets.clear()
        XCTAssertFalse(sockets.ownsPermanentClose(taskIdentifier: 101))

        // Race 2: ordinary close 1006 after receive already called dropCurrent() must
        // not double-count against the 3-failure budget.
        let r2 = HostStreamRecovery(queue: DispatchQueue(label: "maccap-close-1006"))
        sockets.begin(generation: 2, taskIdentifier: 202)
        sockets.dropCurrent()
        XCTAssertEqual(r2.failed().count, 1)
        XCTAssertNil(sockets.current, "ordinary close callback sees no live owner and skips second failed()")
        XCTAssertFalse(r2.isExhausted)
        // Next genuine failure is still count 2 (not 3).
        XCTAssertEqual(r2.failed().count, 2)

        // Race 3: once a newer socket calls begin(), a stale 4000 from an older task
        // must be ignored so it cannot kill the healthy connection.
        sockets.begin(generation: 3, taskIdentifier: 303)
        XCTAssertFalse(sockets.ownsPermanentClose(taskIdentifier: 202))
        XCTAssertTrue(sockets.ownsPermanentClose(taskIdentifier: 303))
    }

    /// Regression for mac-maccap-restore-unowned-bridge-sigtrap:
    /// MacCapChannels' unstructured restore Task can outlive MacCapHostBridge
    /// across disconnect/reconnect/forget. All closures passed from
    /// MacCapHostBridge to MacCapChannels must capture self weakly, and
    /// restore(_:) catch blocks must exit immediately on cancellation/revision
    /// mismatch before auditing, querying policy(), or logging.
    func testChannelsClosuresCaptureBridgeWeaklyAndRestoreGuardsCancellation() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let channelsInit = try LoomSource.slice(bridge, from: "private lazy var channels =", to: "private let session:")
        XCTAssertFalse(channelsInit.contains("[unowned self]"), "MacCapChannels closures must never use [unowned self]")
        XCTAssertTrue(channelsInit.contains("hostName: { [weak self, connectName = self.connectName] in self?.hostName ?? connectName }"), channelsInit)
        XCTAssertTrue(channelsInit.contains("policy: { [weak self] in"), channelsInit)
        XCTAssertTrue(channelsInit.contains("guard let self, !self.stopped, let policy = self.center.existingPolicy(self.hostID) else {"), channelsInit)
        XCTAssertTrue(channelsInit.contains("return MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false)"), channelsInit)
        XCTAssertFalse(channelsInit.contains("center.policy("), "policy closure must not repopulate deleted host policies")

        let channels = try LoomSource.read("MacCap/MacCapChannels.swift")
        let restoreBody = try LoomSource.slice(channels, from: "private func restore(", to: "func suspend(")
        let innerCatch = try LoomSource.slice(restoreBody, from: "} catch is CancellationError {", to: "guard !retry.isEmpty else { return }")
        let innerGuard = try XCTUnwrap(innerCatch.range(of: "guard !Task.isCancelled, rev == self.revision else { return }")).lowerBound
        let innerAudit = try XCTUnwrap(innerCatch.range(of: "audit(\"channel.open\", spec, failure)")).lowerBound
        let innerPolicy = try XCTUnwrap(innerCatch.range(of: "MacCapChannelRestorePolicy.shouldRecordTerminalError(")).lowerBound
        XCTAssertLessThan(innerGuard, innerAudit, "cancelled/superseded restore must not emit error audit or evaluate policy()")
        XCTAssertLessThan(innerGuard, innerPolicy, "cancelled/superseded restore must exit before evaluating shouldRecordTerminalError arguments")
        XCTAssertTrue(innerCatch.contains("channelCancelled: cancelled.contains(spec.name)"),
                      "single-channel close must still allow sibling channels in pendingRestore to continue")

        let outerCatch = try LoomSource.slice(restoreBody, from: "pendingRestore = retry", to: "\n        }\n    }")
        let outerGuard = try XCTUnwrap(outerCatch.range(of: "guard !Task.isCancelled, rev == self.revision else { return }")).lowerBound
        let outerLog = try XCTUnwrap(outerCatch.range(of: "NSLog(\"Argo 通道恢复失败")).lowerBound
        XCTAssertLessThan(outerGuard, outerLog, "cancelled/superseded restore must not log or read hostName()")
    }

    func testMacCapAskWithdrawsDeterministicNotificationAndOnboardingRespectsCloseAndPermissions() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        XCTAssertTrue(ask.contains(#"let noticeID = "loom.maccap.ask.\(hostID.uuidString).\(r.id)""#), ask)
        XCTAssertTrue(ask.contains("Notifier.post(title: title, body: detail, hostName: hostName, hostID: hostID, identifier: noticeID)"), ask)
        XCTAssertTrue(ask.contains("defer { Notifier.withdraw([noticeID]) }"), ask)

        let onboarding = try LoomSource.read("MacCap/MacCapOnboarding.swift")
        let teardown = try LoomSource.slice(onboarding, from: "private static func teardown(closing: NSWindow)", to: "\n}\n")
        XCTAssertTrue(teardown.contains("UserDefaults.standard.set(true, forKey: doneKey)"), teardown)

        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let connect = try LoomSource.slice(center, from: "func connect(host: LoomHost, port: Int, token: String, transport:", to: "func connect(host: LoomHost, port: Int, token: String, tunnel:")
        XCTAssertTrue(connect.contains("!(MacCapPermissions.accessibility && MacCapPermissions.screenRecording)"), connect)
        XCTAssertTrue(connect.contains("MacCapOnboarding.showIfNeeded()"), connect)
    }
}
