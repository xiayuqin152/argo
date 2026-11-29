import AppKit
import Dispatch
import LoomKit

/// MAC-11: macOS's memory pressure events (the same signal Safari and Xcode
/// use). Nothing happens while the level is normal; on warning and critical
/// every window gives back what `MemoryPressurePlan` lists, and each relief is
/// logged and kept for 性能诊断 (ShellDiagnostics).
@MainActor
final class MemoryPressureCenter {
    static let shared = MemoryPressureCenter()
    private(set) var level: MemoryPressureLevel = .normal
    private var source: DispatchSourceMemoryPressure?
    var onPressure: ((MemoryPressureLevel) -> Void)?

    func start() {
        guard source == nil else { return }
        let source = DispatchSource.makeMemoryPressureSource(eventMask: [.normal, .warning, .critical], queue: .main)
        source.setEventHandler { [weak self, weak source] in
            guard let event = source?.data else { return }
            let level: MemoryPressureLevel = event.contains(.critical) ? .critical : event.contains(.warning) ? .warning : .normal
            MainActor.assumeIsolated { self?.changed(level) }
        }
        source.resume()
        self.source = source
    }

    func stop() {
        source?.cancel()
        source = nil
        onPressure = nil
    }

    private func changed(_ next: MemoryPressureLevel) {
        guard next != level else { return }
        level = next
        onPressure?(next)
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
