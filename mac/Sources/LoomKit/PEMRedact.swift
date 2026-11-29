import Foundation

/// internal/redact's private key rule (maskPEM, BG263-01) for DiagMasker:
/// each PEM private key block, BEGIN to its END, or with no END after it
/// BEGIN and the key lines that follow it. A lone BEGIN line (a grep hit, a
/// doc) keeps the lines after it. Held to Fixtures/redact.json by
/// DiagMasker's shared-table test; offsets are UTF-16, as
/// NSRegularExpression's.
public enum PEMRedact {
    public static let mask = "-----BEGIN PRIVATE KEY----- ***"
    private static let begin = try! NSRegularExpression(pattern: "-----BEGIN [A-Z ]*PRIVATE KEY-----")
    private static let end = try! NSRegularExpression(pattern: "-----END [A-Z ]*PRIVATE KEY-----")
    /// internal/redact pemLine: the shortest base64 line taken for key body.
    private static let minLine = 16

    public static func text(_ input: String) -> String {
        let s = input as NSString
        let all = NSRange(location: 0, length: s.length)
        let begins = begin.matches(in: input, range: all).map(\.range)
        guard !begins.isEmpty else { return input }
        var ends = end.matches(in: input, range: all).map(\.range)[...]
        var out = "", last = 0
        for b in begins where b.location >= last {
            let after = b.location + b.length
            while let e = ends.first, e.location < after { ends = ends.dropFirst() }
            out += s.substring(with: NSRange(location: last, length: b.location - last)) + mask
            last = ends.first.map { $0.location + $0.length } ?? after + body(s.substring(from: after) as NSString)
        }
        return out + s.substring(from: last)
    }

    /// internal/redact pemBody, without the open answer only loomd's terminal
    /// reader needs: how much of s (after a BEGIN marker) is key lines — PEM
    /// headers, blank lines before more, base64 lines of minLine+ characters;
    /// lines end in LF, CRLF or an escaped "\n".
    static func body(_ s: NSString) -> Int {
        let stops = CharacterSet(charactersIn: "\r\n\\")
        var n = 0, full = false, short = false, i = 0
        while true {
            let head = s.substring(with: NSRange(location: i, length: min(4, s.length - i)))
            guard let br = ["\r\n", "\n", "\\r\\n", "\\n"].first(where: { head.hasPrefix($0) }) else { return n }
            let j = i + (br as NSString).length
            let stop = s.rangeOfCharacter(from: stops, range: NSRange(location: j, length: s.length - j))
            let e = stop.location == NSNotFound ? s.length : stop.location
            let line = s.substring(with: NSRange(location: j, length: e - j))
            let rest = s.substring(from: e)
            let final = rest.isEmpty || rest == "\r"
            let base64 = line.unicodeScalars.allSatisfy { $0.isASCII && (CharacterSet.alphanumerics.contains($0) || "+/=".unicodeScalars.contains($0)) }
            if line.isEmpty {
            } else if short {
                return n
            } else if line.hasPrefix("Proc-Type:") || line.hasPrefix("DEK-Info:") {
                n = e
            } else if line.utf16.count >= minLine && base64 {
                n = e
                full = true
            } else if base64 && (final || full) {
                short = !final // too short to take: the key's last line, or one being written
            } else {
                return n
            }
            if final { return n }
            i = e
        }
    }
}
