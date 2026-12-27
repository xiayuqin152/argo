import AppKit
import Darwin
import Dispatch
import LoomKit

/// MAC-11: macOS's memory pressure events (the same signal Safari and Xcode
/// use). Transient `.warning` and brief `.critical` spikes are ignored via
/// `MemoryPressureGate`; only sustained `.critical` triggers relief, and each
/// relief is logged and kept for 性能诊断 (ShellDiagnostics).
@MainActor
final class MemoryPressureCenter {
    static let shared = MemoryPressureCenter()
    static let watchdogPressureNotification = Notification.Name("Argo.MemoryPressure.watchdog")
    private var gate = MemoryPressureGate(mode: PerformanceModeCenter.shared.mode)
    private var criticalTimer: Timer?
    var level: MemoryPressureLevel { gate.effectiveLevel }
    private var source: DispatchSourceMemoryPressure?
    var onPressure: ((MemoryPressureLevel) -> Void)?

    func setPerformanceMode(_ mode: PerformanceMode) {
        apply(gate.setMode(mode, liveLevel: Self.currentSystemLevel))
    }

    func start() {
        guard source == nil else { return }
        let source = DispatchSource.makeMemoryPressureSource(eventMask: [.normal, .warning, .critical], queue: .main)
        source.setEventHandler { [weak self, weak source] in
            guard let event = source?.data else { return }
            let level = MemoryPressureDecoding.resolve(
                hasNormal: event.contains(.normal),
                hasWarning: event.contains(.warning),
                hasCritical: event.contains(.critical),
                liveLevel: Self.currentSystemLevel
            )
            MainActor.assumeIsolated { self?.changed(level) }
        }
        source.resume()
        self.source = source
    }

    func stop() {
        criticalTimer?.invalidate()
        criticalTimer = nil
        source?.cancel()
        source = nil
        gate.reset()
        onPressure = nil
    }

    private func changed(_ next: MemoryPressureLevel) {
        if next == .warning || next == .critical {
            NotificationCenter.default.post(name: Self.watchdogPressureNotification, object: nil, userInfo: ["level": next])
        }
        apply(gate.receive(next))
    }

    private func criticalTimerFired(_ timer: Timer, token: UInt64) {
        if criticalTimer === timer { criticalTimer = nil }
        apply(gate.confirmCritical(token: token, liveLevel: Self.currentSystemLevel))
    }

    private static func currentSystemLevel() -> MemoryPressureLevel? {
        var raw: Int32 = 0
        var size = MemoryLayout<Int32>.size
        guard sysctlbyname("kern.memorystatus_vm_pressure_level", &raw, &size, nil, 0) == 0,
              size == MemoryLayout<Int32>.size else {
            return nil
        }
        return MemoryPressureDecoding.fromSysctl(raw)
    }

    private func scheduleCriticalTimer(delay: TimeInterval, token: UInt64) {
        criticalTimer?.invalidate()
        let timer = Timer(timeInterval: delay, repeats: false) { [weak self] fired in
            MainActor.assumeIsolated { self?.criticalTimerFired(fired, token: token) }
        }
        timer.tolerance = 1
        RunLoop.main.add(timer, forMode: .common)
        criticalTimer = timer
    }

    private func apply(_ action: MemoryPressureGate.Action) {
        switch action {
        case .none:
            break
        case .armCriticalTimer(let delay, let token):
            scheduleCriticalTimer(delay: delay, token: token)
        case .cancelCriticalTimer:
            criticalTimer?.invalidate()
            criticalTimer = nil
        case .emit(let effective):
            criticalTimer?.invalidate()
            criticalTimer = nil
            onPressure?(effective)
        case .emitAndArmCriticalTimer(let effective, let delay, let token):
            scheduleCriticalTimer(delay: delay, token: token)
            onPressure?(effective)
        }
    }

    /// One line in the system log and in 性能诊断's findings.
    static func record(_ level: MemoryPressureLevel, released: String) {
        let time = DateFormatter.localizedString(from: Date(), dateStyle: .none, timeStyle: .medium)
        let label = level == .critical ? "严重" : "偏高"
        let text = released.isEmpty ? "\(time) 系统内存压力\(label)：没有可释放的内容"
                                     : "\(time) 系统内存压力\(label)：已释放 \(released)"
        if ShellDiagnostics.shared.note(text) { NSLog("Argo memory pressure: %@", text) }
    }
}
