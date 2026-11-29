import Foundation

/// The outcome of opening several gateway streams at the same moment, as the
/// Doctor does it: what a page that opens a dozen connections at once gets.
public struct StreamBurstResult: Equatable, Sendable {
    public var requested: Int
    /// Seconds from the start of the burst until each successful open.
    public var seconds: [TimeInterval]
    /// The reason of each failed open.
    public var errors: [String]

    public init(requested: Int, seconds: [TimeInterval], errors: [String]) {
        self.requested = requested
        self.seconds = seconds
        self.errors = errors
    }
}

public enum StreamBurst {
    /// Seconds for the slowest open that is still fine.
    public static let slow: TimeInterval = 3

    public static func check(_ r: StreamBurstResult) -> DoctorCheck {
        let sorted = r.seconds.sorted()
        let median = sorted.isEmpty ? 0 : sorted[sorted.count / 2]
        let slowest = sorted.last ?? 0
        let timing = sorted.isEmpty ? "" : "；中位 \(ms(median))，最慢 \(ms(slowest))"
        let counts = "\(r.requested) 条通道同时打开：成功 \(r.seconds.count)，失败 \(r.errors.count)"
        if !r.errors.isEmpty {
            let first = r.errors.first ?? ""
            return DoctorCheck(
                id: "mac.streams", label: "并发通道", status: .error,
                detail: counts + timing + "；首个错误：\(first)",
                remedy: "同时新建的连接被丢掉了。网关对同一出口地址最多容忍 16 条尚未认证的连接，超出的会在握手时被直接关闭；"
                    + "系统代理、虚拟网卡（如 Clash TUN）或公司网络设备对短连接限流也会这样。"
                    + "请关掉代理/虚拟网卡后重试，并把本次体检文本发给开发者。")
        }
        if slowest >= slow {
            return DoctorCheck(
                id: "mac.streams", label: "并发通道", status: .warn, detail: counts + timing,
                remedy: "全部打开了，但最慢的超过 \(Int(slow)) 秒：页面同时需要很多连接，网络延迟会被放大。")
        }
        return DoctorCheck(id: "mac.streams", label: "并发通道", status: .ok, detail: counts + timing)
    }

    private static func ms(_ seconds: TimeInterval) -> String { "\(Int((seconds * 1000).rounded())) ms" }
}
