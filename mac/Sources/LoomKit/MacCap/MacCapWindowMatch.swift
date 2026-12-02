import Foundation

/// Public AX/CG window info has no shared window number, so native matches by
/// frame and optional title. Only a unique match is usable; ambiguity must
/// fail instead of guessing the first candidate.
public enum MacCapWindowMatch {
    public static func unique<T>(_ candidates: [T], expectedTitle: String?,
                                 title: (T) -> String?) -> T? {
        if let expectedTitle {
            let exact = candidates.filter { title($0) == expectedTitle }
            return exact.count == 1 ? exact[0] : nil
        }
        return candidates.count == 1 ? candidates[0] : nil
    }

    public static func frameMatches(_ a: CGRect, _ b: CGRect, tolerance: CGFloat = 2) -> Bool {
        abs(a.minX - b.minX) <= tolerance && abs(a.minY - b.minY) <= tolerance
            && abs(a.width - b.width) <= tolerance && abs(a.height - b.height) <= tolerance
    }

    /// Verifies that a cached single-window CG lookup still represents the exact
    /// same `(pid, frame, title)` before bypassing a full `.optionAll` scan.
    public static func matchesHint(pid: Int32, frame: CGRect, title: String?,
                                   candidatePid: Int32, candidateBounds: CGRect, candidateTitle: String?) -> Bool {
        guard candidatePid == pid, frameMatches(frame, candidateBounds) else { return false }
        return title == candidateTitle
    }

    /// Single-window hint reuse is safe only when the caller asks for the exact
    /// same AX window (`sameElement`) and the app currently exposes a single AX
    /// window (`axWindowCount == 1`), preserving uniqueness when two windows
    /// share `(pid, frame, title)`.
    public static func canUseSingleWindowHint(
        sameElement: Bool,
        axWindowCount: Int,
        pid: Int32, frame: CGRect, title: String?,
        candidatePid: Int32, candidateBounds: CGRect, candidateTitle: String?
    ) -> Bool {
        guard sameElement, axWindowCount == 1 else { return false }
        return matchesHint(pid: pid, frame: frame, title: title,
                           candidatePid: candidatePid, candidateBounds: candidateBounds, candidateTitle: candidateTitle)
    }

    /// Only cache a single-window hint when both CoreGraphics and Accessibility
    /// report a single window for the pid.
    public static func canCacheSingleWindowHint(cgWindowCount: Int, axWindowCount: Int) -> Bool {
        cgWindowCount == 1 && axWindowCount == 1
    }
}

/// Pure decoder for multi-attribute AX results: filters out error sentinels
/// (`AXValueType.axError` / `kCFNull`) while preserving positional alignment.
public enum MacCapAXBatchValues {
    public static func decode<T>(count: Int, expectedCount: Int,
                                 valueAt: (Int) -> T?,
                                 isSentinel: (T) -> Bool) -> [T?]? {
        guard count == expectedCount else { return nil }
        var out: [T?] = []
        out.reserveCapacity(count)
        for i in 0..<count {
            guard let v = valueAt(i), !isSentinel(v) else {
                out.append(nil)
                continue
            }
            out.append(v)
        }
        return out
    }
}
