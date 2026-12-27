import Foundation
import XCTest
@testable import LoomKit

/// 「在 Mac 上打开」: the ssh-config matching, the argument lines and the
/// custom-app rules. The AppKit side (installed apps, Process, NSWorkspace) is
/// Loom/OpenInAppService.swift and is exercised by the real app.
final class OpenInAppTests: XCTestCase {
    // MARK: ssh config

    func testParseKeywordsHostPatternsAndFirstValueWins() {
        let text = """
        # a comment
        Host devbox
          HostName 192.0.2.3
          User me
          Port 2222
          HostName ignored.example

        Host=alias2 alias3
          HostName=box.example
        Match host *.corp
          HostName match.example
        Host *
          User nobody
        """
        let entries = SSHConfig.parse(text)
        XCTAssertEqual(entries.count, 3)
        XCTAssertEqual(entries[0].patterns, ["devbox"])
        XCTAssertEqual(entries[0].hostName, "192.0.2.3", "the first obtained value wins")
        XCTAssertEqual(entries[0].user, "me")
        XCTAssertEqual(entries[0].port, 2222)
        XCTAssertEqual(entries[1].patterns, ["alias2", "alias3"])
        XCTAssertEqual(entries[1].hostName, "box.example")
        XCTAssertNil(entries[1].user)
        // Match blocks take no alias; the wildcard entry remains but is never
        // offered as a destination.
        XCTAssertEqual(entries[2].patterns, ["*"])
        XCTAssertNil(entries[2].hostName)
    }

    func testAliasPrefersANamedHostOverTheAddressItself() {
        let entries = SSHConfig.parse("""
        Host 192.0.2.3
          User direct
        Host devbox
          HostName 192.0.2.3
        Host other
          HostName 198.51.100.9
        """)
        XCTAssertEqual(SSHConfig.alias(for: "192.0.2.3", entries: entries), "devbox")
        XCTAssertEqual(SSHConfig.alias(for: "DEVBOX", entries: entries), "devbox", "host names are case-insensitive")
        XCTAssertEqual(SSHConfig.alias(for: "198.51.100.9", entries: entries), "other")
        XCTAssertNil(SSHConfig.alias(for: "192.0.2.1", entries: entries))
    }

    func testAliasSkipsWildcardsNegationAndPercentExpansion() {
        let entries = SSHConfig.parse("""
        Host *
          HostName 192.0.2.3
        Host !bad
          HostName 192.0.2.3
        Host proxy
          HostName %h.internal
        """)
        XCTAssertNil(SSHConfig.alias(for: "192.0.2.3", entries: entries))
        XCTAssertFalse(SSHConfig.isConcrete("*.example"))
        XCTAssertFalse(SSHConfig.isConcrete("bad host"))
        XCTAssertFalse(SSHConfig.isConcrete("a@b"))
        XCTAssertTrue(SSHConfig.isConcrete("devbox-1.sg"))
        // An address used as its own Host pattern is a valid last resort.
        XCTAssertEqual(SSHConfig.alias(for: "192.0.2.3", entries: SSHConfig.parse("Host 192.0.2.3")), "192.0.2.3")
    }

    func testIncludeGlobMatchesAndExpandsInStableOrder() {
        XCTAssertTrue(SSHConfigGlob.matches("*.conf", "work.conf"))
        XCTAssertTrue(SSHConfigGlob.matches("dev-?", "dev-1"))
        XCTAssertFalse(SSHConfigGlob.matches("dev-?", "dev-12"))
        XCTAssertTrue(SSHConfigGlob.matches("a*b*c", "axxbyyc"))

        let tree: [String: [String]] = [
            "/home/u/.ssh": ["config", "config.d", "known_hosts"],
            "/home/u/.ssh/config.d": ["b.conf", "a.conf", "notes.txt"],
        ]
        let list = { (dir: String) in tree[dir] ?? [] }
        XCTAssertEqual(SSHConfigGlob.expand("~/.ssh/config.d/*.conf", relativeTo: "/tmp", home: "/home/u", list: list),
                       ["/home/u/.ssh/config.d/a.conf", "/home/u/.ssh/config.d/b.conf"])
        XCTAssertEqual(SSHConfigGlob.expand("config.d/*.conf", relativeTo: "/home/u/.ssh", home: "/home/u", list: list),
                       ["/home/u/.ssh/config.d/a.conf", "/home/u/.ssh/config.d/b.conf"])
        XCTAssertEqual(SSHConfigGlob.expand("~/missing/*.conf", relativeTo: "/tmp", home: "/home/u", list: list), [])
    }

    func testSSHCommentsEndAtCommentTokens() {
        let entries = SSHConfig.parse("""
        Host devbox # prod box
          HostName 198.51.100.7 # address note
          User me # login note
          Port 2222 # port note
        Host devbox#suffix # another comment
          HostName host#suffix
        """)
        XCTAssertEqual(entries, [
            SSHConfig.Entry(patterns: ["devbox"], hostName: "198.51.100.7", user: "me", port: 2222),
            SSHConfig.Entry(patterns: ["devbox#suffix"], hostName: "host#suffix"),
        ])
        XCTAssertEqual(SSHConfigFiles.includePatterns("Include=config.d/* hosts/* # ignore this"), ["config.d/*", "hosts/*"])
        XCTAssertEqual(SSHConfigFiles.includePatterns("Include config#prod/* # ignore this"), ["config#prod/*"])
        XCTAssertEqual(SSHConfigFiles.includePatterns("# Include hidden"), [])
    }

    func testIncludeGlobsRequireAnExplicitDotInEachComponent() {
        XCTAssertFalse(SSHConfigGlob.matches("*", ".old.bak"))
        XCTAssertFalse(SSHConfigGlob.matches("?old.bak", ".old.bak"))
        XCTAssertTrue(SSHConfigGlob.matches(".old*", ".old.bak"))
        let tree = [
            "/home/u/.ssh": [".hidden", "config.d"],
            "/home/u/.ssh/.hidden": ["a.conf"],
            "/home/u/.ssh/config.d": [".old.conf", "a.conf"],
        ]
        let list = { (dir: String) in tree[dir] ?? [] }
        XCTAssertEqual(SSHConfigGlob.expand("*/*.conf", relativeTo: "/home/u/.ssh", home: "/home/u", list: list),
                       ["/home/u/.ssh/config.d/a.conf"])
        XCTAssertEqual(SSHConfigGlob.expand(".hidden/*", relativeTo: "/home/u/.ssh", home: "/home/u", list: list),
                       ["/home/u/.ssh/.hidden/a.conf"])
        XCTAssertEqual(SSHConfigGlob.expand("config.d/.*", relativeTo: "/home/u/.ssh", home: "/home/u", list: list),
                       ["/home/u/.ssh/config.d/.old.conf"])
    }

    func testNestedRelativeIncludesUseTheSSHDirectory() throws {
        let home = try makeSSHHome()
        try writeSSHFile(home, ".ssh/config", "Include config.d/work # decoy\n")
        try writeSSHFile(home, ".ssh/config.d/work", "Include hosts/*\n")
        try writeSSHFile(home, ".ssh/hosts/devbox", "Host devbox\n HostName 198.51.100.7\n")
        try writeSSHFile(home, ".ssh/config.d/hosts/wrong", "Host wrong\n HostName 198.51.100.7\n")
        try writeSSHFile(home, ".ssh/decoy", "Host decoy\n HostName 198.51.100.7\n")
        let entries = try SSHConfigFiles.load(home: home)
        XCTAssertEqual(entries.map(\.patterns), [["devbox"]])
        XCTAssertEqual(SSHConfig.alias(for: "198.51.100.7", entries: entries), "devbox")
    }

    func testIncludesAndCommentsMatchRealSSH() throws {
        let home = try makeSSHHome()
        // The real ssh receives the same private HOME and config. Neither
        // reader can consult the user's actual ~/.ssh or open a connection.
        try writeSSHFile(home, ".ssh/config", "Include config.d/* # ignored\n")
        try writeSSHFile(home, ".ssh/config.d/work", "Include hosts/* # ignored\n")
        try writeSSHFile(home, ".ssh/hosts/devbox", "Host devbox # prod box\n HostName 198.51.100.7 # address\n")
        try writeSSHFile(home, ".ssh/config.d/.old.bak", "Host stale\n HostName 198.51.100.7\n")
        let config = home + "/.ssh/config"
        let entries = try SSHConfigFiles.load(home: home)
        XCTAssertEqual(entries.map(\.patterns), [["devbox"]])
        XCTAssertEqual(SSHConfig.alias(for: "198.51.100.7", entries: entries), "devbox")
        for alias in ["devbox", "stale", "prod", "box"] {
            let expected = alias == "devbox" ? "198.51.100.7" : alias
            let actual = try sshHostName(config: config, alias: alias, privateHome: home)
            XCTAssertEqual(actual, expected, "ssh -G \(alias)")
            XCTAssertEqual(entries.first { $0.patterns.contains(alias) }?.hostName ?? alias, actual)
            print("ssh -G \(alias): hostname \(actual)")
        }
        // An explicit dot pattern does include the backup, just like glob(3).
        try writeSSHFile(home, ".ssh/config", "Include config.d/.old*\n")
        let explicit = try SSHConfigFiles.load(home: home)
        XCTAssertEqual(SSHConfig.alias(for: "198.51.100.7", entries: explicit), "stale")
        XCTAssertEqual(try sshHostName(config: config, alias: "stale", privateHome: home), "198.51.100.7")
    }

    // MARK: launch lines

    func testLocalLaunchLines() {
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/w/a", "/w/b"], line: nil, remote: .vscode, alias: nil),
                       ["/w/a", "/w/b"], "VS Code opens several folders as one window")
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/w/a.go"], line: 12, remote: .vscode, alias: nil),
                       ["--goto", "/w/a.go:12"])
        // A local-only app gets the path and never a --goto it does not know.
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/w/a.go"], line: 12, remote: nil, alias: nil), ["/w/a.go"])
    }

    func testRemoteLaunchLinesUseTheValidatedAlias() {
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/data/w"], line: nil, remote: .vscode, alias: "devbox"),
                       ["--remote", "ssh-remote+devbox", "/data/w"])
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/data/w/a.go"], line: 7, remote: .vscode, alias: "me@devbox"),
                       ["--remote", "ssh-remote+me@devbox", "--goto", "/data/w/a.go:7"])
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/data/w"], line: nil, remote: .zed, alias: "devbox"),
                       ["ssh://devbox/data/w"])
        XCTAssertEqual(OpenInAppPlanner.zedURL(alias: "me@devbox", path: "/data/w"), "ssh://me@devbox/data/w")
        // A remote path handed to a local-only app is never turned into a
        // command line; the service refuses it with a readable message first.
        XCTAssertEqual(OpenInAppPlanner.arguments(paths: ["/data/w"], line: nil, remote: nil, alias: "devbox"), [])
    }

    func testAnArgumentWithSpacesStaysOneArgument() {
        let launch = OpenInAppPlanner.launch(command: "/usr/local/bin/code", paths: ["/data/my project"],
                                             line: nil, remote: .vscode, alias: "devbox")
        XCTAssertEqual(launch.executable, "/usr/local/bin/code")
        XCTAssertEqual(launch.arguments, ["--remote", "ssh-remote+devbox", "/data/my project"])
    }

    func testZedRemoteURLsEncodeThePathWithoutChangingItsMeaning() throws {
        for (path, encoded) in [
            ("/data/C#/A?B 100% done", "/data/C%23/A%3FB%20100%25%20done"),
            ("/data/literal%2Fname", "/data/literal%252Fname"),
            ("/data/caf\u{e9}", "/data/caf%C3%A9"),
            ("data/work", "/data/work"),
        ] {
            let text = OpenInAppPlanner.zedURL(alias: "me@devbox", path: path)
            XCTAssertEqual(text, "ssh://me@devbox" + encoded)
            let url = try XCTUnwrap(URLComponents(string: text))
            XCTAssertEqual(url.host, "devbox")
            XCTAssertEqual(url.user, "me")
            XCTAssertNil(url.query)
            XCTAssertNil(url.fragment)
            XCTAssertEqual(url.path, path.hasPrefix("/") ? path : "/" + path)
            XCTAssertEqual(OpenInAppPlanner.arguments(paths: [path], line: nil, remote: .zed, alias: "me@devbox"), [text])
        }
    }

    func testFinderRevealsRunnableBundlesAndOpensOrdinaryFolders() throws {
        XCTAssertFalse(OpenInAppFinder.shouldReveal(path: "/work/folder", isDirectory: true))
        XCTAssertTrue(OpenInAppFinder.shouldReveal(path: "/work/report.pdf", isDirectory: false))
        for ext in ["app", "workflow", "prefPane", "scptd", "plugin", "action"] {
            XCTAssertTrue(OpenInAppFinder.shouldReveal(path: "/work/target." + ext, isDirectory: true), ext)
        }
        let reveal = try LoomSource.slice(try LoomSource.read("OpenInAppService.swift"), from: "static func reveal(", to: "/// Small thread-safe buffer")
        let resolve = try XCTUnwrap(reveal.range(of: "resolvingSymlinksInPath()"))
        let check = try XCTUnwrap(reveal.range(of: "OpenInAppFinder.shouldReveal(path: url.path, isDirectory: isDirectory.boolValue)"))
        XCTAssertLessThan(resolve.upperBound, check.lowerBound, "a symlink must use the target bundle's name")
        XCTAssertTrue(reveal.contains("activateFileViewerSelecting(files)"))
    }

    private func makeSSHHome() throws -> String {
        let root = FileManager.default.temporaryDirectory.resolvingSymlinksInPath().appendingPathComponent("loom-open-ssh-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        addTeardownBlock {
            do { try FileManager.default.removeItem(at: root) }
            catch { XCTFail("remove private SSH home: \(error)") }
        }
        return root.path
    }

    private func writeSSHFile(_ home: String, _ relative: String, _ text: String) throws {
        let file = URL(fileURLWithPath: home).appendingPathComponent(relative)
        try FileManager.default.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
        try text.write(to: file, atomically: false, encoding: .utf8)
    }

    private func sshHostName(config: String, alias: String, privateHome: String) throws -> String {
        let process = Process(), output = Pipe(), errors = Pipe()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/ssh")
        process.arguments = ["-G", "-F", config, alias]
        var environment = ProcessInfo.processInfo.environment
        environment["HOME"] = privateHome
        process.environment = environment
        process.standardOutput = output
        process.standardError = errors
        try process.run()
        let text = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        process.waitUntilExit()
        let error = String(decoding: errors.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        XCTAssertEqual(process.terminationStatus, 0, error)
        return String(try XCTUnwrap(text.split(separator: "\n").first { $0.hasPrefix("hostname ") }).dropFirst("hostname ".count))
    }

    // MARK: custom apps

    func testCustomRulesKeepTheIdOfAnUnchangedCommand() throws {
        let previous = [OpenInAppCustom(id: "custom-12345678", label: "Sublime", command: "subl")]
        let list = try OpenInAppCustomRules.normalize([
            OpenInAppCustomDraft(label: "  Sublime Text  ", command: "subl"),
            OpenInAppCustomDraft(label: "Zed", command: "zed"),
        ], keeping: previous)
        XCTAssertEqual(list[0].id, "custom-12345678", "a renamed label keeps the command's id")
        XCTAssertEqual(list[0].label, "Sublime Text")
        XCTAssertEqual(list[1].label, "Zed")
        XCTAssertTrue(list[1].id.hasPrefix("custom-"))
        XCTAssertTrue(list[1].id != list[0].id)
    }

    func testCustomRulesRejectWhatCannotBeLaunchedSafely() {
        func problem(_ drafts: [OpenInAppCustomDraft]) -> String? {
            do { _ = try OpenInAppCustomRules.normalize(drafts, keeping: []); return nil }
            catch let failure as OpenInAppFailure { return failure.message }
            catch { return error.localizedDescription }
        }
        XCTAssertEqual(problem([.init(label: "", command: "code")]), "App 名称不能为空")
        XCTAssertEqual(problem([.init(label: "X", command: "")]), "「X」的命令不能为空")
        XCTAssertTrue(problem([.init(label: "X", command: "code --wait")])?.contains("不能带参数") == true)
        XCTAssertEqual(problem([.init(label: "A", command: "code"), .init(label: "B", command: "code")]), "命令重复：code")
        XCTAssertTrue(problem([.init(label: String(repeating: "x", count: 61), command: "code")])?.hasPrefix("App 名称最多 60 个字") == true)
        let many = (0...OpenInAppCustomRules.maxApps).map { OpenInAppCustomDraft(label: "A\($0)", command: "app\($0)") }
        XCTAssertEqual(problem(many), "最多添加 20 个外部 App")
    }

    func testCustomRemoteStyleFollowsTheLauncher() {
        XCTAssertEqual(OpenInAppCustomRules.remoteStyle(command: "code"), .vscode)
        XCTAssertEqual(OpenInAppCustomRules.remoteStyle(command: "/usr/local/bin/code-insiders"), .vscode)
        XCTAssertEqual(OpenInAppCustomRules.remoteStyle(command: "cursor"), .vscode)
        XCTAssertEqual(OpenInAppCustomRules.remoteStyle(command: "zed"), .zed)
        XCTAssertNil(OpenInAppCustomRules.remoteStyle(command: "subl"))
    }

    // MARK: page payload

    func testCatalogJSONCarriesWhatThePageNeeds() throws {
        let apps = [
            OpenInApp(id: "vscode", label: "VS Code", command: "/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code",
                      installed: true, remote: .vscode),
            OpenInAppFinder.entry,
            OpenInApp(id: "custom-12345678", label: "Sublime", command: "/usr/local/bin/subl", installed: false, custom: true),
        ]
        var appsWithID = apps
        appsWithID[2].remote = nil
        let text = OpenInAppMessage.catalog(id: 7, apps: appsWithID)
        XCTAssertTrue(text.contains(#""type":"openInApps""#))
        XCTAssertTrue(text.contains(#""id":7"#))
        XCTAssertTrue(text.contains(#""id":"vscode""#))
        XCTAssertTrue(text.contains(#""remote":"vscode""#))
        XCTAssertTrue(text.contains(#""id":"finder""#))
        XCTAssertTrue(text.contains(#""installed":false"#))
        XCTAssertTrue(text.contains("loom:native"), "the page receives it as a native event")
        XCTAssertNil(appsWithID[2].json["remote"], "a nil remote is omitted")
        XCTAssertFalse(text.contains(#""remote":"""#), "a nil remote is never an empty string")
        XCTAssertTrue(OpenInAppMessage.result(id: 8, ok: false, message: "no alias").contains(#""ok":false"#))
    }

    func testOpenInAppRunDisarmsEOFAndNullsStdioAndWindowOffloadsCatalogAndSave() throws {
        let service = try LoomSource.read("OpenInAppService.swift")
        let run = try LoomSource.slice(service, from: "static func run(_ plan: OpenInAppLaunch)", to: "static func openApplication(")
        XCTAssertTrue(run.contains("process.standardOutput = FileHandle.nullDevice"), "unread stdout pipe must not deadlock")
        XCTAssertTrue(run.contains("process.standardInput = FileHandle.nullDevice"))
        XCTAssertFalse(run.contains("process.standardOutput = Pipe()"))
        XCTAssertTrue(run.contains("if chunk.isEmpty {\n                handle.readabilityHandler = nil\n                return\n            }"),
                      "EOF must disarm readabilityHandler immediately to prevent 100% CPU spin")
        let runCatch = try LoomSource.slice(run, from: "} catch {", to: "let deadline =")
        XCTAssertTrue(runCatch.contains("errorPipe.fileHandleForReading.readabilityHandler = nil"),
                      "launch failure must disarm readabilityHandler")

        let window = try LoomSource.read("LoomWindow.swift")
        let query = try LoomSource.slice(window, from: "case \"openInAppsQuery\":", to: "case \"openInAppsSave\":")
        XCTAssertTrue(query.contains("enqueueOpenInApps(id: id)"))
        XCTAssertTrue(query.contains("OpenInAppService.catalog()"))

        let save = try LoomSource.slice(window, from: "case \"openInAppsSave\":", to: "case \"openInApp\":")
        XCTAssertTrue(save.contains("enqueueOpenInApps(id: id, allowAfterClose: true)"))
        XCTAssertTrue(save.contains("OpenInAppService.save(drafts: drafts)"))

        let enqueue = try LoomSource.slice(window, from: "private func enqueueOpenInApps(", to: "func windowWillClose(")
        XCTAssertTrue(enqueue.contains("await previous?.value"))
        XCTAssertTrue(enqueue.contains("Task.detached(priority: .userInitiated)"))
        XCTAssertTrue(enqueue.contains("guard let self, !self.closed else { return }"))
    }

    func testOpenInAppRunKeepsDiscardOnlyStderrDrainForStillRunningChild() throws {
        let service = try LoomSource.read("OpenInAppService.swift")
        let run = try LoomSource.slice(service, from: "static func run(_ plan: OpenInAppLaunch)", to: "static func openApplication(")
        XCTAssertTrue(run.contains("var launched = false"))
        let launchTry = try LoomSource.slice(run, from: "do {", to: "} catch {")
        let runIdx = try XCTUnwrap(launchTry.range(of: "try process.run()")).lowerBound
        let launchedIdx = try XCTUnwrap(launchTry.range(of: "launched = true")).lowerBound
        let closeWriteIdx = try XCTUnwrap(launchTry.range(of: "try? errorPipe.fileHandleForWriting.close()")).lowerBound
        XCTAssertLessThan(runIdx, launchedIdx)
        XCTAssertLessThan(launchedIdx, closeWriteIdx)

        let deferBlock = try LoomSource.slice(run, from: "defer {", to: "do {\n            try process.run()")
        let runningBranch = try LoomSource.slice(deferBlock, from: "if launched && process.isRunning {", to: "} else {")
        XCTAssertTrue(runningBranch.contains("if handle.availableData.isEmpty"))
        XCTAssertTrue(runningBranch.contains("handle.readabilityHandler = nil"))
        XCTAssertFalse(runningBranch.contains("errors"), "discard-only stderr drain must not retain ErrorCollector")
        XCTAssertFalse(runningBranch.contains("process.terminationStatus"), "discard-only stderr drain must not retain Process")
        let stoppedBranch = try LoomSource.slice(deferBlock, from: "} else {", to: "        }\n")
        XCTAssertTrue(stoppedBranch.contains("errorPipe.fileHandleForReading.readabilityHandler = nil"))
    }
}
