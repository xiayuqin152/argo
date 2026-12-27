import Foundation
import XCTest
@testable import LoomKit

final class HostArchiveTests: XCTestCase {
    func testFirstLaunchAndSavedHostsRoundTrip() throws {
        let fixture = try ArchiveFixture()
        let fresh = fixture.load()
        XCTAssertTrue(fresh.hosts.isEmpty)
        XCTAssertNil(fresh.loadError)
        XCTAssertNil(fresh.recoveryNotice)
        var hosts = fresh.hosts
        let local = LocalHostIdentity.ensureLocal(in: &hosts).host
        try fresh.save(hosts)
        let loaded = fixture.load()
        XCTAssertNil(loaded.loadError)
        XCTAssertNil(loaded.recoveryNotice)
        XCTAssertEqual(loaded.hosts.map(\.id), [local.id])
        try loaded.save([])
        XCTAssertTrue(fixture.load().hosts.isEmpty)
        XCTAssertFalse(FileManager.default.fileExists(atPath: fixture.backupDirectory.path))
    }

    /// BG162-01: one broken entry, one entry with a value only a newer Argo
    /// knows, and two good ones. The good ones load with their ids; the other
    /// two are kept exactly and written back; nothing is deleted or backed up.
    func testBrokenAndNewerEntriesAreIsolatedAndKept() throws {
        let fixture = try ArchiveFixture()
        let good = [LoomHost.local(), try remoteHost()]
        let encoded = try good.map { try JSONSerialization.jsonObject(with: JSONEncoder().encode($0)) }
        let broken: [String: Any] = ["id": "not-a-uuid", "name": "坏的"]
        let newer: [String: Any] = ["id": "6A6B2F86-9C6C-4451-8738-669D117BA766", "name": "新版本的", "transport": "future-transport"]
        let original = try JSONSerialization.data(withJSONObject: [encoded[0], broken, newer, encoded[1]])
        fixture.defaults.set(original, forKey: "loom.hosts")
        let archive = fixture.load()
        XCTAssertEqual(archive.hosts.map(\.id), good.map(\.id), "the good ones load, ids unchanged")
        XCTAssertNil(archive.loadError, "isolating an entry does not make the list read-only")
        XCTAssertEqual(archive.unreadable.map(\.name), ["坏的", "新版本的"])
        XCTAssertEqual(archive.unreadable.map(\.newer), [false, true])
        XCTAssertNil(archive.unreadable[0].id)
        XCTAssertEqual(archive.unreadable[1].id?.uuidString, "6A6B2F86-9C6C-4451-8738-669D117BA766")
        XCTAssertTrue(archive.unreadable[1].reason.contains("更新版本"), archive.unreadable[1].reason)
        XCTAssertTrue(try XCTUnwrap(archive.recoveryNotice).contains("2 台远程记录"))
        XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original, "loading writes nothing")
        XCTAssertFalse(FileManager.default.fileExists(atPath: fixture.backupDirectory.path), "no backup-and-delete path")

        // A save (a new pairing) keeps both kept entries; the next load sees the same.
        var hosts = archive.hosts
        hosts.append(try remoteHost())
        try archive.save(hosts)
        let again = fixture.load()
        XCTAssertEqual(again.hosts.map(\.id), hosts.map(\.id))
        XCTAssertEqual(again.unreadable.map(\.name), ["坏的", "新版本的"])
        XCTAssertEqual(fixture.defaults.integer(forKey: "loom.hosts.version"), HostArchive.version)
        let entries = try XCTUnwrap(JSONSerialization.jsonObject(with: try XCTUnwrap(fixture.defaults.data(forKey: "loom.hosts"))) as? [[String: Any]],
                                    "still a bare array: an older Argo after a rollback reads it")
        XCTAssertEqual(entries.first { $0["name"] as? String == "新版本的" }?["transport"] as? String, "future-transport", "the newer value is not rewritten")

        // The user removes the broken one from Settings; the newer one stays.
        try again.removeUnreadable(at: 0)
        XCTAssertEqual(fixture.load().unreadable.map(\.name), ["新版本的"])
    }

    /// BG187-02: an unreadable 「本机」 entry is not replaced by a second local
    /// host. This run uses a stand-in with the same id (layouts and cookies by
    /// id still match) that is never saved while the original is kept.
    func testUnreadableLocalEntryIsNotReplacedByASecondLocal() throws {
        let fixture = try ArchiveFixture()
        let localID = UUID()
        let brokenLocal: [String: Any] = ["id": localID.uuidString, "name": "本机", "runtime": "local", "gatewayPort": "坏"]
        let remote = try JSONSerialization.jsonObject(with: JSONEncoder().encode(try remoteHost()))
        fixture.defaults.set(try JSONSerialization.data(withJSONObject: [brokenLocal, remote]), forKey: "loom.hosts")
        let archive = fixture.load()
        XCTAssertTrue(try XCTUnwrap(archive.unreadable.first).isLocal)
        let standIn = try XCTUnwrap(archive.localStandIn(), "the stand-in for this run")
        XCTAssertEqual(standIn.id, localID, "same id: layouts, cookies, page data still match")
        var hosts = archive.hosts
        hosts.insert(standIn, at: 0)
        XCTAssertFalse(LocalHostIdentity.ensureLocal(in: &hosts).created, "no second local host")
        try archive.save(hosts)
        let again = fixture.load()
        XCTAssertEqual(again.hosts.filter(\.isLocal).count, 0, "the stand-in is not saved next to the kept original")
        XCTAssertEqual(again.unreadable.map(\.isLocal), [true])
        // Delete before the caller has requested a stand-in or saved anything.
        try again.removeUnreadable(at: 0)
        let reloaded = fixture.load()
        XCTAssertEqual(reloaded.hosts, hosts, "deletion must persist the stand-in without a later save")
        XCTAssertEqual(reloaded.hosts.filter(\.isLocal).map(\.id), [localID])
        XCTAssertTrue(reloaded.unreadable.isEmpty)
        XCTAssertNil(reloaded.localStandIn())
    }

    func testDeletingLocalWithInvalidIDKeepsItsGeneratedStandIn() throws {
        let fixture = try ArchiveFixture()
        let broken = Data(#"[{"id":"bad","runtime":"local"},{"id":"bad","name":"other"}]"#.utf8)
        fixture.defaults.set(broken, forKey: "loom.hosts")
        let archive = fixture.load()
        let local = try XCTUnwrap(archive.localStandIn())
        try archive.removeUnreadable(at: 0)

        let reloaded = fixture.load()
        XCTAssertEqual(reloaded.hosts, [local])
        XCTAssertEqual(reloaded.unreadable.map(\.name), ["other"])
    }

    func testDeletingUnreadableEntriesKeepsCurrentLocalPortAndSingleIdentity() throws {
        let fixture = try ArchiveFixture()
        let broken = Data(#"[{"id":"bad","name":"remote"},{"id":"bad","runtime":"local"}]"#.utf8)
        fixture.defaults.set(broken, forKey: "loom.hosts")
        let archive = fixture.load()
        var local = try XCTUnwrap(archive.localStandIn())
        local.localPort = 34567
        try archive.save([local])

        try archive.removeUnreadable(at: 0)
        let kept = fixture.load()
        XCTAssertTrue(kept.hosts.isEmpty, "the stand-in stays out of the list until the local entry is deleted")
        XCTAssertEqual(kept.unreadable.map(\.isLocal), [true])
        try archive.removeUnreadable(at: 0)
        XCTAssertEqual(archive.hosts, [local])
        XCTAssertEqual(fixture.load().hosts, [local])
    }

    func testDeletingBrokenLocalKeepsRemoteUUIDSeparateAcrossRestart() throws {
        let fixture = try ArchiveFixture()
        var remote = try remoteHost()
        remote.localPort = 34568
        remote.socksPort = 34569
        remote.transport = .tailcat
        let remoteEntry = try JSONSerialization.jsonObject(with: JSONEncoder().encode(remote))
        let brokenLocal = ["id": remote.id.uuidString.lowercased(), "runtime": "local", "localPort": "坏"]
        let original = try JSONSerialization.data(withJSONObject: [brokenLocal, remoteEntry])
        fixture.defaults.set(original, forKey: "loom.hosts")

        let archive = fixture.load()
        let local = try XCTUnwrap(LocalHostIdentity.local(in: archive.hosts) ?? archive.localStandIn())
        XCTAssertTrue(Set(HostDataStores.all(local.id)).isDisjoint(with: HostDataStores.all(remote.id)))
        XCTAssertEqual(archive.hosts.filter { !$0.isLocal }, [remote])
        XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
        try archive.removeUnreadable(at: 0)

        let reloaded = fixture.load()
        XCTAssertEqual(reloaded.hosts, [local, remote])
        XCTAssertNotEqual(reloaded.hosts.first?.id, remote.id)
        XCTAssertTrue(reloaded.unreadable.isEmpty)
    }

    func testRemovingUnreadableRemoteFirstKeepsItsUUIDAwayFromLocal() throws {
        let fixture = try ArchiveFixture()
        let sharedID = UUID()
        let brokenRemote = ["id": sharedID.uuidString, "localPort": "坏"]
        let brokenLocal = ["id": sharedID.uuidString, "runtime": "local", "localPort": "坏"]
        fixture.defaults.set(try JSONSerialization.data(withJSONObject: [brokenRemote, brokenLocal]), forKey: "loom.hosts")

        let archive = fixture.load()
        let local = try XCTUnwrap(LocalHostIdentity.local(in: archive.hosts) ?? archive.localStandIn())
        XCTAssertNotEqual(local.id, sharedID)
        XCTAssertEqual(archive.unreadable.map(\.isLocal), [false, true])
        try archive.removeUnreadable(at: 0)

        let reloaded = fixture.load()
        XCTAssertEqual(reloaded.hosts, [local])
        XCTAssertEqual(reloaded.unreadable.map(\.id), [sharedID])
        XCTAssertEqual(reloaded.unreadable.map(\.isLocal), [true])
        try reloaded.removeUnreadable(at: 0)
        XCTAssertEqual(fixture.load().hosts, [local])
        XCTAssertTrue(fixture.load().unreadable.isEmpty)
    }

    func testAlreadySavedLocalCollisionIsRepairedBeforePublishingHosts() throws {
        let fixture = try ArchiveFixture()
        var remote = try remoteHost()
        remote.localPort = 34567
        var conflictingLocal = LoomHost.local(id: remote.id)
        conflictingLocal.localPort = remote.localPort
        for hosts in [[remote, conflictingLocal], [conflictingLocal, remote]] {
            let original = try JSONEncoder().encode(hosts)
            fixture.defaults.set(original, forKey: "loom.hosts")

            let archive = fixture.load()
            let local = try XCTUnwrap(LocalHostIdentity.local(in: archive.hosts))
            XCTAssertNotEqual(local.id, remote.id)
            XCTAssertEqual(local.localPort, 0, "keep the remote's saved port")
            XCTAssertEqual(archive.hosts.filter { !$0.isLocal }, [remote])
            XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
            try archive.save(archive.hosts)

            let reloaded = fixture.load()
            XCTAssertEqual(reloaded.hosts.filter(\.isLocal), [local])
            XCTAssertEqual(reloaded.hosts.filter { !$0.isLocal }, [remote])
        }
    }

    func testBackupResetThenRemoteRestoreKeepsRepairedLocalIdentity() throws {
        let fixture = try ArchiveFixture()
        let remote = try remoteHost()
        let shared = [LoomHost.local(id: remote.id), remote]
        fixture.defaults.set(try JSONEncoder().encode(shared), forKey: "loom.hosts")
        let repaired = fixture.load()
        var local = try XCTUnwrap(LocalHostIdentity.local(in: repaired.hosts))
        XCTAssertNotEqual(local.id, remote.id)
        local.localPort = 34567
        try repaired.save([local, remote])

        let remoteEntry = try JSONSerialization.jsonObject(with: JSONEncoder().encode(remote))
        let damaged = try JSONSerialization.data(withJSONObject: ["hosts": [remoteEntry]])
        fixture.defaults.set(damaged, forKey: "loom.hosts")
        let archive = fixture.load()
        let backup = try archive.backupAndReset(keepingLocalFrom: [remote, local])
        let backupData = try Data(contentsOf: backup)
        XCTAssertEqual(backupData, damaged)
        let reset = fixture.load()
        XCTAssertEqual(reset.hosts, [local])

        let backedUp = try XCTUnwrap(JSONSerialization.jsonObject(with: backupData) as? [String: Any])
        let entries = try XCTUnwrap(backedUp["hosts"] as? [Any])
        let restoredRemotes = try JSONDecoder().decode([LoomHost].self, from: JSONSerialization.data(withJSONObject: entries))
        try reset.save(reset.hosts + restoredRemotes)
        XCTAssertEqual(fixture.load().hosts, [local, remote])
        XCTAssertNotEqual(fixture.load().hosts.first?.id, remote.id)
    }

    func testSaveAndResetRejectLocalUUIDAlreadyClaimedByRemote() throws {
        let fixture = try ArchiveFixture()
        let remote = try remoteHost()
        let local = LoomHost.local(id: remote.id)
        let original = try JSONEncoder().encode([remote])
        fixture.defaults.set(original, forKey: "loom.hosts")
        let archive = fixture.load()
        XCTAssertThrowsError(try archive.save([local]))
        XCTAssertThrowsError(try archive.save([local, remote]))
        XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
        XCTAssertEqual(archive.hosts, [remote])

        let unreadableRemote = [["id": remote.id.uuidString, "runtime": "future-remote"]]
        let kept = try JSONSerialization.data(withJSONObject: unreadableRemote)
        fixture.defaults.set(kept, forKey: "loom.hosts")
        XCTAssertThrowsError(try fixture.load().save([local]))
        XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), kept)

        let damaged = Data("[{".utf8)
        fixture.defaults.set(damaged, forKey: "loom.hosts")
        let reset = fixture.load()
        XCTAssertThrowsError(try reset.backupAndReset(keepingLocalFrom: [local, remote]))
        XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), damaged)
        XCTAssertTrue(reset.listUnreadable)
        XCTAssertFalse(FileManager.default.fileExists(atPath: fixture.backupDirectory.path))
    }

    func testResetKeepsRunningLocalAndItsWorkspace() throws {
        let fixture = try ArchiveFixture()
        let original = Data("[{".utf8)
        fixture.defaults.set(original, forKey: "loom.hosts")
        let archive = fixture.load()
        var running = archive.hosts
        let local = LocalHostIdentity.ensureLocal(in: &running).host
        running[0].localPort = 34567
        let layouts = HostLayoutStore(directory: fixture.root.appendingPathComponent("Layouts"))
        let ui: [String: Any] = ["ctx": "root:/project", "contexts": [String: Any]()]
        XCTAssertTrue(layouts.save(hostID: local.id, snapshot: [
            "version": HostLayoutStore.version, "hostID": local.id.uuidString.lowercased(),
            "savedAt": 1, "lastWs": "w1", "workspaces": ["w1": ["savedAt": 1, "ui": ui]],
        ]))

        let backup = try archive.backupAndReset(keepingLocalFrom: running)
        XCTAssertEqual(try Data(contentsOf: backup), original)
        XCTAssertFalse(archive.listUnreadable)
        XCTAssertNil(archive.loadError)
        var restored = archive.hosts
        let current = LocalHostIdentity.ensureLocal(in: &restored)
        XCTAssertEqual(current.host.id, local.id, "reset must reuse the running local UUID")
        XCTAssertFalse(current.created)
        XCTAssertEqual(restored, running)
        XCTAssertEqual(fixture.load().hosts, running)
        XCTAssertEqual(layouts.record(hostID: current.host.id)?["lastWs"] as? String, "w1")
    }

    /// A list written by a newer Argo (higher version) opens read-only and is never rewritten.
    func testNewerListVersionOpensReadOnly() throws {
        let fixture = try ArchiveFixture()
        let host = try JSONSerialization.jsonObject(with: JSONEncoder().encode(try remoteHost()))
        fixture.defaults.set(HostArchive.version + 1, forKey: "loom.hosts.version")
        for (root, count) in [([host], 1), (["hosts": [host]], 0)] as [(Any, Int)] {
            let original = try JSONSerialization.data(withJSONObject: root)
            fixture.defaults.set(original, forKey: "loom.hosts")
            let archive = fixture.load()
            XCTAssertEqual(archive.hosts.count, count, "what this version understands is still usable")
            let error = try XCTUnwrap(archive.loadError)
            XCTAssertTrue(error.contains("更新版本的 Argo"), error)
            XCTAssertFalse(archive.listUnreadable, "an unknown newer format must not offer reset")
            XCTAssertThrowsError(try archive.save(archive.hosts))
            XCTAssertThrowsError(try archive.backupAndReset(keepingLocalFrom: [.local()]))
            XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
            XCTAssertEqual(fixture.defaults.integer(forKey: "loom.hosts.version"), HostArchive.version + 1)
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: fixture.backupDirectory.path))
    }

    func testResetCannotReportABackupIfTheOriginalDisappeared() throws {
        let fixture = try ArchiveFixture()
        fixture.defaults.set(Data("[{".utf8), forKey: "loom.hosts")
        let archive = fixture.load()
        fixture.defaults.removeObject(forKey: "loom.hosts")
        XCTAssertThrowsError(try archive.backupAndReset(keepingLocalFrom: [.local()]))
        XCTAssertTrue(archive.listUnreadable)
        XCTAssertNotNil(archive.loadError)
        XCTAssertNil(fixture.defaults.object(forKey: "loom.hosts"))
    }

    /// A record that is not a list at all: kept untouched and read-only until
    /// the user chooses 「备份并重置」; then the backup holds the exact bytes.
    func testUnreadableListIsKeptUntilTheUserResetsIt() throws {
        for (scenario, value) in [("truncated", Data("[{\"id\":\"broken".utf8)), ("null", Data("null".utf8)), ("wrong root", Data("{}".utf8))] as [(String, Any)] {
            let fixture = try ArchiveFixture()
            fixture.defaults.set(value, forKey: "loom.hosts")
            let archive = fixture.load()
            XCTAssertTrue(archive.hosts.isEmpty, scenario)
            XCTAssertNotNil(archive.loadError, scenario)
            XCTAssertThrowsError(try archive.save([try remoteHost()]), scenario)
            XCTAssertEqual(fixture.defaults.object(forKey: "loom.hosts") as? NSObject, value as? NSObject, "\(scenario): kept as is")
            XCTAssertFalse(FileManager.default.fileExists(atPath: fixture.backupDirectory.path), scenario)
            let backup = try archive.backupAndReset()
            XCTAssertEqual(try Data(contentsOf: backup), value as? Data, scenario)
            try assertPrivateBackup(backup)
            let fresh = fixture.load()
            XCTAssertNil(fresh.loadError, scenario)
            try fresh.save([try remoteHost()])
        }
    }

    /// The 0→1 step: a list from older Argo (no version) loads and is saved with version 1.
    func testBareArrayIsUpgradedOnSave() throws {
        let fixture = try ArchiveFixture()
        let hosts = [LoomHost.local(), try remoteHost()]
        fixture.defaults.set(try JSONEncoder().encode(hosts), forKey: "loom.hosts")
        let archive = fixture.load()
        XCTAssertEqual(archive.hosts, hosts)
        try archive.save(archive.hosts)
        XCTAssertEqual(fixture.defaults.integer(forKey: "loom.hosts.version"), 1)
        XCTAssertEqual(try JSONDecoder().decode([LoomHost].self, from: try XCTUnwrap(fixture.defaults.data(forKey: "loom.hosts"))), hosts,
                       "the array an older Argo decodes")
        XCTAssertEqual(fixture.load().hosts, hosts)
    }

    func testNonDataPreferencesAreBackedUpAsBinaryPropertyListsOnReset() throws {
        for value: Any in ["wrong preferences type", 42, ["hosts": ["unrecognized": true]]] {
            let fixture = try ArchiveFixture()
            fixture.defaults.set(value, forKey: "loom.hosts")
            let stored = try XCTUnwrap(fixture.defaults.object(forKey: "loom.hosts"))
            let archive = fixture.load()
            XCTAssertNotNil(archive.loadError)
            XCTAssertEqual(fixture.defaults.object(forKey: "loom.hosts") as? NSObject, stored as? NSObject, "kept until the user resets")
            let backup = try archive.backupAndReset()
            XCTAssertNil(fixture.defaults.object(forKey: "loom.hosts.version"))
            XCTAssertEqual(backup.pathExtension, "plist")
            let bytes = try Data(contentsOf: backup)
            XCTAssertEqual(bytes.prefix(8), Data("bplist00".utf8))
            var format = PropertyListSerialization.PropertyListFormat.xml
            XCTAssertEqual(try PropertyListSerialization.propertyList(from: bytes, options: [], format: &format) as? NSObject, stored as? NSObject)
            try assertPrivateBackup(backup)
            XCTAssertNil(fixture.defaults.object(forKey: "loom.hosts"))
        }
    }

    /// A reset whose backup cannot be written keeps the original and stays read-only.
    func testResetWithoutABackupKeepsTheOriginal() throws {
        let unwritable = try ArchiveFixture()
        try FileManager.default.createDirectory(at: unwritable.backupDirectory, withIntermediateDirectories: true)
        try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: unwritable.backupDirectory.path)
        defer { try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: unwritable.backupDirectory.path) }
        XCTAssertThrowsError(try Data("probe".utf8).write(to: unwritable.backupDirectory.appendingPathComponent("probe")),
                             "the fixture must really deny writes, including inside a user namespace")
        let notAFolder = try ArchiveFixture()
        try Data("not a directory".utf8).write(to: notAFolder.backupDirectory)
        for fixture in [unwritable, notAFolder] {
            let original = Data("[{".utf8)
            fixture.defaults.set(original, forKey: "loom.hosts")
            let archive = fixture.load()
            XCTAssertThrowsError(try archive.backupAndReset(keepingLocalFrom: [.local()])) {
                XCTAssertTrue($0.localizedDescription.contains(fixture.backupDirectory.path), $0.localizedDescription)
            }
            XCTAssertTrue(archive.listUnreadable)
            XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
            XCTAssertThrowsError(try archive.save([try remoteHost()]))
            XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
        }
    }

    func testValidArchiveIsLoadedWithoutRewritingOrCreatingBackup() throws {
        let fixture = try ArchiveFixture()
        var remote = try remoteHost()
        remote.transport = .tailcat
        remote.localPort = 12345
        remote.socksPort = 12346
        let hosts = [LoomHost.local(), remote]
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let original = try encoder.encode(hosts)
        fixture.defaults.set(original, forKey: "loom.hosts")
        let archive = fixture.load()
        XCTAssertEqual(archive.hosts, hosts)
        XCTAssertNil(archive.loadError)
        XCTAssertNil(archive.recoveryNotice)
        XCTAssertEqual(fixture.defaults.data(forKey: "loom.hosts"), original)
        XCTAssertFalse(FileManager.default.fileExists(atPath: fixture.backupDirectory.path))
    }

    func testRepeatedResetsKeepEachOriginalBackup() throws {
        let fixture = try ArchiveFixture()
        let originals = [Data("null".utf8), Data("[{".utf8)]
        for original in originals {
            fixture.defaults.set(original, forKey: "loom.hosts")
            _ = try fixture.load().backupAndReset()
        }
        let backups = try fixture.backups()
        XCTAssertEqual(backups.count, 2)
        let bytes = try backups.map { try Data(contentsOf: $0) }
        for original in originals { XCTAssertTrue(bytes.contains(original)) }
        for backup in backups { try assertPrivateBackup(backup) }
    }

    /// The app side: unreadable entries are shown in 「连接」 and only the
    /// user deletes one or resets the list; a newer entry has no delete.
    func testConnectionsPageLetsOnlyTheUserDecide() throws {
        let store = try LoomSource.read("HostStore.swift")
        XCTAssertTrue(store.contains("unreadable = archive.unreadable"))
        let initBody = try LoomSource.slice(store, from: "private init()", to: "func host(_ id: UUID)")
        XCTAssertFalse(initBody.contains("removeObject") || initBody.contains("backupAndReset()") || initBody.contains("removeUnreadable("), "loading never drops or resets the archive")
        let standIn = try XCTUnwrap(initBody.range(of: "if let standIn = archive.localStandIn() { hosts.insert(standIn, at: 0) }"))
        let ensure = try XCTUnwrap(initBody.range(of: "_ = ensureLocalHost()"))
        XCTAssertTrue(standIn.upperBound < ensure.lowerBound, "BG187-02: the stand-in is there before a local host would be created")
        let app = try LoomSource.slice(LoomSource.read("AppDelegate.swift"), from: "@objc func showHostSettings(", to: "@objc func runWebCommand(")
        XCTAssertTrue(app.contains("openSettings(\"hosts\")"), "the shared window still shows the host settings")
        XCTAssertTrue(app.contains("HostActions.shared.showArchiveRecovery(window:"), "the existing manage-hosts entry also exposes archive recovery")
        let actions = try LoomSource.read("HostActions.swift")
        let present = try LoomSource.slice(actions, from: "func showArchiveRecovery(", to: "// MARK: Pairing")
        XCTAssertTrue(present.contains("store.isReadOnly || !store.unreadable.isEmpty || store.recoveryNotice != nil"))
        XCTAssertTrue(present.contains("HostArchiveRecoveryView(close: close)"), "recovery uses the same single-sheet presenter as other host actions")
        let view = try LoomSource.slice(actions, from: "private struct HostArchiveRecoveryView:", to: "\n}\n")
        XCTAssertTrue(view.contains("ForEach(Array(store.unreadable.enumerated())"))
        XCTAssertTrue(view.contains("if !entry.newer {"), "a newer entry is kept read-only, no delete")
        XCTAssertTrue(view.contains("store.removeUnreadable(at: index)"))
        XCTAssertTrue(view.contains(".disabled(store.isReadOnly)"))
        XCTAssertTrue(view.contains("if store.canResetList {"), "a newer archive offers no reset")
        XCTAssertTrue(view.contains("Button(\"备份并重置远程列表\", role: .destructive, action: store.backupAndReset)"))
    }

    func testHostActionsSheetCompletionWindowCloseAndDeferredRepairWiring() throws {
        let actions = try LoomSource.read("HostActions.swift")
        let sheets = try LoomSource.slice(actions, from: "// MARK: Sheets", to: "private struct HostArchiveRecoveryView:")
        XCTAssertTrue(sheets.contains("created.isReleasedWhenClosed = false"))
        XCTAssertTrue(sheets.contains("NSWindow.willCloseNotification"))
        XCTAssertTrue(sheets.contains("handleParentWindowClose(id: id)"))
        XCTAssertTrue(sheets.contains("window.beginSheet(created) {"))
        XCTAssertTrue(sheets.contains("finishSheet(id: id, runAfterDismiss: true)"))
        XCTAssertTrue(sheets.contains("finishSheet(id: id, runAfterDismiss: false)"))
        XCTAssertTrue(sheets.contains("parent.endSheet(panel, returnCode: .abort)"))
        XCTAssertTrue(sheets.contains("guard let panel = sheet, !sheetClosing else { return }"))
        XCTAssertFalse(sheets.contains("window.isVisible"), "do not gate present(on:) on window.isVisible")

        let edit = try LoomSource.slice(actions, from: "private func edit(", to: "private func writable(")
        XCTAssertTrue(edit.contains("self?.dismissSheet {"))
        XCTAssertTrue(edit.contains("self.pair(existing: current, window: window)"))
        XCTAssertFalse(edit.contains("close()\n                self?.pair("), "edit->repair must defer pair until sheet dismissal completes")
    }

    private func assertPrivateBackup(_ backup: URL) throws {
        let attributes = try FileManager.default.attributesOfItem(atPath: backup.path)
        XCTAssertEqual((attributes[.posixPermissions] as? NSNumber)?.intValue, 0o600)
    }

    private func remoteHost() throws -> LoomHost {
        let host = LoomHost(name: "Development", address: "dev.example.com", gatewayPort: 6779,
                            fingerprint: Base64URL.encode(Data(repeating: 1, count: 32)), deviceID: "device-new")
        try host.validate()
        return host
    }
}

private final class ArchiveFixture {
    let name = "host-archive-\(UUID().uuidString)"
    let defaults: UserDefaults
    let root: URL
    let backupDirectory: URL

    init() throws {
        defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        root = FileManager.default.temporaryDirectory.appendingPathComponent(name, isDirectory: true)
        backupDirectory = root.appendingPathComponent("Argo", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    func load() -> HostArchive { HostArchive(defaults: defaults, backupDirectory: backupDirectory) }

    func backups() throws -> [URL] {
        try FileManager.default.contentsOfDirectory(at: backupDirectory, includingPropertiesForKeys: nil)
    }

    deinit {
        defaults.removePersistentDomain(forName: name)
        try? FileManager.default.removeItem(at: root)
    }
}
