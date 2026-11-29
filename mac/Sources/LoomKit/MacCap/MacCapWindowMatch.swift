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
}
