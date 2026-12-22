import Foundation

public enum PtydUpgradeNotice {
    /// At most this many stranded terminals are named; the rest are counted.
    public static let shownStranded = 8

    public static func informativeText(stranded terminals: [String]) -> String {
        var list = terminals.prefix(shownStranded).map { "• " + $0 }.joined(separator: "\n")
        if terminals.count > shownStranded { list += "\n…另有 \(terminals.count - shownStranded) 个" }
        return "本地终端协议即将变更。以下终端会继续运行，升级后 Argo 将无法接回它们。\n"
            + list + "\n选择「暂不升级」可保留当前连接。"
    }
}
