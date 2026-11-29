import Foundation

/// Turns raw wake and path notifications into the two kinds of recovery event.
///
/// A wake while the network is down must not start a round: the three attempts
/// would run out before Wi-Fi reassociates, and the path recovery that follows
/// is then refused by the 30-second gate. The wake is therefore held and merged
/// into the `false → true` path update, which starts the one round the wake was
/// allowed.
///
/// A path update while it stayed satisfied (a Wi-Fi or VPN switch) is only a
/// probe: the control stream may be dead, but this is not new evidence of an
/// outage, so it never starts a round.
public struct ExternalEventPolicy: Equatable, Sendable {
    public enum Event: Equatable, Sendable {
        /// A wake with a usable path, or the path came back: a new round may start.
        case recovered
        /// The path stayed satisfied (interface or gateway changed): probe only.
        case pathChanged
    }

    private var available: Bool?
    private var wakePending = false

    public init() {}

    /// nil until the first path snapshot.
    public var networkAvailable: Bool? { available }
    /// A wake arrived while the path was unavailable and has not been merged
    /// into a recovery yet.
    public var hasDeferredWake: Bool { wakePending }

    /// A wake notification while the monitor already knows the path is down.
    public mutating func deferWake() {
        wakePending = true
    }

    /// A lid-open / wake notification.
    public mutating func wake() -> Event? {
        if available == false {
            wakePending = true
            return nil
        }
        return .recovered
    }

    /// An `NWPathMonitor` update.
    public mutating func path(_ satisfied: Bool) -> Event? {
        let previous = available
        available = satisfied
        guard satisfied else { return nil }
        if wakePending {
            wakePending = false
            return .recovered
        }
        switch previous {
        case .some(false): return .recovered
        case .some(true): return .pathChanged
        case .none: return nil // the first snapshot is the current path, not a change
        }
    }

    /// The wake grace expired. `pathSatisfied` is the live `NWPathMonitor`
    /// status read at expiry (H4), not the last callback value.
    /// Returns `.recovered` when the round may start; nil keeps the wake
    /// deferred until the path comes back.
    public mutating func wakeGraceExpired(pathSatisfied: Bool) -> Event? {
        guard !wakePending else { return nil }
        guard pathSatisfied else {
            deferWake()
            return nil
        }
        return .recovered
    }
}
