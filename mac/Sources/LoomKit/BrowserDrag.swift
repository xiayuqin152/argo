import Foundation

/// drag (api.md v1.42): `drag @eA @eB` (to the target's center), `drag @eA
/// --to @eB --offset x,y` (from the target's top-left, its CSS pixels) or
/// `drag @eA --by dx,dy` (page pixels from the source point).
public struct BrowserDragPlan: Equatable, Sendable {
    public enum End: Equatable, Sendable {
        case ref(String, offset: CGPoint?)
        case by(CGPoint)
    }
    public let end: End

    public static let maxDistance = 100_000.0

    public static func parse(_ args: [String: Any]) throws -> BrowserDragPlan {
        let to = (args["to"] as? String)?.trimmingCharacters(in: .whitespaces)
        let offset = try pair(args["offset"], "offset")
        let by = try pair(args["by"], "by")
        switch (to?.isEmpty == false ? to : nil, by) {
        case (nil, nil):
            throw BrowserError.badArgs("drag 需要终点：@eB、--to @eB 或 --by dx,dy")
        case (.some, .some):
            throw BrowserError.badArgs("drag 的 --to 和 --by 只能用一个")
        case (let to?, nil):
            guard case .ref(let ref)? = BrowserTarget.parse(to) else {
                throw BrowserError.badArgs("drag 的终点要是元素引用（如 @e12）：\(to.prefix(100))")
            }
            return BrowserDragPlan(end: .ref(ref, offset: offset))
        case (nil, let by?):
            guard offset == nil else { throw BrowserError.badArgs("--offset 只和 --to 一起用") }
            return BrowserDragPlan(end: .by(by))
        }
    }

    /// [x, y] numbers or "x,y".
    static func pair(_ raw: Any?, _ name: String) throws -> CGPoint? {
        guard let raw, !(raw is NSNull) else { return nil }
        var nums: [Double] = []
        if let list = raw as? [Any] {
            nums = list.compactMap { $0 is Bool ? nil : ($0 as? NSNumber)?.doubleValue }
            if nums.count != list.count { nums = [] }
        } else if let text = raw as? String {
            let parts = text.split(separator: ",", omittingEmptySubsequences: false)
            nums = parts.compactMap { Double($0.trimmingCharacters(in: .whitespaces)) }
            if nums.count != parts.count { nums = [] }
        }
        guard nums.count == 2, nums.allSatisfy({ $0.isFinite && abs($0) <= maxDistance }) else {
            throw BrowserError.badArgs("--\(name) 应为 x,y 两个数")
        }
        return CGPoint(x: nums[0], y: nums[1])
    }

    /// Mouse positions after the button goes down at `from`: a 6 px first
    /// move toward the end (past the 5 px activation distance of dnd-kit,
    /// react-beautiful-dnd and similar), then `steps` even steps to `to`.
    public static func path(from: CGPoint, to: CGPoint, steps: Int = 12) -> [CGPoint] {
        let dx = to.x - from.x, dy = to.y - from.y
        let length = max(1, (dx * dx + dy * dy).squareRoot())
        let nudge = CGPoint(x: from.x + dx / length * 6, y: from.y + dy / length * 6)
        let n = max(1, steps)
        return [nudge] + (1...n).map { i in
            let t = CGFloat(i) / CGFloat(n)
            return CGPoint(x: nudge.x + (to.x - nudge.x) * t, y: nudge.y + (to.y - nudge.y) * t)
        }
    }
}
