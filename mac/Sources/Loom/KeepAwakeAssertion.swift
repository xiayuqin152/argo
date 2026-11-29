import Foundation
import IOKit.pwr_mgt
import LoomKit

/// The real IOKit assertion. PreventUserIdleSystemSleep lets the display sleep
/// and leaves lid-close policy to macOS; device control never needs a lit Mac.
final class IOPMKeepAwakeAssertion: KeepAwakeAssertion {
    private var assertionID: IOPMAssertionID?

    func begin() -> Bool {
        if assertionID != nil { return true }
        var created = IOPMAssertionID(0)
        let result = IOPMAssertionCreateWithName(
            kIOPMAssertionTypePreventUserIdleSystemSleep as CFString,
            IOPMAssertionLevel(kIOPMAssertionLevelOn),
            "Argo：Agent 工作或手机/浏览器操控，已阻止睡眠（屏幕可熄灭）" as CFString,
            &created)
        guard result == kIOReturnSuccess else {
            NSLog("Argo 保持唤醒：IOPMAssertionCreateWithName 失败（%d）", result)
            return false
        }
        assertionID = created
        NSLog("Argo 保持唤醒：已创建 PreventUserIdleSystemSleep assertion（%u）", created)
        return true
    }

    func end() {
        guard let assertionID else { return }
        self.assertionID = nil
        let result = IOPMAssertionRelease(assertionID)
        if result == kIOReturnSuccess {
            NSLog("Argo 保持唤醒：已释放 assertion（%u）", assertionID)
        } else {
            NSLog("Argo 保持唤醒：释放 assertion（%u）失败（%d）", assertionID, result)
        }
    }

    deinit {
        if let assertionID { _ = IOPMAssertionRelease(assertionID) }
    }
}
