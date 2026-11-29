import Foundation
import IOKit.ps
import LoomKit

/// Owns the Mac-wide three-mode setting, one IOPM assertion and the control-time
/// App Nap activity. Page reports are scoped to their window; native commands
/// have their own owners so an occluded/throttled page is not the only signal.
@MainActor
final class KeepAwakeCenter {
    static let shared = KeepAwakeCenter()

    private let settings = KeepAwakeSettings()
    private var powerSource: CFRunLoopSource?
    private let windows = NSHashTable<LoomWindowController>.weakObjects()
    private lazy var hold = KeepAwakeHold<ObjectIdentifier>(
        mode: settings.mode, assertion: IOPMKeepAwakeAssertion())
    private lazy var napActivity = ConnectionActivity<NSObjectProtocol>(
        begin: {
            NSLog("Argo 操控活动：开始（手机/浏览器，App Nap 豁免；允许熄屏与系统睡眠策略）")
            return ProcessInfo.processInfo.beginActivity(
                options: .userInitiatedAllowingIdleSystemSleep, reason: "Argo 正在操控手机或浏览器")
        },
        end: { token in
            NSLog("Argo 操控活动：结束")
            ProcessInfo.processInfo.endActivity(token)
        })
    private var browserExpiry: Timer?
    private var awayRequested = false
    private var localWorking = 0
    private var power: LocalAwake.Power = .unknown

    var onChange: (() -> Void)?
    var holding: Bool { hold.active }
    var reason: String { hold.status.reason }

    private init() {}

    func start() {
        guard powerSource == nil else { return }
        if let source = IOPSNotificationCreateRunLoopSource({ _ in
            MainActor.assumeIsolated { KeepAwakeCenter.shared.powerChanged() }
        }, nil)?.takeRetainedValue() {
            CFRunLoopAddSource(CFRunLoopGetMain(), source, .defaultMode)
            powerSource = source
        }
        powerChanged()
    }

    func stop() {
        if let powerSource { CFRunLoopRemoveSource(CFRunLoopGetMain(), powerSource, .defaultMode) }
        powerSource = nil
        browserExpiry?.invalidate()
        browserExpiry = nil
        hold.stop()
        napActivity.update(live: false)
        windows.removeAllObjects()
    }

    /// AttentionCenter: the local host's snapshot feeds only the explicit away
    /// hold. The three-mode setting instead comes from every page's host cache.
    func agentsChanged(working: Int) {
        guard working != localWorking else { return }
        localWorking = working
        updateAway()
    }

    func setAway(_ on: Bool) {
        awayRequested = on
        updateAway()
    }

    func setMode(_ mode: KeepAwakeMode) {
        settings.mode = mode
        // A quick Off is a real stop, including an earlier 「我先走了」 hold.
        if mode == .off { awayRequested = false }
        apply(hold.set(mode: mode), forcePush: true)
        updateAway()
    }

    func attach(_ window: LoomWindowController) {
        windows.add(window)
        window.pushKeepAwake(NativeBridge.keepAwake(hold.status))
    }

    func update(_ window: LoomWindowController, page: KeepAwakePage) {
        windows.add(window)
        apply(hold.set(page: page, owner: ObjectIdentifier(window)))
    }

    func detach(_ window: LoomWindowController) {
        windows.remove(window)
        apply(hold.detach(ObjectIdentifier(window)))
    }

    /// A native Agent command or user control session. Object identity keeps
    /// concurrent commands independent; ending the last browser command starts
    /// the same five-minute recent window as the page model.
    func control(_ kind: KeepAwakeControl, active: Bool, owner: AnyObject) {
        apply(hold.set(control: kind, active: active, owner: ObjectIdentifier(owner),
                       now: Date().timeIntervalSince1970))
        scheduleBrowserExpiry()
    }

    private func scheduleBrowserExpiry() {
        browserExpiry?.invalidate()
        browserExpiry = nil
        guard let until = hold.browserExpiry else { return }
        let delay = max(0.01, until - Date().timeIntervalSince1970)
        browserExpiry = Timer.scheduledTimer(withTimeInterval: delay, repeats: false) { [weak self] _ in
            Task { @MainActor in
                guard let self else { return }
                self.apply(self.hold.expire(now: Date().timeIntervalSince1970))
                self.scheduleBrowserExpiry()
            }
        }
    }

    private func powerChanged() {
        power = LocalAwake.power(providingType: Self.readPower())
        updateAway()
    }

    private static func readPower() -> String? {
        guard let info = IOPSCopyPowerSourcesInfo()?.takeRetainedValue() else { return nil }
        return IOPSGetProvidingPowerSourceType(info)?.takeUnretainedValue() as String?
    }

    private func updateAway() {
        apply(hold.set(away: LocalAwake.hold(enabled: awayRequested, power: power, working: localWorking)))
    }

    private func apply(_ update: KeepAwakeHold<ObjectIdentifier>.Update, forcePush: Bool = false) {
        napActivity.update(live: hold.controlling)
        if forcePush || update.changed {
            for window in windows.allObjects { window.pushKeepAwake(NativeBridge.keepAwake(update.status)) }
        }
        // Reason-only transitions must update the menu while active stays true.
        if update.changed { onChange?() }
    }
}
