import Foundation

/// Sends already-paired down/up input actions. Focus is checked only before a
/// new down; once a down is sent its up is always sent, even when the key
/// changes focus. A cancel/secure-input/target check can only stop the next
/// pair, not strand the pressed key.
public enum MacCapInputSequence {
    /// `@MainActor`: the callbacks touch MacCap's main-actor state (focus checks and
    /// `CGEvent` posting); a non-isolated async function would run them on the global
    /// executor after SE-0338 (the same F-N1 shape).
    @MainActor
    public static func sendPairs<Event>(
        _ pairs: [(down: Event, up: Event)],
        send: (Event) -> Void,
        beforePair: () async throws -> Void,
        betweenPair: () async throws -> Void = {},
        afterPair: () async throws -> Void
    ) async rethrows {
        for pair in pairs {
            try await beforePair()
            send(pair.down)
            // 取消和延时失败也必须释放已经按下的键/按钮。
            do {
                defer { send(pair.up) }
                try await betweenPair()
            }
            try await afterPair()
        }
    }
}
