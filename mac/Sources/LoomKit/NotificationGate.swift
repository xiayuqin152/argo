import Foundation

/// What macOS currently allows for Argo's notifications (FT16-03), as
/// `UNUserNotificationCenter.notificationSettings()` reports it.
public enum NotificationPermission: String, Equatable, Sendable {
    case notDetermined, granted, denied
}

/// The shell's notification permission state. Before FT16-03 the answer to
/// the first request was kept for the life of the process, so a user who
/// clicked 「不允许」 and later allowed Argo in System Settings got nothing
/// until a restart. The shell now re-reads the system's answer whenever Argo
/// becomes active (a read never prompts) and this type decides what a post
/// does with the latest answer.
public struct NotificationGate: Equatable, Sendable {
    public enum Request: Equatable, Sendable { case unknown, asking, granted, denied }
    public enum PostDecision: Equatable, Sendable {
        /// Hand it to the system now.
        case add
        /// The permission prompt is open: keep it until the answer.
        case hold
        /// Keep it and ask for permission (the first post ever).
        case ask
        /// macOS does not allow notifications: it is dropped. `hint`: this is
        /// the first needs-you notice lost this way, tell the page once.
        case drop(hint: Bool)
    }

    public private(set) var request: Request = .unknown
    /// The last answer read from the system; nil until the first read.
    public private(set) var permission: NotificationPermission?
    /// The one-time page hint about a lost needs-you notice was shown. The
    /// caller persists it; allowing notifications again resets it.
    public private(set) var hintShown: Bool

    public init(hintShown: Bool = false) { self.hintShown = hintShown }

    public mutating func post(needsYou: Bool) -> PostDecision {
        switch request {
        case .granted: return .add
        case .asking: return .hold
        case .unknown:
            request = .asking
            return .ask
        case .denied:
            guard needsYou, !hintShown else { return .drop(hint: false) }
            return .drop(hint: true)
        }
    }

    /// The page took the hint; it is not offered again until a new denial.
    public mutating func hinted() { hintShown = true }

    /// The answer to the permission prompt, applied like a read.
    public mutating func answered(granted: Bool) -> (changed: Bool, flush: Bool) {
        read(granted ? .granted : .denied)
    }

    /// A fresh read of the system's settings. `changed`: the page should be
    /// told; `flush`: notifications held while asking may be added now.
    public mutating func read(_ next: NotificationPermission) -> (changed: Bool, flush: Bool) {
        let changed = next != permission
        permission = next
        switch next {
        case .granted:
            let flush = request != .granted
            request = .granted
            hintShown = false
            return (changed, flush)
        case .denied:
            request = .denied
            return (changed, false)
        case .notDetermined:
            // Never undo an open prompt: asking again would show a second one.
            if request != .asking { request = .unknown }
            return (changed, false)
        }
    }
}
