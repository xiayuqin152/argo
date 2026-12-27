import Foundation

/// A previously paired machine may still use the original loomd command.
public enum RemoteHint {
    /// `argo <args>`, and the same command under the name an older remote has.
    public static func command(_ args: String) -> String {
        "argo \(args)（旧版远程用 loomd \(args)）"
    }
}
