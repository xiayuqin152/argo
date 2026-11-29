import Foundation

// Pure pieces of the Mac executor that do not need AppKit, so their tests
// also run on Linux.

/// A key combination like `Enter`, `Control+A`, `Cmd+Shift+T`.
public struct MacCapKeyCombo: Equatable, Sendable {
    /// macOS virtual key code (ANSI layout, Carbon kVK_*).
    public let keyCode: UInt16
    /// CGEventFlags raw value.
    public let flags: UInt64

    public static let shift: UInt64 = 0x0002_0000
    public static let control: UInt64 = 0x0004_0000
    public static let option: UInt64 = 0x0008_0000
    public static let command: UInt64 = 0x0010_0000

    private static let modifiers: [String: UInt64] = [
        "shift": shift, "control": control, "ctrl": control, "option": option, "alt": option, "opt": option,
        "command": command, "cmd": command, "meta": command, "super": command,
    ]

    private static let keys: [String: UInt16] = {
        var map: [String: UInt16] = [
            "a": 0x00, "s": 0x01, "d": 0x02, "f": 0x03, "h": 0x04, "g": 0x05, "z": 0x06, "x": 0x07, "c": 0x08,
            "v": 0x09, "b": 0x0B, "q": 0x0C, "w": 0x0D, "e": 0x0E, "r": 0x0F, "y": 0x10, "t": 0x11,
            "1": 0x12, "2": 0x13, "3": 0x14, "4": 0x15, "6": 0x16, "5": 0x17, "=": 0x18, "9": 0x19, "7": 0x1A,
            "-": 0x1B, "8": 0x1C, "0": 0x1D, "]": 0x1E, "o": 0x1F, "u": 0x20, "[": 0x21, "i": 0x22, "p": 0x23,
            "l": 0x25, "j": 0x26, "'": 0x27, "k": 0x28, ";": 0x29, "\\": 0x2A, ",": 0x2B, "/": 0x2C,
            "n": 0x2D, "m": 0x2E, ".": 0x2F, "`": 0x32,
            "enter": 0x24, "return": 0x24, "tab": 0x30, "space": 0x31, "backspace": 0x33, "delete": 0x75,
            "escape": 0x35, "esc": 0x35, "home": 0x73, "end": 0x77, "pageup": 0x74, "pagedown": 0x79,
            "arrowleft": 0x7B, "left": 0x7B, "arrowright": 0x7C, "right": 0x7C,
            "arrowdown": 0x7D, "down": 0x7D, "arrowup": 0x7E, "up": 0x7E,
        ]
        let fkeys: [UInt16] = [0x7A, 0x78, 0x63, 0x76, 0x60, 0x61, 0x62, 0x64, 0x65, 0x6D, 0x67, 0x6F]
        for (i, code) in fkeys.enumerated() { map["f\(i + 1)"] = code }
        return map
    }()

    public static func parse(_ text: String) throws -> MacCapKeyCombo {
        let parts = text.split(separator: "+", omittingEmptySubsequences: false).map { $0.trimmingCharacters(in: .whitespaces).lowercased() }
        // "Control++" means Control and the plus key, which has no ANSI code of its own.
        guard !parts.isEmpty, !parts.contains(""), parts.count <= 5 else { throw MacCapError.usage("按键格式不对：\(text)（例：Enter、Control+A、Cmd+Shift+T）") }
        var flags: UInt64 = 0
        for mod in parts.dropLast() {
            guard let bit = modifiers[mod] else { throw MacCapError.usage("不认识的修饰键：\(mod)") }
            flags |= bit
        }
        guard let code = keys[parts[parts.count - 1]] else { throw MacCapError.usage("不认识的按键：\(parts[parts.count - 1])") }
        return MacCapKeyCombo(keyCode: code, flags: flags)
    }
}

/// What `loomd mac open` is asked to open. Only http(s) URLs: other schemes
/// (file:, x-apple.systempreferences:, custom app schemes) can trigger actions.
/// Paths that would run code when opened (scripts, apps, installers,
/// executables) are refused; apps are opened by name or bundle id.
public enum MacCapOpenTarget: Equatable, Sendable {
    case url(URL)
    case app(String)
    case path(String)

    public static let runnableExtensions: Set<String> = [
        "app", "command", "tool", "sh", "bash", "zsh", "csh", "ksh", "fish", "py", "pl", "rb", "php", "js",
        "scpt", "scptd", "applescript", "workflow", "action", "terminal", "pkg", "mpkg", "jar", "dmg",
        "webloc", "inetloc", "fileloc", "prefpane", "kext", "plugin", "osax", "mobileconfig", "dylib",
    ]

    public static func classify(_ target: String, kind: String?) throws -> MacCapOpenTarget {
        guard !target.isEmpty, target.utf8.count <= 4096, !target.contains("\0") else { throw MacCapError.usage("open 需要 url、App 名或路径") }
        switch kind ?? guess(target) {
        case "url":
            guard let url = URL(string: target), let scheme = url.scheme?.lowercased(), ["http", "https"].contains(scheme),
                  url.host?.isEmpty == false else {
                throw MacCapError.usage("只能打开 http/https 网址：\(target)")
            }
            return .url(url)
        case "app":
            guard !target.contains("/"), target.count <= 200 else { throw MacCapError.usage("App 用名字或 bundle id 指定：\(target)") }
            return .app(target)
        case "path":
            return .path(target)
        default:
            throw MacCapError.usage("kind 只能是 url、app 或 path")
        }
    }

    static func guess(_ target: String) -> String {
        if target.hasPrefix("/") || target.hasPrefix("~") { return "path" }
        if target.contains("://") { return "url" }
        return "app"
    }

    /// Whether opening this resolved path would run something. `mode` is the
    /// file's st_mode; folders other than bundles are fine (Finder shows them).
    public static func runsCode(path: String, mode: UInt32, isDirectory: Bool) -> Bool {
        let ext = (path as NSString).pathExtension.lowercased()
        if runnableExtensions.contains(ext) { return true }
        if isDirectory { return false }
        return mode & 0o111 != 0
    }
}

/// adb version handshakes for `loomd phone doctor`.
public enum MacCapAdb {
    /// `adb version` prints "Android Debug Bridge version 1.0.41"; the last
    /// number is the protocol version the server answers to host:version.
    public static func parseVersion(_ output: String) -> (version: String, proto: Int)? {
        for line in output.split(whereSeparator: \.isNewline) where line.hasPrefix("Android Debug Bridge version ") {
            let version = line.dropFirst("Android Debug Bridge version ".count).trimmingCharacters(in: .whitespaces)
            guard let last = version.split(separator: ".").last, let proto = Int(last) else { return nil }
            return (version, proto)
        }
        return nil
    }

    /// The smart-socket request: 4 hex digits of length, then the service.
    public static func request(_ service: String) -> Data {
        Data((String(format: "%04x", service.utf8.count) + service).utf8)
    }

    /// The server's reply to host:version: "OKAY" + "0004" + 4 hex digits.
    public static func parseHostVersion(_ data: Data) -> Int? {
        guard data.count >= 12, let text = String(data: data.prefix(12), encoding: .ascii), text.hasPrefix("OKAY") else { return nil }
        let len = text.dropFirst(4).prefix(4)
        guard Int(len, radix: 16) == 4 else { return nil }
        return Int(text.dropFirst(8).prefix(4), radix: 16)
    }
}

/// "Wait until I'm idle": run once neither keyboard nor mouse was used for
/// `need` seconds. `idle` reads seconds since the last user input; `sleep`
/// waits; `cancelled` ends the wait (switch off, request abandoned).
/// 「演示中」 (FT124-02): while the user shares the screen, an Agent's request
/// to work in the foreground gets no card and no 「等我空闲」 takeover; it is
/// refused at once (the `denied` path), and one already waiting is cancelled.
public enum MacCapPresentation {
    public static let refusal = MacCapError(.denied, "用户正在演示，稍后再试：演示期间不弹前台操作卡片，也不会等空闲后接管屏幕")
}

public enum MacCapIdle {
    /// 「等我空闲」: seconds without keyboard or mouse input before an L3 job
    /// may take the foreground (D67, so it does not jump in on a reader).
    public static let threshold: Double = 30
    /// Then a countdown the user can cancel before the job starts (D67).
    public static let countdown: Double = 3

    /// Counts `seconds` down. False when the user touched the keyboard or
    /// mouse meanwhile (the idle time dropped) or it was cancelled.
    @MainActor
    public static func countDown(seconds: Double, idle: () -> Double,
                                 sleep: (Double) async -> Void, cancelled: () -> Bool) async -> Bool {
        var counted = 0.0
        var last = idle()
        while counted < seconds {
            if cancelled() { return false }
            let step = min(0.1, seconds - counted)
            await sleep(step)
            counted += step
            // Without input the idle time only grows; any input resets it.
            let now = idle()
            if now + 0.01 < last { return false }
            last = now
        }
        return !cancelled()
    }

    /// `@MainActor`: the closures read MacCap's main-actor state (`MacCapInput`,
    /// `cancelled`); a non-isolated async function would run them on the global
    /// executor after SE-0338 (the same F-N1 shape).
    @MainActor
    public static func waitUntilIdle(need: Double, timeout: Double, idle: () -> Double,
                                     sleep: (Double) async -> Void, cancelled: () -> Bool) async -> Bool {
        var waited = 0.0
        while !cancelled() {
            let now = idle()
            if now >= need { return true }
            guard waited < timeout else { return false }
            // Sleep just long enough for the idle time to reach `need`, but
            // look again at least every 2 s so cancellation is quick.
            let step = min(max(need - now, 0.25), 2, max(timeout - waited, 0.25))
            await sleep(step)
            waited += step
        }
        return false
    }
}

/// The reply for an op that cannot be done without the foreground when the
/// agent did not pass `allowForeground`.
public enum MacCapEscalate {
    public static func refusal(reason: String, seconds: Int) -> MacCapError {
        MacCapError(.escalation, "这一步需要在前台操作（\(reason)）。确有必要时加 --allow-foreground 重试，Argo 会请用户确认。",
                    escalation: MacCapEscalation(reason: reason, seconds: seconds))
    }
}

/// The device operations loomd runs itself (phone tools act through the adb
/// channel's bytes, not through a Mac request): loomd sends
/// `{"type":"activity","id","op","done"?}` so the menu bar shows 「正在操作」
/// for them too. Counted by id, so a repeated start or end changes nothing,
/// and everything still open ends with the connection.
public struct MacCapRemoteActivity: Sendable {
    private var open: Set<Int> = []

    public init() {}

    public var count: Int { open.count }

    /// Applies one frame; returns +1 (started), -1 (ended) or 0.
    public mutating func apply(_ object: [String: Any]) -> Int {
        guard (object["type"] as? String) == "activity", let id = MacCapJSON.int(object["id"]) else { return 0 }
        if (object["done"] as? Bool) == true { return open.remove(id) == nil ? 0 : -1 }
        return open.insert(id).inserted ? 1 : 0
    }

    /// The connection ended: the ids that were still open, in stable order.
    public mutating func reset() -> [Int] {
        defer { open = [] }
        return open.sorted()
    }
}
