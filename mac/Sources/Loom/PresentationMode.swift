import AppKit
import LoomKit

extension Notification.Name {
    /// 「演示中」 went on or off; every window tells its page.
    static let loomPresentationChanged = Notification.Name("loom.presentation.changed")
}

/// 「演示中」 (FT124-02): while the user shares the screen, Agent foreground
/// work (L3) is refused without a card and no 「等我空闲」 wait can take the
/// screen. Toggled from the menu bar or the page's command palette; not the
/// kill switch, so every Mac-capability grant stays as it is (D67). Not saved:
/// a new launch starts out of presentation.
@MainActor
final class PresentationMode {
    static let shared = PresentationMode()

    private(set) var on = false
    var onChange: (() -> Void)?

    func set(_ value: Bool) {
        guard value != on else { return }
        on = value
        // 电脑操作始终只走后台；演示开关不改变能力授权。
        onChange?()
        NotificationCenter.default.post(name: .loomPresentationChanged, object: nil)
    }

    func toggle() { set(!on) }
}
