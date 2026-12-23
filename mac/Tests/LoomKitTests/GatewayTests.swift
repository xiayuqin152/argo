import Foundation
import XCTest
@testable import LoomKit

enum Fixtures {
    static let print = Data((0..<32).map { UInt8($0) })
    static let secret = Data((0..<16).map { UInt8(200 + $0) })
    static var printText: String { Base64URL.encode(print) }
    static var secretText: String { Base64URL.encode(secret) }
    static func code(host: String = "192.0.2.3", port: String = "6779", print: String? = nil, secret: String? = nil) -> String {
        "argo1:\(host):\(port):\(print ?? printText):\(secret ?? secretText)"
    }
}

final class PairingCodeTests: XCTestCase {
    func testParsesCode() throws {
        let code = try PairingCode(parsing: Fixtures.code())
        XCTAssertEqual(code.host, "192.0.2.3")
        XCTAssertEqual(code.port, 6779)
        XCTAssertEqual(code.fingerprint, Fixtures.print)
        XCTAssertEqual(code.secret, Fixtures.secretText)
    }

    /// A remote that still runs Argo 1.0.9 prints loom1: codes; the Mac has to
    /// pair with it before it can push the upgrade.
    func testParsesTheCodeOfAnOlderRemote() throws {
        let old = Fixtures.code().replacingOccurrences(of: "argo1:", with: "loom1:")
        XCTAssertTrue(old.hasPrefix("loom1:"))
        let code = try PairingCode(parsing: "配对码： \(old)")
        XCTAssertEqual(code.host, "192.0.2.3")
        XCTAssertEqual(code.port, 6779)
        XCTAssertEqual(code.fingerprint, Fixtures.print)
        XCTAssertEqual(code.secret, Fixtures.secretText)
        XCTAssertTrue(PairingCode.appearsIn(old))
        XCTAssertTrue(PairingCode.appearsIn("$ argo pair\n\(Fixtures.code())"))
        XCTAssertFalse(PairingCode.appearsIn("loom2:192.0.2.3:6779:x:y"))
        XCTAssertFalse(PairingCode.appearsIn("nothing to see"))
    }

    func testTheErrorNamesTheCodeOfBothVersionsAndBothCommands() {
        XCTAssertThrowsError(try PairingCode(parsing: "")) { error in
            let message = "\(error)"
            XCTAssertTrue(message.contains("argo1:") && message.contains("loom1:"), message)
            XCTAssertTrue(message.contains("argo pair") && message.contains("loomd pair"), message)
        }
    }

    func testFindsCodeInCopiedTerminalText() throws {
        let code = try PairingCode(parsing: "  配对码（10 分钟内有效）：\n\(Fixtures.code(host: "devbox.example.com"))\n$ ")
        XCTAssertEqual(code.host, "devbox.example.com")
    }

    func testIPv6Hosts() throws {
        XCTAssertEqual(try PairingCode(parsing: Fixtures.code(host: "[fd00::1]")).host, "fd00::1")
        XCTAssertEqual(try PairingCode(parsing: Fixtures.code(host: "fd00::1")).host, "fd00::1")
    }

    func testRejectsBadCodes() {
        let bad = [
            "",
            "loom2:192.0.2.3:6779:\(Fixtures.printText):\(Fixtures.secretText)",
            "argo1:192.0.2.3:6779:\(Fixtures.printText)",
            Fixtures.code(port: "0"),
            Fixtures.code(port: "70000"),
            Fixtures.code(port: "+80"),
            Fixtures.code(port: ""),
            Fixtures.code(host: ""),
            Fixtures.code(host: "-oProxyCommand=x"),
            Fixtures.code(host: "-devbox"),
            Fixtures.code(host: "a;b"),
            Fixtures.code(host: "a/b"),
            Fixtures.code(print: Base64URL.encode(Data(repeating: 1, count: 31))),
            Fixtures.code(print: Base64URL.encode(Data(repeating: 1, count: 33))),
            Fixtures.code(print: "not+base64/url"),
            Fixtures.code(secret: Base64URL.encode(Data(repeating: 1, count: 8))),
            Fixtures.code(secret: ""),
        ]
        for text in bad {
            XCTAssertThrowsError(try PairingCode(parsing: text), text)
        }
    }

    func testBase64URL() {
        let data = Data([0xfb, 0xff, 0xfe, 0x00, 0x10])
        let text = Base64URL.encode(data)
        XCTAssertFalse(text.contains("+") || text.contains("/") || text.contains("="))
        XCTAssertEqual(Base64URL.decode(text), data)
        XCTAssertEqual(Base64URL.decode(text + "="), Base64URL.decode(text))
        XCTAssertNil(Base64URL.decode("+/8="))
        XCTAssertNil(Base64URL.decode(""))
        XCTAssertNil(Base64URL.decode("a"))
    }
}

final class FingerprintTests: XCTestCase {
    func testOnlyTheExactDigestMatches() {
        XCTAssertTrue(Fingerprint.matches(digest: Fixtures.print, expected: Fixtures.print))
        for i in [0, 15, 31] {
            var other = Fixtures.print
            other[i] ^= 0x01
            XCTAssertFalse(Fingerprint.matches(digest: other, expected: Fixtures.print), "byte \(i)")
        }
        XCTAssertFalse(Fingerprint.matches(digest: Fixtures.print.prefix(16), expected: Fixtures.print.prefix(16)))
        XCTAssertFalse(Fingerprint.matches(digest: Data(), expected: Data()))
        XCTAssertFalse(Fingerprint.matches(digest: Fixtures.print + Data([0]), expected: Fixtures.print + Data([0])))
    }

    func testShort() {
        XCTAssertEqual(Fingerprint.short(Fixtures.print), "00:01:02:03:04:05:06:07")
    }
}

final class GatewayProtocolTests: XCTestCase {
    let credential = GatewayCredential(device: "dev_1", token: String(repeating: "a", count: 43))

    func object(_ line: Data) throws -> [String: Any] {
        XCTAssertEqual(line.last, 0x0A)
        XCTAssertEqual(line.filter { $0 == 0x0A }.count, 1, "exactly one newline, at the end")
        return try XCTUnwrap(JSONSerialization.jsonObject(with: line.dropLast()) as? [String: Any])
    }

    func testHeaderCarriesCredentialAndOpFields() throws {
        var h = GatewayHeader(op: .connect, credential: credential)
        h.host = "example.com"
        h.port = 443
        let o = try object(try h.line())
        XCTAssertEqual(o["v"] as? Int, 1)
        XCTAssertEqual(o["op"] as? String, "connect")
        XCTAssertEqual(o["device"] as? String, "dev_1")
        XCTAssertEqual(o["token"] as? String, credential.token)
        XCTAssertEqual(o["host"] as? String, "example.com")
        XCTAssertEqual(o["port"] as? Int, 443)
        XCTAssertNil(o["secret"])
    }

    func testHeaderLineMatchesJSONEncoderForAllFields() throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        for flag in [false, true] {
            var h = GatewayHeader(op: .http, credential: credential)
            h.v = 2
            h.secret = "sec/ret\"with\\slash"
            h.name = "Mac\t中文🚀\nLine\rEnd"
            h.host = "a/b/c.example.com"
            h.port = 8443
            h.stream = "s-1/2"
            h.warm = flag
            var expected = try encoder.encode(h)
            expected.append(0x0A)
            XCTAssertEqual(try h.line(), expected, "flag=\(flag)")
        }

        // Verify RFC 8259 escaping for all remaining control characters (< 0x20).
        var ctrl = GatewayHeader(op: .pair, credential: credential)
        let rawControls = "\u{0000}\u{0008}\u{000B}\u{000C}\u{001F}/ok"
        ctrl.name = rawControls
        let encoded = try ctrl.line()
        let text = String(decoding: encoded.dropLast(), as: UTF8.self)
        XCTAssertTrue(text.contains("\\u0000\\b\\u000b\\f\\u001f/ok"), text)
        XCTAssertFalse(encoded.dropLast().contains { $0 < 0x20 })
        let decoded = try object(encoded)
        XCTAssertEqual(decoded["name"] as? String, rawControls)
    }

    func testWarmHTTPHeaderAsksForAnIdleStreamAndOtherHeadersDoNot() throws {
        let warm = try object(try GatewayHeader.warmHTTP(credential: credential).line())
        XCTAssertEqual(warm["op"] as? String, "http")
        XCTAssertEqual(warm["warm"] as? Bool, true)
        XCTAssertEqual(warm["device"] as? String, "dev_1")
        let plain = try object(try GatewayHeader(op: .http, credential: credential).line())
        XCTAssertNil(plain["warm"], "an ordinary stream never says warm: it must keep dialing argo at once")
    }

    func testHelloAnnouncesWarmStreamsOnlyWhenTheGatewayListsThem() {
        XCTAssertTrue(GatewayHello(version: nil, commit: nil, ptyd: nil, arch: nil, capabilities: ["transfer", "http-warm"]).has("http-warm"))
        XCTAssertFalse(GatewayHello(version: nil, commit: nil, ptyd: nil, arch: nil, capabilities: ["transfer"]).has("http-warm"))
        XCTAssertFalse(GatewayHello(version: nil, commit: nil, ptyd: nil, arch: nil).has("http-warm"))
    }

    func testPairHeaderHasNoCredentialAndCannotBreakTheLine() throws {
        let o = try object(try GatewayHeader.pair(secret: "s3cr3t", name: "Mac\n{\"op\":\"http\"}\r\n" + String(repeating: "x", count: 100)).line())
        XCTAssertEqual(o["op"] as? String, "pair")
        XCTAssertEqual(o["secret"] as? String, "s3cr3t")
        XCTAssertNil(o["token"])
        XCTAssertNil(o["device"])
        XCTAssertEqual((o["name"] as? String)?.count, 64)
    }

    func testOversizedHeaderIsRefused() {
        var h = GatewayHeader(op: .connect, credential: credential)
        h.host = String(repeating: "a", count: GatewayHeader.maxLine)
        XCTAssertThrowsError(try h.line())
    }

    func testReplies() throws {
        let ok = try GatewayReply.parse(Data(#"{"ok":true,"token":"abc"}"#.utf8))
        XCTAssertNil(ok.failure)
        XCTAssertEqual(ok.token, "abc")
        let codes: [String: GatewayError] = [
            "auth": .unauthorized("x"), "pair": .pairingRejected("x"), "banned": .banned("x"),
            "refused": .refused("x"), "unreachable": .unreachable("x"), "other": .rejected("x"),
        ]
        for (code, want) in codes {
            let r = try GatewayReply.parse(Data(#"{"ok":false,"error":"x","code":"\#(code)"}"#.utf8))
            XCTAssertEqual(r.failure, want, code)
        }
        XCTAssertThrowsError(try GatewayReply.parse(Data("HTTP/1.1 400 Bad Request".utf8)))
    }

    func testOnlyCertificateAndCredentialFailuresStopReconnecting() {
        XCTAssertTrue(GatewayError.fingerprintChanged.isFatal)
        XCTAssertTrue(GatewayError.unauthorized("").isFatal)
        for e: GatewayError in [.network("x"), .timeout("x"), .banned("x"), .rejected("x"), .protocolError("x"), .pairingRejected("x")] {
            XCTAssertFalse(e.isFatal, "\(e)")
        }
        XCTAssertTrue(GatewayError.fingerprintChanged.localizedDescription.contains("重新配对"))
    }

    func testCredentialFormats() {
        XCTAssertTrue(GatewayCredential.validDevice("d-1_A"))
        XCTAssertTrue(GatewayCredential.validDevice("a"))
        XCTAssertTrue(GatewayCredential.validDevice(String(repeating: "a", count: 64)))
        XCTAssertFalse(GatewayCredential.validDevice(""))
        XCTAssertFalse(GatewayCredential.validDevice("a b"))
        XCTAssertFalse(GatewayCredential.validDevice(String(repeating: "a", count: 65)))
        XCTAssertFalse(GatewayCredential.validDevice("e\u{0301}"))
        XCTAssertFalse(GatewayCredential.validDevice("中文"))
        XCTAssertFalse(GatewayCredential.validDevice("a\0b"))
        XCTAssertFalse(GatewayCredential.validDevice("a\r"))
        XCTAssertTrue(GatewayCredential.validToken(Base64URL.encode(Data(repeating: 9, count: 32))))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 31)))
        XCTAssertTrue(GatewayCredential.validToken(String(repeating: "a", count: 32)))
        XCTAssertTrue(GatewayCredential.validToken(String(repeating: "a", count: 128)))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 129)))
        XCTAssertFalse(GatewayCredential.validToken("short"))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 40) + "\n"))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 40) + "\"}"))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 32) + "\u{0301}"))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 31) + "\0"))
        XCTAssertFalse(GatewayCredential.validToken(String(repeating: "a", count: 31) + "\r"))
    }

    /// NSRegularExpression's `$` also matches before a final newline.
    func testValidatorsRejectATrailingNewline() {
        XCTAssertFalse(GatewayCredential.validDevice("d1\n"))
        XCTAssertFalse(PairingCode.validHost("devbox\n"))
        XCTAssertFalse(PairingCode.validHost("fd00::1\n"))
        XCTAssertFalse(ControlMessage.validName("adb\n", max: 64))
        XCTAssertFalse(ControlMessage.validName("adb\r", max: 64))
        XCTAssertFalse(ControlMessage.validName("adb\0", max: 64))
        XCTAssertFalse(ControlMessage.validName("a", max: 0))
        XCTAssertFalse(ControlMessage.validName("", max: 1))
        XCTAssertFalse(ControlMessage.validName("e\u{0301}", max: 64))
        XCTAssertFalse(ControlMessage.validName("中文", max: 64))
        XCTAssertTrue(ControlMessage.validName("a.b_c-1", max: 7))
        XCTAssertFalse(ControlMessage.validName("a.b_c-1", max: 6))
        XCTAssertFalse(isHex64(String(repeating: "a", count: 64) + "\n"))
        XCTAssertNil(Base64URL.decode("AAAA\n"))
    }

    func testControlMessages() {
        let hello = ControlMessage.parse(Data(#"{"type":"hello","version":"0.3.0","commit":"abc","ptyd":2,"arch":"amd64","capabilities":["mac"]}"#.utf8))
        XCTAssertEqual(hello, .hello(GatewayHello(version: "0.3.0", commit: "abc", ptyd: 2, arch: "amd64", capabilities: ["mac"])))
        XCTAssertEqual(ControlMessage.parse(Data(#"{"type":"hello","version":"0.3.0","commit":"abc","build":1264}"#.utf8)),
                       .hello(GatewayHello(version: "0.3.0", commit: "abc", ptyd: nil, arch: nil, build: 1264)))
        // An old loomd has no build: absent stays nil (0 in every comparison).
        if case .hello(let old)? = ControlMessage.parse(Data(#"{"type":"hello","version":"0.3.0"}"#.utf8)) {
            XCTAssertNil(old.build)
        } else {
            XCTFail("old hello did not parse")
        }
        // A negative build is clamped rather than trusted.
        if case .hello(let negative)? = ControlMessage.parse(Data(#"{"type":"hello","build":-4}"#.utf8)) {
            XCTAssertEqual(negative.build, 0)
        } else {
            XCTFail("negative build hello did not parse")
        }
        XCTAssertEqual(ControlMessage.parse(Data(#"{"type":"ping","t":7}"#.utf8)), .ping(7))
        XCTAssertEqual(ControlMessage.parse(Data(#"{"type":"pong","t":8}"#.utf8)), .pong(8))
        XCTAssertEqual(ControlMessage.parse(Data(#"{"type":"open","stream":"s-1","channel":"adb"}"#.utf8)), .open(stream: "s-1", channel: "adb"))
        XCTAssertEqual(ControlMessage.parse(Data(#"{"type":"future"}"#.utf8)), .other("future"))
        XCTAssertNil(ControlMessage.parse(Data(#"{"type":"open","stream":"../x y","channel":"adb"}"#.utf8)))
        XCTAssertNil(ControlMessage.parse(Data(#"{"type":"open","stream":"s","channel":""}"#.utf8)))
        XCTAssertNil(ControlMessage.parse(Data(#"{"type":"ping"}"#.utf8)))
        XCTAssertNil(ControlMessage.parse(Data("not json".utf8)))
    }

    func testClientControlLines() throws {
        XCTAssertEqual(try object(ControlMessage.ping(id: 3))["type"] as? String, "ping")
        XCTAssertEqual(try object(ControlMessage.pong(id: 3))["t"] as? Int, 3)
        for id: Int64 in [0, 1, 42, -1, Int64.min, Int64.max] {
            XCTAssertEqual(ControlMessage.ping(id: id), Data("{\"t\":\(id),\"type\":\"ping\"}\n".utf8))
            XCTAssertEqual(ControlMessage.pong(id: id), Data("{\"t\":\(id),\"type\":\"pong\"}\n".utf8))
        }
        let refuse = try object(ControlMessage.refuse(stream: "s", reason: "a\nb"))
        XCTAssertEqual(refuse["type"] as? String, "open-failed")
        XCTAssertEqual(refuse["error"] as? String, "a\nb")
        let hello = try object(ControlMessage.clientHello(version: "1.2.3"))
        XCTAssertEqual(hello["type"] as? String, "hello")
        XCTAssertEqual(hello["version"] as? String, "1.2.3")
    }

    func testLineBuffer() {
        var b = LineBuffer(max: 10)
        b.append(Data("{\"a\"".utf8))
        XCTAssertEqual(b.next(), .needMore)
        b.append(Data(":1}\nRAW".utf8))
        XCTAssertEqual(b.next(), .line(Data("{\"a\":1}".utf8)))
        XCTAssertEqual(b.next(), .needMore)
        let restAfterRead = b.takeRest()
        XCTAssertEqual(restAfterRead.startIndex, 0)
        XCTAssertEqual(restAfterRead, Data("RAW".utf8))
        XCTAssertEqual(b.takeRest(), Data())

        // takeRest() when readOffset == 0 returns 0-based Data and resets buffer.
        var zeroOffset = LineBuffer(max: 10)
        zeroOffset.append(Data("TAIL".utf8))
        let restZero = zeroOffset.takeRest()
        XCTAssertEqual(restZero.startIndex, 0)
        XCTAssertEqual(restZero, Data("TAIL".utf8))
        XCTAssertEqual(zeroOffset.takeRest(), Data())

        // Multi-chunk single-line assembly verifying scannedOffset resumes across chunks.
        var chunked = LineBuffer(max: 32)
        for part in ["abc", "def", "ghi", "\n"] {
            chunked.append(Data(part.utf8))
            if part != "\n" {
                XCTAssertEqual(chunked.next(), .needMore)
            }
        }
        XCTAssertEqual(chunked.next(), .line(Data("abcdefghi".utf8)))
        XCTAssertEqual(chunked.next(), .needMore)
        XCTAssertEqual(chunked.takeRest(), Data())

        // Multi-line single-chunk draining crossing the 4096-byte compaction threshold with a partial tail.
        var bulk = LineBuffer(max: 2048)
        let payload = String(repeating: "x", count: 1000)
        var raw = Data()
        for i in 0..<8 {
            raw.append(Data("\(i):\(payload)\n".utf8))
        }
        raw.append(Data("partial-tail".utf8))
        // Also exercise appending a non-zero-based Data slice.
        let prefixed = Data("PREFIX".utf8) + raw
        bulk.append(prefixed[6...])
        for i in 0..<8 {
            XCTAssertEqual(bulk.next(), .line(Data("\(i):\(payload)".utf8)))
        }
        XCTAssertEqual(bulk.next(), .needMore)
        let tail = bulk.takeRest()
        XCTAssertEqual(tail.startIndex, 0)
        XCTAssertEqual(tail, Data("partial-tail".utf8))

        // Oversized line without newline.
        var long = LineBuffer(max: 4)
        long.append(Data("12345".utf8))
        XCTAssertEqual(long.next(), .tooLong)

        // Oversized line with newline is consumed so the following valid line still drains.
        var longLine = LineBuffer(max: 4)
        longLine.append(Data("12345\nok\n".utf8))
        XCTAssertEqual(longLine.next(), .tooLong)
        XCTAssertEqual(longLine.next(), .line(Data("ok".utf8)))
        XCTAssertEqual(longLine.next(), .needMore)
        XCTAssertEqual(longLine.takeRest(), Data())
    }
}

final class ChannelTargetTests: XCTestCase {
    func testOnlyLoopbackTargets() {
        for host in ["127.0.0.1", "127.1.2.3", "::1", "localhost"] {
            XCTAssertNoThrow(try ChannelTarget(host: host, port: 5037), host)
        }
        for host in ["192.0.2.1", "0.0.0.0", "127.0.0.1.evil.com", "localhost.evil.com", "127.1", "0x7f.0.0.1",
                     "127.0.0.256", "127.+1.0.1", "127.0.0.", "", "::ffff:192.0.2.1", "example.com"] {
            XCTAssertThrowsError(try ChannelTarget(host: host, port: 5037), host)
        }
        XCTAssertThrowsError(try ChannelTarget(host: "127.0.0.1", port: 0))
        XCTAssertThrowsError(try ChannelTarget(host: "127.0.0.1", port: 65536))
    }
}

final class Socks5Tests: XCTestCase {
    func testGreeting() {
        XCTAssertEqual(Socks5.parseGreeting(Data()), .needMore)
        XCTAssertEqual(Socks5.parseGreeting(Data([5])), .needMore)
        XCTAssertEqual(Socks5.parseGreeting(Data([5, 2, 2])), .needMore)
        XCTAssertEqual(Socks5.parseGreeting(Data([5, 2, 2, 0])), .done(true, consumed: 4))
        XCTAssertEqual(Socks5.parseGreeting(Data([5, 1, 2])), .invalid(Socks5.methodRejected), "only username auth offered")
        XCTAssertEqual(Socks5.parseGreeting(Data([5, 0])), .invalid(Socks5.methodRejected))
        XCTAssertEqual(Socks5.parseGreeting(Data([4, 1, 0, 80])), .invalid(Data()), "SOCKS4")
        XCTAssertEqual(Socks5.parseGreeting(Data("GET / HTTP/1.1".utf8)), .invalid(Data()))
    }

    func testConnectRequests() {
        let domain = Data([5, 1, 0, 3, 11]) + Data("example.com".utf8) + Data([0x01, 0xBB])
        XCTAssertEqual(Socks5.parseRequest(domain), .done(.init(host: "example.com", port: 443), consumed: domain.count))
        XCTAssertEqual(Socks5.parseRequest(domain.prefix(8)), .needMore)
        XCTAssertEqual(Socks5.parseRequest(domain + Data("GET".utf8)), .done(.init(host: "example.com", port: 443), consumed: domain.count))
        XCTAssertEqual(Socks5.parseRequest(Data([5, 1, 0, 1, 93, 184, 216, 34, 0, 80])), .done(.init(host: "93.184.216.34", port: 80), consumed: 10))
        let v6 = Data([5, 1, 0, 4] + [0x20, 0x01, 0x0d, 0xb8] + [UInt8](repeating: 0, count: 11) + [1] + [0x1F, 0x90])
        XCTAssertEqual(Socks5.parseRequest(v6), .done(.init(host: "2001:db8:0:0:0:0:0:1", port: 8080), consumed: 22))
    }

    func testRefusesWhatItDoesNotSupport() {
        XCTAssertEqual(Socks5.parseRequest(Data([5, 2, 0, 1, 1, 2, 3, 4, 0, 80])), .invalid(Socks5.reply(.commandNotSupported)), "BIND")
        XCTAssertEqual(Socks5.parseRequest(Data([5, 3, 0, 1, 1, 2, 3, 4, 0, 80])), .invalid(Socks5.reply(.commandNotSupported)), "UDP ASSOCIATE")
        XCTAssertEqual(Socks5.parseRequest(Data([5, 1, 0, 9, 1, 2, 3, 4, 0, 80])), .invalid(Socks5.reply(.addressTypeNotSupported)))
        let evil = Data([5, 1, 0, 3, 5]) + Data("a\nb\"c".utf8) + Data([0, 80])
        XCTAssertEqual(Socks5.parseRequest(evil), .invalid(Socks5.reply(.hostUnreachable)))
        XCTAssertEqual(Socks5.parseRequest(Data([5, 1, 0, 1, 1, 2, 3, 4, 0, 0])), .invalid(Socks5.reply(.hostUnreachable)), "port 0")
        XCTAssertEqual(Socks5.parseRequest(Data([4, 1, 0, 1, 1, 2, 3, 4, 0, 80])), .invalid(Data()))
    }

    func testReplies() {
        XCTAssertEqual(Socks5.reply(.succeeded), Data([5, 0, 0, 1, 0, 0, 0, 0, 0, 0]))
        XCTAssertEqual(Socks5.reply(for: .refused("")), .connectionRefused)
        XCTAssertEqual(Socks5.reply(for: .unreachable("")), .hostUnreachable)
        XCTAssertEqual(Socks5.reply(for: .network("")), .generalFailure)
    }
}

final class BackoffTests: XCTestCase {
    func testScheduleThenEvery30SecondsForever() {
        var b = Backoff()
        XCTAssertEqual((0..<12).map { _ in b.next() }, [1, 2, 5, 5, 10, 10, 10, 30, 30, 30, 30, 30])
        b.reset()
        XCTAssertEqual(b.next(), 1)
    }
}


final class HostTests: XCTestCase {
    func paired() -> LoomHost {
        LoomHost(name: "dev", address: "192.0.2.3", gatewayPort: 6779, fingerprint: Fixtures.printText, deviceID: "d1")
    }

    func testHostsSavedBeforeTheGatewayStillDecodeAsUnpaired() throws {
        let id = UUID()
        let json = #"[{"id":"\#(id.uuidString)","name":"a","target":"devbox","loomd":"~/.local/bin/argo","remotePort":3430,"localPort":34301}]"#
        let hosts = try JSONDecoder().decode([LoomHost].self, from: Data(json.utf8))
        XCTAssertEqual(hosts.count, 1)
        XCTAssertEqual(hosts[0].id, id)
        XCTAssertEqual(hosts[0].localPort, 34301, "the page origin survives pairing again")
        XCTAssertFalse(hosts[0].isPaired)
        XCTAssertEqual(hosts[0].target, "devbox")
        XCTAssertThrowsError(try hosts[0].validate())
    }

    func testRoundTrip() throws {
        var host = paired()
        host.socksPort = 34400
        XCTAssertEqual(try JSONDecoder().decode(LoomHost.self, from: JSONEncoder().encode(host)), host)
    }

    func testBrowserEgressSettingRoundTripsWithoutChangingTransportOrPairing() throws {
        for transport in [GatewayTransport.direct, .tailcat] {
            var host = paired()
            host.transport = transport
            host.localPort = 34401
            host.browserViaDevMachine = false
            let decoded = try JSONDecoder().decode(LoomHost.self, from: JSONEncoder().encode(host))
            XCTAssertEqual(decoded, host)
            XCTAssertFalse(decoded.browserViaDevMachine)
            let roundTrip = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(decoded)) as? [String: Any])
            XCTAssertEqual(roundTrip["browserViaDevMachine"] as? Bool, false)
        }
    }

    func testHostWithoutBrowserEgressKeyDefaultsToDevMachine() throws {
        let id = UUID()
        let json = #"{"id":"\#(id.uuidString)","name":"a","target":"devbox","loomd":"~/.local/bin/argo","remotePort":3430,"localPort":34301}"#
        let host = try JSONDecoder().decode(LoomHost.self, from: Data(json.utf8))
        XCTAssertTrue(host.browserViaDevMachine)
    }

    func testTokenIsNeverPartOfTheSavedHost() throws {
        let json = String(decoding: try JSONEncoder().encode(paired()), as: UTF8.self)
        XCTAssertFalse(json.contains("token"))
    }

    func testValidation() {
        XCTAssertNoThrow(try paired().validate())
        var h = paired()
        h.address = "a b"
        XCTAssertThrowsError(try h.validate())
        h = paired()
        h.gatewayPort = 0
        XCTAssertThrowsError(try h.validate())
        h = paired()
        h.fingerprint = Base64URL.encode(Data(repeating: 1, count: 20))
        XCTAssertThrowsError(try h.validate())
        h = paired()
        h.deviceID = "x;y"
        XCTAssertThrowsError(try h.validate())
    }

    func testGatewayLabel() {
        XCTAssertEqual(paired().gatewayLabel, "192.0.2.3:6779")
        var h = paired()
        h.address = "fd00::1"
        XCTAssertEqual(h.gatewayLabel, "[fd00::1]:6779")
    }
}

final class CrashLimiterTests: XCTestCase {
    func testStopsAfterThreeCrashesInAMinute() {
        var limiter = CrashLimiter(limit: 3, window: 60)
        let t = Date()
        XCTAssertTrue(limiter.shouldReload(now: t))
        XCTAssertTrue(limiter.shouldReload(now: t.addingTimeInterval(1)))
        XCTAssertTrue(limiter.shouldReload(now: t.addingTimeInterval(2)))
        XCTAssertFalse(limiter.shouldReload(now: t.addingTimeInterval(3)))
        XCTAssertTrue(limiter.shouldReload(now: t.addingTimeInterval(200)))
    }

}
