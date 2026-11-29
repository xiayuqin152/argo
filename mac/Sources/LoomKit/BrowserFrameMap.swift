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
    public private(set) var docs: [String: BrowserFrameDoc] = [:]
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
            for k in docs.keys { docs[k]?.alive = false }
            mainToken = token
        }
        var doc = docs[token] ?? BrowserFrameDoc(token: token, id: isMain ? 0 : take(), isMain: isMain, url: url,
                                                 path: nil, width: 0, height: 0, alive: true)
        if docs[token] == nil, !isMain { names[doc.id] = .doc(token) }
        doc.url = url
        doc.path = isMain ? [] : path
        doc.width = width
        doc.height = height
        doc.alive = true
        docs[token] = doc
        prune()
        return doc.id
    }

    /// A "gone" message (pagehide).
    public func gone(token: String) { docs[token]?.alive = false }

    /// Fresh path and viewport of a live document (read before composing).
    public func update(token: String, url: String, path: [Int]?, width: Double, height: Double) {
        guard var d = docs[token] else { return }
        d.url = url
        d.path = d.isMain ? [] : path
        d.width = width
        d.height = height
        docs[token] = d
    }

    public func markDead(token: String) { docs[token]?.alive = false }

    /// The main document; one without a report (no frame script yet) is the
    /// main frame without a token.
    public var main: BrowserFrameDoc {
        if let mainToken, let d = docs[mainToken] { return d }
        return BrowserFrameDoc(token: "", id: 0, isMain: true, url: "", path: [], width: 0, height: 0, alive: true)
    }

    /// Live subframe documents by name.
    public var liveFrames: [BrowserFrameDoc] {
        docs.values.filter { $0.alive && !$0.isMain }.sorted { $0.id < $1.id }
    }

    /// ctx.remote for the page side: paths of frames with their own instance.
    public func remotePaths() -> [String] {
        liveFrames.compactMap { $0.path.map(Self.pathKey) }
    }

    public func doc(atPath path: String) -> BrowserFrameDoc? {
        liveFrames.first { $0.path.map(Self.pathKey) == path }
    }

    static func pathKey(_ p: [Int]) -> String { p.map(String.init).joined(separator: ".") }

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
        guard let m = ref.range(of: #"^(f[0-9]{1,6})?e[0-9]{1,9}$"#, options: .regularExpression), m.lowerBound == ref.startIndex else {
            throw BrowserError.badArgs("不是有效的元素引用：\(raw)（例如 @e12 或 @f3e12）")
        }
        guard ref.hasPrefix("f"), let e = ref.firstIndex(of: "e") else { return (.main, ref) }
        return (try frame(Int(ref[ref.index(after: ref.startIndex)..<e]) ?? -1, shown: ref), ref)
    }

    /// `find --frame f3`.
    public func frame(named name: String) throws -> BrowserFrameTarget {
        guard name.range(of: #"^f[0-9]{1,6}$"#, options: .regularExpression) != nil else {
            throw BrowserError.badArgs("--frame 应为 f2 这样的 frame 名：\(name)")
        }
        return try frame(Int(name.dropFirst()) ?? -1, shown: name)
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
        for o in liveFrames where o.token != d.token {
            guard let op = o.path else { continue }
            let n = op.count, bestN = best.path?.count ?? 0
            guard n < path.count, n > bestN, Array(path.prefix(n)) == op else { continue }
            best = o
        }
        let start = best.path?.count ?? 0
        return (best, Array(path[start..<(path.count - 1)]), slot)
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

    private func prune() {
        let dead = docs.values.filter { !$0.alive && !$0.isMain }.sorted { $0.id < $1.id }
        guard dead.count > Self.keepDead else { return }
        for d in dead.prefix(dead.count - Self.keepDead) { docs[d.token] = nil }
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
                let iframeRef = raw.range(of: #"\[ref=[^\]]+\]"#, options: .regularExpression)
                    .map { String(raw[$0].dropFirst(5).dropLast()) }
                if !viewport || iframeRef == nil || near.contains(iframeRef!) {
                    for n in sub.near where !near.contains(n) { near.insert(n); order.append(n) }
                }
            }
            return (lines, order)
        }
        return try await walk(start, "", 0, root)
    }
}
