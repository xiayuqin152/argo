import Foundation

/// What the tunnel's recent stream opens did, so a failure can say why.
///
/// A local connection whose stream failed to open is simply closed, and the
/// page or the health check only sees a reset; without this, "20 seconds and
/// nothing opened" has no cause attached. The log keeps the last few results
/// and turns them into one line for the failure text.
///
/// Not thread-safe: every call runs on the owner's serial queue.
public struct StreamOpenLog: Sendable {
    public enum Kind: String, Sendable {
        /// Opened for a local connection.
        case direct
        /// Opened ahead of need for the pool.
        case warm
    }

    public struct Record: Equatable, Sendable {
        public var at: Date
        public var kind: Kind
        public var seconds: TimeInterval
        /// nil when the open worked.
        public var error: String?
    }

    public struct Report: Equatable, Sendable {
        public var opened = 0
        public var failed = 0
        public var slowest: TimeInterval = 0
        public var lastError: String?
        public var lastErrorAgo: TimeInterval?
    }

    private var records: [Record] = []
    private let capacity: Int

    public init(capacity: Int = 128) {
        self.capacity = max(1, capacity)
    }

    public mutating func record(_ kind: Kind, seconds: TimeInterval, error: String?, at: Date = Date()) {
        records.append(Record(at: at, kind: kind, seconds: seconds, error: error))
        if records.count > capacity { records.removeFirst(records.count - capacity) }
    }

    /// The results of the last `window` seconds.
    public func report(window: TimeInterval = 60, now: Date = Date()) -> Report {
        var report = Report()
        for r in records where now.timeIntervalSince(r.at) <= window {
            if let error = r.error {
                report.failed += 1
                report.lastError = error
                report.lastErrorAgo = now.timeIntervalSince(r.at)
            } else {
                report.opened += 1
                report.slowest = max(report.slowest, r.seconds)
            }
        }
        return report
    }

    /// One line for a failure message; nil when nothing was opened lately.
    public func summary(window: TimeInterval = 60, now: Date = Date()) -> String? {
        let r = report(window: window, now: now)
        guard r.opened + r.failed > 0 else { return nil }
        var text = "最近 \(Int(window)) 秒打开通道 \(r.opened + r.failed) 次，成功 \(r.opened) 次，失败 \(r.failed) 次"
        if r.opened > 0 { text += "，最慢 \(String(format: "%.1f", r.slowest)) 秒" }
        if let error = r.lastError, let ago = r.lastErrorAgo {
            text += "；最近一次失败（\(Int(ago.rounded())) 秒前）：\(error)"
        }
        return text
    }
}
