import Foundation

/// The Mac-wide choice in Settings › Agent. The shell owns and persists it so
/// every window and the status-bar action agree.
public enum KeepAwakeMode: String, CaseIterable, Equatable, Sendable {
    /// Agent work or a phone/browser control session holds the assertion.
    case auto
    /// An online page holds it even when every Agent is idle.
    case on
    case off
}

public struct KeepAwakePage: Equatable, Sendable {
    public let online: Bool
    public let working: Bool
    public let phone: Bool
    public let browser: Bool

    public init(online: Bool, working: Bool, phone: Bool = false, browser: Bool = false) {
        self.online = online
        self.working = working
        self.phone = phone
        self.browser = browser
    }
}

public enum KeepAwakeControl: Equatable, Sendable {
    case phone
    case browser
}

/// The page's `keepAwake` bridge message. A mode request changes the Mac-wide
/// setting; a page request replaces only the sending window's contribution.
public enum KeepAwakeRequest: Equatable {
    case mode(KeepAwakeMode)
    case page(KeepAwakePage)

    public init?(body: [String: Any]) {
        if let raw = body["mode"] {
            guard let raw = raw as? String, let mode = KeepAwakeMode(rawValue: raw),
                  body["online"] == nil, body["working"] == nil,
                  body["phone"] == nil, body["browser"] == nil else { return nil }
            self = .mode(mode)
            return
        }
        guard let online = body["online"] as? Bool, let working = body["working"] as? Bool,
              let phone = body["phone"] as? Bool, let browser = body["browser"] as? Bool else { return nil }
        self = .page(KeepAwakePage(online: online, working: working, phone: phone, browser: browser))
    }
}

public struct KeepAwakeStatus: Equatable, Sendable {
    public let mode: KeepAwakeMode
    public let active: Bool
    /// Why the assertion is held, already deduplicated across every owner.
    public let reason: String

    public init(mode: KeepAwakeMode, active: Bool, reason: String = "") {
        self.mode = mode
        self.active = active
        self.reason = reason
    }
}

public enum KeepAwake {
    public static let tooltip = "保持唤醒中：Argo 正在阻止系统空闲睡眠（屏幕可熄灭）"

    public static func tooltip(reason: String) -> String {
        reason.isEmpty ? tooltip : "保持唤醒中：\(reason)，已阻止睡眠（屏幕可熄灭）"
    }

    public static func holds(mode: KeepAwakeMode, page: KeepAwakePage) -> Bool {
        guard page.online else { return false }
        switch mode {
        case .auto: return page.working || page.phone || page.browser
        case .on: return true
        case .off: return false
        }
    }
}

/// The IOKit adapter lives in the AppKit target. Tests inject a fake, which
/// exercises the complete create/release lifecycle without a Mac power API.
public protocol KeepAwakeAssertion: AnyObject {
    /// Takes the assertion. False means no assertion is held.
    func begin() -> Bool
    /// Releases a previously taken assertion. Repeated calls are harmless.
    func end()
}

/// One assertion shared by every page and native device command. Each page or
/// command is an owner; navigation/close/detach removes only that contribution.
/// Browser control remains recent for five minutes after the last command so
/// back-to-back operations do not repeatedly release and recreate the assertion.
public final class KeepAwakeHold<Owner: Hashable> {
    public static var browserLinger: TimeInterval { 5 * 60 }

    public struct Update: Equatable, Sendable {
        public let changed: Bool
        public let activeChanged: Bool
        public let status: KeepAwakeStatus
    }

    private let assertion: KeepAwakeAssertion
    private var pages: [Owner: KeepAwakePage] = [:]
    private var phoneControls: Set<Owner> = []
    private var browserControls: Set<Owner> = []
    private var browserRecentUntil: TimeInterval?
    private var now: TimeInterval = 0
    private var away = false
    /// The last desired state for which begin/end was attempted. A failed
    /// begin is not retried by an identical page update; a real transition is.
    private var desired = false
    public private(set) var mode: KeepAwakeMode
    public private(set) var active = false

    public init(mode: KeepAwakeMode, assertion: KeepAwakeAssertion) {
        self.mode = mode
        self.assertion = assertion
    }

    private var nativeBrowser: Bool {
        !browserControls.isEmpty || (browserRecentUntil.map { $0 > now } ?? false)
    }
    private var nativeControl: Bool { !phoneControls.isEmpty || nativeBrowser }
    public var controllingPhone: Bool {
        !phoneControls.isEmpty || pages.values.contains { $0.online && $0.phone }
    }
    public var controllingBrowser: Bool {
        nativeBrowser || pages.values.contains { $0.online && $0.browser }
    }
    /// App Nap is suppressed for control even when the sleep setting is Off.
    public var controlling: Bool { controllingPhone || controllingBrowser }
    public var browserExpiry: TimeInterval? {
        browserControls.isEmpty ? browserRecentUntil : nil
    }

    public var status: KeepAwakeStatus {
        KeepAwakeStatus(mode: mode, active: active, reason: active ? reason() : "")
    }

    private func reason() -> String {
        var parts: [String] = []
        if mode == .auto {
            if pages.values.contains(where: { $0.online && $0.working }) { parts.append("Agent 正在工作") }
            if controllingPhone { parts.append("Agent 正在操控手机") }
            if controllingBrowser { parts.append("Agent 正在操控浏览器") }
        }
        if away { parts.append("「我先走了」已开启") }
        if mode == .on, pages.values.contains(where: { $0.online }) || nativeControl {
            parts.append("按「始终」设置保持唤醒")
        }
        return parts.joined(separator: "、")
    }

    @discardableResult
    public func set(mode: KeepAwakeMode) -> Update {
        self.mode = mode
        return apply()
    }

    @discardableResult
    public func set(page: KeepAwakePage, owner: Owner) -> Update {
        pages[owner] = page
        return apply()
    }

    @discardableResult
    public func set(control: KeepAwakeControl, active: Bool, owner: Owner, now: TimeInterval) -> Update {
        self.now = now
        switch control {
        case .phone:
            if active { phoneControls.insert(owner) } else { phoneControls.remove(owner) }
        case .browser:
            if active {
                browserControls.insert(owner)
                browserRecentUntil = nil
            } else {
                endBrowser(owner, now: now)
            }
        }
        return apply()
    }

    private func endBrowser(_ owner: Owner, now: TimeInterval) {
        let wasRunning = !browserControls.isEmpty
        browserControls.remove(owner)
        if wasRunning && browserControls.isEmpty {
            browserRecentUntil = now + Self.browserLinger
        }
    }

    /// Timer-driven release of the five-minute browser grace period.
    @discardableResult
    public func expire(now: TimeInterval) -> Update {
        self.now = now
        if let until = browserRecentUntil, until <= now { browserRecentUntil = nil }
        return apply()
    }

    @discardableResult
    public func detach(_ owner: Owner) -> Update {
        pages.removeValue(forKey: owner)
        phoneControls.remove(owner)
        endBrowser(owner, now: now)
        return apply()
    }

    @discardableResult
    public func set(away: Bool) -> Update {
        self.away = away
        return apply()
    }

    /// Quit: forget every owner and release exactly when an assertion exists.
    public func stop() {
        pages.removeAll()
        phoneControls.removeAll()
        browserControls.removeAll()
        browserRecentUntil = nil
        away = false
        desired = false
        guard active else { return }
        active = false
        assertion.end()
    }

    private func apply() -> Update {
        let before = status
        let nativePage = KeepAwakePage(online: nativeControl, working: false,
                                       phone: !phoneControls.isEmpty, browser: nativeBrowser)
        let next = away || pages.values.contains { KeepAwake.holds(mode: mode, page: $0) }
            || KeepAwake.holds(mode: mode, page: nativePage)
        if next != desired {
            desired = next
            if next {
                active = assertion.begin()
            } else if active {
                active = false
                assertion.end()
            }
        }
        return Update(changed: status != before, activeChanged: active != before.active, status: status)
    }
}

public struct KeepAwakeSettings {
    public static let key = "loom.keepAwake.mode"
    private let defaults: UserDefaults

    public init(defaults: UserDefaults = .standard) { self.defaults = defaults }

    public var mode: KeepAwakeMode {
        get { defaults.string(forKey: Self.key).flatMap(KeepAwakeMode.init(rawValue:)) ?? .auto }
        nonmutating set { defaults.set(newValue.rawValue, forKey: Self.key) }
    }
}

/// FT5-03's explicit 「我先走了」 hold: while local Agents work on AC, keep
/// this Mac awake even after its window closes. This is separate from the new
/// multi-host page setting; battery, no local work, return, or quit releases it.
public enum LocalAwake {
    public enum Power: String, Equatable, Sendable {
        case ac, battery
        case unknown
    }

    /// What is working on the local loomd: its own `working` count, which
    /// includes background tasks and background commands (BG34-01); a loomd
    /// without it is counted by its working runs. An offline stream counts 0.
    public static func working(_ snapshot: AttentionSnapshot?, online: Bool) -> Int {
        guard online, let snapshot else { return 0 }
        return snapshot.working ?? snapshot.agents?.filter { $0.state == "working" }.count ?? 0
    }

    public static func power(providingType: String?) -> Power {
        switch providingType {
        case "AC Power": return .ac
        case "Battery Power", "UPS Power": return .battery
        default: return .unknown
        }
    }

    public static func hold(enabled: Bool, power: Power, working: Int) -> Bool {
        enabled && power == .ac && working > 0
    }
}

/// FT23-01: the page's `{type:"away", on, notify, keepAwake}`. `on` is
/// required; the others default to what the confirm offers first.
public struct AwayRequest: Equatable, Sendable {
    public let on: Bool
    public let notify: Bool
    public let keepAwake: Bool

    public init(on: Bool, notify: Bool, keepAwake: Bool) {
        self.on = on
        self.notify = notify
        self.keepAwake = keepAwake
    }

    public init?(body: [String: Any]) {
        guard let on = body["on"] as? Bool else { return nil }
        self.init(on: on, notify: body["notify"] as? Bool ?? true, keepAwake: body["keepAwake"] as? Bool ?? false)
    }
}

extension NativeBridge {
    public static func away(_ request: AwayRequest) -> String {
        script(#"{"type":"away","on":\#(request.on),"notify":\#(request.notify)}"#)
    }

    /// `window.loomNative.keepAwake`: the Mac-wide mode, real assertion state
    /// and deduplicated reason. A failed assertion never presents as active.
    public static func keepAwake(_ status: KeepAwakeStatus) -> String {
        script(#"{"type":"keepAwake","mode":"\#(status.mode.rawValue)","active":\#(status.active),"reason":"\#(status.reason)"}"#)
    }
}
