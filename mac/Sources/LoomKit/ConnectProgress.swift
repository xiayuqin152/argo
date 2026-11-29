import Foundation

/// FT63-02: the overlay text of one connection pass. The tunnel retries in
/// the background while the pass waits for its hello; those retries used to
/// reach only a page that was already loaded, so a first connect showed
/// 「正在连接 …」 for up to 30 s and then 「自动重连已停止」. The pass now shows
/// the retry (the reconnect notices' own words), how long an unchanged step
/// has waited, and the health check's attempt once a step is slow.
public struct ConnectProgress: Sendable {
    /// A step that has not changed for this long says how long it has waited.
    public static let slow: TimeInterval = 3

    public private(set) var active = false
    private var step = ""
    private var since: TimeInterval = 0
    private var health: Int?
    private var retry: String?

    public init() {}

    public mutating func begin(now: TimeInterval) {
        self = ConnectProgress()
        active = true
        since = now
    }

    public mutating func end() { self = ConnectProgress() }

    /// A busy status of the pass. The same text again keeps its start time,
    /// so a stalled upload counts as waiting and a moving one does not.
    public mutating func step(_ text: String, now: TimeInterval) {
        guard text != step else { return }
        step = text
        since = now
        health = nil
    }

    /// The health check's k-th probe for `step` (reported from another
    /// thread, so a count for a step already left is dropped).
    public mutating func healthAttempt(_ k: Int, during text: String) {
        guard text == step else { return }
        health = k
    }

    /// Attempt 1 is the tunnel's first start; later ones are retries.
    public mutating func tunnelStarting(attempt: Int, max: Int) {
        guard attempt > 1 else { return }
        retry = "正在重新连接远程（\(attempt)/\(max)）…"
    }

    public mutating func tunnelExited(message: String, attempt: Int, max: Int) {
        retry = "与远程的连接断开（\(attempt)/\(max)），自动重连中…" + (message.isEmpty ? "" : "\n\(message)")
    }

    /// The control stream said hello: the retries are over.
    public mutating func linkUp() { retry = nil }

    public func text(now: TimeInterval) -> String {
        var line = step
        let waited = Int(now - since)
        if Double(waited) >= Self.slow {
            var parts = ["已等待 \(waited) 秒"]
            if let health { parts.append("健康检查第 \(health) 次") }
            line += "（\(parts.joined(separator: "，"))）"
        }
        return [line, retry].compactMap { $0 }.joined(separator: "\n")
    }
}
