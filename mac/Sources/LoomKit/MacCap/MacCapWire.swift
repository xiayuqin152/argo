import Foundation

/// The public Mac control vocabulary shared by CLI, MCP and the native host.
/// Numeric targets are CG window ids; every other target is an app/bundle name.
public enum MacCapTarget: Equatable, Sendable {
    case window(Int)
    case app(String)

    public init(raw: String) throws {
        guard !raw.isEmpty, raw.utf8.count <= 256 else {
            throw MacCapError.usage("target 不能为空，且最多 256 字节")
        }
        if Self.isASCIIInteger(raw) {
            self = .window(try Self.windowID(raw))
        } else {
            self = .app(raw)
        }
    }

    /// The `win` field is always a window id, never an app name.
    public static func windowID(_ raw: String) throws -> Int {
        guard isASCIIInteger(raw), let id = Int(raw), id > 0, id <= Int(UInt32.max) else {
            throw MacCapError.usage("窗口 id 必须是非零纯数字：\(raw)")
        }
        return id
    }

    private static func isASCIIInteger(_ raw: String) -> Bool {
        !raw.isEmpty && raw.utf8.allSatisfy { $0 >= 48 && $0 <= 57 }
    }
}

public enum MacCapClickButton: String, Sendable {
    case left
    case right
    case middle
}

/// Parses the public control fields once, before the AppKit layer. These are
/// the same names sent by loomd's CLI/MCP schema (`target`, `depth`, `win`,
/// `keys`, `button`, `count`, `allowForeground`); the old native-only
/// `window`/`maxDepth`/`key`/`foreground` spellings are not fallbacks.
public enum MacCapWire {
    public static func target(_ r: MacCapRequest) throws -> MacCapTarget {
        try MacCapTarget(raw: r.requiredString("target"))
    }

    public static func depth(_ r: MacCapRequest, default value: Int = 40, max limit: Int = 50) throws -> Int {
        guard r.args["depth"] != nil else { return value }
        guard let depth = r.int("depth"), (1...limit).contains(depth) else {
            throw MacCapError.usage("depth 必须是 1...\(limit) 的整数")
        }
        return depth
    }

    public static func win(_ r: MacCapRequest) throws -> Int? {
        guard let value = r.args["win"] else { return nil }
        guard let raw = value as? String else { throw MacCapError.usage("win 必须是字符串窗口 id") }
        return try MacCapTarget.windowID(raw)
    }

    public static func coordinate(_ r: MacCapRequest) throws -> (x: Double, y: Double)? {
        guard r.args["x"] != nil || r.args["y"] != nil else { return nil }
        guard let x = r.double("x"), let y = r.double("y") else {
            throw MacCapError.usage("x、y 必须同时提供数字")
        }
        return (x, y)
    }

    public static func button(_ r: MacCapRequest) throws -> MacCapClickButton {
        guard let value = r.args["button"] else { return .left }
        guard let raw = value as? String, !raw.isEmpty else {
            throw MacCapError.usage("button 必须是字符串 left、right 或 middle")
        }
        guard let button = MacCapClickButton(rawValue: raw.lowercased()) else {
            throw MacCapError.usage("button 只能是 left、right 或 middle")
        }
        return button
    }

    public static func count(_ r: MacCapRequest) throws -> Int {
        guard r.args["count"] != nil else { return 1 }
        guard let count = r.int("count"), (1...3).contains(count) else {
            throw MacCapError.usage("count 只能是 1、2 或 3")
        }
        return count
    }

    public static func keys(_ r: MacCapRequest) throws -> String {
        try r.requiredString("keys")
    }
}
