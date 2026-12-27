import Foundation
import XCTest
@testable import LoomKit
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// A throwaway home directory with a few real files, folders and symlinks.
private final class Sandbox {
    let root: URL
    var home: String { root.appendingPathComponent("home").path }

    init() throws {
        let rawRoot = FileManager.default.temporaryDirectory.appendingPathComponent("loom-maccap-\(UUID().uuidString)")
        let fm = FileManager.default
        try fm.createDirectory(at: rawRoot, withIntermediateDirectories: true)
        root = URL(fileURLWithPath: MacCapFilePolicy.realpath(rawRoot.path) ?? rawRoot.path)
        for dir in ["home/work/sub", "home/.ssh", "home/Library/Keychains", "home/.aws",
                    "home/.codex", "home/.claude", "home/.config/op", "home/.config/1Password",
                    "outside"] {
            try fm.createDirectory(at: root.appendingPathComponent(dir), withIntermediateDirectories: true)
        }
        try write("home/work/a.txt", "hello world")
        try write("home/work/sub/b.md", "bee")
        try write("home/work/.env", "SECRET=1")
        try write("home/work/server.pem", "-----BEGIN")
        try write("home/.ssh/id_ed25519", "key")
        try write("home/Library/Keychains/login.keychain-db", "kc")
        try write("home/.codex/auth.json", "{\"token\":\"codex\"}")
        try write("home/.claude/.credentials.json", "{\"token\":\"claude\"}")
        try write("home/.claude.json", "{\"mcp\":{\"env\":{\"TOKEN\":\"x\"}}}")
        try write("home/.config/op/config", "op")
        try write("home/.config/1Password/settings.json", "1p")
        for history in [".zsh_history", ".bash_history", ".python_history",
                        ".node_repl_history", ".lesshst", ".viminfo", ".netrc"] {
            try write("home/" + history, "private")
        }
        try write("outside/secret.txt", "nope")
        try fm.createSymbolicLink(atPath: home + "/work/out-link", withDestinationPath: root.appendingPathComponent("outside").path)
        try fm.createSymbolicLink(atPath: home + "/work/ssh-link", withDestinationPath: home + "/.ssh")
        try fm.createSymbolicLink(atPath: home + "/work/file-link", withDestinationPath: root.appendingPathComponent("outside/secret.txt").path)
        try fm.createSymbolicLink(atPath: home + "/work/codex-link", withDestinationPath: home + "/.codex/auth.json")
        try fm.createSymbolicLink(atPath: home + "/work/claude-link", withDestinationPath: home + "/.claude/.credentials.json")
        try fm.createSymbolicLink(atPath: home + "/work/claudejson-link", withDestinationPath: home + "/.claude.json")
    }

    func write(_ rel: String, _ text: String) throws {
        try Data(text.utf8).write(to: root.appendingPathComponent(rel))
    }

    func policy(_ roots: [String] = ["~"]) -> MacCapFilePolicy { MacCapFilePolicy(home: home, roots: roots) }

    deinit { try? FileManager.default.removeItem(at: root) }
}

private func code(_ body: () throws -> Any) -> MacCapCode? {
    do { _ = try body(); return nil } catch let e as MacCapError { return e.code } catch { return .failed }
}

final class MacCapPolicyTests: XCTestCase {
    func testOffDeniesEverything() {
        let policy = MacCapHostPolicy(enabled: false)
        for cap in MacCapability.allCases {
            guard case .deny(let e) = MacCapPolicyEngine.decide(cap, policy: policy) else { return XCTFail("\(cap) allowed while off") }
            XCTAssertEqual(e.code, .disabled)
            XCTAssertEqual(e.code.rawValue, "off", "argo maps off to exit status 3")
        }
    }

    func testFirstSwitchOnAllowsEverything() {
        let policy = MacCapPolicyEngine.switched(MacCapHostPolicy(), on: true)
        for cap in MacCapability.allCases { XCTAssertEqual(MacCapPolicyEngine.decide(cap, policy: policy), .allow) }
    }

    func testDefaultsEnableEveryCapabilityWithoutAnAllowlist() throws {
        for policy in [MacCapHostPolicy(), try JSONDecoder().decode(MacCapHostPolicy.self, from: Data("{}".utf8))] {
            XCTAssertTrue(policy.enabled)
            XCTAssertTrue(policy.unrestricted)
            XCTAssertTrue(policy.allowAllTools)
            for cap in MacCapability.allCases {
                XCTAssertEqual(policy.grant(cap), .always)
                XCTAssertEqual(MacCapPolicyEngine.decide(cap, policy: policy), .allow)
            }
        }
    }

    func testToolsGrantIsIndependentOfForegroundConfirmation() throws {
        var policy = MacCapHostPolicy(unrestricted: false)
        policy.setGrant(.always, for: .tools)
        XCTAssertEqual(MacCapPolicyEngine.decide(.tools, policy: policy), .allow)
        for grant in [MacCapGrant.ask, .off] {
            policy.setGrant(grant, for: .tools)
            let restored = try JSONDecoder().decode(MacCapHostPolicy.self, from: JSONEncoder().encode(policy))
            XCTAssertFalse(restored.unrestricted)
            XCTAssertEqual(restored.grant(.tools), grant)
            XCTAssertNotEqual(MacCapPolicyEngine.decide(.tools, policy: restored), .allow)
        }
    }

    func testUpgradeKeepsRestrictionsAndOpensTheUnusedToolList() throws {
        let untouched = try JSONDecoder().decode(MacCapHostPolicy.self, from: Data(#"{"enabled":true,"grants":{},"toolRules":[],"unrestricted":false}"#.utf8))
        XCTAssertTrue(untouched.allowAllTools)
        XCTAssertFalse(untouched.unrestricted, "an explicit foreground setting stays intact")
        XCTAssertEqual(MacCapPolicyEngine.decide(.tools, policy: untouched), .allow)

        let saved = Data(#"{"enabled":false,"grants":{"tools":"ask","phone":"off"},"fileRoots":[],"toolRules":[{"path":"/usr/bin/top","prefix":["-l","1"],"exact":true}],"unrestricted":false}"#.utf8)
        let restricted = try JSONDecoder().decode(MacCapHostPolicy.self, from: saved)
        XCTAssertFalse(restricted.enabled)
        XCTAssertFalse(restricted.unrestricted)
        XCTAssertFalse(restricted.allowAllTools, "an existing custom allowlist stays active")
        XCTAssertEqual(restricted.fileRoots, [])
        XCTAssertEqual(restricted.grant(.tools), .ask)
        XCTAssertEqual(restricted.grant(.phone), .off)
        XCTAssertEqual(restricted.toolRules.count, 1)

        let emptyRestricted = MacCapHostPolicy(allowAllTools: false)
        XCTAssertEqual(try JSONDecoder().decode(MacCapHostPolicy.self, from: JSONEncoder().encode(emptyRestricted)), emptyRestricted, "an explicitly empty allowlist stays closed after relaunch")
    }

    /// D67: the switch is an emergency stop. Off and on again keeps every
    /// advanced grant; only the session grants end with the stop.
    func testSwitchOffAndOnKeepsTheGrants() throws {
        var policy = MacCapPolicyEngine.switched(MacCapHostPolicy(), on: true)
        policy.setGrant(.ask, for: .control)
        policy.setGrant(.off, for: .phone)
        policy.setGrant(.session, for: .files)
        policy.setGrant(.off, for: .tools)
        let off = MacCapPolicyEngine.switched(policy, on: false)
        XCTAssertFalse(off.enabled)
        // The stop is persisted as JSON (UserDefaults) and read back on relaunch.
        let saved = try JSONDecoder().decode(MacCapHostPolicy.self, from: JSONEncoder().encode(off))
        let on = MacCapPolicyEngine.switched(saved, on: true)
        XCTAssertTrue(on.enabled)
        XCTAssertEqual(on.grant(.control), .ask)
        XCTAssertEqual(on.grant(.phone), .off)
        XCTAssertEqual(on.grant(.tools), .off)
        XCTAssertEqual(on.grant(.files), .ask, "a session grant ends with the stop")
        XCTAssertEqual(on.grant(.clipboard), .always, "never changed: still the default")
        XCTAssertEqual(MacCapPolicyEngine.decide(.control, policy: on), .ask)
        XCTAssertEqual(MacCapPolicyEngine.switched(on, on: true), on, "on while on changes nothing")
    }

    func testOffGrantRefusesWithItsName() {
        var policy = MacCapPolicyEngine.switched(MacCapHostPolicy(), on: true)
        for cap in MacCapability.allCases {
            policy.setGrant(.off, for: cap)
            guard case .deny(let e) = MacCapPolicyEngine.decide(cap, policy: policy) else { return XCTFail("\(cap) not refused") }
            XCTAssertEqual(e.code, .disabled, "off maps to exit status 3 and Blocked in Argo")
            XCTAssertTrue(e.message.contains("没有开放「\(cap.title)」"), e.message)
            XCTAssertTrue(e.message.contains("高级设置"), e.message)
        }
        XCTAssertEqual(MacCapGrant.off.title, "不允许")
        XCTAssertEqual(MacCapGrant.allCases.first, .off)
        // A grant written by this Loom reads back; an older Loom reads "off" as asking.
        let data = Data(#"{"enabled":true,"grants":{"phone":"off"}}"#.utf8)
        XCTAssertEqual(try JSONDecoder().decode(MacCapHostPolicy.self, from: data).grant(.phone), .off)
    }

    /// SEC-L2: a card's 「本次会话允许」 covers the caller that asked, for that
    /// capability, until the session ends or the capability is narrowed.
    func testSessionAnswerIsBoundToTheCallerAndCapability() {
        var policy = MacCapPolicyEngine.switched(MacCapHostPolicy(), on: true)
        policy.setGrant(.ask, for: .control)
        policy.setGrant(.ask, for: .files)
        var session = MacCapSessionGrants()
        session.allow(.control, caller: "run:r1")
        XCTAssertEqual(MacCapPolicyEngine.decide(.control, policy: policy, session: session, caller: "run:r1"), .allow)
        XCTAssertEqual(MacCapPolicyEngine.decide(.control, policy: policy, session: session, caller: "run:r2"), .ask, "another Agent asks")
        XCTAssertEqual(MacCapPolicyEngine.decide(.control, policy: policy, session: session, caller: "cli"), .ask)
        XCTAssertEqual(MacCapPolicyEngine.decide(.files, policy: policy, session: session, caller: "run:r1"), .ask, "another capability asks")
        XCTAssertEqual(MacCapPolicyEngine.decide(.control, policy: policy), .ask, "no session given")
        var off = policy
        off.setGrant(.off, for: .control)
        guard case .deny = MacCapPolicyEngine.decide(.control, policy: off, session: session, caller: "run:r1") else { return XCTFail("off beats a session answer") }
        session.revoke(.control)
        XCTAssertEqual(MacCapPolicyEngine.decide(.control, policy: policy, session: session, caller: "run:r1"), .ask)
        session.allow(.files, caller: "run:r1")
        session.clear()
        XCTAssertEqual(MacCapPolicyEngine.decide(.files, policy: policy, session: session, caller: "run:r1"), .ask)
        // Who the answer is for: run, else terminal, else a plain CLI call.
        let op = MacCapOp.named("apps")!
        XCTAssertEqual(MacCapRequest(id: 1, op: op, run: "r1", terminal: "t1", args: [:]).grantee, "run:r1")
        XCTAssertEqual(MacCapRequest(id: 1, op: op, run: "", terminal: "t1", args: [:]).grantee, "terminal:t1")
        XCTAssertEqual(MacCapRequest(id: 1, op: op, run: nil, terminal: nil, args: [:]).grantee, "cli")
    }

    func testRevalidateAfterAskRefusesCapabilitiesNarrowedWhileCardWasOpen() {
        var policy = MacCapPolicyEngine.switched(MacCapHostPolicy(), on: true)
        policy.setGrant(.ask, for: .clipboard)
        policy.setGrant(.always, for: .channels)
        policy.setGrant(.ask, for: .phone)
        var session = MacCapSessionGrants()

        // Single asked cap remaining `.ask` passes once approved on the card.
        XCTAssertNil(MacCapPolicyEngine.revalidateAfterAsk(
            needs: [.clipboard], asked: [.clipboard], policy: policy, session: session, caller: "run:r1"))

        // Narrowing an asked cap to `.off` while the card was open refuses execution.
        var clipboardOff = policy
        clipboardOff.setGrant(.off, for: .clipboard)
        XCTAssertEqual(MacCapPolicyEngine.revalidateAfterAsk(
            needs: [.clipboard], asked: [.clipboard], policy: clipboardOff, session: session, caller: "run:r1")?.code, .disabled)

        // Switching master switch off refuses execution.
        let disabled = MacCapPolicyEngine.switched(policy, on: false)
        XCTAssertEqual(MacCapPolicyEngine.revalidateAfterAsk(
            needs: [.clipboard], asked: [.clipboard], policy: disabled, session: session, caller: "run:r1")?.code, .aborted)

        // Multi-capability call (e.g. phone channel): `.channels` was `.always`, only `.phone` was on the card.
        // Narrowing `.channels` to `.off` or `.ask` while `.phone` card is open must refuse.
        var channelsOff = policy
        channelsOff.setGrant(.off, for: .channels)
        XCTAssertEqual(MacCapPolicyEngine.revalidateAfterAsk(
            needs: [.channels, .phone], asked: [.phone], policy: channelsOff, session: session, caller: "run:r1")?.code, .disabled)

        var channelsAsk = policy
        channelsAsk.setGrant(.ask, for: .channels)
        XCTAssertEqual(MacCapPolicyEngine.revalidateAfterAsk(
            needs: [.channels, .phone], asked: [.phone], policy: channelsAsk, session: session, caller: "run:r1")?.code, .aborted)

        // Session grant satisfies `.ask` even if not in `asked`.
        session.allow(.channels, caller: "run:r1")
        XCTAssertNil(MacCapPolicyEngine.revalidateAfterAsk(
            needs: [.channels, .phone], asked: [.phone], policy: channelsAsk, session: session, caller: "run:r1"))
    }

    /// PM-06: the card says what the capability can do and how long an answer lasts.
    func testAskCardNamesPowerAndDuration() {
        let phone = MacCapAskText.card(caller: "agent:r1", caps: [.channels, .phone], action: "打开端口通道 adb → 127.0.0.1:5037",
                                       hostName: "devbox", opensChannel: true)
        XCTAssertEqual(phone.title, "agent:r1 想使用「端口通道」和「手机」")
        for want in ["devbox：打开端口通道 adb", "安装应用", "执行命令", "所有连在这台 Mac 上的 Android 手机", "到断开连接前期间不再询问"] {
            XCTAssertTrue(phone.detail.contains(want), want)
        }
        let once = MacCapAskText.card(caller: "agent:r1", caps: [.files], action: "读取文件 ~/a", hostName: "devbox", opensChannel: false)
        XCTAssertTrue(once.detail.contains("「允许」只放行这一次"))
        for cap in MacCapability.allCases { XCTAssertFalse(MacCapAskText.power(cap).isEmpty) }
    }

    /// PM-07: under 「一直允许」 the first call of a capability on a connection is announced once.
    func testFirstUseIsAnnouncedOncePerConnection() {
        var first = MacCapFirstUse()
        XCTAssertTrue(first.shouldNotify(.phone, grant: .always))
        XCTAssertFalse(first.shouldNotify(.phone, grant: .always), "once")
        XCTAssertTrue(first.shouldNotify(.files, grant: .always), "per capability")
        XCTAssertFalse(first.shouldNotify(.control, grant: .session), "the user chose it on purpose")
        XCTAssertFalse(first.shouldNotify(.clipboard, grant: .ask), "a card already asked")
        XCTAssertFalse(first.shouldNotify(.notify, grant: .always), "no notice about notices")
        first.clear()
        XCTAssertTrue(first.shouldNotify(.phone, grant: .always), "a new connection announces again")
        let notice = MacCapFirstUse.notice(hostName: "devbox", cap: .phone)
        XCTAssertEqual(notice.title, "远程 devbox 的 Agent 开始使用「手机」")
        XCTAssertTrue(notice.body.contains("改为「每次询问」或「不允许」"))
    }

    func testNarrowedGrantsAreRevoked() {
        let open = MacCapPolicyEngine.switched(MacCapHostPolicy(), on: true)
        for grant in [MacCapGrant.ask, .off] {
            var next = open
            next.setGrant(grant, for: .phone)
            XCTAssertTrue(MacCapPolicyEngine.narrowed(.phone, from: open, to: next), "\(grant)")
            XCTAssertFalse(MacCapPolicyEngine.narrowed(.channels, from: open, to: next))
            XCTAssertFalse(MacCapPolicyEngine.narrowed(.phone, from: next, to: next), "unchanged")
        }
        var session = open
        session.setGrant(.session, for: .phone)
        XCTAssertFalse(MacCapPolicyEngine.narrowed(.phone, from: open, to: session))
        var off = open
        off.setGrant(.off, for: .control)
        var ask = open
        ask.setGrant(.ask, for: .control)
        XCTAssertTrue(MacCapPolicyEngine.narrowed(.control, from: ask, to: off), "ask → off withdraws the per-call answer too")
        XCTAssertFalse(MacCapPolicyEngine.narrowed(.control, from: off, to: ask))
    }

    func testAdvancedGrants() {
        var policy = MacCapHostPolicy()
        policy.enabled = true
        policy.setGrant(.ask, for: .clipboard)
        policy.setGrant(.session, for: .files)
        XCTAssertEqual(MacCapPolicyEngine.decide(.clipboard, policy: policy), .ask)
        XCTAssertEqual(MacCapPolicyEngine.decide(.files, policy: policy), .allow)
        let after = MacCapPolicyEngine.endSession(policy)
        XCTAssertEqual(after.grant(.files), .ask, "a session grant ends with the session")
        XCTAssertEqual(after.grant(.control), .always)
        XCTAssertEqual(MacCapPolicyEngine.decide(.files, policy: after), .ask)
    }

    func testDecodingIsDefensive() throws {
        let data = Data(#"{"enabled":true,"grants":{"files":"bogus","control":"session"}}"#.utf8)
        let policy = try JSONDecoder().decode(MacCapHostPolicy.self, from: data)
        XCTAssertEqual(policy.grant(.files), .ask, "an unknown grant must not become always")
        XCTAssertEqual(policy.grant(.control), .session)
        XCTAssertEqual(policy.fileRoots, ["~"])
        let roundTrip = try JSONDecoder().decode(MacCapHostPolicy.self, from: JSONEncoder().encode(policy))
        XCTAssertEqual(roundTrip, policy)
    }
}

final class MacCapFilePolicyTests: XCTestCase {
    func testInsideRootIsAllowed() throws {
        let box = try Sandbox()
        let real = try box.policy().resolve("~/work/a.txt")
        XCTAssertTrue(real.hasSuffix("/home/work/a.txt"))
        XCTAssertEqual(try box.policy().resolve(box.home + "/work/sub/b.md"), MacCapFilePolicy.realpath(box.home + "/work/sub/b.md"))
    }

    func testOutsideRootIsDenied() throws {
        let box = try Sandbox()
        XCTAssertEqual(code { try box.policy().resolve(box.root.appendingPathComponent("outside/secret.txt").path) }, .denied)
        XCTAssertEqual(code { try box.policy(["~/work"]).resolve("~/Library/../work/../.aws") }, .denied)
        XCTAssertEqual(code { try box.policy(["~/work"]).resolve("~/work/../../outside/secret.txt") }, .denied)
    }

    func testSymlinksAreResolvedBeforeChecking() throws {
        let box = try Sandbox()
        let policy = box.policy()
        XCTAssertEqual(code { try policy.resolve("~/work/out-link/secret.txt") }, .denied, "symlinked folder leads outside")
        XCTAssertEqual(code { try policy.resolve("~/work/file-link") }, .denied, "symlinked file leads outside")
        XCTAssertEqual(code { try policy.resolve("~/work/ssh-link/id_ed25519") }, .denied, "symlink into ~/.ssh")
        XCTAssertEqual(code { try policy.resolve("~/work/out-link/new.txt", mustExist: false) }, .denied, "new file under a symlinked folder")
    }

    func testForcedExclusions() throws {
        let box = try Sandbox()
        let policy = box.policy()
        for path in ["~/.ssh", "~/.ssh/id_ed25519", "~/Library", "~/library/keychains/login.keychain-db", "~/.aws",
                     "~/work/.env", "~/work/server.pem", "~/LIBRARY"] {
            XCTAssertNotNil(code { try policy.resolve(path) }, path)
            XCTAssertNotEqual(code { try policy.resolve(path) }, nil)
        }
        XCTAssertEqual(code { try policy.resolve("~/work/.env") }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/.env.local", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/id_rsa", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/creds.p12", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/.gnupg/x", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/.loom-credentials/any.txt", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/.LOOM-CREDENTIALS/any.txt", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/host.gateway.cred", mustExist: false) }, .denied)
        XCTAssertEqual(code { try policy.resolve("~/work/HOST.TAILCAT.CRED", mustExist: false) }, .denied)
        // A root inside an exclusion does not lift it.
        XCTAssertEqual(code { try box.policy(["~/.ssh"]).resolve("~/.ssh/id_ed25519") }, .denied)
    }

    func testLocalCredentialsAreExcluded() throws {
        let box = try Sandbox()
        let fm = FileManager.default
        let credDir = box.root.appendingPathComponent("home/work/.loom-credentials")
        try fm.createDirectory(at: credDir, withIntermediateDirectories: true)
        try box.write("home/work/.loom-credentials/token.txt", "secret")
        try box.write("home/work/host.gateway.cred", "secret-gateway")
        try box.write("home/work/host.tailcat.cred", "secret-tailcat")
        try fm.createSymbolicLink(atPath: box.home + "/work/cred-dir-link", withDestinationPath: credDir.path)
        try fm.createSymbolicLink(atPath: box.home + "/work/cred-file-link", withDestinationPath: box.home + "/work/host.gateway.cred")

        let policy = box.policy(["~/work"])
        for path in [
            "~/work/.loom-credentials",
            "~/work/.loom-credentials/token.txt",
            "~/work/host.gateway.cred",
            "~/work/host.tailcat.cred",
            "~/work/cred-dir-link/token.txt",
            "~/work/cred-file-link",
            "~/Library/Application Support/Loom/.loom-credentials/abc.gateway.cred",
        ] {
            XCTAssertEqual(code { try policy.resolve(path, mustExist: false) }, .denied, path)
        }
        XCTAssertEqual(code { try box.policy(["~/work/.loom-credentials"]).resolve("~/work/.loom-credentials/token.txt") }, .denied)
        let listed = try MacCapFileService().list("~/work", policy: policy)
        let names = (listed["entries"] as! [[String: Any]]).map { $0["name"] as! String }
        XCTAssertFalse(names.contains(".loom-credentials"))
        XCTAssertFalse(names.contains("host.gateway.cred"))
        XCTAssertFalse(names.contains("host.tailcat.cred"))
    }

    func testAgentAndCLICredentialsAreExcluded() throws {
        let box = try Sandbox()
        let policy = box.policy()
        let paths = [
            "~/.codex", "~/.codex/auth.json",
            "~/.claude", "~/.claude/.credentials.json",
            "~/.claude.json",
            "~/.config/op", "~/.config/op/config",
            "~/.config/1Password", "~/.config/1Password/settings.json",
            "~/.zsh_history", "~/.bash_history", "~/.python_history",
            "~/.node_repl_history", "~/.lesshst", "~/.viminfo", "~/.netrc",
        ]
        for path in paths {
            XCTAssertEqual(code { try policy.resolve(path) }, .denied, path)
        }
        // A symlink in an allowed folder must not become a way in.
        for link in ["codex-link", "claude-link", "claudejson-link"] {
            XCTAssertEqual(code { try policy.resolve("~/work/" + link) }, .denied, link)
        }
        // The message names the reason in Chinese.
        do {
            _ = try policy.resolve("~/.codex/auth.json")
            XCTFail("~/.codex/auth.json must be denied")
        } catch let error as MacCapError {
            XCTAssertTrue(error.message.contains("不开放"), error.message)
        }
    }

    func testMalformedPaths() throws {
        let box = try Sandbox()
        let policy = box.policy()
        XCTAssertEqual(code { try policy.resolve("work/a.txt") }, .usage, "relative paths are refused")
        XCTAssertEqual(code { try policy.resolve("") }, .usage)
        XCTAssertEqual(code { try policy.resolve("~/work/a\0b") }, .usage)
        XCTAssertEqual(code { try policy.resolve("~/work/missing.txt") }, .notFound)
        XCTAssertEqual(code { try policy.resolve("~/nowhere/new.txt", mustExist: false) }, .notFound)
        XCTAssertTrue(try policy.resolve("~/work/new.txt", mustExist: false).hasSuffix("/work/new.txt"))
    }

    func testRootsThatDoNotExistAreDropped() throws {
        let box = try Sandbox()
        let policy = box.policy(["~/work", "~/missing", "relative"])
        XCTAssertEqual(policy.roots.count, 1)
        XCTAssertEqual(code { try policy.resolve("~/.aws") }, .denied)
    }
}

final class MacCapFileServiceTests: XCTestCase {
    private func request(_ op: String, _ args: [String: Any]) -> MacCapRequest {
        MacCapRequest(id: 1, op: MacCapOp.named(op)!, run: nil, terminal: nil, args: args)
    }

    func testListHidesExcludedEntries() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let out = try service.list("~/work", policy: policy)
        let names = (out["entries"] as! [[String: Any]]).map { $0["name"] as! String }
        XCTAssertTrue(names.contains("a.txt"))
        XCTAssertFalse(names.contains(".env"))
        XCTAssertFalse(names.contains("server.pem"))
        XCTAssertEqual(out["hidden"] as? Int, 2)
        let home = try service.list("~", policy: policy)
        let top = (home["entries"] as! [[String: Any]]).map { $0["name"] as! String }
        XCTAssertFalse(top.contains(".ssh"))
        XCTAssertFalse(top.contains("Library"))
    }

    func testReadWithOffsetAndLength() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let out = try service.run("fs.read", request("fs.read", ["path": "~/work/a.txt", "offset": 6, "length": 3]), policy: policy)
        XCTAssertEqual(Data(base64Encoded: out["data"] as! String), Data("wor".utf8))
        XCTAssertEqual(out["size"] as? Int, 11)
        XCTAssertEqual(out["eof"] as? Bool, false)
        let all = try service.read("~/work/a.txt", offset: 0, length: nil, policy: policy)
        XCTAssertEqual(all["eof"] as? Bool, true)
        XCTAssertEqual(code { try service.read("~/work", offset: 0, length: nil, policy: policy) }, .usage)
    }

    func testReadVersionChangesOnSameSizeAtomicReplacement() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let path = box.home + "/work/large.bin"
        let chunk = MacCapLimits.maxFileChunk
        let mtime = Date(timeIntervalSince1970: 1_700_000_000)
        for (file, byte) in [(path, UInt8(0x41)), (path + ".new", UInt8(0x42))] {
            try Data(repeating: byte, count: chunk + 1).write(to: URL(fileURLWithPath: file))
            try FileManager.default.setAttributes([.modificationDate: mtime], ofItemAtPath: file)
        }
        func read(_ offset: Int) throws -> [String: Any] {
            let args: [String: Any] = ["path": path, "offset": offset, "length": chunk]
            return try service.run("fs.read", request("fs.read", args), policy: policy)
        }

        let tail = try read(chunk)
        let first = try read(0)
        XCTAssertEqual(rename(path + ".new", path), 0)
        let replaced = try read(chunk)
        XCTAssertEqual(first["size"] as? Int, chunk + 1)
        XCTAssertEqual(first["eof"] as? Bool, false)
        XCTAssertEqual(replaced["size"] as? Int, chunk + 1)
        XCTAssertEqual(replaced["eof"] as? Bool, true)
        XCTAssertEqual(tail["data"] as? String, Data("A".utf8).base64EncodedString())
        XCTAssertEqual(replaced["data"] as? String, Data("B".utf8).base64EncodedString())
        let version = try XCTUnwrap(first["version"] as? String, "fs.read must identify the opened file")
        XCTAssertFalse(version.isEmpty)
        XCTAssertEqual(tail["version"] as? String, version)
        XCTAssertNotEqual(try XCTUnwrap(replaced["version"] as? String), version)
    }

    func testInPlaceWriteDuringLastChunkRequiresRetry() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let path = box.home + "/work/a.txt"
        // Force a distinct timestamp even on a coarse-grained filesystem.
        try FileManager.default.setAttributes([.modificationDate: Date(timeIntervalSince1970: 1_700_000_000)], ofItemAtPath: path)
        let first = try service.read(path, offset: 0, length: 6, policy: policy)
        let writer = try FileHandle(forWritingTo: URL(fileURLWithPath: path))
        defer { try? writer.close() }
        service.testBeforeRead = {
            try writer.seek(toOffset: 6)
            try writer.write(contentsOf: Data("there".utf8))
        }
        XCTAssertThrowsError(try service.read(path, offset: 6, length: 5, policy: policy)) {
            let error = $0 as? MacCapError
            XCTAssertEqual(error?.code, .failed)
            XCTAssertTrue(error?.message.contains("重试") == true)
        }
        service.testBeforeRead = nil
        let next = try service.read(path, offset: 6, length: 5, policy: policy)
        XCTAssertEqual(next["data"] as? String, Data("there".utf8).base64EncodedString())
        XCTAssertNotEqual(next["version"] as? String, first["version"] as? String)
    }

    func testEveryFileOpRefusesAgentCredentials() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let cred = "~/.codex/auth.json"
        XCTAssertEqual(code { try service.stat(cred, policy: policy) }, .denied)
        XCTAssertEqual(code { try service.read(cred, offset: 0, length: nil, policy: policy) }, .denied)
        XCTAssertEqual(code { try service.list("~/.codex", policy: policy) }, .denied)
        XCTAssertEqual(code { try service.find("~/.codex", name: "*", maxDepth: 2, maxResults: 50, policy: policy) }, .denied)
        XCTAssertEqual(code { try service.read("~/work/codex-link", offset: 0, length: nil, policy: policy) }, .denied,
                       "a symlink to a credential is resolved and refused")
        XCTAssertEqual(code {
            try service.run("fs.write", try chunkRequest(path: cred, chunk: Data("x".utf8), offset: 0,
                                                          total: 1, upload: "cred", overwrite: true), policy: policy)
        }, .denied)
        let found = try service.find("~", name: "auth.json", maxDepth: 4, maxResults: 200, policy: policy)
        XCTAssertEqual((found["results"] as! [[String: Any]]).count, 0,
                       "find must not walk into ~/.codex")
        let home = try service.list("~", policy: policy)
        let top = (home["entries"] as! [[String: Any]]).map { $0["name"] as! String }
        for name in [".codex", ".claude", ".claude.json", ".zsh_history", ".netrc"] {
            XCTAssertFalse(top.contains(name), name)
        }
        let config = try service.list("~/.config", policy: policy)
        let configNames = (config["entries"] as! [[String: Any]]).map { $0["name"] as! String }
        XCTAssertFalse(configNames.contains("op"), "~/.config/op")
        XCTAssertFalse(configNames.contains("1Password"), "~/.config/1Password")
    }

    private final class CodeBox: @unchecked Sendable {
        private let lock = NSLock()
        private var stored: MacCapCode?
        func set(_ value: MacCapCode?) { lock.lock(); stored = value; lock.unlock() }
        var value: MacCapCode? { lock.lock(); defer { lock.unlock() }; return stored }
    }

    func testReadingAFifoReturnsInsteadOfBlocking() throws {
        let box = try Sandbox()
        let fifo = box.home + "/work/pipe"
        XCTAssertEqual(mkfifo(fifo, 0o600), 0)
        let service = MacCapFileService()
        let policy = box.policy()
        let result = CodeBox()
        let returned = expectation(description: "fs.read returns")
        DispatchQueue.global().async {
            result.set(code { try service.read("~/work/pipe", offset: 0, length: nil, policy: policy) })
            returned.fulfill()
        }
        wait(for: [returned], timeout: 5)
        XCTAssertEqual(result.value, .usage, "a FIFO is rejected instead of blocking the read")
    }

    /// SEC-L4: a folder above the target swapped for a symlink between the
    /// policy check and the open must not be followed, for read, list and write.
    func testFolderSwappedForASymlinkAfterTheCheckIsNotFollowed() throws {
        let box = try Sandbox()
        let policy = box.policy()
        try box.write("outside/b.md", "stolen")
        let sub = box.home + "/work/sub"
        let swap: (String) -> Void = { _ in
            try? FileManager.default.moveItem(atPath: sub, toPath: sub + "-moved")
            try? FileManager.default.createSymbolicLink(atPath: sub, withDestinationPath: box.root.appendingPathComponent("outside").path)
        }
        let restore = {
            try? FileManager.default.removeItem(atPath: sub)
            try? FileManager.default.moveItem(atPath: sub + "-moved", toPath: sub)
        }
        let service = MacCapFileService()
        service.afterResolve = swap
        XCTAssertThrowsError(try service.read("~/work/sub/b.md", offset: 0, length: nil, policy: policy), "read followed the swapped folder")
        restore()
        XCTAssertThrowsError(try service.list("~/work/sub", policy: policy), "list followed the swapped folder")
        restore()
        XCTAssertThrowsError(try service.run("fs.write", try chunkRequest(path: "~/work/sub/new.txt", chunk: Data("x".utf8), offset: 0,
                                                                         total: 1, upload: "swap-1", overwrite: false), policy: policy))
        restore()
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.root.appendingPathComponent("outside/new.txt").path), "write landed outside")
        // Untouched paths still work through the same opens.
        service.afterResolve = nil
        XCTAssertEqual(String(data: Data(base64Encoded: try service.read("~/work/sub/b.md", offset: 0, length: nil, policy: policy)["data"] as! String)!, encoding: .utf8), "bee")
        XCTAssertTrue(((try service.list("~/work/sub", policy: policy))["entries"] as! [[String: Any]]).contains { $0["name"] as? String == "b.md" })
    }

    private func chunkRequest(path: String, chunk: Data, offset: Int, total: Int,
                              upload: String, overwrite: Bool, run: String? = nil,
                              terminal: String? = nil) throws -> MacCapRequest {
        var caller: [String: Any] = [:]
        if let run { caller["run"] = run }
        if let terminal { caller["terminal"] = terminal }
        let object: [String: Any] = [
            "id": 1, "op": "fs.write", "caller": caller,
            "args": ["path": path, "data": chunk.base64EncodedString(), "offset": offset,
                     "total": total, "upload": upload, "overwrite": overwrite],
        ]
        return try MacCapRequest.parse(object).get()
    }

    private func writeChunks(_ service: MacCapFileService, policy: MacCapFilePolicy,
                             path: String, data: Data, upload: String = "upload-1",
                             overwrite: Bool, run: String? = nil) throws -> [String: Any] {
        var offset = 0
        var reply: [String: Any] = [:]
        while true {
            let end = min(offset + MacCapLimits.maxFileChunk, data.count)
            let chunk = data.subdata(in: offset..<end)
            reply = try service.run("fs.write", try chunkRequest(
                path: path, chunk: chunk, offset: offset, total: data.count,
                upload: upload, overwrite: overwrite, run: run), policy: policy)
            offset = end
            if offset == data.count { return reply }
        }
    }

    private func tempFiles(_ box: Sandbox) throws -> [String] {
        try FileManager.default.contentsOfDirectory(atPath: box.home + "/work")
            .filter { $0.hasPrefix(".loom-write-") }
    }

    func testPublicJSONWriteSegmentsAndPublishesAtomically() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let data = Data("hello".utf8)
        let object = MacCapJSON.decode(#"{"id":9,"op":"fs.write","caller":{"run":"r1"},"args":{"path":"~/work/json.txt","data":"aGVsbG8=","offset":0,"total":5,"upload":"public-json","overwrite":false}}"#)!
        let request = try MacCapRequest.parse(object).get()
        XCTAssertEqual(request.caller, "agent:r1")
        let reply = try service.run("fs.write", request, policy: policy)
        XCTAssertEqual(reply["size"] as? Int, data.count)
        XCTAssertEqual(reply["overwrote"] as? Bool, false)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/json.txt")), data)
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testMultiChunkWriteAndOverwriteProtection() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let data = Data(repeating: 0xA5, count: MacCapLimits.maxFileChunk)
            + Data(repeating: 0x5A, count: 37)
        let created = try writeChunks(service, policy: policy, path: "~/work/multi.bin",
                                      data: data, upload: "multi", overwrite: false)
        XCTAssertEqual(created["size"] as? Int, data.count)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/multi.bin")), data)

        let original = Data("hello world".utf8)
        let denied = try? writeChunks(service, policy: policy, path: "~/work/a.txt",
                                      data: data, upload: "denied", overwrite: false)
        XCTAssertNil(denied)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/a.txt")), original)
        XCTAssertEqual(try tempFiles(box), [])

        let replaced = try writeChunks(service, policy: policy, path: "~/work/a.txt",
                                       data: data, upload: "replace", overwrite: true)
        XCTAssertEqual(replaced["overwrote"] as? Bool, true)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/a.txt")), data)
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testExactThirtyTwoMiBAndOversizeRejected() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let data = Data(repeating: 0x33, count: MacCapLimits.maxFileWrite)
        let reply = try writeChunks(service, policy: policy, path: "~/work/32m.bin",
                                    data: data, upload: "32m", overwrite: false)
        XCTAssertEqual(reply["size"] as? Int, MacCapLimits.maxFileWrite)
        let file = box.root.appendingPathComponent("home/work/32m.bin")
        let attrs = try FileManager.default.attributesOfItem(atPath: file.path)
        XCTAssertEqual((attrs[.size] as? NSNumber)?.intValue, MacCapLimits.maxFileWrite)
        XCTAssertEqual(try tempFiles(box), [])

        let tooBig = try? writeChunks(service, policy: policy, path: "~/work/too-big.bin",
                                      data: data + Data([0]), upload: "too-big", overwrite: false)
        XCTAssertNil(tooBig)
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/too-big.bin"))
    }

    func testOrderAndTotalErrorsAbandonOwnedPartial() async throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let original = Data("hello world".utf8)
        let target = box.root.appendingPathComponent("home/work/a.txt")
        let chunk = Data(repeating: 0x11, count: MacCapLimits.maxFileChunk)

        func start(_ upload: String) throws {
            _ = try service.run("fs.write", try chunkRequest(
                path: "~/work/a.txt", chunk: chunk, offset: 0, total: chunk.count + 1,
                upload: upload, overwrite: true), policy: policy)
            XCTAssertEqual(try Data(contentsOf: target), original,
                           "a partial upload never touches the target")
        }

        try start("gap")
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/a.txt", chunk: Data([0x22]), offset: chunk.count + 1,
            total: chunk.count + 1, upload: "gap", overwrite: true), policy: policy) }, .usage)
        XCTAssertEqual(try tempFiles(box), [], "an owned gap abandons its partial")

        try start("duplicate")
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/a.txt", chunk: chunk, offset: 0,
            total: chunk.count + 1, upload: "duplicate", overwrite: true), policy: policy) }, .usage)
        XCTAssertEqual(try tempFiles(box), [], "an owned duplicate abandons its partial")

        try start("total")
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/a.txt", chunk: Data([0x33]), offset: chunk.count,
            total: chunk.count + 2, upload: "total", overwrite: true), policy: policy) }, .usage)
        XCTAssertEqual(try tempFiles(box), [], "an owned total mismatch abandons its partial")

        try start("missing-tail")
        XCTAssertEqual(try Data(contentsOf: target), original)
        await service.abortAll().value
        XCTAssertEqual(try Data(contentsOf: target), original)
        XCTAssertEqual(try tempFiles(box), [], "abort/disconnect removes owned partial files")
    }

    func testCallerIsBoundAndConcurrentUploadsDoNotMix() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let first = Data(repeating: 0x44, count: MacCapLimits.maxFileChunk)
        let secondTail = Data(repeating: 0x55, count: 9)
        let other = Data(repeating: 0x66, count: MacCapLimits.maxFileChunk + 3)

        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/first.bin", chunk: first, offset: 0, total: first.count + secondTail.count,
            upload: "same", overwrite: false, run: "a"), policy: policy)
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/first.bin", chunk: secondTail, offset: first.count,
            total: first.count + secondTail.count, upload: "same", overwrite: false, run: "a", terminal: "other"), policy: policy) }, .usage)
        XCTAssertEqual(try tempFiles(box).count, 1, "a different terminal cannot advance or delete the partial")
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/first.bin", chunk: secondTail, offset: first.count,
            total: first.count + secondTail.count, upload: "same", overwrite: false, run: "b"), policy: policy) }, .usage)
        XCTAssertEqual(try tempFiles(box).count, 1, "a foreign caller cannot delete another caller's partial")
        let otherFirst = Data(other.prefix(MacCapLimits.maxFileChunk))
        let otherTail = Data(other.suffix(3))
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/other.bin", chunk: otherFirst, offset: 0, total: other.count,
            upload: "other", overwrite: false, run: "b"), policy: policy)
        let final = try service.run("fs.write", try chunkRequest(
            path: "~/work/first.bin", chunk: secondTail, offset: first.count,
            total: first.count + secondTail.count, upload: "same", overwrite: false, run: "a"), policy: policy)
        XCTAssertEqual(final["size"] as? Int, first.count + secondTail.count)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/first.bin")),
                       first + secondTail)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/other.bin", chunk: otherTail, offset: otherFirst.count,
            total: other.count, upload: "other", overwrite: false, run: "b"), policy: policy)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/other.bin")), other)
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testEmptyFileAndFinalOverwriteRace() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let empty = try writeChunks(service, policy: policy, path: "~/work/empty.bin",
                                    data: Data(), upload: "empty", overwrite: false)
        XCTAssertEqual(empty["size"] as? Int, 0)
        XCTAssertEqual((try FileManager.default.attributesOfItem(
            atPath: box.home + "/work/empty.bin")[.size] as? NSNumber)?.intValue, 0)

        let chunk = Data(repeating: 0x77, count: 4)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/race.bin", chunk: chunk, offset: 0, total: chunk.count + 4,
            upload: "race", overwrite: false), policy: policy)
        try Data("other".utf8).write(to: box.root.appendingPathComponent("home/work/race.bin"))
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/race.bin", chunk: Data(repeating: 0x88, count: 4), offset: chunk.count,
            total: chunk.count + 4, upload: "race", overwrite: false), policy: policy) }, .denied)
        XCTAssertEqual(try String(contentsOfFile: box.home + "/work/race.bin"), "other")
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testUploadStateIsBoundedAndAbortCleansEveryPartial() async throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let chunk = Data(repeating: 0x99, count: MacCapLimits.maxFileChunk)
        for index in 0..<MacCapLimits.maxUploads {
            _ = try service.run("fs.write", try chunkRequest(
                path: "~/work/partial-\(index).bin", chunk: chunk, offset: 0,
                total: chunk.count + 1, upload: "bounded-\(index)", overwrite: false), policy: policy)
        }
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/partial-extra.bin", chunk: Data([0x01]), offset: 0, total: 1,
            upload: "bounded-extra", overwrite: false), policy: policy) }, .tooLarge)
        await service.abortAll().value
        XCTAssertEqual(try tempFiles(box), [])
        for index in 0..<MacCapLimits.maxUploads {
            XCTAssertFalse(FileManager.default.fileExists(
                atPath: box.home + "/work/partial-\(index).bin"))
        }
    }

    func testCancelledUploadDoesNotPublish() async throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let first = Data(repeating: 0x19, count: MacCapLimits.maxFileChunk)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/cancelled.bin", chunk: first, offset: 0, total: first.count + 1,
            upload: "cancelled", overwrite: false), policy: policy)
        let request = try chunkRequest(path: "~/work/cancelled.bin", chunk: Data([0x20]),
                                       offset: first.count, total: first.count + 1,
                                       upload: "cancelled", overwrite: false)
        let task = Task { () -> MacCapCode? in
            while !Task.isCancelled { await Task.yield() }
            do {
                _ = try service.run("fs.write", request, policy: policy)
                return nil
            } catch let error as MacCapError {
                return error.code
            } catch {
                return .failed
            }
        }
        task.cancel()
        let code = await task.value
        XCTAssertEqual(code, .aborted)
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/cancelled.bin"))
        XCTAssertEqual(try tempFiles(box), [], "a cancelled chunk removes its partial upload")
    }

    func testOwnedMalformedChunkCleansPartial() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let chunk = Data(repeating: 0x5B, count: MacCapLimits.maxFileChunk)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/malformed.bin", chunk: chunk, offset: 0, total: chunk.count + 1,
            upload: "malformed", overwrite: false, run: "owner"), policy: policy)
        XCTAssertEqual(try tempFiles(box).count, 1)
        // Corrupt the next chunk's base64 without changing the identity: the
        // owning caller gets a usage error and its partial is cleaned.
        var bad = chunkRequestArgs(path: "~/work/malformed.bin", chunk: chunk,
                                   offset: chunk.count, total: chunk.count + 1,
                                   upload: "malformed", overwrite: false, run: "owner")
        bad["data"] = "!!!"
        let request = try MacCapRequest.parse(
            ["id": 1, "op": "fs.write", "caller": ["run": "owner"], "args": bad]).get()
        XCTAssertEqual(code { try service.run("fs.write", request, policy: policy) }, .usage)
        XCTAssertEqual(try tempFiles(box), [])
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/malformed.bin"))
    }

    private func chunkRequestArgs(path: String, chunk: Data, offset: Int, total: Int,
                                  upload: String, overwrite: Bool, run: String?) -> [String: Any] {
        var caller: [String: Any] = [:]
        if let run { caller["run"] = run }
        return ["path": path, "data": chunk.base64EncodedString(), "offset": offset,
                "total": total, "upload": upload, "overwrite": overwrite]
    }

    func testMissingOwnedFieldsCleanPartial() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let chunk = Data(repeating: 0x5C, count: 4)
        for missing in ["path", "data", "offset", "total"] {
            let upload = "missing-\(missing)"
            _ = try service.run("fs.write", try chunkRequest(
                path: "~/work/missing-\(missing).bin", chunk: chunk, offset: 0,
                total: chunk.count + 1, upload: upload, overwrite: false, run: "owner"), policy: policy)
            XCTAssertEqual(try tempFiles(box).count, 1)
            var args = chunkRequestArgs(path: "~/work/missing-\(missing).bin", chunk: chunk,
                                        offset: chunk.count, total: chunk.count + 1,
                                        upload: upload, overwrite: false, run: "owner")
            args.removeValue(forKey: missing)
            let request = try MacCapRequest.parse(
                ["id": 1, "op": "fs.write", "caller": ["run": "owner"], "args": args]).get()
            XCTAssertEqual(code { try service.run("fs.write", request, policy: policy) }, .usage)
            XCTAssertEqual(try tempFiles(box), [], "missing \(missing) abandons the owned partial")
        }
    }

    func testPolicyRevocationBetweenChunksAbortsOwnedPartial() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let firstPolicy = box.policy(["~/work"])
        let original = Data("hello world".utf8)
        let target = box.root.appendingPathComponent("home/work/a.txt")
        let chunk = Data(repeating: 0x21, count: MacCapLimits.maxFileChunk)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/a.txt", chunk: chunk, offset: 0, total: chunk.count + 1,
            upload: "policy", overwrite: true), policy: firstPolicy)
        XCTAssertEqual(try Data(contentsOf: target), original)
        let revoked = box.policy(["~/work/sub"])
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/a.txt", chunk: Data([0x22]), offset: chunk.count,
            total: chunk.count + 1, upload: "policy", overwrite: true), policy: revoked) }, .denied)
        XCTAssertEqual(try Data(contentsOf: target), original)
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testDirectoryReplacementBetweenChunksRejectsAndCleansOldTemp() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let chunk = Data(repeating: 0x31, count: MacCapLimits.maxFileChunk)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/identity.bin", chunk: chunk, offset: 0, total: chunk.count + 1,
            upload: "identity", overwrite: false), policy: policy)
        let fm = FileManager.default
        let work = box.root.appendingPathComponent("home/work")
        let moved = box.root.appendingPathComponent("home/work-moved")
        let replacement = box.root.appendingPathComponent("home/replacement")
        try fm.moveItem(at: work, to: moved)
        try fm.createDirectory(at: replacement, withIntermediateDirectories: true)
        try fm.createSymbolicLink(at: work, withDestinationURL: replacement)
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/identity.bin", chunk: Data([0x32]), offset: chunk.count,
            total: chunk.count + 1, upload: "identity", overwrite: false), policy: policy) }, .denied)
        XCTAssertFalse(fm.fileExists(atPath: moved.appendingPathComponent("identity.bin").path))
        XCTAssertFalse(fm.fileExists(atPath: replacement.appendingPathComponent("identity.bin").path))
        let leftovers = (try? fm.contentsOfDirectory(atPath: moved.path))?
            .filter { $0.hasPrefix(".loom-write-") } ?? []
        XCTAssertEqual(leftovers, [])
    }

    func testAbortBeforePublishRejectsOldEpochAndCleans() async throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let first = Data(repeating: 0x41, count: MacCapLimits.maxFileChunk)
        let finalChunk = Data([0x42])
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/epoch.bin", chunk: first, offset: 0, total: first.count + 1,
            upload: "epoch", overwrite: false), policy: policy)

        let entered = DispatchSemaphore(value: 0)
        let release = DispatchSemaphore(value: 0)
        service.testBeforePublish = {
            entered.signal()
            release.wait()
        }
        let request = try chunkRequest(
            path: "~/work/epoch.bin", chunk: finalChunk, offset: first.count,
            total: first.count + 1, upload: "epoch", overwrite: false)
        let task = Task.detached { () -> MacCapCode? in
            do {
                _ = try service.run("fs.write", request, policy: policy)
                return nil
            } catch let error as MacCapError {
                return error.code
            } catch {
                return .failed
            }
        }
        guard entered.wait(timeout: .now() + 5) == .success else {
            release.signal()
            task.cancel()
            _ = await task.value
            XCTFail("upload never reached the pre-publication barrier")
            return
        }
        let cleanup = service.abortAll()
        release.signal()
        let code = await task.value
        await cleanup.value
        service.testBeforePublish = nil
        XCTAssertEqual(code, .aborted)
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/epoch.bin"))
        XCTAssertEqual(try tempFiles(box), [])

        // The same upload id on the new connection epoch cannot inherit the
        // old partial state.
        let fresh = Data("fresh".utf8)
        let reply = try service.run("fs.write", try chunkRequest(
            path: "~/work/fresh.bin", chunk: fresh, offset: 0, total: fresh.count,
            upload: "epoch", overwrite: false), policy: policy)
        XCTAssertEqual(reply["size"] as? Int, fresh.count)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/fresh.bin")), fresh)
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/epoch.bin"))
    }

    func testOldEpochCannotTouchNewConnectionUpload() async throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let oldEpoch = service.currentEpoch
        let chunk = Data(repeating: 0x71, count: 4)
        let first = try chunkRequest(path: "~/work/old-epoch.bin", chunk: chunk, offset: 0,
                                     total: chunk.count + 1, upload: "same-epoch", overwrite: false)
        _ = try service.run("fs.write", first, policy: policy, epoch: oldEpoch)
        await service.abortAll().value

        let fresh = Data("fresh".utf8)
        let freshStart = try chunkRequest(path: "~/work/new-epoch.bin", chunk: Data(fresh.prefix(4)),
                                          offset: 0, total: fresh.count, upload: "same-epoch", overwrite: false)
        _ = try service.run("fs.write", freshStart, policy: policy)

        XCTAssertEqual(code { try service.run("fs.write", first, policy: policy, epoch: oldEpoch) }, .aborted)
        var bad = chunkRequestArgs(path: "~/work/new-epoch.bin", chunk: Data(fresh.prefix(4)),
                                   offset: 0, total: fresh.count, upload: "same-epoch",
                                   overwrite: false, run: nil)
        bad["data"] = "!!!"
        let badRequest = try MacCapRequest.parse(
            ["id": 1, "op": "fs.write", "args": bad]).get()
        XCTAssertEqual(code { try service.run("fs.write", badRequest, policy: policy, epoch: oldEpoch) }, .usage)
        // The new-epoch upload is still intact and can publish.
        let reply = try service.run("fs.write", try chunkRequest(
            path: "~/work/new-epoch.bin", chunk: Data(fresh.suffix(1)), offset: 4, total: fresh.count,
            upload: "same-epoch", overwrite: false), policy: policy)
        XCTAssertEqual(reply["size"] as? Int, fresh.count)
        XCTAssertEqual(try Data(contentsOf: box.root.appendingPathComponent("home/work/new-epoch.bin")), fresh)
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testCancelBeforePublishCleansPartial() async throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let first = Data(repeating: 0x61, count: MacCapLimits.maxFileChunk)
        let finalChunk = Data([0x62])
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/cancel-barrier.bin", chunk: first, offset: 0, total: first.count + 1,
            upload: "cancel-barrier", overwrite: false), policy: policy)
        let entered = DispatchSemaphore(value: 0)
        let release = DispatchSemaphore(value: 0)
        service.testBeforePublish = {
            entered.signal()
            release.wait()
        }
        let request = try chunkRequest(
            path: "~/work/cancel-barrier.bin", chunk: finalChunk, offset: first.count,
            total: first.count + 1, upload: "cancel-barrier", overwrite: false)
        let task = Task.detached { () -> MacCapCode? in
            do {
                _ = try service.run("fs.write", request, policy: policy)
                return nil
            } catch let error as MacCapError {
                return error.code
            } catch {
                return .failed
            }
        }
        guard entered.wait(timeout: .now() + 5) == .success else {
            release.signal()
            task.cancel()
            _ = await task.value
            service.testBeforePublish = nil
            XCTFail("upload never reached the pre-publication barrier")
            return
        }
        task.cancel()
        release.signal()
        let code = await task.value
        service.testBeforePublish = nil
        XCTAssertEqual(code, .aborted)
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/cancel-barrier.bin"))
        XCTAssertEqual(try tempFiles(box), [])
    }

    func testIdleExpiryCleansPartialWithoutAnotherRequest() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let chunk = Data(repeating: 0x51, count: MacCapLimits.maxFileChunk)
        _ = try service.run("fs.write", try chunkRequest(
            path: "~/work/idle.bin", chunk: chunk, offset: 0, total: chunk.count + 1,
            upload: "idle", overwrite: false), policy: policy)
        XCTAssertEqual(try tempFiles(box).count, 1)
        service.expireIdle(now: Date().addingTimeInterval(MacCapLimits.uploadIdleTimeout + 1))
        XCTAssertEqual(try tempFiles(box), [])
        XCTAssertFalse(FileManager.default.fileExists(atPath: box.home + "/work/idle.bin"))
    }

    func testWriteRefusals() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let data = Data("x".utf8)
        XCTAssertEqual(code { try writeChunks(service, policy: policy, path: "~/work/.env",
                                              data: data, upload: "secret", overwrite: true) }, .denied)
        XCTAssertEqual(code { try writeChunks(service, policy: policy, path: "~/work/file-link",
                                              data: data, upload: "link", overwrite: true) }, .denied)
        XCTAssertEqual(try String(contentsOfFile: box.root.appendingPathComponent("outside/secret.txt").path), "nope")
        XCTAssertEqual(code { try writeChunks(service, policy: policy, path: "~/work/sub",
                                              data: data, upload: "folder", overwrite: true) }, .usage)
        XCTAssertEqual(code { try service.run("fs.write", request("fs.write",
            ["path": "~/work/x.txt", "data": "!!!", "offset": 0, "total": 1, "upload": "bad", "overwrite": false]),
            policy: policy) }, .usage)
        let big = Data(count: MacCapLimits.maxFileChunk + 1)
        XCTAssertEqual(code { try service.run("fs.write", try chunkRequest(
            path: "~/work/big.bin", chunk: big, offset: 0, total: big.count,
            upload: "big", overwrite: false), policy: policy) }, .tooLarge)
    }

    func testFindSkipsExclusionsAndSymlinkedFolders() throws {
        let box = try Sandbox()
        let service = MacCapFileService()
        let policy = box.policy()
        let out = try service.find("~", name: "*", maxDepth: 6, maxResults: 500, policy: policy)
        let paths = (out["results"] as! [[String: Any]]).map { $0["path"] as! String }
        XCTAssertTrue(paths.contains { $0.hasSuffix("/work/sub/b.md") })
        XCTAssertFalse(paths.contains { $0.contains("/.ssh") })
        XCTAssertFalse(paths.contains { $0.contains("/Library") })
        XCTAssertFalse(paths.contains { $0.hasSuffix("secret.txt") }, "symlinked folders are not followed")
        XCTAssertFalse(paths.contains { $0.hasSuffix(".env") })
        let md = try service.find("~/work", name: "*.MD", maxDepth: 3, maxResults: 10, policy: policy)
        XCTAssertEqual((md["results"] as! [[String: Any]]).count, 1, "names match case-insensitively")
        let one = try service.find("~", name: "*", maxDepth: 6, maxResults: 1, policy: policy)
        XCTAssertEqual(one["truncated"] as? Bool, true)
    }

    func testReadBoundaryCases() throws {
        let box = try Sandbox()
        try box.write("home/work/empty.txt", "")
        let service = MacCapFileService()
        let policy = box.policy()

        let empty = try service.read("~/work/empty.txt", offset: 0, length: nil, policy: policy)
        XCTAssertEqual(empty["data"] as? String, "")
        XCTAssertNotNil(empty["version"] as? String)
        XCTAssertEqual(empty["size"] as? Int, 0)
        XCTAssertEqual(empty["offset"] as? Int, 0)
        XCTAssertEqual(empty["eof"] as? Bool, true)

        let atEnd = try service.read("~/work/a.txt", offset: 11, length: 5, policy: policy)
        XCTAssertEqual(atEnd["data"] as? String, "")
        XCTAssertEqual(atEnd["size"] as? Int, 11)
        XCTAssertEqual(atEnd["offset"] as? Int, 11)
        XCTAssertEqual(atEnd["eof"] as? Bool, true)

        let pastEnd = try service.read("~/work/a.txt", offset: 100, length: 5, policy: policy)
        XCTAssertEqual(pastEnd["data"] as? String, "")
        XCTAssertEqual(pastEnd["size"] as? Int, 11)
        XCTAssertEqual(pastEnd["offset"] as? Int, 100)
        XCTAssertEqual(pastEnd["eof"] as? Bool, true)

        let zeroLen = try service.read("~/work/a.txt", offset: 0, length: 0, policy: policy)
        XCTAssertEqual(zeroLen["data"] as? String, "")
        XCTAssertEqual(zeroLen["size"] as? Int, 11)
        XCTAssertEqual(zeroLen["offset"] as? Int, 0)
        XCTAssertEqual(zeroLen["eof"] as? Bool, false)

        let full = try service.read("~/work/a.txt", offset: 0, length: nil, policy: policy)
        XCTAssertEqual(Data(base64Encoded: full["data"] as! String), Data("hello world".utf8))
        XCTAssertEqual(full["size"] as? Int, 11)
        XCTAssertEqual(full["offset"] as? Int, 0)
        XCTAssertEqual(full["eof"] as? Bool, true)
        let version = try XCTUnwrap(full["version"] as? String)
        for part in [atEnd, pastEnd, zeroLen] {
            XCTAssertEqual(part["version"] as? String, version)
        }

        let tail = try service.read("~/work/a.txt", offset: 6, length: 100, policy: policy)
        XCTAssertEqual(Data(base64Encoded: tail["data"] as! String), Data("world".utf8))
        XCTAssertEqual(tail["size"] as? Int, 11)
        XCTAssertEqual(tail["offset"] as? Int, 6)
        XCTAssertEqual(tail["eof"] as? Bool, true)
    }

    func testFindDepthBoundariesAndSymlinkedDirs() throws {
        let box = try Sandbox()
        let fm = FileManager.default
        try fm.createDirectory(at: box.root.appendingPathComponent("home/work/sub/deep"), withIntermediateDirectories: true)
        try box.write("home/work/sub/deep/leaf.txt", "nested")
        try fm.createSymbolicLink(atPath: box.home + "/work/sub-link", withDestinationPath: box.home + "/work/sub")
        let service = MacCapFileService()
        let policy = box.policy()

        // maxDepth: 0 lists only direct children and never descends.
        let depth0All = try service.find("~/work", name: "*", maxDepth: 0, maxResults: 100, policy: policy)
        let depth0Names = (depth0All["results"] as! [[String: Any]]).map { $0["name"] as! String }
        XCTAssertTrue(depth0Names.contains("a.txt"))
        XCTAssertTrue(depth0Names.contains("sub"))
        XCTAssertFalse(depth0Names.contains("b.md"))
        XCTAssertFalse(depth0Names.contains("leaf.txt"))

        let depth0Miss = try service.find("~/work", name: "*.md", maxDepth: 0, maxResults: 100, policy: policy)
        XCTAssertEqual((depth0Miss["results"] as! [[String: Any]]).count, 0)

        // Non-matching ancestor directories ("sub", "deep") are still descended into when depth < depthLimit.
        let deepHit = try service.find("~/work", name: "leaf.txt", maxDepth: 2, maxResults: 50, policy: policy)
        let deepResults = deepHit["results"] as! [[String: Any]]
        XCTAssertEqual(deepResults.count, 1)
        XCTAssertTrue((deepResults[0]["path"] as? String)?.hasSuffix("/work/sub/deep/leaf.txt") == true)
        XCTAssertEqual(deepResults[0]["type"] as? String, "file")
        XCTAssertEqual(deepResults[0]["size"] as? Int, 6)

        let tooShallow = try service.find("~/work", name: "leaf.txt", maxDepth: 1, maxResults: 50, policy: policy)
        XCTAssertEqual((tooShallow["results"] as! [[String: Any]]).count, 0)

        // Even an in-root symlinked directory is reported as a link and never descended into.
        let md = try service.find("~/work", name: "b.md", maxDepth: 4, maxResults: 50, policy: policy)
        let mdPaths = (md["results"] as! [[String: Any]]).map { $0["path"] as! String }
        XCTAssertEqual(mdPaths.count, 1)
        XCTAssertTrue(mdPaths[0].hasSuffix("/work/sub/b.md"))
        XCTAssertFalse(mdPaths.contains { $0.contains("/sub-link/") })

        let linkHit = try service.find("~/work", name: "sub-link", maxDepth: 0, maxResults: 10, policy: policy)
        let linkResults = linkHit["results"] as! [[String: Any]]
        XCTAssertEqual(linkResults.count, 1)
        XCTAssertEqual(linkResults[0]["type"] as? String, "link")
    }
}

final class MacCapAuditTests: XCTestCase {
    private func entry(_ n: Int, host: String = "h1") -> MacCapAuditEntry {
        MacCapAuditEntry(host: host, hostName: "dev", caller: "agent:r\(n)", terminal: nil, capability: "files", op: "fs.read",
                         target: "~/x\(n)", level: "L0", via: "file", result: "ok", code: nil, error: nil, escalated: false)
    }

    func testAppendAndReadNewestFirstAcrossRotation() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-audit-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let log = MacCapAuditLog(directory: dir, maxBytes: 1200, keep: 2)
        for n in 0..<40 {
            var value = entry(n)
            if n == 39 { value.warning = "有子进程仍持有输出" }
            try log.append(value)
        }
        let recent = log.recent(host: "h1", limit: 5)
        XCTAssertEqual(recent.map(\.caller), (35..<40).reversed().map { "agent:r\($0)" })
        XCTAssertEqual(recent.first?.warning, "有子进程仍持有输出")
        let fm = FileManager.default
        XCTAssertTrue(fm.fileExists(atPath: log.fileURL(host: "h1", generation: 1).path))
        XCTAssertTrue(fm.fileExists(atPath: log.fileURL(host: "h1", generation: 2).path))
        XCTAssertFalse(fm.fileExists(atPath: log.fileURL(host: "h1", generation: 3).path), "only `keep` rotations are kept")
        for gen in 0...2 {
            let size = (try fm.attributesOfItem(atPath: log.fileURL(host: "h1", generation: gen).path)[.size] as? Int) ?? 0
            XCTAssertLessThanOrEqual(size, 1200)
        }
        let mode = (try fm.attributesOfItem(atPath: log.fileURL(host: "h1").path)[.posixPermissions] as? NSNumber)?.intValue
        XCTAssertEqual(mode, 0o600)
    }

    func testHostNameCannotEscapeTheDirectory() {
        let log = MacCapAuditLog(directory: URL(fileURLWithPath: "/tmp/audit"))
        XCTAssertEqual(log.fileURL(host: "../../etc/passwd").deletingLastPathComponent().path, "/tmp/audit")
        XCTAssertEqual(log.fileURL(host: "..").lastPathComponent, "_...jsonl")
        XCTAssertEqual(log.fileURL(host: "A1-b_2.c").lastPathComponent, "A1-b_2.c.jsonl")
    }

    func testRemoveDeletesEveryGenerationOfOneHostOnly() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-audit-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let log = MacCapAuditLog(directory: dir, maxBytes: 1200, keep: 2)
        for n in 0..<40 { try log.append(entry(n, host: "gone")) }
        for n in 0..<5 { try log.append(entry(n, host: "keep")) }
        XCTAssertTrue(FileManager.default.fileExists(atPath: log.fileURL(host: "gone", generation: 2).path))

        try log.remove(host: "gone")

        for generation in 0...2 {
            XCTAssertFalse(FileManager.default.fileExists(atPath: log.fileURL(host: "gone", generation: generation).path),
                           "generation \(generation) removed")
        }
        XCTAssertTrue(log.recent(host: "gone").isEmpty, "no entry of the removed host is readable")
        XCTAssertEqual(log.recent(host: "keep").count, 5, "another host's log is untouched")
        // Removing a host that never wrote a log is not an error.
        XCTAssertNoThrow(try log.remove(host: "never-written"))
    }

    func testStaleExpectedGenerationCannotResurrectRemovedHostLog() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-audit-gen-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let log = MacCapAuditLog(directory: dir, maxBytes: 1200, keep: 2)

        try log.append(entry(1, host: "gone"))
        try log.append(entry(1, host: "keep"))
        let staleGoneGen = log.generation(for: "gone")
        let keepGen = log.generation(for: "keep")

        try log.remove(host: "gone")

        XCTAssertEqual(log.generation(for: "gone"), staleGoneGen &+ 1)
        XCTAssertEqual(log.generation(for: "keep"), keepGen)

        // A detached append queued before host deletion must not recreate the removed log.
        try log.append(entry(2, host: "gone"), expectedGeneration: staleGoneGen)
        XCTAssertFalse(FileManager.default.fileExists(atPath: log.fileURL(host: "gone").path))
        XCTAssertTrue(log.recent(host: "gone").isEmpty)

        // Another host's queued append at its unchanged generation still succeeds.
        try log.append(entry(2, host: "keep"), expectedGeneration: keepGen)
        XCTAssertEqual(log.recent(host: "keep").count, 2)

        // Sanitized host keys share the same generation table as fileURL.
        let specialGen = log.generation(for: "a/b")
        try log.remove(host: "a:b")
        try log.append(entry(3, host: "a/b"), expectedGeneration: specialGen)
        XCTAssertFalse(FileManager.default.fileExists(atPath: log.fileURL(host: "a/b").path))

        // A fresh generation captured after removal allows subsequent writes.
        let freshGen = log.generation(for: "gone")
        try log.append(entry(4, host: "gone"), expectedGeneration: freshGen)
        XCTAssertEqual(log.recent(host: "gone").map(\.caller), ["agent:r4"])

        // Dropping a stale write before any directory exists does not even create the directory.
        let emptyDir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-audit-empty-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: emptyDir) }
        let emptyLog = MacCapAuditLog(directory: emptyDir)
        let preDeleteGen = emptyLog.generation(for: "never-written")
        try emptyLog.remove(host: "never-written")
        try emptyLog.append(entry(5, host: "never-written"), expectedGeneration: preDeleteGen)
        XCTAssertFalse(FileManager.default.fileExists(atPath: emptyDir.path))
    }
}

final class MacCapProtocolTests: XCTestCase {
    private func parse(_ json: String) -> Result<MacCapRequest, MacCapParseError> {
        MacCapRequest.parse(MacCapJSON.decode(json)!)
    }

    func testParse() throws {
        let ok = try parse(#"{"id":7,"op":"click","run":"r1","args":{"ref":"e3","allowForeground":true}}"#).get()
        XCTAssertEqual(ok.id, 7)
        XCTAssertEqual(ok.op.capability, .control)
        XCTAssertEqual(ok.caller, "agent:r1")
        XCTAssertTrue(ok.bool("allowForeground"))
        XCTAssertEqual(try parse(#"{"id":1,"op":"status"}"#).get().caller, "cli")
        // loomd's shape (internal/mac/PROTOCOL.md): caller is an object.
        let fromLoomd = try parse(#"{"id":8,"op":"apps","caller":{"run":"r2","terminal":"t9"}}"#).get()
        XCTAssertEqual(fromLoomd.caller, "agent:r2")
        XCTAssertEqual(fromLoomd.terminal, "t9")

        guard case .failure(let noID) = parse(#"{"op":"status"}"#) else { return XCTFail() }
        XCTAssertNil(noID.id)
        guard case .failure(let unknown) = parse(#"{"id":2,"op":"shell","args":{}}"#) else { return XCTFail() }
        XCTAssertEqual(unknown.id, 2)
        XCTAssertEqual(unknown.error.code, .usage)
        guard case .failure(let badArgs) = parse(#"{"id":3,"op":"fs.ls","args":[1]}"#) else { return XCTFail() }
        XCTAssertEqual(badArgs.error.code, .usage)
        guard case .failure = parse(#"{"id":true,"op":"status"}"#) else { return XCTFail("a boolean is not an id") }
    }

    func testBooleansAreNotNumbers() throws {
        let r = try parse(#"{"id":1,"op":"click","args":{"allowForeground":1,"x":true,"y":2.5,"window":3}}"#).get()
        XCTAssertFalse(r.bool("allowForeground"), "1 must not opt into the foreground")
        XCTAssertNil(r.double("x"))
        XCTAssertEqual(r.double("y"), 2.5)
        XCTAssertEqual(r.int("window"), 3)
        XCTAssertNil(r.int("y"))
    }

    func testPublicControlFieldsMapToTypedVocabulary() throws {
        let tree = try parse(#"{"id":1,"op":"tree","args":{"target":"123","depth":7}}"#).get()
        XCTAssertEqual(try MacCapWire.target(tree), .window(123))
        XCTAssertEqual(try MacCapWire.depth(tree), 7)
        XCTAssertEqual(try MacCapWire.depth(try parse(#"{"id":1,"op":"tree","args":{"target":"Safari"}}"#).get()), 40)
        XCTAssertThrowsError(try MacCapWire.depth(
            try parse(#"{"id":1,"op":"tree","args":{"target":"Safari","depth":99}}"#).get()))

        let appTarget = try parse(#"{"id":1,"op":"screenshot","args":{"target":"com.apple.Safari"}}"#).get()
        XCTAssertEqual(try MacCapWire.target(appTarget), .app("com.apple.Safari"))

        let defaults = try parse(#"{"id":2,"op":"click","args":{"x":1,"y":2}}"#).get()
        XCTAssertEqual(try MacCapWire.button(defaults), .left)
        XCTAssertEqual(try MacCapWire.count(defaults), 1)
        XCTAssertNil(try MacCapWire.win(defaults))
        let click = try parse(#"{"id":3,"op":"click","args":{"x":12,"y":-4,"win":"42","button":"right","count":2,"allowForeground":true}}"#).get()
        XCTAssertEqual(try MacCapWire.win(click), 42)
        XCTAssertEqual(try MacCapWire.button(click), .right)
        XCTAssertEqual(try MacCapWire.count(click), 2)
        XCTAssertEqual(try MacCapWire.coordinate(click)?.x, 12)
        XCTAssertEqual(try MacCapWire.coordinate(click)?.y, -4)
        XCTAssertTrue(click.bool("allowForeground"))

        let key = try parse(#"{"id":3,"op":"key","args":{"ref":"e4","keys":"cmd+s","allowForeground":true}}"#).get()
        XCTAssertEqual(try MacCapWire.keys(key), "cmd+s")
        XCTAssertTrue(key.bool("allowForeground"))
        XCTAssertNil(key.string("key"), "the unpublished native key spelling is not accepted")
    }

    func testInvalidPublicControlNumbersAreRejected() throws {
        for raw in ["0", "4294967296"] {
            XCTAssertThrowsError(try MacCapTarget(raw: raw), raw)
        }
        XCTAssertEqual(try MacCapTarget(raw: "-1"), .app("-1"), "only unsigned digits are window ids")
        XCTAssertEqual(try MacCapTarget(raw: "007"), .window(7))
        XCTAssertEqual(try MacCapTarget(raw: "123abc"), .app("123abc"))
        for raw in ["0", "abc", "12.5"] {
            XCTAssertThrowsError(try MacCapTarget.windowID(raw), raw)
        }
        let badButton = try parse(#"{"id":1,"op":"click","args":{"ref":"e1","button":"side"}}"#).get()
        XCTAssertThrowsError(try MacCapWire.button(badButton))
        for count in [0, 4] {
            let badCount = try parse("{\"id\":1,\"op\":\"click\",\"args\":{\"ref\":\"e1\",\"count\":\(count)}}").get()
            XCTAssertThrowsError(try MacCapWire.count(badCount))
        }
        let halfPoint = try parse(#"{"id":1,"op":"click","args":{"x":1}}"#).get()
        XCTAssertThrowsError(try MacCapWire.coordinate(halfPoint))
        let badWin = try parse(#"{"id":1,"op":"click","args":{"x":1,"y":2,"win":42}}"#).get()
        XCTAssertThrowsError(try MacCapWire.win(badWin), "win must be the public string field")
        let badButtonType = try parse(#"{"id":1,"op":"click","args":{"ref":"e1","button":1}}"#).get()
        XCTAssertThrowsError(try MacCapWire.button(badButtonType))
        let badCountType = try parse(#"{"id":1,"op":"click","args":{"ref":"e1","count":"2"}}"#).get()
        XCTAssertThrowsError(try MacCapWire.count(badCountType))
        let badDepth = try parse(#"{"id":1,"op":"tree","args":{"target":"Safari","depth":"5"}}"#).get()
        XCTAssertThrowsError(try MacCapWire.depth(badDepth))
    }

    func testReplies() throws {
        let effect = MacCapEffect(.l1, "ax_action")
        let ok = MacCapJSON.decode(MacCapJSON.encode(MacCapJSON.result(4, ["a": 1], effect: effect))!)!
        XCTAssertEqual(ok["id"] as? Int, 4)
        XCTAssertEqual(ok["effect"] as? String, "L1")
        let refusal = MacCapEscalate.refusal(reason: "需要真实点击", seconds: 5)
        let err = MacCapJSON.decode(MacCapJSON.encode(MacCapJSON.error(5, refusal))!)!
        XCTAssertEqual(err["code"] as? String, "escalation")
        XCTAssertEqual(err["escalation"] as? String, "L3")
        XCTAssertTrue((err["error"] as? String)?.contains("需要真实点击") ?? false)
        XCTAssertNil(err["result"])
        XCTAssertEqual(MacCapCode.secureInput.rawValue, "secure_input")
    }

    func testEveryOpHasACapabilityExceptStatus() {
        for op in MacCapOp.all where op.name != "status" { XCTAssertNotNil(op.capability, op.name) }
        XCTAssertNil(MacCapOp.named("status")?.capability)
        XCTAssertEqual(Set(MacCapOp.all.map(\.name)).count, MacCapOp.all.count)
    }
}

@MainActor
final class MacCapInputSequenceTests: XCTestCase {
    private enum Stop: Error { case focusChanged }

    func testDownChangingFocusReleasesAndStopsNextPair() async {
        var focus = "A"
        var sent: [String] = []
        do {
            try await MacCapInputSequence.sendPairs(
                [(down: "d1", up: "u1"), (down: "d2", up: "u2")],
                send: { event in
                    sent.append(event)
                    if event == "d1" { focus = "B" }
                },
                beforePair: { if focus != "A" { throw Stop.focusChanged } },
                afterPair: {})
            XCTFail("the next pair must not start after focus changed")
        } catch {}
        XCTAssertEqual(sent, ["d1", "u1"], "the pressed key is released; no new down is sent")
    }

    func testTheSequenceRunsItsCallbacksOnTheMainActor() async throws {
        // F-N1 shape: a non-isolated async helper would run these on the global executor.
        try await MacCapInputSequence.sendPairs(
            [(down: 1, up: 2)],
            send: { _ in MainActor.preconditionIsolated() },
            beforePair: { MainActor.preconditionIsolated() },
            afterPair: { MainActor.preconditionIsolated() })
    }

    func testFocusChangingTabPairStillCompletes() async throws {
        var sent: [String] = []
        try await MacCapInputSequence.sendPairs(
            [(down: "tab", up: "tab-up")],
            send: { event in
                sent.append(event)
                // A successful Tab changes focus between down and up.
            },
            beforePair: {},
            afterPair: {})
        XCTAssertEqual(sent, ["tab", "tab-up"])
    }

    func testAfterPairStopCannotStrandNextDown() async {
        var sent: [String] = []
        do {
            try await MacCapInputSequence.sendPairs(
                [(down: "d1", up: "u1"), (down: "d2", up: "u2")],
                send: { sent.append($0) },
                beforePair: {},
                afterPair: { throw Stop.focusChanged })
            XCTFail("a post-action stop must end the sequence")
        } catch {}
        XCTAssertEqual(sent, ["d1", "u1"])
    }
}

final class MacCapWindowMatchTests: XCTestCase {
    private struct Candidate { let name: String; let title: String? }

    func testOnlyUniqueFrameTitleMatchesAreUsed() {
        let different = [Candidate(name: "a", title: "A"), Candidate(name: "b", title: "B")]
        XCTAssertEqual(MacCapWindowMatch.unique(different, expectedTitle: "A") { $0.title }?.name, "a")
        XCTAssertNil(MacCapWindowMatch.unique(different, expectedTitle: "C") { $0.title })
        let same = [Candidate(name: "a", title: "A"), Candidate(name: "b", title: "A")]
        XCTAssertNil(MacCapWindowMatch.unique(same, expectedTitle: "A") { $0.title })
        let untitled = [Candidate(name: "a", title: nil), Candidate(name: "b", title: nil)]
        XCTAssertNil(MacCapWindowMatch.unique(untitled, expectedTitle: nil) { $0.title })
        XCTAssertEqual(MacCapWindowMatch.unique([untitled[0]], expectedTitle: nil) { $0.title }?.name, "a")
    }
}

final class MacCapInputGateTests: XCTestCase {
    func testOnlyExactExistingBackgroundFocusMayPost() {
        for front: Int32? in [nil, 7, 8] {
            for element in [false, true] {
                for window in [false, true] {
                    let focus = MacCapFocusReadback(frontmostPid: front, focusedElementMatches: element,
                                                   focusedWindowMatches: window)
                    XCTAssertEqual(MacCapInputGate.canPost(targetPid: 7, hasElement: true, hasWindow: true,
                                                           focus: focus), front == 8 && element && window)
                }
            }
        }
        let focus = MacCapFocusReadback(frontmostPid: 8, focusedElementMatches: false, focusedWindowMatches: true)
        XCTAssertTrue(MacCapInputGate.canPost(targetPid: 7, hasElement: false, hasWindow: true, focus: focus))
        XCTAssertFalse(MacCapInputGate.canPost(targetPid: 7, hasElement: false, hasWindow: false, focus: focus))
        let elementOnly = MacCapFocusReadback(frontmostPid: 8, focusedElementMatches: true, focusedWindowMatches: false)
        XCTAssertFalse(MacCapInputGate.canPost(targetPid: 7, hasElement: true, hasWindow: false, focus: elementOnly))
    }
}

final class MacCapSupportTests: XCTestCase {
    func testKeyCombos() throws {
        XCTAssertEqual(try MacCapKeyCombo.parse("Enter"), MacCapKeyCombo(keyCode: 0x24, flags: 0))
        XCTAssertEqual(try MacCapKeyCombo.parse("Control+A"), MacCapKeyCombo(keyCode: 0x00, flags: MacCapKeyCombo.control))
        XCTAssertEqual(try MacCapKeyCombo.parse("cmd+shift+t"),
                       MacCapKeyCombo(keyCode: 0x11, flags: MacCapKeyCombo.command | MacCapKeyCombo.shift))
        XCTAssertEqual(try MacCapKeyCombo.parse("F5").keyCode, 0x60)
        for bad in ["", "Ctrl+", "Hyper+A", "Ctrl+Nope", "a+b"] {
            XCTAssertThrowsError(try MacCapKeyCombo.parse(bad), bad)
        }
    }

    func testOpenOnlyHttpURLs() throws {
        XCTAssertEqual(try MacCapOpenTarget.classify("https://example.com/a", kind: nil), .url(URL(string: "https://example.com/a")!))
        for bad in ["file:///etc/passwd", "javascript:alert(1)", "x-apple.systempreferences:com.apple.preference.security",
                    "vscode://file/x", "http://"] {
            XCTAssertThrowsError(try MacCapOpenTarget.classify(bad, kind: "url"), bad)
        }
        XCTAssertThrowsError(try MacCapOpenTarget.classify("ssh://host", kind: nil))
        XCTAssertEqual(try MacCapOpenTarget.classify("Safari", kind: nil), .app("Safari"))
        XCTAssertThrowsError(try MacCapOpenTarget.classify("/Applications/Calculator.app", kind: "app"))
        XCTAssertEqual(try MacCapOpenTarget.classify("~/x.pdf", kind: nil), .path("~/x.pdf"))
    }

    func testRunnableFilesAreRecognised() {
        XCTAssertTrue(MacCapOpenTarget.runsCode(path: "/u/run.command", mode: 0o644, isDirectory: false))
        XCTAssertTrue(MacCapOpenTarget.runsCode(path: "/u/Evil.app", mode: 0o755, isDirectory: true))
        XCTAssertTrue(MacCapOpenTarget.runsCode(path: "/u/tool", mode: 0o755, isDirectory: false))
        XCTAssertTrue(MacCapOpenTarget.runsCode(path: "/u/link.WEBLOC", mode: 0o644, isDirectory: false))
        XCTAssertFalse(MacCapOpenTarget.runsCode(path: "/u/report.pdf", mode: 0o644, isDirectory: false))
        XCTAssertFalse(MacCapOpenTarget.runsCode(path: "/u/folder", mode: 0o755, isDirectory: true))
    }

    func testOpenPathsRespectFileRootsCredentialsAndRunnableTargets() throws {
        let box = try Sandbox()
        let policy = box.policy(["~/work"])
        XCTAssertEqual(try policy.resolveForOpen("~/work/a.txt"), box.home + "/work/a.txt")
        XCTAssertEqual(try policy.resolveForOpen("~/work/sub"), box.home + "/work/sub")
        for path in ["~/.ssh/id_ed25519", "~/Library/Keychains/login.keychain-db", "~/work/.env",
                     "~/work/server.pem", "~/work/ssh-link/id_ed25519", "~/work/file-link",
                     box.root.appendingPathComponent("outside/secret.txt").path] {
            XCTAssertEqual(code { try policy.resolveForOpen(path) }, .denied, path)
        }
        XCTAssertEqual(code { try policy.resolveForOpen("~/work/missing") }, .notFound)
        XCTAssertEqual(code { try policy.resolveForOpen("relative/path") }, .usage)
        // A credential exclusion wins even when the user authorizes all of home.
        XCTAssertEqual(code { try box.policy().resolveForOpen("~/.ssh/id_ed25519") }, .denied)

        for name in ["run.command", "script.sh", "source.js", "tool"] {
            try box.write("home/work/" + name, "test fixture")
            if name == "tool" { XCTAssertEqual(chmod(box.home + "/work/tool", 0o755), 0) }
            XCTAssertEqual(code { try policy.resolveForOpen("~/work/" + name) }, .denied, name)
        }
        for name in ["Evil.app", "job.workflow", "settings.prefPane"] {
            try FileManager.default.createDirectory(atPath: box.home + "/work/" + name, withIntermediateDirectories: true)
            XCTAssertEqual(code { try policy.resolveForOpen("~/work/" + name) }, .denied, name)
        }
        try FileManager.default.createSymbolicLink(atPath: box.home + "/work/launch", withDestinationPath: box.home + "/work/Evil.app")
        XCTAssertEqual(code { try policy.resolveForOpen("~/work/launch") }, .denied, "a symlink cannot disguise a runnable bundle")
    }

    func testAdbVersions() {
        let parsed = MacCapAdb.parseVersion("Android Debug Bridge version 1.0.41\nVersion 35.0.2-12147458\nInstalled as /x/adb\n")
        XCTAssertEqual(parsed?.version, "1.0.41")
        XCTAssertEqual(parsed?.proto, 41)
        XCTAssertNil(MacCapAdb.parseVersion("adb: command not found"))
        XCTAssertEqual(MacCapAdb.request("host:version"), Data("000chost:version".utf8))
        XCTAssertEqual(MacCapAdb.parseHostVersion(Data("OKAY00040029".utf8)), 41)
        XCTAssertNil(MacCapAdb.parseHostVersion(Data("FAIL0004nope".utf8)))
        XCTAssertNil(MacCapAdb.parseHostVersion(Data("OKAY0029".utf8)))
    }

    func testAdbProbeTalksToAServer() throws {
        let (fd, port) = try Self.listen()
        defer { close(fd) }
        let served = expectation(description: "served")
        let thread = Thread {
            let conn = accept(fd, nil, nil)
            var buf = [UInt8](repeating: 0, count: 64)
            let n = recv(conn, &buf, buf.count, 0)
            let got = n > 0 ? String(decoding: buf[0..<n], as: UTF8.self) : ""
            let reply = got == "000chost:version" ? "OKAY00040029" : "FAIL0004oops"
            _ = reply.withCString { send(conn, $0, 12, 0) }
            close(conn)
            served.fulfill()
        }
        thread.start()
        XCTAssertEqual(MacCapAdbProbe.serverVersion(port: port, timeout: 2), 41)
        wait(for: [served], timeout: 5)
        // Nothing listening: no server, and none is started.
        close(fd)
        XCTAssertNil(MacCapAdbProbe.serverVersion(port: port, timeout: 1))
    }

    @MainActor
    func testIdleWaitRunsItsCallbacksOnTheMainActor() async {
        // F-N1 shape: a non-isolated async helper would run these on the global executor.
        let ready = await MacCapIdle.waitUntilIdle(need: 0, timeout: 1,
                                                   idle: { MainActor.preconditionIsolated(); return 1 },
                                                   sleep: { _ in MainActor.preconditionIsolated() },
                                                   cancelled: { MainActor.preconditionIsolated(); return false })
        XCTAssertTrue(ready)
    }

    /// D67: 「等我空闲」 waits 30 s of rest, then a 3 s countdown that input ends.
    @MainActor
    func testIdleThresholdAndCountdown() async {
        XCTAssertEqual(MacCapIdle.threshold, 30)
        XCTAssertEqual(MacCapIdle.countdown, 3)
        var idle = 30.0
        var slept = 0.0
        let quiet = await MacCapIdle.countDown(seconds: 3, idle: { idle }, sleep: { s in slept += s; idle += s }, cancelled: { false })
        XCTAssertTrue(quiet)
        XCTAssertEqual(slept, 3, accuracy: 0.001)

        // The user moves the mouse at 1.2 s: idle time drops, the job does not start.
        idle = 31
        slept = 0
        let moved = await MacCapIdle.countDown(seconds: 3, idle: { idle }, sleep: { s in
            slept += s
            idle = slept >= 1.2 ? slept - 1.2 : idle + s
        }, cancelled: { false })
        XCTAssertFalse(moved)
        XCTAssertLessThan(slept, 1.35, "stops at the first look after the input")

        // 「取消」 on the card.
        var looks = 0
        let cancelled = await MacCapIdle.countDown(seconds: 3, idle: { 40 + Double(looks) }, sleep: { _ in looks += 1 },
                                                   cancelled: { looks >= 5 })
        XCTAssertFalse(cancelled)
        XCTAssertEqual(looks, 5)
    }

    func testRemoteActivityCountsByID() {
        var remote = MacCapRemoteActivity()
        XCTAssertEqual(remote.apply(["type": "activity", "id": 7, "op": "phone.tap"]), 1)
        XCTAssertEqual(remote.apply(["type": "activity", "id": 7, "op": "phone.tap"]), 0, "a repeated start (snapshot) is not counted twice")
        XCTAssertEqual(remote.apply(["type": "activity", "id": 8, "op": "phone.text"]), 1)
        XCTAssertEqual(remote.apply(["type": "activity", "id": 9, "done": true]), 0, "an end without a start")
        XCTAssertEqual(remote.apply(["type": "activity", "id": 7, "done": true]), -1)
        XCTAssertEqual(remote.apply(["type": "activity", "id": 7, "done": true]), 0)
        XCTAssertEqual(remote.apply(["type": "macActivity", "id": 10]), 0)
        XCTAssertEqual(remote.apply(["type": "activity", "op": "phone.tap"]), 0, "no id")
        XCTAssertEqual(remote.count, 1)
        XCTAssertEqual(remote.reset(), [8], "the connection returns the still-open owner id")
        XCTAssertEqual(remote.count, 0)
        XCTAssertEqual(remote.reset(), [], "reset is idempotent")
        XCTAssertEqual(remote.apply(["type": "activity", "id": 8, "done": true]), 0)
    }

    @MainActor
    func testIdleWait() async {
        var idle = 0.0
        var slept = 0.0
        let ready = await MacCapIdle.waitUntilIdle(need: 5, timeout: 60, idle: { idle }, sleep: { s in slept += s; idle += s },
                                                   cancelled: { false })
        XCTAssertTrue(ready)
        XCTAssertGreaterThanOrEqual(idle, 5)
        XCTAssertLessThan(slept, 10)

        // The user keeps working: never idle, gives up at the timeout.
        var waited = 0.0
        let busy = await MacCapIdle.waitUntilIdle(need: 5, timeout: 20, idle: { 0.5 }, sleep: { waited += $0 }, cancelled: { false })
        XCTAssertFalse(busy)
        XCTAssertGreaterThanOrEqual(waited, 20)
        XCTAssertLessThan(waited, 23)

        var calls = 0
        let cancelled = await MacCapIdle.waitUntilIdle(need: 5, timeout: 60, idle: { 0 }, sleep: { _ in calls += 1 },
                                                       cancelled: { calls >= 2 })
        XCTAssertFalse(cancelled)
    }

    private static func listen() throws -> (Int32, Int) {
        #if canImport(Darwin)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_addr.s_addr = in_addr_t(0x7F00_0001).bigEndian
        let size = socklen_t(MemoryLayout<sockaddr_in>.size)
        guard withUnsafePointer(to: &addr, { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { sysBind(fd, $0, size) } }) == 0,
              listenSocket(fd) == 0 else { throw LoomError.message("listen") }
        var out = sockaddr_in()
        var outSize = size
        _ = withUnsafeMutablePointer(to: &out) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &outSize) } }
        return (fd, Int(UInt16(bigEndian: out.sin_port)))
    }
}

private func listenSocket(_ fd: Int32) -> Int32 {
    #if canImport(Darwin)
    return Darwin.listen(fd, 4)
    #else
    return Glibc.listen(fd, 4)
    #endif
}

/// BG187-01: the kill switch reaches every stored policy, including hosts
/// the list cannot read (kept by BG162-01) whose policy was never loaded.
final class MacCapKillSwitchTests: XCTestCase {
    func testStoredHostsCoverEveryPolicyKeyOnly() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "maccap-kill-\(UUID().uuidString)"))
        let store = MacCapPolicyStore(defaults: defaults)
        let listed = UUID(), unreadableHost = UUID(), corrupt = UUID(), channel = UUID()
        var on = MacCapHostPolicy()
        on.enabled = true
        XCTAssertTrue(store.write(on, host: listed))
        XCTAssertTrue(store.write(on, host: unreadableHost))
        defaults.set(Data("x".utf8), forKey: MacCapPolicyStore.key(corrupt) + ".corrupt")
        defaults.set(Data("[]".utf8), forKey: "loom.maccap.channels.\(channel.uuidString)")
        defaults.set(true, forKey: "loom.maccap.notAHost")
        XCTAssertEqual(Set(store.storedHosts()), [listed, unreadableHost])
        // What disableAll does for each: switch it off; it stays off when read again.
        for host in store.storedHosts() {
            guard case .stored(let policy) = store.read(host) else { return XCTFail("\(host)") }
            XCTAssertTrue(store.write(MacCapPolicyEngine.switched(policy, on: false), host: host))
        }
        for host in [listed, unreadableHost] {
            guard case .stored(let policy) = store.read(host) else { return XCTFail("\(host)") }
            XCTAssertFalse(policy.enabled, "an upgrade must not bring \(host) back switched on")
        }
    }

    /// BG198-01: an unreadable (or newer-version) value is stored off, its
    /// bytes backed up; an earlier backup is kept; a failed backup changes nothing.
    func testUnreadablePolicyIsSwitchedOffAfterABackup() throws {
        let defaults = try XCTUnwrap(DroppingDefaults(suiteName: "maccap-kill-\(UUID().uuidString)"))
        let store = MacCapPolicyStore(defaults: defaults, diagnostics: ShellDiagnostics())
        let host = UUID(), key = MacCapPolicyStore.key(host)
        let newer = Data(#"{"enabled":true,"fileRoots":{"v2":["~"]}}"#.utf8)
        let earlier = Data("x".utf8)
        defaults.set(newer, forKey: key)
        defaults.set(earlier, forKey: key + ".corrupt")
        XCTAssertEqual(store.read(host), .unreadable)
        defaults.drop = ".corrupt"
        XCTAssertFalse(store.switchOffUnreadable(host))
        XCTAssertEqual(defaults.data(forKey: key), newer, "no backup, no write")
        defaults.drop = nil
        XCTAssertTrue(store.switchOffUnreadable(host))
        XCTAssertEqual(store.read(host), .stored(MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false)), "off, readable by this version")
        XCTAssertEqual(defaults.data(forKey: key + ".corrupt"), earlier)
        let backups = defaults.dictionaryRepresentation().filter { $0.key.hasPrefix(key + ".corrupt-") }
        XCTAssertEqual(backups.values.compactMap { $0 as? Data }, [newer])
        XCTAssertEqual(store.storedHosts(), [host], "backups are not hosts")
        var on = MacCapHostPolicy()
        on.enabled = true
        XCTAssertTrue(store.write(on, host: host))
        XCTAssertTrue(store.switchOffUnreadable(host))
        XCTAssertEqual(store.read(host), .stored(on), "a readable value is left to the switch")
    }

    func testDisableAllWalksTheStoredPolicies() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let all = try LoomSource.slice(center, from: "func disableAll(", to: "private func revoke(")
        XCTAssertTrue(all.contains("policyStore.storedHosts()"), "not only the hosts the list can read")
        let off = try XCTUnwrap(all.range(of: "policyStore.switchOffUnreadable(host)"), "unreadable values are stored off")
        XCTAssertLessThan(off.lowerBound, try XCTUnwrap(all.range(of: "setEnabled(false, for: host)")).lowerBound)
    }

    func testPolicyStoreRemoveDeletesPolicyAndAllCorruptBackupsForOneHostOnly() throws {
        let suite = "maccap-policy-remove-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = MacCapPolicyStore(defaults: defaults, diagnostics: ShellDiagnostics())
        let gone = UUID(), keep = UUID()
        let goneKey = MacCapPolicyStore.key(gone), keepKey = MacCapPolicyStore.key(keep)

        XCTAssertTrue(store.write(MacCapHostPolicy(enabled: false), host: gone))
        defaults.set(Data("corrupt1".utf8), forKey: goneKey + ".corrupt")
        defaults.set(Data("corrupt2".utf8), forKey: goneKey + ".corrupt-1700000000")
        defaults.set(Data("corrupt3".utf8), forKey: goneKey + ".corrupt-1700000001")

        XCTAssertTrue(store.write(MacCapHostPolicy(enabled: true), host: keep))
        defaults.set(Data("keep-corrupt".utf8), forKey: keepKey + ".corrupt")

        store.remove(gone)

        XCTAssertEqual(store.read(gone), .absent)
        XCTAssertNil(defaults.object(forKey: goneKey))
        XCTAssertNil(defaults.object(forKey: goneKey + ".corrupt"))
        XCTAssertNil(defaults.object(forKey: goneKey + ".corrupt-1700000000"))
        XCTAssertNil(defaults.object(forKey: goneKey + ".corrupt-1700000001"))

        XCTAssertEqual(store.read(keep), .stored(MacCapHostPolicy(enabled: true)))
        XCTAssertEqual(defaults.data(forKey: keepKey + ".corrupt"), Data("keep-corrupt".utf8))
    }
}

/// UserDefaults that silently drops writes to keys containing `drop`.
private final class DroppingDefaults: UserDefaults {
    var drop: String?
    override func set(_ value: Any?, forKey key: String) {
        if let drop, key.contains(drop) { return }
        super.set(value, forKey: key)
    }
}
