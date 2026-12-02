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

    // MARK: zero-bridge UTF-8 prefilters

    private static let sentinelPrivateKey = Array("PRIVATE KEY-----".utf8)
    private static let sentinelScheme = Array("://".utf8)
    private static let sentinelFeishuHook = Array("/open-apis/bot/v2/hook/".utf8)
    private static let sentinelSK = Array("sk-".utf8)
    private static let sentinelXox = Array("xox".utf8)
    private static let sentinelGH = Array("gh".utf8)
    private static let sentinelGitHubPat = Array("github_pat_".utf8)
    private static let sentinelGLPat = Array("glpat-".utf8)
    private static let sentinelAKLT = Array("AKLT".utf8)
    private static let sentinelAKIA = Array("AKIA".utf8)
    private static let sentinelASIA = Array("ASIA".utf8)
    private static let sentinelJWT = Array("eyJ".utf8)
    private static let sentinelDashU = Array("-u".utf8)
    private static let sentinelDashDashUser = Array("--user".utf8)
    private static let sentinelDashP = Array("-p".utf8)
    private static let sentinelDashA = Array("-a".utf8)
    private static let sentinelMysql = Array("mysql".utf8)
    private static let sentinelMariadb = Array("mariadb".utf8)
    private static let sentinelSshpass = Array("sshpass".utf8)
    private static let sentinelRedisCli = Array("redis-cli".utf8)
    private static let sentinelDocker = Array("docker".utf8)
    private static let sentinelLogin = Array("login".utf8)
    private static let sentinelOTPZh = Array("验证码".utf8)
    private static let sentinelOTPCode = Array("code".utf8)

    @inline(__always)
    private static func asciiLower(_ b: UInt8) -> UInt8 {
        (b >= 65 && b <= 90) ? b &+ 32 : b
    }

    private static func containsUTF8(_ haystack: String, _ needle: [UInt8]) -> Bool {
        guard !needle.isEmpty else { return true }
        if let found = haystack.utf8.withContiguousStorageIfAvailable({ buf -> Bool in
            let n = needle.count
            guard buf.count >= n else { return false }
            let first = needle[0]
            let limit = buf.count - n
            var i = 0
            while i <= limit {
                if buf[i] == first {
                    var j = 1
                    while j < n && buf[i + j] == needle[j] { j += 1 }
                    if j == n { return true }
                }
                i += 1
            }
            return false
        }) {
            return found
        }
        let utf8 = haystack.utf8
        let n = needle.count
        let first = needle[0]
        var i = utf8.startIndex
        let end = utf8.endIndex
        while i < end {
            if utf8[i] == first {
                var k = utf8.index(after: i)
                var j = 1
                while j < n && k < end && utf8[k] == needle[j] {
                    utf8.formIndex(after: &k)
                    j += 1
                }
                if j == n { return true }
            }
            utf8.formIndex(after: &i)
        }
        return false
    }

    private static func containsASCIIFolded(_ haystack: String, _ lowerNeedle: [UInt8]) -> Bool {
        guard !lowerNeedle.isEmpty else { return true }
        if let found = haystack.utf8.withContiguousStorageIfAvailable({ buf -> Bool in
            let n = lowerNeedle.count
            guard buf.count >= n else { return false }
            let first = lowerNeedle[0]
            let limit = buf.count - n
            var i = 0
            while i <= limit {
                if asciiLower(buf[i]) == first {
                    var j = 1
                    while j < n && asciiLower(buf[i + j]) == lowerNeedle[j] { j += 1 }
                    if j == n { return true }
                }
                i += 1
            }
            return false
        }) {
            return found
        }
        let utf8 = haystack.utf8
        let n = lowerNeedle.count
        let first = lowerNeedle[0]
        var i = utf8.startIndex
        let end = utf8.endIndex
        while i < end {
            if asciiLower(utf8[i]) == first {
                var k = utf8.index(after: i)
                var j = 1
                while j < n && k < end && asciiLower(utf8[k]) == lowerNeedle[j] {
                    utf8.formIndex(after: &k)
                    j += 1
                }
                if j == n { return true }
            }
            utf8.formIndex(after: &i)
        }
        return false
    }

    @inline(__always)
    private static func isEntropyByte(_ b: UInt8) -> Bool {
        (b >= 48 && b <= 57) || (b >= 65 && b <= 90) || (b >= 97 && b <= 122)
            || b == 95 || b == 43 || b == 61 || b == 46 || b == 47 || b == 45
    }

    private static func hasEntropyCandidate(_ input: String) -> Bool {
        if let found = input.utf8.withContiguousStorageIfAvailable({ buf -> Bool in
            var run = 0
            for b in buf {
                if isEntropyByte(b) {
                    run += 1
                    if run >= 20 { return true }
                } else {
                    run = 0
                }
            }
            return false
        }) {
            return found
        }
        var run = 0
        for b in input.utf8 {
            if isEntropyByte(b) {
                run += 1
                if run >= 20 { return true }
            } else {
                run = 0
            }
        }
        return false
    }

    // MARK: structural forms

    private enum Replace: Sendable {
        case template(String)
        case rewrite(@Sendable ([String]) -> String)
    }

    private struct StructuralRule: Sendable {
        let regex: NSRegularExpression
        let replace: Replace
        let mightMatch: @Sendable (String) -> Bool
    }

    private static func tool(_ names: [String], _ flag: String) -> NSRegularExpression {
        regex("(\(b)(?:\(names.map(ci).joined(separator: "|")))\(b)[^\\n|&;]*?\(s)\(flag))\(value)")
    }

    private static let structural: [StructuralRule] = [
        StructuralRule(
            regex: regex("(?i)\(b)([a-z][a-z0-9+.-]*://)([^\(ns)'\"<>]+)"),
            replace: .rewrite(maskURLPassword),
            mightMatch: { containsUTF8($0, sentinelScheme) }
        ),
        StructuralRule(
            regex: regex("(/open-apis/bot/v2/hook/)[A-Za-z0-9_-]+"),
            replace: .template("$1" + mask),
            mightMatch: { containsUTF8($0, sentinelFeishuHook) }
        ),
        StructuralRule(
            regex: regex("\(b)sk-[A-Za-z0-9_-]{16,}"),
            replace: .template(mask),
            mightMatch: { containsUTF8($0, sentinelSK) }
        ),
        StructuralRule(
            regex: regex("\(b)xox[abprs]-[A-Za-z0-9_-]{10,}"),
            replace: .template(mask),
            mightMatch: { containsUTF8($0, sentinelXox) }
        ),
        StructuralRule(
            regex: regex("\(b)(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\(w){20,}|glpat-[A-Za-z0-9_-]{20,})"),
            replace: .template(mask),
            mightMatch: { containsUTF8($0, sentinelGH) || containsUTF8($0, sentinelGitHubPat) || containsUTF8($0, sentinelGLPat) }
        ),
        StructuralRule(
            regex: regex("\(b)AKLT[A-Za-z0-9_-]{16,}"),
            replace: .template(mask),
            mightMatch: { containsUTF8($0, sentinelAKLT) }
        ),
        StructuralRule(
            regex: regex("\(b)(?:AKIA|ASIA)[0-9A-Z]{16}\(b)"),
            replace: .template(mask),
            mightMatch: { containsUTF8($0, sentinelAKIA) || containsUTF8($0, sentinelASIA) }
        ),
        StructuralRule(
            regex: regex("\(b)eyJ[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}"),
            replace: .template(mask),
            mightMatch: { containsUTF8($0, sentinelJWT) }
        ),
        StructuralRule(
            regex: regex("(\(s)(?:-u\(s)*|--user(?:\(s)+|=)))\(value)"),
            replace: .rewrite { $0[1] + maskUserPass($0[2]) },
            mightMatch: { containsUTF8($0, sentinelDashU) || containsUTF8($0, sentinelDashDashUser) }
        ),
        StructuralRule(
            regex: tool(["mysql", "mysqldump", "mysqladmin", "mariadb"], "-p"),
            replace: .rewrite { $0[1] + maskValue($0[2]) },
            mightMatch: { containsUTF8($0, sentinelDashP) && (containsASCIIFolded($0, sentinelMysql) || containsASCIIFolded($0, sentinelMariadb)) }
        ),
        StructuralRule(
            regex: tool(["sshpass"], "-p\(s)*"),
            replace: .rewrite { $0[1] + maskValue($0[2]) },
            mightMatch: { containsUTF8($0, sentinelDashP) && containsASCIIFolded($0, sentinelSshpass) }
        ),
        StructuralRule(
            regex: tool(["redis-cli"], "-a\(s)*"),
            replace: .rewrite { $0[1] + maskValue($0[2]) },
            mightMatch: { containsUTF8($0, sentinelDashA) && containsASCIIFolded($0, sentinelRedisCli) }
        ),
        StructuralRule(
            regex: regex("(\(b)\(ci("docker"))\(s)+\(ci("login"))\(b)[^\\n|&;]*?\(s)-p\(s)*)\(value)"),
            replace: .rewrite { $0[1] + maskValue($0[2]) },
            mightMatch: { containsUTF8($0, sentinelDashP) && containsASCIIFolded($0, sentinelDocker) && containsASCIIFolded($0, sentinelLogin) }
        ),
    ]

    private static func maskStructural(_ input: String) -> String {
        var s = input
        for rule in structural {
            guard rule.mightMatch(s) else { continue }
            s = apply(rule.regex, rule.replace, to: s)
        }
        return s
    }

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
        let all = NSRange(location: 0, length: input.utf16.count)
        switch replace {
        case .template(let t):
            guard re.rangeOfFirstMatch(in: input, range: all).location != NSNotFound else { return input }
            return re.stringByReplacingMatches(in: input, range: all, withTemplate: t)
        case .rewrite(let fn):
            let ms = re.matches(in: input, range: all)
            guard !ms.isEmpty else { return input }
            let text = input as NSString
            var out = "", cursor = 0
            for m in ms {
                let groups = (0..<m.numberOfRanges).map { m.range(at: $0).location == NSNotFound ? "" : text.substring(with: m.range(at: $0)) }
                out += text.substring(with: NSRange(location: cursor, length: m.range.location - cursor)) + fn(groups)
                cursor = m.range.location + m.range.length
            }
            return out + text.substring(from: cursor)
        }
    }

    // MARK: rule 1: the keyword window

    /// ASCII-only word-continuation negative lookahead so ICU `(?i)` does not
    /// fold Unicode characters like Kelvin sign `K` or long `ſ` into ASCII letters.
    private static let wordEnd = "(?!(?-i:[A-Za-z0-9]|[-_][A-Za-z0-9]))"
    private static let keyword = regex("(?i)(密码|口令|密钥|秘钥|私钥|令牌|凭证|凭据|验证码)"
        + "|(password|passwd|passphrase|token|secret|credentials?|apikey|authorization|signature|cookie|bearer|sessionid|session_id|(?:verification|one-time|device|user)[ \\t]+code)\(wordEnd)"
        + "|(pwd|pass|key|auth|ak|sk|sign|jwt|ticket|sid|(?<=[?&])t(?==))\(wordEnd)")
    private static let connectors = ["设置为", "就是", "改成", "改为", "设为", "换成", "=>", "->", "→", "是", "为", "：", "＝", ":", "="]
    private static let connectorUnits: [[UInt16]] = connectors.map { Array($0.utf16) }
    private static let stops = "\n\r，。；！？、）】」』"
    private static let stopUnits: Set<UInt16> = Set(stops.utf16)
    private static let valueBreakUnits: Set<UInt16> = Set(" \t\"'`<>)：＝（【「『“‘".utf16).union(stopUnits)
    private static let trimPunctUnits: Set<UInt16> = Set(".,;:!?]}".utf16)
    private static let maxWords = 4
    private static let countWords = ["用量", "输入", "输出", "消耗", "累计", "上下文", "usage", "context", "input", "output"]
    private static let countWordSet: Set<String> = Set(countWords)

    private struct Span { var a: Int, b: Int }

    /// The text as UTF-16 units, the offsets NSRegularExpression reports.
    private struct Units {
        let string: String
        let ns: NSString
        let u: [UInt16]
        init(_ s: String) { string = s; ns = s as NSString; u = Array(s.utf16) }
        var count: Int { u.count }
        subscript(i: Int) -> UInt16 { u[i] }
        func slice(_ a: Int, _ b: Int) -> String { ns.substring(with: NSRange(location: a, length: b - a)) }
        func runeLength(at i: Int) -> Int {
            (0xD800...0xDBFF).contains(u[i]) && i + 1 < u.count ? 2 : 1
        }
        func starts(_ prefix: [UInt16], at i: Int) -> Bool {
            let n = prefix.count
            guard i + n <= u.count else { return false }
            var j = 0
            while j < n {
                if u[i + j] != prefix[j] { return false }
                j += 1
            }
            return true
        }
        func index(of unit: UInt16, from: Int, to: Int) -> Int? {
            var i = from
            while i < to {
                if u[i] == unit { return i }
                i += 1
            }
            return nil
        }
        func lineEnd(from: Int, to: Int) -> Int {
            var i = from
            while i < to {
                let c = u[i]
                if c == 10 || c == 13 { return i }
                i += 1
            }
            return to
        }
    }

    private static func isAlnum(_ c: UInt16) -> Bool {
        (48...57).contains(c) || (97...122).contains(c) || (65...90).contains(c)
    }

    private static func keywordWindow(_ input: String) -> String {
        let length = input.utf16.count
        guard length > 0 else { return input }
        var units: Units?
        var spans: [Span] = []
        var cursor = 0
        keyword.enumerateMatches(in: input, options: [], range: NSRange(location: 0, length: length)) { m, _, _ in
            guard let m else { return }
            let a = m.range.location, b = a + m.range.length
            if a < cursor { return }
            let s: Units
            if let existing = units {
                s = existing
            } else {
                let created = Units(input)
                units = created
                s = created
            }
            let kw: String
            if m.range(at: 1).location != NSNotFound {
                kw = ""
            } else if m.range(at: 2).location != NSNotFound {
                kw = s.slice(a, b).lowercased()
            } else {
                let lower = s.slice(a, b).lowercased()
                guard isShortKeyword(s, lower, a, b) else { return }
                kw = lower
            }
            let found = valueAfter(s, kw, a, b)
            if !found.isEmpty {
                spans.append(contentsOf: found)
                if let last = found.last { cursor = last.b }
            }
        }
        guard let s = units, !spans.isEmpty else { return input }
        return maskSpans(s, spans)
    }

    private static func maskSpans(_ s: Units, _ spans: [Span]) -> String {
        guard !spans.isEmpty else { return s.string }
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

    private static func isShortKeyword(_ s: Units, _ kw: String, _ a: Int, _ b: Int) -> Bool {
        let prev: UInt16 = a > 0 ? s[a - 1] : 0
        let camel = (97...122).contains(prev) && (65...90).contains(s[a])
        switch kw {
        // Also as a config key of its own: pass=x, sk = x (BG440-01).
        case "pass", "ak", "sk": return prev == 95 || prev == 45 || camel || !isAlnum(prev) && keyAssign(s, b)
        case "t": return (prev == 63 || prev == 38) && b < s.count && s[b] == 61
        default: return !isAlnum(prev) || camel
        }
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
            if pos >= s.count || stopUnits.contains(s[pos]) { break }
            let u = s[pos]
            if u == 40 || u == 0xFF08 {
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
            if next == pos { next = pos + s.runeLength(at: pos) }
            pos = next
            explicit = false
        }
        return found
    }

    private static func paren(_ s: Units, _ pos: Int) -> (Span, Int)? {
        let closer: UInt16 = s[pos] == 0xFF08 ? 0xFF09 : 41
        let from = pos + 1
        let lineEnd = s.lineEnd(from: from, to: s.count)
        guard let e = s.index(of: closer, from: from, to: lineEnd) else { return nil }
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
        countWordSet.contains(v.lowercased())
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
            var matchedConnector = false
            for c in connectorUnits where s.starts(c, at: pos) {
                pos += c.count
                explicit = true
                matchedConnector = true
                break
            }
            if matchedConnector { continue }
            if hasIsWord(s, pos) {
                pos += 2
                explicit = true
                continue
            }
            return (pos, explicit)
        }
        return (pos, explicit)
    }

    private static func connectorAt(_ s: Units, _ pos: Int) -> Bool {
        for c in connectorUnits where s.starts(c, at: pos) { return true }
        return hasIsWord(s, pos)
    }

    private static func hasIsWord(_ s: Units, _ pos: Int) -> Bool {
        guard s.count > pos + 2 else { return false }
        let c0 = s[pos], c1 = s[pos + 1], c2 = s[pos + 2]
        return (c0 == 105 || c0 == 73) && (c1 == 115 || c1 == 83) && (c2 == 32 || c2 == 9)
    }

    /// internal/redact headerValue (BG434-01): a known scheme word stays and
    /// one token68 credential after it is masked alone; anything else up to
    /// the value's end, which is the quote it is written in or the end of the line.
    private static let authScheme = regex("^(?i:bearer|basic|digest|negotiate|ntlm|token|apikey|aws4-hmac-sha256)[ \\t]+")
    private static let token68 = regex("^[A-Za-z0-9._~+/-]+=*")

    private static func headerValue(_ s: Units, _ a: Int, _ from: Int) -> [Span] {
        var p = from
        var end = s.lineEnd(from: p, to: s.count)
        var n = a
        while n > 0 && (isAlnum(s[n - 1]) || s[n - 1] == 45) { n -= 1 }
        var q: UInt16?
        if p < end && (s[p] == 34 || s[p] == 39) {
            q = s[p]
            p += 1
        } else if n > 0 && (s[n - 1] == 34 || s[n - 1] == 39) {
            q = s[n - 1]
        }
        if let q, let i = s.index(of: q, from: p, to: end) { end = i }
        if let m = firstMatchRange(authScheme, s.slice(p, end)), m.length < end - p {
            p += m.length
            if let m = firstMatchRange(token68, s.slice(p, end)) {
                let t = p + m.length
                if t == end || s[t] == 32 || s[t] == 9 || s[t] >= 0x80 { return [Span(a: p, b: t)] }
            }
        }
        return p < end ? [Span(a: p, b: end)] : []
    }

    private static let closerUnits: [UInt16: UInt16] = [
        96: 96,       // ` -> `
        39: 39,       // ' -> '
        34: 34,       // " -> "
        0x300C: 0x300D, // 「 -> 」
        0x300E: 0x300F, // 『 -> 』
        0x201C: 0x201D, // “ -> ”
        0x2018: 0x2019, // ‘ -> ’
    ]

    private static func valueSpan(_ s: Units, _ from: Int) -> (Int, Int, Int) {
        guard from < s.count else { return (from, from, from) }
        var pos = from
        if let closer = closerUnits[s[pos]] {
            let inner = pos + 1
            let lineEnd = s.lineEnd(from: inner, to: s.count)
            if let e = s.index(of: closer, from: inner, to: lineEnd) { return (inner, e, e + 1) }
            pos = inner
        }
        var end = pos
        while end < s.count {
            let c = s[end]
            if valueBreakUnits.contains(c) { break }
            end += s.runeLength(at: end)
        }
        let next = end
        while end > pos && trimPunctUnits.contains(s[end - 1]) { end -= 1 } // sentence punctuation after the value stays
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

    private static func firstMatchRange(_ re: NSRegularExpression, _ s: String) -> NSRange? {
        let r = re.rangeOfFirstMatch(in: s, range: NSRange(location: 0, length: s.utf16.count))
        return r.location == NSNotFound ? nil : r
    }

    private static func nameLike(_ seg: String) -> Bool {
        if seg.utf8.count == 36, firstMatchRange(uuid, seg) != nil { return true }
        guard firstMatchRange(nameSegment, seg) != nil else { return false }
        let head = String(seg.split(separator: ".", maxSplits: 1, omittingEmptySubsequences: false).first ?? "")
        let humps = hump.matches(in: head, range: NSRange(location: 0, length: head.utf16.count))
        var short = 0
        for h in humps where h.range.length <= 2 { short += 1 }
        return humps.count < 3 || short * 3 <= humps.count
    }

    private static func highEntropy(_ input: String) -> String {
        guard input.utf8.count >= 20 && hasEntropyCandidate(input) else { return input }
        var units: Units?
        var spans: [Span] = []
        entropy.enumerateMatches(in: input, options: [], range: NSRange(location: 0, length: input.utf16.count)) { res, _, _ in
            guard let m = res?.range else { return }
            let s: Units
            if let existing = units {
                s = existing
            } else {
                let created = Units(input)
                units = created
                s = created
            }
            var (a, b) = trimRun(s, m.location, m.location + m.length)
            // internal/redact assignment (BG427-01): a key-length value after
            // a leading NAME= is judged alone.
            if let n = firstMatchRange(assignment, s.slice(a, b)) {
                let (va, vb) = trimRun(s, a + n.length, b)
                if vb - va >= 20 { (a, b) = (va, vb) }
            }
            if b - a < 20 { return }
            let run = s.slice(a, b)
            if !run.contains("/") {
                if random(run) { spans.append(Span(a: a, b: b)) }
                return
            }
            var segs: [Span] = []
            // long: a 20+ segment that is not random (a long name) makes the
            // run a path, never one base64 key.
            var names = true, long = false
            var i = a
            while i <= b {
                let e = (s.index(of: 47, from: i, to: b) ?? b) - i
                let seg = s.slice(i, i + e)
                let name = nameLike(seg)
                if e >= 20 && !name {
                    if random(seg) { segs.append(Span(a: i, b: i + e)) } else { long = true }
                }
                if !name { names = false }
                i += e + 1
            }
            let url = a >= 3 && s[a - 3] == 58 && s[a - 2] == 47 && s[a - 1] == 47
            if !segs.isEmpty {
                spans.append(contentsOf: segs)
            } else if !names && !url && !long && random(run) {
                spans.append(Span(a: a, b: b))
            }
        }
        guard let s = units, !spans.isEmpty else { return input }
        return maskSpans(s, spans)
    }

    private static let assignment = regex("^[A-Za-z_][A-Za-z0-9_.-]*=")

    @inline(__always)
    private static func isRunTrimUnit(_ c: UInt16) -> Bool {
        c == 46 || c == 95 || c == 45 || c == 47
    }

    private static func trimRun(_ s: Units, _ from: Int, _ to: Int) -> (Int, Int) {
        var (a, b) = (from, to)
        while a < b && isRunTrimUnit(s[a]) { a += 1 }
        while b > a && isRunTrimUnit(s[b - 1]) { b -= 1 }
        return (a, b)
    }

    private static func isHex(_ c: String) -> Bool { c.allSatisfy { $0.isHexDigit && $0.isASCII } }

    private static func random(_ c: String) -> Bool {
        if let p = firstMatchRange(shortPrefix, c) {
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
        return upper + lower > 0 && firstMatchRange(paddedBase64, c) != nil && firstMatchRange(envName, c) == nil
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
        guard containsUTF8(input, sentinelOTPZh) || containsASCIIFolded(input, sentinelOTPCode) else { return input }
        let ms = oneTimeCode.matches(in: input, range: NSRange(location: 0, length: input.utf16.count))
        guard !ms.isEmpty else { return input }
        let s = input as NSString
        var out = ""
        var cursor = 0
        var changed = false
        for m in ms {
            guard m.range(at: 4).length == 0 else { continue }
            let r3 = m.range(at: 3)
            guard r3.location != NSNotFound, r3.location >= cursor else { continue }
            let value = s.substring(with: r3)
            var n = 0
            var hasDigit = false
            var noLower = true
            for b in value.utf8 {
                if b == 45 || b == 95 { continue }
                n += 1
                if b >= 48 && b <= 57 { hasDigit = true }
                else if b >= 97 && b <= 122 { noLower = false }
            }
            guard (4...12).contains(n), hasDigit || noLower else { continue }
            out += s.substring(with: NSRange(location: cursor, length: r3.location - cursor)) + mask
            cursor = r3.location + r3.length
            changed = true
        }
        guard changed else { return input }
        return out + s.substring(from: cursor)
    }

    private struct HomeRule: Sendable {
        let bytes: [UInt8]
        let regex: NSRegularExpression
    }

    private let homes: [HomeRule]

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
        self.homes = list.sorted { $0.count > $1.count }.map { path in
            HomeRule(
                bytes: Array(path.utf8),
                regex: try! NSRegularExpression(pattern: NSRegularExpression.escapedPattern(for: path) + "([^A-Za-z0-9_.-]|\\z)")
            )
        }
    }

    /// The credential rules alone, as `redact.Text` (no home rule).
    public static func credentials(_ input: String) -> String {
        guard !input.isEmpty else { return input }
        // BG263-01: redact.go maskPEM, before the structural forms.
        let afterPEM = containsUTF8(input, sentinelPrivateKey) ? PEMRedact.text(input) : input
        let afterStructural = maskStructural(afterPEM)
        // One-time codes last, as redact.Text does.
        return maskOneTimeCodes(highEntropy(keywordWindow(afterStructural)))
    }

    /// The home directory is replaced first, as internal/diag Masker.Text: a
    /// home that reads as random (mktemp's mixed-case suffix) would otherwise
    /// be masked as one high-entropy key together with the path around it,
    /// and the home rule would no longer match. The credential rules still
    /// run afterwards, so a home path never bypasses them.
    public func text(_ input: String) -> String {
        guard !input.isEmpty else { return input }
        var s = input
        for home in homes {
            guard Self.containsUTF8(s, home.bytes) else { continue }
            s = home.regex.stringByReplacingMatches(in: s, range: NSRange(location: 0, length: s.utf16.count), withTemplate: "~$1")
        }
        return Self.credentials(s)
    }
}
