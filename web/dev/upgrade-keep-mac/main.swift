// Mac shell state for web/dev/upgrade-keep.mjs, through LoomKit's real stores.
// run-upgrade-keep.sh builds this once against the old LoomKit sources and
// once against the new ones; the old build writes, both builds read.
//
//   upgrade-keep-mac write SPEC.json     store SPEC with the stores of this build
//   upgrade-keep-mac dump SPEC.json      print what this build reads back
//   upgrade-keep-mac adopt SPEC.json     the shell's answer to the page's boot
//                                        notifySettingsQuery (SPEC.proposal)
//
// UserDefaults uses the suite SPEC.suite (HOME must be private: on Linux the
// suite is a plist under it); HostLayoutStore uses SPEC.layoutDir.
import Foundation
import LoomKit

struct Spec: Decodable {
    struct Host: Decodable {
        var id: String
        var name: String
        var address: String
        var gatewayPort: Int
        var fingerprint: String
        var deviceID: String
        var local: Bool?
        var autoInstall: Bool?
        var browserViaDevMachine: Bool?
        var localPort: Int?
        var socksPort: Int?
    }
    struct Visit: Decodable { var url: String; var title: String; var at: Double }
    struct Zoom: Decodable { var site: String; var level: Double }
    struct Notify: Decodable { var needsYou: Bool; var done: Bool }
    var suite: String
    var layoutDir: String
    var hosts: [Host]
    var layout: [String: JSONValue]?      // host id -> page snapshot (layoutSave body)
    var cookies: [String: Bool]?          // host id -> allowThirdParty
    var zoom: [String: [Zoom]]?
    var history: [String: [Visit]]?
    var notify: [String: Notify]?         // only written where this build has the store
    var proposal: [String: Notify]?       // adopt: what the page proposes per host
    var connectedHosts: [String]?        // connections actually established by the driver
}

/// Arbitrary JSON, so the page's snapshot reaches the store as [String: Any].
enum JSONValue: Decodable {
    case object([String: JSONValue]), array([JSONValue]), string(String), number(Double), bool(Bool), null
    init(from decoder: Decoder) throws {
        let c = try decoder.singleValueContainer()
        if c.decodeNil() { self = .null }
        else if let b = try? c.decode(Bool.self) { self = .bool(b) }
        else if let n = try? c.decode(Double.self) { self = .number(n) }
        else if let s = try? c.decode(String.self) { self = .string(s) }
        else if let a = try? c.decode([JSONValue].self) { self = .array(a) }
        else { self = .object(try c.decode([String: JSONValue].self)) }
    }
    var any: Any {
        switch self {
        case .object(let o): return o.mapValues { $0.any }
        case .array(let a): return a.map { $0.any }
        case .string(let s): return s
        case .number(let n): return n
        case .bool(let b): return b
        case .null: return NSNull()
        }
    }
}

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(1)
}

func uuid(_ s: String) -> UUID {
    guard let id = UUID(uuidString: s) else { fail("bad host id \(s)") }
    return id
}

let args = CommandLine.arguments
guard args.count == 3, let data = FileManager.default.contents(atPath: args[2]) else {
    fail("usage: upgrade-keep-mac write|dump|adopt SPEC.json")
}
let spec: Spec
do { spec = try JSONDecoder().decode(Spec.self, from: data) } catch { fail("spec: \(error)") }
guard let defaults = UserDefaults(suiteName: spec.suite) else { fail("no defaults suite \(spec.suite)") }
let layouts = HostLayoutStore(directory: URL(fileURLWithPath: spec.layoutDir, isDirectory: true))

func hosts() -> [LoomHost] {
    spec.hosts.map { h in
        var host = h.local == true ? LoomHost.local(id: uuid(h.id), name: h.name)
            : LoomHost(name: h.name, address: h.address, gatewayPort: h.gatewayPort, fingerprint: h.fingerprint, deviceID: h.deviceID)
        host.id = uuid(h.id)
        if let v = h.autoInstall { host.autoInstall = v }
        if let v = h.browserViaDevMachine { host.browserViaDevMachine = v }
        if let v = h.localPort { host.localPort = v }
        if let v = h.socksPort { host.socksPort = v }
        return host
    }
}

func encoded<T: Encodable>(_ value: T) -> Any {
    let enc = JSONEncoder()
    enc.outputFormatting = [.sortedKeys]
    guard let data = try? enc.encode(value), let obj = try? JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed]) else { return NSNull() }
    return obj
}

func emit(_ obj: Any) {
    guard let out = try? JSONSerialization.data(withJSONObject: obj, options: [.sortedKeys, .prettyPrinted]) else { fail("unencodable result") }
    FileHandle.standardOutput.write(out)
    FileHandle.standardOutput.write(Data("\n".utf8))
}

switch args[1] {
case "write":
    do { try HostArchive(defaults: defaults).save(hosts()) } catch { fail("HostArchive.save: \(error)") }
    for (id, snap) in spec.layout ?? [:] {
        guard let raw = snap.any as? [String: Any] else { fail("layout of \(id) is not an object") }
        if !layouts.save(hostID: uuid(id), snapshot: raw) { fail("HostLayoutStore.save refused the page snapshot of \(id)") }
    }
    for (id, allow) in spec.cookies ?? [:] {
        let c = BrowserCookieSettings(host: uuid(id), defaults: defaults)
        c.allowThirdParty = allow
    }
    for (id, list) in spec.zoom ?? [:] {
        let z = BrowserZoomSettings(host: uuid(id), defaults: defaults)
        var prefs = z.prefs
        for e in list { prefs.set(e.level, for: e.site) }
        z.prefs = prefs
    }
    for (id, list) in spec.history ?? [:] {
        let h = BrowserHistorySettings(host: uuid(id), defaults: defaults)
        var visits = h.visits
        for v in list { visits.record(url: v.url, title: v.title, at: v.at) }
        h.visits = visits
    }
    for (id, n) in spec.notify ?? [:] { notifyWrite(defaults, uuid(id), needsYou: n.needsYou, done: n.done) }
    defaults.synchronize()
    emit(["written": true, "notifyStore": notifyStorePresent])
case "dump":
    let archive = HostArchive(defaults: defaults)
    var perHost: [String: Any] = [:]
    for h in spec.hosts {
        let id = uuid(h.id)
        var one: [String: Any] = [
            "cookiesAllowThirdParty": BrowserCookieSettings(host: id, defaults: defaults).allowThirdParty,
            "zoom": encoded(BrowserZoomSettings(host: id, defaults: defaults).prefs),
            "history": encoded(BrowserHistorySettings(host: id, defaults: defaults).visits.ranked()),
            "layout": layouts.record(hostID: id) ?? NSNull(),
            "layoutBootstrap": layouts.bootstrapJSON(hostID: id),
            // What LoomWindow injects at document start (titlebar values are display-only).
            "bootstrapScript": layoutBootstrap(hostID: id, layouts: layouts, hosts: archive.hosts,
                                                connected: Set((spec.connectedHosts ?? []).map(uuid))),
        ]
        one["notify"] = notifyDump(defaults, id)
        perHost[h.id] = one
    }
    emit([
        "hosts": encoded(archive.hosts),
        "hostsLoadError": archive.loadError ?? NSNull(),
        "hostsRecoveryNotice": archive.recoveryNotice ?? NSNull(),
        "perHost": perHost,
        "shellCaps": ShellCapability.all,
        "notifyStore": notifyStorePresent,
    ])
case "adopt":
    var out: [String: Any] = [:]
    for (id, p) in spec.proposal ?? [:] { out[id] = notifyAdopt(defaults, uuid(id), needsYou: p.needsYou, done: p.done) }
    defaults.synchronize()
    emit(["adopted": out, "notifyStore": notifyStorePresent])
default:
    fail("unknown command \(args[1])")
}
