import Foundation
import LoomKit

extension Notification.Name {
    static let loomPerformanceModeChanged = Notification.Name("loom.performanceMode.changed")
}

/// Mac-wide 「性能模式」 (设置 › 终端与显示): persisted in UserDefaults
/// (default `.high`). Toggling in Web Settings immediately propagates to
/// MemoryPressureCenter, active Tunnels, BrowserTabs/DarkMode caches, and
/// hidden window retention timers.
@MainActor
final class PerformanceModeCenter {
    static let shared = PerformanceModeCenter()

    private let settings = PerformanceModeSettings()
    private(set) var mode: PerformanceMode

    private init() {
        mode = settings.mode
    }

    func apply(_ request: PerformanceModeRequest) {
        if request.persist { settings.mode = request.mode }
        guard request.mode != mode else { return }
        mode = request.mode
        MemoryPressureCenter.shared.setPerformanceMode(mode)
        HostSessionCenter.shared.applyPerformanceMode(mode)
        NotificationCenter.default.post(name: .loomPerformanceModeChanged, object: nil)
    }
}
