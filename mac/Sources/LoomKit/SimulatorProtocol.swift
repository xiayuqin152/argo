import Foundation

public struct SimulatorDevice: Equatable, Sendable {
    public let udid: String
    public let name: String
    public let runtime: String
    public let version: String
    public let state: String
    public let available: Bool
    public let reason: String
    public var json: [String: Any] {
        ["udid": udid, "name": name, "runtime": runtime, "version": version,
         "state": state, "available": available, "reason": reason]
    }
}

public enum SimulatorProtocol {
    public static func uuid(_ value: String) -> Bool {
        value.range(of: "^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$", options: .regularExpression) != nil
    }
    public static func workspace(_ value: String) -> Bool {
        value.range(of: "^[A-Za-z0-9_-]{1,200}$", options: .regularExpression) != nil
    }
    public static func bundleID(_ value: String) -> Bool {
        value.range(of: "^[A-Za-z0-9][A-Za-z0-9.-]{0,254}$", options: .regularExpression) != nil
    }
    public static func inventory(_ data: Data) throws -> [SimulatorDevice] {
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let runtimes = object["runtimes"] as? [[String: Any]],
              let groups = object["devices"] as? [String: [[String: Any]]] else {
            throw MacCapError(.failed, "simctl 返回的设备清单格式无效")
        }
        var out: [SimulatorDevice] = []
        for runtime in runtimes {
            guard let id = runtime["identifier"] as? String,
                  id.hasPrefix("com.apple.CoreSimulator.SimRuntime.iOS-") else { continue }
            let version = runtime["version"] as? String ?? id.components(separatedBy: "iOS-").last!.replacingOccurrences(of: "-", with: ".")
            for d in groups[id] ?? [] {
                guard let udid = d["udid"] as? String, uuid(udid), let name = d["name"] as? String,
                      let state = d["state"] as? String else { throw MacCapError(.failed, "simctl 设备缺少名称、状态或 UDID") }
                let available = (runtime["isAvailable"] as? Bool) == true && (d["isAvailable"] as? Bool) == true
                let runtimeError = (runtime["availabilityError"] as? String) ?? ((runtime["error"] as? [String: Any])?["localizedDescription"] as? String) ?? ""
                let reason = (d["availabilityError"] as? String) ?? runtimeError
                out.append(SimulatorDevice(udid: udid.uppercased(), name: name, runtime: id, version: version,
                                           state: state, available: available, reason: reason))
            }
        }
        return out.sorted { ($0.version, $0.name, $0.udid) < ($1.version, $1.name, $1.udid) }
    }

    public static func frame(_ data: Data, session: String, udid: String) throws -> [String: Any] {
        guard data.count >= 24, data.count <= MacCapLimits.maxPNG,
              Array(data.prefix(8)) == [137,80,78,71,13,10,26,10],
              String(data: data[12..<16], encoding: .ascii) == "IHDR" else { throw MacCapError(.failed, "simctl 未返回有效 PNG 画面") }
        func u32(_ offset: Int) -> Int { data[offset..<offset+4].reduce(0) { ($0 << 8) | Int($1) } }
        let width = u32(16), height = u32(20)
        guard (1...16384).contains(width), (1...16384).contains(height) else { throw MacCapError(.failed, "模拟器画面尺寸无效") }
        return ["png": data.base64EncodedString(), "width": width, "height": height, "session": session, "udid": udid]
    }
}

public enum SimulatorInput: Equatable, Sendable {
    case tap(Double, Double)
    case swipe(Double, Double, Double, Double, Int)
    case text(String)
    case button(String)

    public init(_ args: [String: Any]) throws {
        var keys: Set<String> = ["workspace", "session", "kind"]
        func coord(_ key: String) throws -> Double {
            guard let n = MacCapJSON.double(args[key]), (0...1).contains(n) else { throw MacCapError.usage("\(key) 须为画面内 0–1 的坐标") }
            return n
        }
        switch args["kind"] as? String {
        case "tap": keys.formUnion(["x", "y"]); self = .tap(try coord("x"), try coord("y"))
        case "swipe":
            keys.formUnion(["x", "y", "x2", "y2", "duration"])
            guard let ms = MacCapJSON.int(args["duration"]), (50...2000).contains(ms) else { throw MacCapError.usage("滑动时长须为 50–2000 毫秒") }
            self = .swipe(try coord("x"), try coord("y"), try coord("x2"), try coord("y2"), ms)
        case "text":
            keys.insert("text")
            guard let text = args["text"] as? String, !text.isEmpty, text.utf8.count <= 4096 else { throw MacCapError.usage("文本须为 1–4096 字节") }
            _ = try SimulatorKeyboard.events(text) // reject before sending any character
            self = .text(text)
        case "button":
            keys.insert("button")
            guard let name = args["button"] as? String, ["home", "lock", "keyboard", "enter", "backspace"].contains(name) else { throw MacCapError.usage("不支持的模拟器按键") }
            self = .button(name)
        default: throw MacCapError.usage("不支持的模拟器输入")
        }
        guard Set(args.keys).isSubset(of: keys) else { throw MacCapError.usage("模拟器输入含有未知参数") }
    }
}

/// US HID mapping adapted from serve-sim text-to-keys.ts (Apache-2.0).
/// Validate the whole string first; unsupported text never partially types.
public enum SimulatorKeyboard {
    public struct Event: Equatable, Sendable {
        public let usage: UInt32
        public let down: Bool
        public init(_ usage: UInt32, _ down: Bool) { self.usage = usage; self.down = down }
    }
    public static func events(_ text: String) throws -> [Event] {
        var map: [Character: (UInt32, Bool)] = [:]
        for (i, ch) in "abcdefghijklmnopqrstuvwxyz".enumerated() { map[ch] = (UInt32(i + 4), false); map[Character(String(ch).uppercased())] = (UInt32(i + 4), true) }
        let plain = Array("1234567890-=[]\\;'`,./"), shifted = Array("!@#$%^&*()_+{}|:\"~<>?")
        let usages: [UInt32] = Array(0x1e...0x27) + [0x2d,0x2e,0x2f,0x30,0x31,0x33,0x34,0x35,0x36,0x37,0x38]
        for i in plain.indices { map[plain[i]] = (usages[i], false); map[shifted[i]] = (usages[i], true) }
        map[" "] = (0x2c, false); map["\n"] = (0x28, false); map["\t"] = (0x2b, false)
        var events: [Event] = []
        for ch in text.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n") {
            guard let (usage, shift) = map[ch] else { throw MacCapError.usage("直接输入支持英文、数字和常用符号；中文请使用模拟器的屏幕键盘。未发送文本。") }
            if shift { events.append(Event(0xe1, true)) }
            events += [Event(usage, true), Event(usage, false)]
            if shift { events.append(Event(0xe1, false)) }
        }
        return events
    }
}

public protocol SimulatorInputDriver: Sendable {
    func prepare(session: String, udid: String, developerDir: String) async throws
    func send(session: String, udid: String, input: SimulatorInput) async throws
    func release(session: String) async
}
