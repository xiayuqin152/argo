import Foundation
#if canImport(FoundationXML)
import FoundationXML
#endif

/// A bounded plist smart-socket guard. After Connect, bytes belong to the
/// selected device protocol; before it every request, including later requests
/// on a persistent connection, must pass this guard.
public final class MacCapUSBMuxGuard {
    public struct Frame: Sendable {
        public let data: Data
        public let pairRecordID: String?
    }
    private var buffer = Data()
    private var connected = false
    private var listening = false
    private var awaitingConnect = false
    private var replies = Data()
    private var pending: [(UInt32, String)] = []
    public static let maxMessage = 1 << 20
    public init() {}

    public func ingest(_ data: Data) throws -> [Frame] {
        if connected { return [Frame(data: data, pairRecordID: nil)] }
        guard !listening, !awaitingConnect else { throw MacCapError(.denied, "usbmux Connect/Listen 后不接受额外控制请求") }
        buffer.append(data)
        var result: [Frame] = []
        func u32(_ at: Int) -> UInt32 {
            (0..<4).reduce(UInt32(0)) { $0 | UInt32(buffer[buffer.startIndex + at + $1]) << ($1 * 8) }
        }
        while buffer.count >= 16 {
            let length = Int(u32(0))
            guard (16...Self.maxMessage).contains(length), u32(4) == 1, u32(8) == 8 else {
                throw MacCapError(.denied, "仅允许有界的 usbmux plist v1 请求")
            }
            guard buffer.count >= length else { break }
            let frame = Data(buffer.prefix(length))
            let payload = Data(frame.dropFirst(16))
            let keys = USBMuxKeys()
            let parser = XMLParser(data: payload)
            parser.delegate = keys
            guard parser.parse(), !keys.invalid,
                  let dict = try PropertyListSerialization.propertyList(from: payload, format: nil) as? [String: Any],
                  let op = dict["MessageType"] as? String,
                  ["ListDevices", "Listen", "Connect", "ReadBUID", "ReadPairRecord"].contains(op) else {
                throw MacCapError(.denied, "usbmux 请求格式或操作未允许")
            }
            var pair: String?
            if op == "ReadPairRecord" {
                guard let id = dict["PairRecordID"] as? String, !id.isEmpty, id.utf8.count <= 256 else {
                    throw MacCapError(.denied, "配对记录 ID 无效")
                }
                pair = id
            }
            guard pending.count < 64 else { throw MacCapError(.denied, "usbmux 未完成请求过多") }
            pending.append((u32(12), op))
            result.append(Frame(data: frame, pairRecordID: pair))
            buffer.removeFirst(length)
            if op == "Connect" || op == "Listen" {
                guard buffer.isEmpty else { throw MacCapError(.denied, "usbmux Connect/Listen 握手前不允许流水线数据") }
                awaitingConnect = true
                break
            }
        }
        guard buffer.count <= Self.maxMessage else { throw MacCapError(.tooLarge, "usbmux 请求超过 1 MiB") }
        return result
    }
    /// A Connect request alone never opens an unfiltered path. The system
    /// daemon must acknowledge success with the matching tag first.
    public func receive(_ data: Data) throws -> Data {
        if connected || listening { return data }
        replies.append(data)
        var output = Data()
        while replies.count >= 16 {
            func u32(_ at: Int) -> UInt32 { (0..<4).reduce(UInt32(0)) { $0 | UInt32(replies[replies.startIndex + at + $1]) << ($1 * 8) } }
            let size = Int(u32(0))
            guard (16...Self.maxMessage).contains(size), u32(4) == 1, u32(8) == 8, let request = pending.first else { throw MacCapError(.denied, "usbmux 回复格式无效") }
            guard replies.count >= size else { break }
            guard u32(12) == request.0 else { throw MacCapError(.denied, "usbmux 回复标签不匹配") }
            let frame = Data(replies.prefix(size))
            replies.removeFirst(size)
            pending.removeFirst()
            if request.1 == "Connect" || request.1 == "Listen" {
                let payload = Data(frame.dropFirst(16))
                let keys = USBMuxKeys(), parser = XMLParser(data: payload)
                parser.delegate = keys
                guard parser.parse(), !keys.invalid,
                      let dict = try PropertyListSerialization.propertyList(from: payload, format: nil) as? [String: Any],
                      dict["MessageType"] as? String == "Result", let number = MacCapJSON.int(dict["Number"]), number == 0 else {
                    throw MacCapError(.denied, "usbmux Connect/Listen 失败，连接已结束")
                }
                connected = request.1 == "Connect"
                listening = request.1 == "Listen"
                awaitingConnect = false
                output.append(frame)
                output.append(replies)
                replies = Data()
                return output
            }
            output.append(frame)
        }
        guard replies.count <= Self.maxMessage else { throw MacCapError(.tooLarge, "usbmux 回复超过 1 MiB") }
        return output
    }

}

private final class USBMuxKeys: NSObject, XMLParserDelegate {
    var invalid = false
    private var depth = 0
    private var key: String?
    private var seen: Set<String> = []
    func parser(_ parser: XMLParser, didStartElement elementName: String, namespaceURI: String?, qualifiedName qName: String?, attributes attributeDict: [String: String] = [:]) {
        depth += 1
        if elementName == "key", depth == 3 { key = "" }
    }
    func parser(_ parser: XMLParser, foundCharacters string: String) { if key != nil { key! += string } }
    func parser(_ parser: XMLParser, didEndElement elementName: String, namespaceURI: String?, qualifiedName qName: String?) {
        if elementName == "key", depth == 3, let value = key {
            if !seen.insert(value).inserted { invalid = true }
            key = nil
        }
        depth -= 1
    }
    func parser(_ parser: XMLParser, resolveExternalEntityName name: String, systemID: String?) -> Data? { invalid = true; return nil }
}
