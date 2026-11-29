import Foundation

/// 显示层的安静期，不延长控制权或保活。时钟由宿主注入，测试不用等待。
public struct MacCapActivityHold: Sendable {
    public static let lingerSeconds: Double = 30
    public private(set) var count = 0
    private var until: Double = 0

    public init() {}

    public mutating func begin() { count += 1 }

    public mutating func end(now: Double) {
        guard count > 0 else { return }
        count -= 1
        if count == 0 { until = now + Self.lingerSeconds }
    }

    public func working(now: Double) -> Bool { count > 0 || now < until }

    public func expiry(now: Double) -> Double? { count == 0 && now < until ? until : nil }

    public mutating func clearRecent() { until = 0 }

    public mutating func reset() { count = 0; until = 0 }
}
