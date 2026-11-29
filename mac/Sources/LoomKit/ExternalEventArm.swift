import Foundation

/// One wake/network event that arrived while the control stream still looked
/// alive but was not proven healthy.
///
/// G6 lets such an event skip the 30-second gate ("nothing to do yet"). If the
/// probe or the in-flight attempt then fails, that failure is the proof the
/// event was needed after all. `claim` resets the budget before the failure is
/// recorded, so the user still gets a full round; a rejected claim is recorded
/// by `ReconnectCycle` as an owed event.
///
/// A hello or a pong clears the arm. A healthy connection must never consume
/// the gate for an unrelated outage hours later.
public struct ExternalEventArm: Equatable, Sendable {
    public private(set) var isArmed = false

    public init() {}

    public mutating func arm() { isArmed = true }

    /// A hello or a pong proved the control healthy. A later, unrelated
    /// failure must not consume the gate for the event that armed it.
    public mutating func healthy() { isArmed = false }

    /// Clears the arm for a manual restart, stop or teardown that is not a
    /// health signal.
    public mutating func clear() { isArmed = false }

    /// Claims the event for the failure that is about to be recorded. Returns
    /// whether one was armed. The caller records the failure after this call.
    @discardableResult
    public mutating func claim(_ cycle: ReconnectCycle,
                               now: TimeInterval = MonotonicClock.now()) -> Bool {
        guard isArmed else { return false }
        isArmed = false
        cycle.restartAfterExternalEvent(now: now)
        return true
    }
}
