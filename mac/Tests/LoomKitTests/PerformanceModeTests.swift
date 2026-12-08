import Foundation
import XCTest
@testable import LoomKit

final class PerformanceModeTests: XCTestCase {
    func testModeCasesDefaultParsingPersistenceAndBridge() throws {
        XCTAssertEqual(PerformanceMode.allCases, [.high, .eco])
        XCTAssertEqual(PerformanceMode.default, .high)
        XCTAssertEqual(PerformanceMode.requested("high"), .high)
        XCTAssertEqual(PerformanceMode.requested("eco"), .eco)
        for bad in [nil, "", "balanced", "HIGH", 1] as [Any?] {
            XCTAssertNil(PerformanceMode.requested(bad), "\(String(describing: bad))")
        }
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.performanceMode))

        let req = try XCTUnwrap(PerformanceModeRequest(body: ["type": "performanceMode", "mode": "eco"]))
        XCTAssertEqual(req.mode, .eco)
        XCTAssertTrue(req.persist)
        let ephem = try XCTUnwrap(PerformanceModeRequest(body: ["mode": "high", "persist": false]))
        XCTAssertEqual(ephem.mode, .high)
        XCTAssertFalse(ephem.persist)
        XCTAssertNil(PerformanceModeRequest(body: ["mode": "turbo"]))
        XCTAssertNil(PerformanceModeRequest(body: [:]))

        let defaults = try XCTUnwrap(UserDefaults(suiteName: "perfmode-\(UUID().uuidString)"))
        let settings = PerformanceModeSettings(defaults: defaults)
        XCTAssertEqual(settings.mode, .high, "defaults to high performance")
        settings.mode = .eco
        XCTAssertEqual(PerformanceModeSettings(defaults: defaults).mode, .eco)
        defaults.set("bogus", forKey: PerformanceModeSettings.key)
        XCTAssertEqual(PerformanceModeSettings(defaults: defaults).mode, .high, "invalid value falls back to high")

        let script = NativeBridge.performanceMode(.eco)
        XCTAssertTrue(script.contains(#""type":"performanceMode","mode":"eco""#))
        XCTAssertTrue(script.contains(#"if(m.type==="performanceMode")n.performanceMode={mode:m.mode};"#))
    }

    func testHighVsEcoPolicyProfilesMatchSpec() {
        // High (default)
        XCTAssertEqual(WindowRetention.keep(for: .high), 24 * 60 * 60)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .warning, mode: .high), .hide)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .critical, mode: .high), .close)
        XCTAssertEqual(MemoryPressurePlan.reliefs(.warning, mode: .high), [])
        XCTAssertEqual(MemoryPressurePlan.reliefs(.critical, mode: .high),
                       [.sleepIdleBrowserTabs(idle: 3.0 * 60 * 60), .notifyPage, .releaseHiddenWindows])
        XCTAssertFalse(MemoryPressurePlan.clearsOcclusionSnapshot(.warning, mode: .high))
        XCTAssertTrue(MemoryPressurePlan.clearsOcclusionSnapshot(.critical, mode: .high))
        XCTAssertEqual(PortForwardTable.idleTimeout(for: .high), 12 * 60 * 60)
        XCTAssertEqual(PerformanceMode.high.warmPoolIdleTarget, 6)
        XCTAssertEqual(PerformanceMode.high.warmPoolIdleAfter, 30 * 60)
        XCTAssertEqual(PerformanceMode.high.warmPoolMaxAge, 150)
        XCTAssertEqual(BrowserSleep.idleLimit(for: .high), 3 * 60 * 60)
        XCTAssertEqual(PerformanceMode.high.browserDarkCacheTTL, 1_800_000_000_000)
        XCTAssertEqual(PerformanceMode.high.browserDarkCacheMaxEntries, 512)
        XCTAssertEqual(PerformanceMode.high.browserDarkCacheMaxBytes, 128 * 1024 * 1024)

        // Eco (conservative memory-saver)
        XCTAssertEqual(WindowRetention.keep(for: .eco), 10 * 60)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .warning, mode: .eco), .close)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .critical, mode: .eco), .close)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .normal, mode: .eco), .hide)
        XCTAssertEqual(MemoryPressurePlan.reliefs(.warning, mode: .eco),
                       [.sleepIdleBrowserTabs(idle: 10.0 * 60), .notifyPage])
        XCTAssertEqual(MemoryPressurePlan.reliefs(.critical, mode: .eco),
                       [.sleepIdleBrowserTabs(idle: 10.0 * 60), .notifyPage, .releaseHiddenWindows])
        XCTAssertTrue(MemoryPressurePlan.clearsOcclusionSnapshot(.warning, mode: .eco))
        XCTAssertTrue(MemoryPressurePlan.clearsOcclusionSnapshot(.critical, mode: .eco))
        XCTAssertFalse(MemoryPressurePlan.clearsOcclusionSnapshot(.normal, mode: .eco))
        XCTAssertEqual(PortForwardTable.idleTimeout(for: .eco), 5 * 60)
        XCTAssertEqual(PerformanceMode.eco.warmPoolIdleTarget, 2)
        XCTAssertEqual(PerformanceMode.eco.warmPoolIdleAfter, 2 * 60)
        XCTAssertEqual(PerformanceMode.eco.warmPoolMaxAge, 60)
        XCTAssertEqual(BrowserSleep.idleLimit(for: .eco), 30 * 60)
        XCTAssertEqual(PerformanceMode.eco.browserDarkCacheTTL, 60_000_000_000)
        XCTAssertEqual(PerformanceMode.eco.browserDarkCacheMaxEntries, 64)
        XCTAssertEqual(PerformanceMode.eco.browserDarkCacheMaxBytes, 32 * 1024 * 1024)
    }

    func testMemoryPressureGateSwitchesBetweenHighAndEcoAtRuntime() {
        var gate = MemoryPressureGate(mode: .eco)
        // Eco acts immediately on warning and critical with no 20s sustain delay.
        XCTAssertEqual(gate.receive(.warning), .emit(.warning))
        XCTAssertEqual(gate.effectiveLevel, .warning)
        XCTAssertEqual(gate.receive(.critical), .emit(.critical))
        XCTAssertEqual(gate.effectiveLevel, .critical)
        XCTAssertEqual(gate.receive(.warning), .emit(.warning))
        XCTAssertEqual(gate.effectiveLevel, .warning)

        // Switching eco -> high during warning immediately restores normal.
        XCTAssertEqual(gate.setMode(.high), .emit(.normal))
        XCTAssertEqual(gate.mode, .high)
        XCTAssertEqual(gate.effectiveLevel, .normal)
        XCTAssertEqual(gate.rawLevel, .warning)

        // Switching high -> eco while rawLevel is warning immediately emits warning.
        XCTAssertEqual(gate.setMode(.eco), .emit(.warning))
        XCTAssertEqual(gate.effectiveLevel, .warning)

        // Switching to high, arming critical sustain timer, then switching to eco
        // immediately promotes critical without waiting for the 20s timer.
        XCTAssertEqual(gate.setMode(.high), .emit(.normal))
        guard case .armCriticalTimer(_, let token) = gate.receive(.critical) else {
            return XCTFail("high mode must arm sustain timer on critical")
        }
        XCTAssertEqual(gate.setMode(.eco), .emit(.critical))
        XCTAssertEqual(gate.effectiveLevel, .critical)
        XCTAssertEqual(gate.confirmCritical(token: token), .none, "stale timer token ignored in eco")

        // Regression: switching eco (.warning) -> high while liveLevel() is .critical
        // must BOTH lift effectiveLevel to .normal AND arm the 20s critical sustain timer
        // so sustained critical pressure is never dropped.
        XCTAssertEqual(gate.receive(.warning), .emit(.warning))
        XCTAssertEqual(gate.effectiveLevel, .warning)
        guard case .emitAndArmCriticalTimer(let lifted, let sustainDelay, let critToken) =
            gate.setMode(.high, liveLevel: { .critical }) else {
            return XCTFail("switching eco(.warning) -> high while live critical must emit .normal and arm sustain timer")
        }
        XCTAssertEqual(lifted, .normal)
        XCTAssertEqual(sustainDelay, MemoryPressureGate.criticalSustainDelay)
        XCTAssertEqual(gate.effectiveLevel, .normal)
        XCTAssertEqual(gate.rawLevel, .critical)
        XCTAssertEqual(gate.receive(.critical), .none, "pending DispatchSource .critical is deduplicated without dropping timer")
        XCTAssertEqual(gate.confirmCritical(token: critToken, liveLevel: { .critical }), .emit(.critical))
        XCTAssertEqual(gate.effectiveLevel, .critical)

        // Same transition when pressure eases before the 20s sustain timer fires cancels cleanly.
        XCTAssertEqual(gate.setMode(.eco, liveLevel: { .warning }), .emit(.warning))
        guard case .emitAndArmCriticalTimer(.normal, _, let abortToken) =
            gate.setMode(.high, liveLevel: { .critical }) else {
            return XCTFail("expected emitAndArmCriticalTimer")
        }
        XCTAssertEqual(gate.receive(.warning), .cancelCriticalTimer)
        XCTAssertEqual(gate.confirmCritical(token: abortToken, liveLevel: { .critical }), .none)
        XCTAssertEqual(gate.effectiveLevel, .normal)
    }

    func testBrowserDarkFetchCacheShrinksAndClampsTTLWhenSwitchingToEco() {
        var cache = BrowserDarkFetchCache<String>(mode: .high)
        let t0: UInt64 = 1_000_000_000_000
        // Oldest 16 entries use lexicographically largest keys ("z-old-*");
        // newest entry uses the lexicographically smallest key ("a-newest")
        // so any bug that clamps before evicting would evict "a-newest" instead of "z-old-*".
        for i in 0..<16 {
            cache.store(String(format: "z-old-%02d", i), value: "old-\(i)", byteCount: 1024, now: t0 + UInt64(i))
        }
        for i in 16..<79 {
            cache.store(String(format: "m-mid-%02d", i), value: "mid-\(i)", byteCount: 1024, now: t0 + UInt64(i))
        }
        cache.store("a-newest", value: "newest", byteCount: 1024, now: t0 + 79)
        XCTAssertEqual(cache.count, 80)
        XCTAssertEqual(cache.maxEntries, 512)

        // Switching to eco evicts the 16 oldest entries ("z-old-00".."z-old-15")
        // BEFORE clamping surviving deadlines to 60s.
        let switchAt = t0 + 10_000_000_000 // +10s
        cache.apply(mode: .eco, now: switchAt)
        XCTAssertEqual(cache.maxEntries, 64)
        XCTAssertEqual(cache.maxBytes, 32 * 1024 * 1024)
        XCTAssertEqual(cache.ttl, 60_000_000_000)
        XCTAssertEqual(cache.count, 64)
        for i in 0..<16 {
            XCTAssertNil(cache.get(String(format: "z-old-%02d", i), now: switchAt), "oldest entry z-old-\(i) must be evicted")
        }
        XCTAssertEqual(cache.get("m-mid-16", now: switchAt), "mid-16", "oldest surviving entry retained")
        XCTAssertEqual(cache.get("a-newest", now: switchAt), "newest", "newest entry retained even when alphabetically first")

        // Storing another entry while all 64 clamped entries share the exact same
        // deadline must still evict the oldest surviving entry ("m-mid-16"), not "a-newest".
        cache.store("b-extra", value: "extra", byteCount: 1024, now: switchAt + 1_000_000_000)
        XCTAssertNil(cache.get("m-mid-16", now: switchAt + 1_000_000_000), "oldest clamped entry evicted first")
        XCTAssertEqual(cache.get("a-newest", now: switchAt + 59_000_000_000), "newest")
        XCTAssertNil(cache.get("a-newest", now: switchAt + 60_000_000_000), "clamped deadline expires at +60s")
    }

    func testPortForwardTableHonorsRuntimeIdleTimeoutSwitch() throws {
        var now = Date(timeIntervalSince1970: 1_000_000)
        let table = PortForwardTable(idleTimeout: PortForwardTable.idleTimeout(for: .high),
                                     now: { now },
                                     allocate: { taken in
                                         for port in 45_000...65_535 where !taken.contains(port) { return port }
                                         return nil
                                     })
        XCTAssertNotNil(table.reserve(8080))
        now.addTimeInterval(10 * 60) // 10 min idle
        XCTAssertTrue(table.reap().isEmpty, "high mode keeps 10m idle forward alive (12h timeout)")

        // Switching to eco drops idle timeout to 5m; next reap reclaims immediately.
        table.idleTimeout = PortForwardTable.idleTimeout(for: .eco)
        let reaped = table.reap()
        XCTAssertEqual(reaped.map(\.remotePort), [8080])
        XCTAssertTrue(table.isEmpty)
    }

    func testWarmPoolUpdateConfigTrimsAndExpandsLiveStreams() {
        var now = Date(timeIntervalSince1970: 10_000)
        var pending: [(Result<Int, Error>) -> Void] = []
        var closed: [Int] = []
        var nextId = 0

        var highCfg = WarmPool<Int>.Config()
        highCfg.target = 6
        highCfg.parallel = 6
        highCfg.idleTarget = PerformanceMode.high.warmPoolIdleTarget
        highCfg.idleAfter = PerformanceMode.high.warmPoolIdleAfter
        highCfg.maxAge = PerformanceMode.high.warmPoolMaxAge

        let pool = WarmPool<Int>(
            config: highCfg,
            open: { pending.append($0) },
            close: { closed.append($0) },
            isAlive: { _ in true },
            now: { now },
            after: { _, _ in }
        )
        pool.start()
        while !pending.isEmpty {
            nextId += 1
            pending.removeFirst()(.success(nextId))
        }
        XCTAssertEqual(pool.idleCount, 6)

        // Advance 3 minutes (past eco idleAfter=2m, still under high idleAfter=30m)
        // and switch config to eco (idleTarget=2, maxAge=60s).
        now.addTimeInterval(180)
        var ecoCfg = highCfg
        ecoCfg.idleTarget = PerformanceMode.eco.warmPoolIdleTarget
        ecoCfg.idleAfter = PerformanceMode.eco.warmPoolIdleAfter
        ecoCfg.maxAge = PerformanceMode.eco.warmPoolMaxAge
        pool.updateConfig(ecoCfg)
        // All 6 streams were older than eco maxAge=60s, so sweep discarded them and
        // refilled only up to eco's idleTarget=2!
        XCTAssertEqual(closed.count, 6)
        XCTAssertEqual(pending.count, 2, "eco refills only to idleTarget=2 after 3m idle")
        while !pending.isEmpty {
            nextId += 1
            pending.removeFirst()(.success(nextId))
        }
        XCTAssertEqual(pool.idleCount, 2)

        // Switching back to high (idleAfter=30m, target=6) immediately refills back to 6!
        pool.updateConfig(highCfg)
        XCTAssertEqual(pending.count, 4, "high expands back from 2 to 6 immediately")
        while !pending.isEmpty {
            nextId += 1
            pending.removeFirst()(.success(nextId))
        }
        XCTAssertEqual(pool.idleCount, 6)
    }

    func testPerformanceModeIsWiredAcrossMacShell() throws {
        let center = try LoomSource.read("PerformanceModeCenter.swift")
        for needle in ["PerformanceModeSettings()", "MemoryPressureCenter.shared.setPerformanceMode(mode)",
                       "HostSessionCenter.shared.applyPerformanceMode(mode)", "loomPerformanceModeChanged"] {
            XCTAssertTrue(center.contains(needle), needle)
        }
        let window = try LoomSource.read("LoomWindow.swift")
        for needle in ["case \"performanceMode\":", "PerformanceModeRequest(body: body)",
                       "PerformanceModeCenter.shared.apply(request)",
                       "NativeBridge.performanceMode(PerformanceModeCenter.shared.mode)",
                       "loomPerformanceModeChanged", "tabs.applyPerformanceMode(mode)", "updateRetentionTimer(for: mode)"] {
            XCTAssertTrue(window.contains(needle), needle)
        }
        let hostSession = try LoomSource.read("HostSession.swift")
        XCTAssertTrue(hostSession.contains("performanceMode: PerformanceModeCenter.shared.mode"))
        XCTAssertTrue(hostSession.contains("tunnel?.setPerformanceMode(mode)"))
        let hostCenter = try LoomSource.read("HostSessionCenter.swift")
        XCTAssertTrue(hostCenter.contains("session.applyPerformanceMode(mode)"))
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("func applyPerformanceMode(_ mode: PerformanceMode)"))
        XCTAssertTrue(tabs.contains("darkMode.applyPerformanceMode(mode)"))
    }
}
