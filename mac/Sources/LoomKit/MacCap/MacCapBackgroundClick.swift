import Foundation

/// 五个事件的后台单击配方，参考 Cua Driver (MIT, Copyright 2026 Cua AI, Inc.)。
/// 来源与完整许可：mac/Resources/cua-driver-LICENSE.txt。只生成计划，不接触系统光标。
public enum MacCapBackgroundClick {
    public enum Kind: Equatable, Sendable { case move, down, up }
    public struct Step: Sendable {
        public let kind: Kind
        public let screen: CGPoint
        public let windowLocation: CGPoint
        public let phase: Int64
        public let clickState: Int64
    }

    public static func plan(point: CGPoint, bounds: CGRect, button: MacCapClickButton,
                            count: Int, macOSMajor: Int) throws -> [Step] {
        guard button == .left, count == 1 else {
            throw MacCapError(.unavailable, "实验后台像素点击目前只支持左键单击，其他手势请你在 Mac 上操作")
        }
        guard point.x.isFinite, point.y.isFinite, bounds.minX.isFinite, bounds.minY.isFinite,
              bounds.width.isFinite, bounds.height.isFinite, bounds.width > 0, bounds.height > 0,
              point.x >= 0, point.y >= 0, point.x < bounds.width, point.y < bounds.height else {
            throw MacCapError.usage("坐标超出窗口范围")
        }
        let screen = CGPoint(x: bounds.minX + point.x, y: bounds.minY + point.y)
        let local = macOSMajor >= 27 ? point : screen
        let outside = CGPoint(x: -1, y: -1)
        // 旧系统使用屏幕坐标：上方/左侧显示器的窗口可能覆盖(-1,-1)。
        // 此时初始化按下会命中内容，必须在生成任何事件前拒绝。
        guard macOSMajor >= 27 || !bounds.contains(outside) else {
            throw MacCapError(.unavailable, "当前窗口位置不支持实验后台像素点击，这一步请你在 Mac 上操作")
        }
        return [Step(kind: .move, screen: screen, windowLocation: local, phase: 2, clickState: 0),
                Step(kind: .down, screen: outside, windowLocation: outside, phase: 1, clickState: 1),
                Step(kind: .up, screen: outside, windowLocation: outside, phase: 2, clickState: 1),
                Step(kind: .down, screen: screen, windowLocation: local, phase: 3, clickState: 1),
                Step(kind: .up, screen: screen, windowLocation: local, phase: 3, clickState: 1)]
    }
}
