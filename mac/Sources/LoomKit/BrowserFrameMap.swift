import Foundation

/// One frame document that reported itself through loom-frame.js (api.md
/// v1.42): `token` is the document's random id, `id` the tab's name for it
/// (f<id>; 0 is the main frame), `path` its index path from the top window.
public struct BrowserFrameDoc: Equatable, Sendable {
    public let token: String
    public let id: Int
    public let isMain: Bool
    public var url: String
    public var path: [Int]?
    public var width: Double
    public var height: Double
    public var alive: Bool
}

/// Where a call goes. `token` nil is the main frame's current document
/// (callAsyncJavaScript in: nil); `check` is the token the document must
/// still have (nil: no check); `key` is a local frame inside it ("" = the
/// document itself) and `prefix` the ref prefix of that frame.
public struct BrowserFrameTarget: Equatable, Sendable {
    public let token: String?
    public let check: String?
    public let key: String
    public let prefix: String
    public var isMain: Bool { token == nil }
    public init(token: String?, check: String?, key: String, prefix: String) {
        self.token = token; self.check = check; self.key = key; self.prefix = prefix
    }
    public static let main = BrowserFrameTarget(token: nil, check: nil, key: "", prefix: "")
}

/// A frame call found its document gone: the frame shows another document
/// now (`reloaded`) or no longer exists (`removed`).
public enum BrowserFrameStale: Error, Equatable, Sendable {
    case reloaded, removed
}

/// child viewport → parent viewport: p' = o + p·k (CSS pixels).
public struct BrowserFrameAffine: Equatable, Sendable {
    public var ox: Double, oy: Double, kx: Double, ky: Double
    public init(ox: Double, oy: Double, kx: Double, ky: Double) {
        self.ox = ox; self.oy = oy; self.kx = kx; self.ky = ky
    }
    public static let identity = BrowserFrameAffine(ox: 0, oy: 0, kx: 1, ky: 1)

    /// The iframe content box (parent pixels) over the child's viewport
    /// size: covers CSS transforms on the iframe and a zoomed child.
    public init(content: CGRect, childWidth: Double, childHeight: Double) {
        self.init(ox: content.minX, oy: content.minY,
                  kx: childWidth > 0 ? content.width / childWidth : 1,
                  ky: childHeight > 0 ? content.height / childHeight : 1)
    }
    public func apply(_ p: CGPoint) -> CGPoint { CGPoint(x: ox + p.x * kx, y: oy + p.y * ky) }
    public func apply(_ r: CGRect) -> CGRect {
        CGRect(x: ox + r.minX * kx, y: oy + r.minY * ky, width: r.width * kx, height: r.height * ky)
    }
    public func invert(_ p: CGPoint) -> CGPoint {
        CGPoint(x: kx != 0 ? (p.x - ox) / kx : 0, y: ky != 0 ? (p.y - oy) / ky : 0)
    }
    public func invert(_ r: CGRect) -> CGRect {
        guard kx != 0, ky != 0 else { return .zero }
        return CGRect(x: (r.minX - ox) / kx, y: (r.minY - oy) / ky, width: r.width / kx, height: r.height / ky)
    }
    /// self ∘ inner: inner maps child → middle, self middle → top.
    public func then(_ inner: BrowserFrameAffine) -> BrowserFrameAffine {
        BrowserFrameAffine(ox: ox + inner.ox * kx, oy: oy + inner.oy * ky, kx: kx * inner.kx, ky: ky * inner.ky)
    }
}

/// One parent→child step on the way from the main frame to a document:
/// `owner` is the instance that can reach the child's iframe, `rel` the
/// index path through its local frames, `slot` the child's index there.
public struct BrowserFrameLevel: Equatable, Sendable {
    public let owner: BrowserFrameTarget
    public let rel: [Int]
    public let slot: Int
    public let child: BrowserFrameDoc
}

/// The frame documents of one tab and the names the Agent sees (api.md
/// v1.42). Names are handed out once per tab and never reused, so a ref from
/// a replaced document can only fail, never point at another element.
/// Main-actor state of one view (frame messages and commands both run
/// there); a class so a frame message arriving while a command awaits a page
/// call never overlaps an inout access.
@MainActor
public final class BrowserFrameMap {
    private struct DeadEntry {
        let id: Int
        let token: String
    }

    public private(set) var docs: [String: BrowserFrameDoc] = [:]
    private var liveTokens: Set<String> = []
    private var liveMainTokens: Set<String> = []
    private var deadCount = 0
    private var deadHeap: [DeadEntry] = []
    private var inDeadHeap: Set<String> = []
    private var names: [Int: Name] = [:]
    private var locals: [String: Int] = [:]
    private var next = 1
    public private(set) var mainToken: String?
    /// Dead documents kept for their stale-ref message.
    static let keepDead = 2_000

    enum Name: Equatable {
        case doc(String)
        case local(owner: String?, key: String)
    }

    public init() {}

    /// A "frame" message: a new document, or a known one back from bfCache.
    /// A new main document ends every other document.
    @discardableResult
    public func report(token: String, isMain: Bool, url: String, path: [Int]?, width: Double, height: Double) -> Int {
        if isMain, token != mainToken {
            let previousMain = mainToken
            let oldMain = Array(liveMainTokens)
            mainToken = token
            for k in oldMain where k != token { markDocDead(k) }
            if let previousMain, previousMain != token, docs[previousMain]?.alive == false {
                docs[previousMain] = nil
            }
            let oldSub = Array(liveTokens)
            for k in oldSub { markDocDead(k) }
        }
        var doc: BrowserFrameDoc
        if let existing = docs[token] {
            doc = existing
            if !doc.alive, !doc.isMain {
                deadCount -= 1
            }
        } else {
            let id = isMain ? 0 : take()
            doc = BrowserFrameDoc(token: token, id: id, isMain: isMain, url: url,
                                  path: nil, width: 0, height: 0, alive: true)
            if !isMain { names[id] = .doc(token) }
        }
        doc.url = url
        doc.path = isMain ? [] : path
        doc.width = width
        doc.height = height
        doc.alive = true
        docs[token] = doc
        if doc.isMain {
            liveMainTokens.insert(token)
        } else {
            liveTokens.insert(token)
        }
        prune()
        return doc.id
    }

    /// A "gone" message (pagehide).
    public func gone(token: String) { markDocDead(token) }

    /// Fresh path and viewport of a live document (read before composing).
    public func update(token: String, url: String, path: [Int]?, width: Double, height: Double) {
        guard var d = docs[token] else { return }
        d.url = url
        d.path = d.isMain ? [] : path
        d.width = width
        d.height = height
        docs[token] = d
    }

    public func markDead(token: String) { markDocDead(token) }

    private func markDocDead(_ token: String) {
        guard var doc = docs[token], doc.alive else { return }
        doc.alive = false
        docs[token] = doc
        if doc.isMain {
            liveMainTokens.remove(token)
            if token != mainToken {
                docs[token] = nil
            }
        } else {
            liveTokens.remove(token)
            deadCount += 1
            if inDeadHeap.insert(token).inserted {
                deadHeapPush(DeadEntry(id: doc.id, token: token))
            }
        }
    }

    /// The main document; one without a report (no frame script yet) is the
    /// main frame without a token.
    public var main: BrowserFrameDoc {
        if let mainToken, let d = docs[mainToken] { return d }
        return BrowserFrameDoc(token: "", id: 0, isMain: true, url: "", path: [], width: 0, height: 0, alive: true)
    }

    /// Live subframe documents by name.
    public var liveFrames: [BrowserFrameDoc] {
        liveTokens.compactMap { docs[$0] }.sorted { $0.id < $1.id }
    }

    /// ctx.remote for the page side: paths of frames with their own instance.
    public func remotePaths() -> [String] {
        liveFrames.compactMap { $0.path.map(Self.pathKey) }
    }

    public func doc(atPath path: String) -> BrowserFrameDoc? {
        var best: BrowserFrameDoc?
        for token in liveTokens {
            guard let d = docs[token], let p = d.path, Self.pathMatches(p, key: path) else { continue }
            if best == nil || d.id < best!.id { best = d }
        }
        return best
    }

    static func pathKey(_ p: [Int]) -> String { p.map(String.init).joined(separator: ".") }

    static func pathMatches(_ p: [Int], key: String) -> Bool {
        let utf8 = key.utf8
        if p.isEmpty { return utf8.isEmpty }
        if utf8.isEmpty { return false }
        var i = utf8.startIndex
        let end = utf8.endIndex
        for (idx, expected) in p.enumerated() {
            if idx > 0 {
                guard i < end, utf8[i] == 0x2E else { return false }
                utf8.formIndex(after: &i)
            }
            guard i < end else { return false }
            let negative: Bool
            if utf8[i] == 0x2D {
                negative = true
                utf8.formIndex(after: &i)
                guard i < end else { return false }
            } else {
                negative = false
            }
            let first = utf8[i]
            guard first >= 0x30 && first <= 0x39 else { return false }
            if negative && first == 0x30 { return false }
            var value = Int(first - 0x30)
            if negative { value = -value }
            utf8.formIndex(after: &i)
            if first == 0x30 {
                if i < end && utf8[i] != 0x2E { return false }
            } else {
                while i < end && utf8[i] != 0x2E {
                    let b = utf8[i]
                    guard b >= 0x30 && b <= 0x39 else { return false }
                    let digit = Int(b - 0x30)
                    let (scaled, mulOverflow) = value.multipliedReportingOverflow(by: 10)
                    if mulOverflow { return false }
                    let (next, addOverflow) = negative
                        ? scaled.subtractingReportingOverflow(digit)
                        : scaled.addingReportingOverflow(digit)
                    if addOverflow { return false }
                    value = next
                    utf8.formIndex(after: &i)
                }
            }
            if value != expected { return false }
        }
        return i == end
    }

    /// Parses `(f[0-9]{1,6})?e[0-9]{1,9}` in raw UTF-8.
    /// Returns nil when invalid, `.some(nil)` for main-frame refs, or `.some(frameID)` for subframe refs.
    static func parseRouteRef(_ ref: String) -> Int?? {
        let utf8 = ref.utf8
        var i = utf8.startIndex
        let end = utf8.endIndex
        guard i < end else { return nil }
        var frameID: Int? = nil
        if utf8[i] == 0x66 { // 'f'
            utf8.formIndex(after: &i)
            var digits = 0
            var id = 0
            while i < end {
                let b = utf8[i]
                if b >= 0x30 && b <= 0x39 {
                    digits += 1
                    if digits > 6 { return nil }
                    id = id * 10 + Int(b - 0x30)
                    utf8.formIndex(after: &i)
                } else {
                    break
                }
            }
            guard digits >= 1 else { return nil }
            frameID = id
        }
        guard i < end, utf8[i] == 0x65 else { return nil } // 'e'
        utf8.formIndex(after: &i)
        var eDigits = 0
        while i < end {
            let b = utf8[i]
            guard b >= 0x30 && b <= 0x39 else { return nil }
            eDigits += 1
            if eDigits > 9 { return nil }
            utf8.formIndex(after: &i)
        }
        guard eDigits >= 1 else { return nil }
        return .some(frameID)
    }

    /// Parses `f[0-9]{1,6}` in raw UTF-8.
    static func parseFrameName(_ name: String) -> Int? {
        let utf8 = name.utf8
        guard utf8.count >= 2 && utf8.count <= 7 else { return nil }
        var i = utf8.startIndex
        guard utf8[i] == 0x66 else { return nil } // 'f'
        utf8.formIndex(after: &i)
        var id = 0
        while i < utf8.endIndex {
            let b = utf8[i]
            guard b >= 0x30 && b <= 0x39 else { return nil }
            id = id * 10 + Int(b - 0x30)
            utf8.formIndex(after: &i)
        }
        return id
    }

    /// Target of a whole document (its own instance).
    public func target(_ doc: BrowserFrameDoc) -> BrowserFrameTarget {
        doc.isMain ? .main : BrowserFrameTarget(token: doc.token, check: doc.token, key: "", prefix: "f\(doc.id)")
    }

    /// A local frame (no frame script) of a document, named on first sight.
    public func local(of owner: BrowserFrameTarget, key: String) -> BrowserFrameTarget {
        let ownerToken = owner.isMain ? mainToken : owner.token
        let k = (ownerToken ?? "") + "\u{0}" + key
        let id: Int
        if let known = locals[k] {
            id = known
        } else {
            id = take()
            locals[k] = id
            names[id] = .local(owner: ownerToken, key: key)
        }
        return BrowserFrameTarget(token: owner.token, check: ownerToken, key: key, prefix: "f\(id)")
    }

    /// f3e12 / @f3e12 / ref=e12 → the document (and local frame) that owns it.
    public func route(_ raw: String) throws -> (target: BrowserFrameTarget, ref: String) {
        let ref = Self.clean(raw)
        guard let frameID = Self.parseRouteRef(ref) else {
            throw BrowserError.badArgs("不是有效的元素引用：\(raw)（例如 @e12 或 @f3e12）")
        }
        guard let id = frameID else { return (.main, ref) }
        return (try frame(id, shown: ref), ref)
    }

    /// `find --frame f3`.
    public func frame(named name: String) throws -> BrowserFrameTarget {
        guard let id = Self.parseFrameName(name) else {
            throw BrowserError.badArgs("--frame 应为 f2 这样的 frame 名：\(name)")
        }
        return try frame(id, shown: name)
    }

    private func frame(_ id: Int, shown: String) throws -> BrowserFrameTarget {
        switch names[id] {
        case .doc(let token)?:
            return BrowserFrameTarget(token: token, check: token, key: "", prefix: "f\(id)")
        case .local(let owner, let key)?:
            let ownerDoc = owner.flatMap { docs[$0] }
            let main = ownerDoc?.isMain ?? true
            return BrowserFrameTarget(token: main ? nil : owner, check: owner, key: key, prefix: "f\(id)")
        case nil:
            throw BrowserError("not_found", "找不到 \(shown)：先执行 snapshot 或 find（没有 frame f\(id)）")
        }
    }

    /// The document a target calls into (nil: the main frame).
    public func doc(of target: BrowserFrameTarget) -> BrowserFrameDoc? {
        target.token.flatMap { docs[$0] }
    }

    /// The instance that reaches a frame's iframe: the live document whose
    /// path is the longest proper prefix (else the main frame).
    public func owner(of d: BrowserFrameDoc) -> (owner: BrowserFrameDoc, rel: [Int], slot: Int)? {
        guard let path = d.path, let slot = path.last else { return nil }
        var best = main
        var bestN = best.path?.count ?? 0
        for token in liveTokens where token != d.token {
            guard let o = docs[token], let op = o.path else { continue }
            let n = op.count
            guard n < path.count,
                  n > bestN || (!best.isMain && n == bestN && o.id < best.id),
                  path.starts(with: op) else { continue }
            best = o
            bestN = n
        }
        return (best, Array(path[bestN..<(path.count - 1)]), slot)
    }

    /// Main frame → document, top level first; nil when a path is unknown.
    public func levels(to d: BrowserFrameDoc) -> [BrowserFrameLevel]? {
        var out: [BrowserFrameLevel] = []
        var c = d
        while !c.isMain {
            guard let o = owner(of: c), out.count < 32 else { return nil }
            out.insert(BrowserFrameLevel(owner: target(o.owner), rel: o.rel, slot: o.slot, child: c), at: 0)
            c = o.owner
        }
        return out
    }

    public static func clean(_ raw: String) -> String {
        var s = raw.trimmingCharacters(in: .whitespaces)
        if s.hasPrefix("@") { s.removeFirst() } else if s.hasPrefix("ref=") { s.removeFirst(4) }
        return s
    }

    public static func staleError(ref: String, _ kind: BrowserFrameStale, main: Bool) -> BrowserError {
        if main { return BrowserError("frame_reloaded", "@\(ref) 所在的页面已跳转或重新加载，请重新 snapshot") }
        switch kind {
        case .reloaded: return BrowserError("frame_reloaded", "@\(ref) 所在的 iframe 已重新加载，请重新 snapshot")
        case .removed: return BrowserError("frame_reloaded", "@\(ref) 所在的 iframe 已移除，请重新 snapshot")
        }
    }

    /// "[frame f2 https://sso.example.com/login]": origin and path, no query.
    public static func label(id: Int, url: String) -> String {
        var shown = url
        if let u = URLComponents(string: url), let scheme = u.scheme?.lowercased() {
            if scheme == "http" || scheme == "https" {
                shown = scheme + "://" + (u.host ?? "") + (u.port.map { ":\($0)" } ?? "") + u.percentEncodedPath
            } else if scheme == "data" {
                shown = "data:"
            } else {
                shown = scheme + ":" + u.percentEncodedPath
            }
        }
        if shown.count > 120 { shown = String(shown.prefix(119)) + "…" }
        return "[frame f\(id) \(shown)]"
    }

    public static func blocked(noScripts: Bool) -> String {
        noScripts ? "[frame 不可访问：sandbox 未允许脚本]" : "[frame 不可访问：跨源 frame 的脚本未就绪]"
    }

    private func take() -> Int {
        defer { next += 1 }
        return next
    }

    private func deadHeapPush(_ entry: DeadEntry) {
        deadHeap.append(entry)
        var i = deadHeap.count - 1
        while i > 0 {
            let parent = (i - 1) >> 1
            if deadHeap[i].id < deadHeap[parent].id {
                deadHeap.swapAt(i, parent)
                i = parent
            } else {
                break
            }
        }
    }

    private func deadHeapPop() -> DeadEntry? {
        guard !deadHeap.isEmpty else { return nil }
        let top = deadHeap[0]
        if deadHeap.count == 1 {
            deadHeap.removeLast()
        } else {
            deadHeap[0] = deadHeap.removeLast()
            var i = 0
            let n = deadHeap.count
            while true {
                let left = (i << 1) + 1
                if left >= n { break }
                let right = left + 1
                let smallest = (right < n && deadHeap[right].id < deadHeap[left].id) ? right : left
                if deadHeap[smallest].id < deadHeap[i].id {
                    deadHeap.swapAt(i, smallest)
                    i = smallest
                } else {
                    break
                }
            }
        }
        inDeadHeap.remove(top.token)
        return top
    }

    private func prune() {
        while deadCount > Self.keepDead, let entry = deadHeapPop() {
            guard let doc = docs[entry.token], !doc.alive, !doc.isMain else { continue }
            docs[entry.token] = nil
            deadCount -= 1
        }
    }
}

/// One document's snapshot lines from frameLines(): iframe lines are listed
/// in `frames` for the shell to fill in below them.
public struct BrowserFrameLines: Equatable, Sendable {
    public struct Placeholder: Equatable, Sendable {
        public let line: Int
        public let indent: String
        public let kind: String
        public let key: String?
        public let path: String?
        public let url: String?
        public let noScripts: Bool
        public init(line: Int, indent: String, kind: String, key: String? = nil, path: String? = nil,
                    url: String? = nil, noScripts: Bool = false) {
            self.line = line; self.indent = indent; self.kind = kind; self.key = key
            self.path = path; self.url = url; self.noScripts = noScripts
        }
    }
    public var lines: [String]
    public var frames: [Placeholder]
    public var near: [String]
    public init(lines: [String], frames: [Placeholder], near: [String] = []) {
        self.lines = lines; self.frames = frames; self.near = near
    }

    public static func parse(_ raw: Any?) -> BrowserFrameLines? {
        guard let o = raw as? [String: Any], let lines = o["lines"] as? [String] else { return nil }
        let frames = (o["frames"] as? [[String: Any]] ?? []).compactMap { f -> Placeholder? in
            guard let line = (f["line"] as? NSNumber)?.intValue, line >= 0, line < lines.count,
                  let kind = f["kind"] as? String else { return nil }
            return Placeholder(line: line, indent: f["indent"] as? String ?? "", kind: kind, key: f["key"] as? String,
                               path: f["path"] as? String, url: f["url"] as? String,
                               noScripts: (f["noScripts"] as? Bool) ?? false)
        }
        return BrowserFrameLines(lines: lines, frames: frames, near: o["near"] as? [String] ?? [])
    }
}

@MainActor
public enum BrowserFrameCompose {
    public static let maxFrames = 64
    public static let maxDepth = 12

    static func extractIframeRef(_ raw: String) -> String? {
        let utf8 = raw.utf8
        var i = utf8.startIndex
        let end = utf8.endIndex
        while i < end {
            guard utf8[i] == 0x5B else { // '['
                utf8.formIndex(after: &i)
                continue
            }
            var j = utf8.index(after: i)
            guard j < end, utf8[j] == 0x72 else { i = j; continue } // 'r'
            utf8.formIndex(after: &j)
            guard j < end, utf8[j] == 0x65 else { i = j; continue } // 'e'
            utf8.formIndex(after: &j)
            guard j < end, utf8[j] == 0x66 else { i = j; continue } // 'f'
            utf8.formIndex(after: &j)
            guard j < end, utf8[j] == 0x3D else { i = j; continue } // '='
            let valStart = utf8.index(after: j)
            var close = valStart
            while close < end && utf8[close] != 0x5D { // ']'
                utf8.formIndex(after: &close)
            }
            guard close < end else { return nil }
            if close > valStart {
                return String(decoding: utf8[valStart..<close], as: UTF8.self)
            }
            i = utf8.index(after: close)
        }
        return nil
    }

    /// The snapshot of a document with every reachable frame's lines indented
    /// below its iframe line. `load(target, root)` runs frameLines in that
    /// document. A frame that fails to read is marked on its line; only a
    /// usage error (bad --root) fails the whole snapshot.
    public static func snapshot(map: BrowserFrameMap, start: BrowserFrameTarget, root: String?, viewport: Bool,
                                load: (BrowserFrameTarget, String?) async throws -> BrowserFrameLines) async throws -> (lines: [String], near: [String]) {
        var walked = 0
        func walk(_ t: BrowserFrameTarget, _ indent: String, _ depth: Int, _ rootRef: String?) async throws -> (lines: [String], near: [String]) {
            walked += 1
            let r = try await load(t, rootRef)
            var near = Set(r.near)
            var order = r.near
            let at = Dictionary(r.frames.map { ($0.line, $0) }, uniquingKeysWith: { a, _ in a })
            var lines: [String] = []
            for (i, raw) in r.lines.enumerated() {
                let line = indent + raw
                guard let f = at[i] else { lines.append(line); continue }
                var child: BrowserFrameTarget?
                var label = ""
                if f.kind == "local", let key = f.key {
                    let c = map.local(of: t, key: key)
                    child = c
                    label = BrowserFrameMap.label(id: Int(c.prefix.dropFirst()) ?? 0, url: f.url ?? "")
                } else if f.kind == "remote", let path = f.path, let d = map.doc(atPath: path) {
                    child = map.target(d)
                    label = BrowserFrameMap.label(id: d.id, url: d.url)
                } else if f.kind == "remote" || f.kind == "blocked" {
                    label = BrowserFrameMap.blocked(noScripts: f.noScripts)
                }
                var head = line.hasSuffix(":") ? String(line.dropLast()) : line
                if !label.isEmpty { head += " " + label }
                guard let child else { lines.append(head); continue }
                if depth >= maxDepth || walked >= maxFrames {
                    lines.append(head + " [未展开：frame 太多或嵌套太深]")
                    continue
                }
                let sub: (lines: [String], near: [String])
                do {
                    sub = try await walk(child, indent + f.indent + "  ", depth + 1, nil)
                } catch let e as BrowserError where e.code == "usage" {
                    throw e
                } catch let e as BrowserError {
                    lines.append(head + " [读取失败：\(e.message)]")
                    continue
                } catch is BrowserFrameStale {
                    lines.append(head + " [读取失败：frame 已变化]")
                    continue
                }
                lines.append(sub.lines.isEmpty ? head : head + ":")
                lines.append(contentsOf: sub.lines)
                // A frame's content is near the viewport only when its iframe is.
                if !viewport || Self.extractIframeRef(raw).map({ near.contains($0) }) ?? true {
                    for n in sub.near where !near.contains(n) { near.insert(n); order.append(n) }
                }
            }
            return (lines, order)
        }
        return try await walk(start, "", 0, root)
    }
}
