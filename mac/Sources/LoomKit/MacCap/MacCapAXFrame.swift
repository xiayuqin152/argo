import Foundation

/// Formats the `@x,y wxh` part of an AX tree line, in window-relative points.
///
/// A third-party app may report non-finite AX geometry (CGRectNull's
/// infinities, NaN). `Int(_:)` on those values traps, which would take the
/// whole Argo process down, so every component is checked for finiteness
/// before conversion and finite values are clamped to a range far beyond any
/// screen. A frame with a non-finite component is skipped; the caller marks
/// the omission in the line.
public enum MacCapAXFrame {
    /// No real window coordinate comes near this; clamping here keeps
    /// `Int(_:)` from trapping on a finite but absurd value.
    public static let limit: CGFloat = 1_000_000_000

    /// `@10,20 300x40`, or nil when any component is not finite.
    public static func windowRelative(_ frame: CGRect, origin: CGPoint) -> String? {
        let values = [frame.minX - origin.x, frame.minY - origin.y, frame.width, frame.height]
        guard values.allSatisfy({ $0.isFinite }) else { return nil }
        func int(_ value: CGFloat) -> Int {
            Int(min(max(value.rounded(.towardZero), -limit), limit))
        }
        return "@\(int(values[0])),\(int(values[1])) \(int(values[2]))x\(int(values[3]))"
    }
}
