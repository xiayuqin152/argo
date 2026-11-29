import Foundation

/// 导出诊断包 (FT27-01): masks the shell's own log lines before they go into the
/// bundle, with the rules loomd uses (`internal/redact` + `internal/diag.Masker`):
/// credential values become `***`, the home directory (and its symlink
/// target) becomes `~`. Both sides are held to `Fixtures/redact.json` (the
/// shared credential table) and `Fixtures/diag-redact.json` (home, boundaries).
///
/// A line-for-line port of redact.go's D79 rules (keyword window, high-entropy
/// strings, structural forms, one-time codes), as web/js/redact.js is.
/// Positions are UTF-16 offsets where Go has byte offsets; `secretLike`
/// counts UTF-8 bytes as Go's `len` does. The regular expressions spell out
/// Go's ASCII semantics: ICU's `\b`, `\w` and `\s` are Unicode-aware, so
/// `令牌token=x` would keep its value.
public struct DiagMasker: Sendable {
    public static let mask = "***"

    private static let w = "[A-Za-z0-9_]"
    private static let s = "[\\t\\n\\f\\r ]"
    private static let ns = "\\t\\n\\f\\r "
    /// Go's `\b`: one side an ASCII word character, the other not.
    private static let b = "(?:(?<=\(w))(?!\(w))|(?<!\(w))(?=\(w)))"
    /// Go's `(?i:mysql)` is spelled `[mM][yY]…` like the page's copy, so a
    /// following `-p` stays case-sensitive (-P is a port).
    private static func ci(_ word: String) -> String {
        word.map { $0.isLetter ? "[\($0)\($0.uppercased())]" : NSRegularExpression.escapedPattern(for: String($0)) }.joined()
    }
    private static let value = "('[^']*'|\"[^\"]*\"|[^\(ns)'\"]+)"

    private static func regex(_ pattern: String) -> NSRegularExpression {
        // The patterns are constants; a broken one is a programming error.
        try! NSRegularExpression(pattern: pattern)
    }

    // MARK: structural forms

    private enum Replace: Sendable {
        case template(String)
        case rewrite(@Sendable ([String]) -> String)
    }

    private static func tool(_ names: [String], _ flag: String) -> NSRegularExpression {
        regex("(\(b)(?:\(names.map(ci).joined(separator: "|")))\(b)[^\\n|&;]*?\(s)\(flag))\(value)")
    }

    private static let structural: [(NSRegularExpression, Replace)] = [
        (regex("(?i)\(b)([a-z][a-z0-9+.-]*://)([^\(ns)'\"<>]+)"), .rewrite(maskURLPassword)),
        (regex("(/open-apis/bot/v2/hook/)[A-Za-z0-9_-]+"), .template("$1" + mask)),
        (regex("\(b)sk-[A-Za-z0-9_-]{16,}"), .template(mask)),
        (regex("\(b)xox[abprs]-[A-Za-z0-9_-]{10,}"), .template(mask)),
        (regex("\(b)(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\(w){20,}|glpat-[A-Za-z0-9_-]{20,})"), .template(mask)),
        (regex("\(b)AKLT[A-Za-z0-9_-]{16,}"), .template(mask)),
        (regex("\(b)(?:AKIA|ASIA)[0-9A-Z]{16}\(b)"), .template(mask)),
        (regex("\(b)eyJ[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}"), .template(mask)),
        (regex("(\(s)(?:-u\(s)*|--user(?:\(s)+|=)))\(value)"), .rewrite { $0[1] + maskUserPass($0[2]) }),
        (tool(["mysql", "mysqldump", "mysqladmin", "mariadb"], "-p"), .rewrite { $0[1] + maskValue($0[2]) }),
        (tool(["sshpass"], "-p\(s)*"), .rewrite { $0[1] + maskValue($0[2]) }),
        (tool(["redis-cli"], "-a\(s)*"), .rewrite { $0[1] + maskValue($0[2]) }),
        (regex("(\(b)\(ci("docker"))\(s)+\(ci("login"))\(b)[^\\n|&;]*?\(s)-p\(s)*)\(value)"), .rewrite { $0[1] + maskValue($0[2]) }),
    ]

    private static func quoted(_ v: String) -> Bool {
        v.count >= 2 && (v.first == "'" || v.first == "\"") && v.last == v.first
    }

    /// Where a bare value's secret ends (BG416-01): at a clause stop, a
    /// closing curly quote or a Chinese character (「curl -u admin:hunter2，然后重启」);
    /// the sentence after it stays. A secret that starts with a Chinese
    /// character (-p密码1234) is Chinese itself and runs to the stop (BG446-01).
    /// Returns that tail and whether the secret is empty.
    private static let secretStop = regex("[\\p{Han}\(stops)”’]")
    private static let clauseStop = regex("[\(stops)”’]")
    private static let hanFirst = regex("^\\p{Han}")
    private static func secretTail(_ v: String) -> (tail: String, empty: Bool) {
        let ns = v as NSString
        let all = NSRange(location: 0, length: ns.length)
        let stop = hanFirst.firstMatch(in: v, range: all) == nil ? secretStop : clauseStop
        let at = stop.rangeOfFirstMatch(in: v, range: all).location
        return at == NSNotFound ? ("", ns.length == 0) : (ns.substring(from: at), at == 0)
    }

    private static func maskValue(_ v: String) -> String {
        if quoted(v) { return String(v.first!) + mask + String(v.first!) }
        let (tail, empty) = secretTail(v)
        return empty ? v : mask + tail
    }

    private static func maskUserPass(_ v: String) -> String {
        var q = "", inner = v
        if quoted(v) { q = String(v.first!); inner = String(v.dropFirst().dropLast()) }
        guard let colon = inner.firstIndex(of: ":") else { return v }
        let pass = String(inner[inner.index(after: colon)...])
        let (rest, empty) = q.isEmpty ? secretTail(pass) : ("", pass.isEmpty)
        if empty { return v } // no password after the colon
        return q + inner[..<colon] + ":" + mask + rest + q
    }

    private static func maskURLPassword(_ sub: [String]) -> String {
        let scheme = sub[1], rest = Array(sub[2])
        var at = -1
        for i in stride(from: rest.count - 1, through: 0, by: -1) where rest[i] == "@" {
            if rest[..<i].contains(where: { $0 == "?" || $0 == "#" }) { continue }
            at = i
            break
        }
        guard at >= 0 else { return sub[0] }
        let userinfo = String(rest[..<at])
        guard let colon = userinfo.firstIndex(of: ":") else { return sub[0] }
        let name = String(userinfo[..<colon]), pass = String(userinfo[userinfo.index(after: colon)...])
        if pass.isEmpty || name.contains("/") { return sub[0] } // the name may be empty: redis://:pw@host (BG433-01)
        if let slash = pass.firstIndex(of: "/"), pass[..<slash].allSatisfy({ $0.isASCII && $0.isNumber }) { return sub[0] }
        return scheme + name + ":" + mask + String(rest[at...])
    }

    private static func apply(_ re: NSRegularExpression, _ replace: Replace, to input: String) -> String {
        let text = input as NSString
        switch replace {
        case .template(let t):
            return re.stringByReplacingMatches(in: input, range: NSRange(location: 0, length: text.length), withTemplate: t)
        case .rewrite(let fn):
            var out = "", cursor = 0
            for m in re.matches(in: input, range: NSRange(location: 0, length: text.length)) {
                let groups = (0..<m.numberOfRanges).map { m.range(at: $0).location == NSNotFound ? "" : text.substring(with: m.range(at: $0)) }
                out += text.substring(with: NSRange(location: cursor, length: m.range.location - cursor)) + fn(groups)
                cursor = m.range.location + m.range.length
            }
            return out + text.substring(from: cursor)
        }
    }

    // MARK: rule 1: the keyword window

    private static let keyword = regex("(?i)(密码|口令|密钥|秘钥|私钥|令牌|凭证|凭据|验证码)"
        + "|(password|passwd|passphrase|token|secret|credentials?|apikey|authorization|signature|cookie|bearer|sessionid|session_id|(?:verification|one-time|device|user)[ \\t]+code)"
        + "|(pwd|pass|key|auth|ak|sk|sign|jwt|ticket|sid|t)")
    private static let connectors = ["设置为", "就是", "改成", "改为", "设为", "换成", "=>", "->", "→", "是", "为", "：", "＝", ":", "="]
    private static let stops = "\n\r，。；！？、）】」』"
    private static let maxWords = 4
    private static let countWords = ["用量", "输入", "输出", "消耗", "累计", "上下文", "usage", "context", "input", "output"]

    private struct Span { var a: Int, b: Int }

    /// The text as UTF-16 units, the offsets NSRegularExpression reports.
    private struct Units {
        let ns: NSString
        let u: [UInt16]
        init(_ s: String) { ns = s as NSString; u = Array(s.utf16) }
        var count: Int { u.count }
        subscript(i: Int) -> UInt16 { u[i] }
        func slice(_ a: Int, _ b: Int) -> String { ns.substring(with: NSRange(location: a, length: b - a)) }
        /// The character at i and its length in units.
        func rune(_ i: Int) -> String {
            let n = (0xD800...0xDBFF).contains(u[i]) && i + 1 < u.count ? 2 : 1
            return slice(i, i + n)
        }
        func char(_ i: Int) -> Character? { i < u.count ? Character(UnicodeScalar(u[i]) ?? " ") : nil }
        func starts(_ p: String, at i: Int) -> Bool {
            let pu = Array(p.utf16)
            return i + pu.count <= u.count && Array(u[i..<(i + pu.count)]) == pu
        }
        func index(of chars: String, from: Int, to: Int) -> Int? {
            let set = Set(chars.utf16)
            var i = from
            while i < to { if set.contains(u[i]) { return i }; i += 1 }
            return nil
        }
    }

    private static func isAlnum(_ c: UInt16) -> Bool {
        (48...57).contains(c) || (97...122).contains(c) || (65...90).contains(c)
    }

    private static func keywordWindow(_ input: String) -> String {
        let s = Units(input)
        var spans: [Span] = []
        var cursor = 0, pos = 0
        while pos < s.count {
            guard let m = keyword.firstMatch(in: input, range: NSRange(location: pos, length: s.count - pos)) else { break }
            let a = m.range.location, b = a + m.range.length
            if a < cursor || !isKeyword(s, m, a, b) {
                // A rejected match must not swallow the start of the next one:
                // "accessKey" first matches "sK".
                pos = a + s.rune(a).utf16.count
                continue
            }
            let found = valueAfter(s, s.slice(a, b).lowercased(), a, b)
            spans += found
            pos = b
            if let last = found.last { cursor = last.b; pos = cursor }
        }
        return maskSpans(s, spans)
    }

    private static func maskSpans(_ s: Units, _ spans: [Span]) -> String {
        var out = "", cursor = 0
        for sp in spans where sp.a >= cursor {
            out += s.slice(cursor, sp.a) + mask
            cursor = sp.b
        }
        return out + s.slice(cursor, s.count)
    }

    /// internal/redact keyAssign: "=" (either width), or ":" before a
    /// secret-looking value ("PASS: TestName", "pass: 3" are test output).
    private static func keyAssign(_ s: Units, _ b: Int) -> Bool {
        let p = skipSpaces(s, b)
        guard p < s.count else { return false }
        switch s[p] {
        case 61, 0xFF1D: return true
        case 58, 0xFF1A:
            let (start, end, _) = valueSpan(s, skipSpaces(s, p + 1))
            return secretLike(s.slice(start, end))
        default: return false
        }
    }

    private static func isKeyword(_ s: Units, _ m: NSTextCheckingResult, _ a: Int, _ b: Int) -> Bool {
        if m.range(at: 1).location != NSNotFound { return true } // Chinese
        if continuesWord(s, b) { return false }
        if m.range(at: 2).location != NSNotFound { return true } // long English word or code label
        let kw = s.slice(a, b).lowercased()
        let prev: UInt16 = a > 0 ? s[a - 1] : 0
        let camel = (97...122).contains(prev) && (65...90).contains(s[a])
        switch kw {
        // Also as a config key of its own: pass=x, sk = x (BG440-01).
        case "pass", "ak", "sk": return prev == 95 || prev == 45 || camel || !isAlnum(prev) && keyAssign(s, b)
        case "t": return (prev == 63 || prev == 38) && b < s.count && s[b] == 61
        default: return !isAlnum(prev) || camel
        }
    }

    private static func continuesWord(_ s: Units, _ i: Int) -> Bool {
        guard i < s.count else { return false }
        if isAlnum(s[i]) { return true }
        return (s[i] == 45 || s[i] == 95) && i + 1 < s.count && isAlnum(s[i + 1])
    }

    private static func valueAfter(_ s: Units, _ kw: String, _ a: Int, _ b: Int) -> [Span] {
        var pos = b
        if pos < s.count && (s[pos] == 34 || s[pos] == 39) { pos += 1 }
        if kw == "authorization" || kw == "cookie" {
            let p = skipSpaces(s, pos)
            if p < s.count && s[p] == 58 {
                let found = headerValue(s, a, skipSpaces(s, p + 1))
                if !found.isEmpty { return found }
            }
        }
        let flag = startsWithDash(s, a) || kw == "bearer"
        var found: [Span] = []
        var explicit = false
        var counting = kw.hasSuffix("token") && countContext(s, a)
        for words in 0..<maxWords {
            (pos, explicit) = skipConnectors(s, pos, flag, explicit)
            if pos >= s.count || stops.contains(s.rune(pos)) { break }
            let r = s.rune(pos)
            if r == "(" || r == "（" {
                guard let inParen = paren(s, pos) else { break }
                let (inner, after) = inParen
                if connectorAt(s, skipSpaces(s, after)) {
                    let rest = valueAfter(s, kw, a, after)
                    if !rest.isEmpty { return found + rest }
                }
                let v = s.slice(inner.a, inner.b)
                if secretLike(v) || explicit && hasASCIIAlnum(v) && words == 0 { found.append(inner) }
                return found
            }
            let (start, end, valueEnd) = valueSpan(s, pos)
            var next = valueEnd
            let v = s.slice(start, end)
            if countWord(v) {
                counting = true // "token 用量：4096"
            } else if v.isEmpty || !hasASCIIAlnum(v) {
                // A Chinese word ("密码后继续", "令牌为空") or a lone symbol.
            } else if kw.hasSuffix("token") && isNumber(v) && (counting || isCount(v)) {
                return found // a count: Token：12,345, token 用量 4096, token: 300
            } else if explicit && (words == 0 || secretLike(v)) {
                return found + [Span(a: start, b: end)]
            } else if secretLike(v) {
                found.append(Span(a: start, b: end))
            }
            if next == pos { next = pos + s.rune(pos).utf16.count }
            pos = next
            explicit = false
        }
        return found
    }

    private static func paren(_ s: Units, _ pos: Int) -> (Span, Int)? {
        let open = s.rune(pos)
        let closer: UInt16 = open == "（" ? 0xFF09 : 41
        let from = pos + open.utf16.count
        let lineEnd = s.index(of: "\r\n", from: from, to: s.count) ?? s.count
        var e = from
        while e < lineEnd && s[e] != closer { e += 1 }
        guard e < lineEnd else { return nil }
        return (Span(a: from, b: e), e + 1)
    }

    private static func isCount(_ v: String) -> Bool { v.contains(",") || v.utf8.count <= 3 }

    private static func countContext(_ s: Units, _ a: Int) -> Bool {
        var start = a
        while start > 0 && s[start - 1] != 10 && s[start - 1] != 13 { start -= 1 }
        let line = s.slice(start, a).lowercased()
        return countWords.contains { line.contains($0) }
    }

    private static func countWord(_ v: String) -> Bool {
        countWords.contains { $0.lowercased() == v.lowercased() }
    }

    private static func skipSpaces(_ s: Units, _ from: Int) -> Int {
        var i = from
        while i < s.count && (s[i] == 32 || s[i] == 9) { i += 1 }
        return i
    }

    private static func skipConnectors(_ s: Units, _ from: Int, _ flag: Bool, _ wasExplicit: Bool) -> (Int, Bool) {
        var pos = from, explicit = wasExplicit
        while pos < s.count {
            if s[pos] == 32 || s[pos] == 9 {
                pos += 1
                if flag { explicit = true }
                continue
            }
            if let c = connectors.first(where: { s.starts($0, at: pos) }) {
                pos += c.utf16.count
                explicit = true
                continue
            }
            if hasWord(s, pos, "is") {
                pos += 2
                explicit = true
                continue
            }
            return (pos, explicit)
        }
        return (pos, explicit)
    }

    private static func connectorAt(_ s: Units, _ pos: Int) -> Bool {
        connectors.contains { s.starts($0, at: pos) } || hasWord(s, pos, "is")
    }

    private static func hasWord(_ s: Units, _ pos: Int, _ w: String) -> Bool {
        let n = w.utf16.count
        return s.count > pos + n && s.slice(pos, pos + n).lowercased() == w && (s[pos + n] == 32 || s[pos + n] == 9)
    }

    /// internal/redact headerValue (BG434-01): a known scheme word stays and
    /// one token68 credential after it is masked alone; anything else up to
    /// the value's end, which is the quote it is written in or the end of the line.
    private static let authScheme = regex("^(?i:bearer|basic|digest|negotiate|ntlm|token|apikey|aws4-hmac-sha256)[ \\t]+")
    private static let token68 = regex("^[A-Za-z0-9._~+/-]+=*")

    private static func headerValue(_ s: Units, _ a: Int, _ from: Int) -> [Span] {
        var p = from
        var end = s.index(of: "\r\n", from: p, to: s.count) ?? s.count
        var n = a
        while n > 0 && (isAlnum(s[n - 1]) || s[n - 1] == 45) { n -= 1 }
        var q: UInt16?
        if p < end && (s[p] == 34 || s[p] == 39) {
            q = s[p]
            p += 1
        } else if n > 0 && (s[n - 1] == 34 || s[n - 1] == 39) {
            q = s[n - 1]
        }
        if let q, let i = s.index(of: String(UnicodeScalar(UInt8(q))), from: p, to: end) { end = i }
        if let m = matches(authScheme, s.slice(p, end)).first, m.length < end - p {
            p += m.length
            if let m = matches(token68, s.slice(p, end)).first {
                let t = p + m.length
                if t == end || s[t] == 32 || s[t] == 9 || s[t] >= 0x80 { return [Span(a: p, b: t)] }
            }
        }
        return p < end ? [Span(a: p, b: end)] : []
    }

    private static let closers: [String: String] = ["`": "`", "'": "'", "\"": "\"", "「": "」", "『": "』", "“": "”", "‘": "’"]

    private static func valueSpan(_ s: Units, _ from: Int) -> (Int, Int, Int) {
        var pos = from
        let r = s.rune(pos)
        if let closer = closers[r] {
            let inner = pos + r.utf16.count
            let lineEnd = s.index(of: "\r\n", from: inner, to: s.count) ?? s.count
            if let e = s.index(of: closer, from: inner, to: lineEnd) { return (inner, e, e + closer.utf16.count) }
            pos = inner
        }
        var end = pos
        while end < s.count {
            let ch = s.rune(end)
            if [" ", "\t", "\"", "'", "`", "<", ">", ")"].contains(ch) || stops.contains(ch) || "：＝（【「『“‘".contains(ch) { break }
            end += ch.utf16.count
        }
        let next = end
        while end > pos, let c = s.char(end - 1), ".,;:!?]}".contains(c) { end -= 1 } // sentence punctuation after the value stays
        return (pos, end, next)
    }

    private static func secretLike(_ v: String) -> Bool {
        guard v.utf8.count >= 6 else { return false }
        return v.utf8.contains { c in
            (48...57).contains(c) || (0x21...0x7e).contains(c) && !isAlnum(UInt16(c)) && !"-_.()[]{}".utf8.contains(c)
        }
    }

    private static func isNumber(_ v: String) -> Bool {
        guard let f = v.utf8.first, (48...57).contains(f) else { return false }
        return v.allSatisfy { "0123456789,._".contains($0) }
    }

    private static func hasASCIIAlnum(_ v: String) -> Bool { v.utf16.contains(where: isAlnum) }

    private static func startsWithDash(_ s: Units, _ a: Int) -> Bool {
        var i = a
        while i > 0 && (isAlnum(s[i - 1]) || s[i - 1] == 45 || s[i - 1] == 95) { i -= 1 }
        return i < a && s[i] == 45
    }

    // MARK: rule 2: high-entropy strings

    private static let entropy = regex("[A-Za-z0-9_+=./-]{20,}")
    private static let nameSegment = regex("^(?:[a-z0-9._-]+|[A-Z]?[a-z][a-z0-9]*(?:[A-Z][a-z0-9]+)*[A-Z]{0,4}(?:\\.[a-z0-9]+)?|[A-Z0-9_]{1,12}(?:\\.[A-Za-z0-9]+)?|)$")
    private static let hump = regex("[A-Z]?[a-z0-9]+|[A-Z]+")
    private static let uuid = regex("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")
    private static let shortPrefix = regex("^[A-Za-z]{1,4}-")
    private static let paddedBase64 = regex("^[A-Za-z0-9+/_-]+={1,2}$")
    private static let envName = regex("^(?:[A-Z][A-Z0-9_]*|[a-z][a-z0-9_]*)=$")

    private static func matches(_ re: NSRegularExpression, _ s: String) -> [NSRange] {
        re.matches(in: s, range: NSRange(location: 0, length: (s as NSString).length)).map(\.range)
    }

    private static func nameLike(_ seg: String) -> Bool {
        if !matches(uuid, seg).isEmpty { return true }
        guard !matches(nameSegment, seg).isEmpty else { return false }
        let head = String(seg.split(separator: ".", maxSplits: 1, omittingEmptySubsequences: false).first ?? "")
        let humps = matches(hump, head)
        let short = humps.filter { $0.length <= 2 }.count
        return humps.count < 3 || short * 3 <= humps.count
    }

    private static func highEntropy(_ input: String) -> String {
        let s = Units(input)
        var spans: [Span] = []
        for m in matches(entropy, input) {
            var (a, b) = trimRun(s, m.location, m.location + m.length)
            // internal/redact assignment (BG427-01): a key-length value after
            // a leading NAME= is judged alone.
            if let n = matches(assignment, s.slice(a, b)).first {
                let (va, vb) = trimRun(s, a + n.length, b)
                if vb - va >= 20 { (a, b) = (va, vb) }
            }
            if b - a < 20 { continue }
            let run = s.slice(a, b)
            if !run.contains("/") {
                if random(run) { spans.append(Span(a: a, b: b)) }
                continue
            }
            var segs: [Span] = []
            // long: a 20+ segment that is not random (a long name) makes the
            // run a path, never one base64 key.
            var names = true, long = false
            var i = a
            while i <= b {
                let e = (s.index(of: "/", from: i, to: b) ?? b) - i
                let seg = s.slice(i, i + e)
                let name = nameLike(seg)
                if e >= 20 && !name {
                    if random(seg) { segs.append(Span(a: i, b: i + e)) } else { long = true }
                }
                if !name { names = false }
                i += e + 1
            }
            let url = a >= 3 && s.slice(a - 3, a) == "://"
            if !segs.isEmpty {
                spans += segs
            } else if !names && !url && !long && random(run) {
                spans.append(Span(a: a, b: b))
            }
        }
        return maskSpans(s, spans)
    }

    private static let assignment = regex("^[A-Za-z_][A-Za-z0-9_.-]*=")

    private static func trimRun(_ s: Units, _ from: Int, _ to: Int) -> (Int, Int) {
        var (a, b) = (from, to)
        while a < b && "._-/".utf16.contains(s[a]) { a += 1 }
        while b > a && "._-/".utf16.contains(s[b - 1]) { b -= 1 }
        return (a, b)
    }

    private static func isHex(_ c: String) -> Bool { c.allSatisfy { $0.isHexDigit && $0.isASCII } }

    private static func random(_ c: String) -> Bool {
        if let p = matches(shortPrefix, c).first {
            let rest = String(c.dropFirst(p.length))
            if rest.count >= 32 && isHex(rest) { return true }
        }
        var upper = 0, lower = 0, digit = 0, other = 0
        for ch in c.utf8 {
            switch ch {
            case 65...90: upper += 1
            case 97...122: lower += 1
            case 48...57: digit += 1
            default: other += 1
            }
        }
        if isHex(c) { return c.count > 40 } // a commit hash is at most 40 hex digits
        if upper > 0 && lower > 0 && digit > 0 { return true }
        if lower == 0 && other == 0 && upper > 0 && digit > 0 { return true } // base32 / AWS-style keys
        // Padded base64 or base64url; a one-case name before a single = is an
        // assignment (NAME_TOKEN=***), not padding (BG403-01).
        return upper + lower > 0 && !matches(paddedBase64, c).isEmpty && matches(envName, c).isEmpty
    }

    // MARK: one-time codes

    /// internal/redact/otp.go (FT104-01): the value after 验证码 / verification /
    /// one-time / device / user code and up to three joiners (BG216-01:
    /// "验证码是：", "code is:"), 4–12 letters or digits in up to three
    /// "-" groups, with a digit or no lower-case letter; a longer chain is not
    /// a code (group 4).
    private static let oneTimeCode = regex(
        "(?i)(验证码|\(b)(?:verification|one-time|device|user)[ \\t]+code\(b))"
        + "((?:[ \\t]*(?:[:=：＝]|\(b)is\(b)|[是为])){0,3}[ \\t]*[「“\"']?)"
        + "([A-Za-z0-9_]+(?:-[A-Za-z0-9_]+){0,2})(-?)")

    private static func maskOneTimeCodes(_ input: String) -> String {
        let s = input as NSString
        var out = input
        for m in oneTimeCode.matches(in: input, range: NSRange(location: 0, length: s.length)).reversed() {
            let value = s.substring(with: m.range(at: 3))
            let n = value.count - value.filter { $0 == "-" || $0 == "_" }.count
            let hasDigit = value.contains { $0.isASCII && $0.isNumber }
            guard m.range(at: 4).length == 0, (4...12).contains(n), hasDigit || value.uppercased() == value,
                  let range = Range(m.range(at: 3), in: out) else { continue }
            out.replaceSubrange(range, with: mask)
        }
        return out
    }

    private let homes: [NSRegularExpression]

    /// Each home and its symlink target; empty and "/" are ignored.
    public init(homes: [String]) {
        var list: [String] = []
        func add(_ path: String) {
            var p = path // as given: standardizingPath may already resolve the symlink
            while p.count > 1, p.hasSuffix("/") { p.removeLast() }
            if !p.isEmpty, p != "/", !list.contains(p) { list.append(p) }
        }
        for home in homes where !home.isEmpty {
            add(home)
            add(URL(fileURLWithPath: home).resolvingSymlinksInPath().path)
        }
        // Longest first, and only the whole name: /Users/dev2 is not under /Users/dev.
        self.homes = list.sorted { $0.count > $1.count }.map {
            try! NSRegularExpression(pattern: NSRegularExpression.escapedPattern(for: $0) + "([^A-Za-z0-9_.-]|\\z)")
        }
    }

    /// The credential rules alone, as `redact.Text` (no home rule).
    public static func credentials(_ input: String) -> String {
        guard !input.isEmpty else { return input }
        var s = PEMRedact.text(input) // BG263-01: redact.go maskPEM, before the structural forms
        for (re, replace) in structural { s = apply(re, replace, to: s) }
        // One-time codes last, as redact.Text does.
        return maskOneTimeCodes(highEntropy(keywordWindow(s)))
    }

    /// The home directory is replaced first, as internal/diag Masker.Text: a
    /// home that reads as random (mktemp's mixed-case suffix) would otherwise
    /// be masked as one high-entropy key together with the path around it,
    /// and the home rule would no longer match. The credential rules still
    /// run afterwards, so a home path never bypasses them.
    public func text(_ input: String) -> String {
        var s = input
        for re in homes {
            s = re.stringByReplacingMatches(in: s, range: NSRange(s.startIndex..., in: s), withTemplate: "~$1")
        }
        return Self.credentials(s)
    }
}
