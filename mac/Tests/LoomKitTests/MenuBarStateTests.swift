import Foundation
import XCTest
@testable import LoomKit

final class MenuBarStateTests: XCTestCase {
    private let alpha = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let beta = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    private func entries(_ state: MenuBarState) -> [MenuBarEntry] {
        state.menuEntries.compactMap { row in
            if case .item(let entry) = row { return entry }
            return nil
        }
    }

    private func menuCommands(_ state: MenuBarState) -> [MenuBarCommand] { entries(state).map(\.command) }

    private func entry(_ state: MenuBarState, _ command: MenuBarCommand) -> MenuBarEntry? {
        entries(state).first { $0.command == command }
    }

    private func host(_ status: MenuBarHostStatus, name: String = "Alpha",
                      isLocal: Bool = false, address: String = "",
                      waiting: Int = 0, errors: Int = 0) -> MenuBarHost {
        MenuBarHost(id: alpha, name: name, isLocal: isLocal, address: address,
                    status: status, waiting: waiting, errors: errors)
    }

    // MARK: Structure

    func testMenuStructurePutsHostsFirstAndMacCapabilitiesInASubmenu() {
        let state = MenuBarState(hosts: [host(.connected, name: "本机", isLocal: true, waiting: 3),
                                         host(.offline, name: "SG 开发机")],
                                 attentionCount: 3, queued: 3, macActivity: .on)
        XCTAssertEqual(state.menuEntries, [
            .item(MenuBarEntry(title: "打开 Argo", command: .open,
                               accessibilityLabel: "打开 Argo 窗口，快捷键 Command-O")),
            .separator,
            .item(MenuBarEntry(title: "本机 · 运行中 · 3 个等你回答", command: .host(alpha),
                               symbolName: "circle.fill", accessibilityLabel: "本机；运行中 · 3 个等你回答；点击在窗口里切到这台")),
            .item(MenuBarEntry(title: "SG 开发机 · 未连接", command: .host(alpha),
                               symbolName: "circle", accessibilityLabel: "SG 开发机；未连接；点击在窗口里查看")),
            .item(MenuBarEntry(title: "添加远程…", command: .addHost,
                               accessibilityLabel: "添加远程")),
            .separator,
            .item(MenuBarEntry(title: "检查更新…", command: .checkUpdate,
                               accessibilityLabel: "检查 Argo 更新")),
            .separator,
            .item(MenuBarEntry(title: "等你回答（3）…", command: .attention,
                               accessibilityLabel: "等你回答，3 项")),
            .item(MenuBarEntry(title: "下一个等你处理的 Agent", command: .nextAttention,
                               accessibilityLabel: "跳到下一个等你处理的 Agent，快捷键 Control-Command-J")),
            .item(MenuBarEntry(title: "我先走了…", command: .leave,
                               accessibilityLabel: MenuBarState.leaveLabel)),
            .separator,
            .item(MenuBarEntry(title: "Mac 能力：已开启", command: .macCapabilities,
                               accessibilityLabel: "Mac 能力：已开启，打开 Mac 能力子菜单")),
            .item(MenuBarEntry(title: "全部关闭 Mac 能力", command: .disableAll,
                               accessibilityLabel: "全部关闭 Mac 能力")),
            .item(MenuBarEntry(title: "开始演示", command: .presentation, symbolName: "play.rectangle",
                               accessibilityLabel: "开始演示：Agent 要在前台操作 App 时不弹卡片、不等空闲接管")),
            .separator,
            .item(MenuBarEntry(title: "退出 Argo", command: .quit,
                               accessibilityLabel: "退出 Argo，快捷键 Command-Q")),
        ])
        XCTAssertTrue(menuCommands(state).contains(.macCapabilities))
        XCTAssertTrue(menuCommands(state).contains(.addHost))
        XCTAssertTrue(menuCommands(state).contains(.disableAll))
    }

    func testNoHostsStillHasOpenAddAttentionMacAndQuit() {
        let state = MenuBarState()
        XCTAssertNil(state.dockBadge)
        XCTAssertEqual(state.unknown, 0)
        XCTAssertEqual(state.emphasis, .normal)
        XCTAssertTrue(state.tooltip.contains("Argo"))
        XCTAssertEqual(state.menuEntries, [
            .item(MenuBarEntry(title: "打开 Argo", command: .open,
                               accessibilityLabel: "打开 Argo 窗口，快捷键 Command-O")),
            .separator,
            .item(MenuBarEntry(title: "添加远程…", command: .addHost,
                               accessibilityLabel: "添加远程")),
            .separator,
            .item(MenuBarEntry(title: "检查更新…", command: .checkUpdate,
                               accessibilityLabel: "检查 Argo 更新")),
            .separator,
            .item(MenuBarEntry(title: "等你回答…", command: .attention, enabled: false,
                               accessibilityLabel: "当前没有等你回答的 Agent")),
            .item(MenuBarEntry(title: "下一个等你处理的 Agent", command: .nextAttention, enabled: false,
                               accessibilityLabel: "跳到下一个等你处理的 Agent，快捷键 Control-Command-J")),
            .item(MenuBarEntry(title: "我先走了…", command: .leave, enabled: false,
                               accessibilityLabel: MenuBarState.leaveLabel)),
            .separator,
            .item(MenuBarEntry(title: "Mac 能力：已关闭", command: .macCapabilities,
                               accessibilityLabel: "Mac 能力：已关闭，打开 Mac 能力子菜单")),
            .item(MenuBarEntry(title: "开始演示", command: .presentation, symbolName: "play.rectangle",
                               accessibilityLabel: "开始演示：Agent 要在前台操作 App 时不弹卡片、不等空闲接管")),
            .separator,
            .item(MenuBarEntry(title: "退出 Argo", command: .quit,
                               accessibilityLabel: "退出 Argo，快捷键 Command-Q")),
        ])
    }

    /// FT23-01: 「我先走了…」 runs on a host's page, so it needs a connected one.
    func testLeaveNeedsAConnectedHost() {
        for (status, want) in [(MenuBarHostStatus.connected, true), (.offline, false), (.reconnecting(attempt: 1, max: 3), false), (.needsPairing, false)] {
            XCTAssertEqual(entry(MenuBarState(hosts: [host(status)]), .leave)?.enabled, want, "\(status)")
        }
    }

    // MARK: Host status

    func testEveryStatusShowsRealTextAndSymbol() {
        XCTAssertEqual(host(.connected, name: "本机", isLocal: true).title, "本机 · 运行中")
        XCTAssertEqual(host(.connected).title, "Alpha · 已连接")
        XCTAssertEqual(host(.connecting).title, "Alpha · 连接中…")
        XCTAssertEqual(host(.offline).title, "Alpha · 未连接")
        XCTAssertEqual(host(.reconnecting(attempt: 2, max: 3)).title,
                       "Alpha · 连接中断 · 自动重连中（2/3）")
        XCTAssertEqual(host(.reconnectStopped(attempt: 3, max: 3)).title,
                       "Alpha · 重连已停止（3/3）· 点击重连")
        XCTAssertEqual(host(.needsPairing).title, "Alpha · 需要重新配对")
        XCTAssertEqual(host(.deferred).title, "Alpha · 待连接 · 点击连接")
        XCTAssertEqual(host(.failed(reason: "网关拒绝")).title, "Alpha · 连接失败 · 点击重试")
        XCTAssertEqual(host(.unknown(reason: "通知通道断开")).title,
                       "Alpha · 状态未知：通知通道断开")

        XCTAssertEqual(host(.connected).status.symbolName, "circle.fill")
        XCTAssertEqual(host(.connecting).status.symbolName, "circle.lefthalf.filled")
        XCTAssertEqual(host(.offline).status.symbolName, "circle")
        XCTAssertEqual(host(.reconnecting(attempt: 1, max: 3)).status.symbolName, "circle.lefthalf.filled")
        XCTAssertEqual(host(.reconnectStopped(attempt: 3, max: 3)).status.symbolName, "slash.circle")
        XCTAssertEqual(host(.needsPairing).status.symbolName, "exclamationmark.triangle.fill")
        XCTAssertEqual(host(.deferred).status.symbolName, "circle.dashed")
        XCTAssertEqual(host(.failed(reason: "x")).status.symbolName, "xmark.circle.fill")
        XCTAssertEqual(host(.unknown(reason: "x")).status.symbolName, "questionmark.circle")
    }

    func testConnectedShowsCountsOnlyWhenNonZero() {
        XCTAssertEqual(host(.connected, isLocal: true).statusText, "运行中")
        XCTAssertEqual(host(.connected, waiting: 2).statusText, "已连接 · 2 个等你回答")
        XCTAssertEqual(host(.connected, errors: 1).statusText, "已连接 · 1 个出错")
        XCTAssertEqual(host(.connected, waiting: 2, errors: 1).statusText,
                       "已连接 · 2 个等你回答 · 1 个出错")
    }

    func testEachStatusClickDoesWhatTheUserNeeds() {
        XCTAssertEqual(host(.connected).command, .host(alpha))
        XCTAssertEqual(host(.connecting).command, .host(alpha))
        XCTAssertEqual(host(.offline).command, .host(alpha))
        XCTAssertEqual(host(.deferred).command, .connectHost(alpha), "the row says 点击连接: the click connects it")
        XCTAssertEqual(host(.reconnecting(attempt: 1, max: 3)).command, .host(alpha))
        XCTAssertEqual(host(.unknown(reason: "x")).command, .host(alpha))
        XCTAssertEqual(host(.reconnectStopped(attempt: 3, max: 3)).command, .reconnectHost(alpha))
        XCTAssertEqual(host(.failed(reason: "x")).command, .reconnectHost(alpha))
        XCTAssertEqual(host(.needsPairing).command, .pairHost(alpha))
    }

    func testAccessibilityLabelCarriesTheFullChineseStateAndAction() {
        XCTAssertEqual(host(.connected, name: "SG", waiting: 2, errors: 1).accessibilityLabel,
                       "SG；已连接 · 2 个等你回答 · 1 个出错；点击在窗口里切到这台")
        XCTAssertEqual(host(.reconnectStopped(attempt: 3, max: 3)).accessibilityLabel,
                       "Alpha；重连已停止（3/3）· 点击重连；点击重新连接")
        XCTAssertEqual(host(.needsPairing).accessibilityLabel,
                       "Alpha；需要重新配对；点击重新配对")
        XCTAssertEqual(host(.failed(reason: "网关拒绝")).accessibilityLabel,
                       "Alpha；连接失败 · 点击重试；原因：网关拒绝；点击重新连接")
        XCTAssertEqual(host(.unknown(reason: "通知通道断开")).accessibilityLabel,
                       "Alpha；状态未知：通知通道断开；原因：通知通道断开")
    }

    func testNameFallsBackToAddressThenLocalLabelNeverGenericDevMachine() {
        XCTAssertEqual(host(.offline, name: "SG 开发机", address: "192.0.2.2").displayName, "SG 开发机")
        XCTAssertEqual(host(.offline, name: "   ", address: "192.0.2.2").displayName, "192.0.2.2")
        XCTAssertEqual(host(.offline, name: "", address: " 192.0.2.2 ").displayName, "192.0.2.2")
        XCTAssertEqual(host(.offline, name: "", isLocal: true, address: "ignored").displayName, "本地")
        XCTAssertEqual(host(.offline, name: "", address: "").displayName, "未命名主机")
        XCTAssertFalse(host(.offline, name: "", address: "").displayName == "开发机")
    }

    // MARK: Attention and Mac capabilities

    func testZeroAttentionIsGreyedOutButShortcutRowStillExists() {
        var state = MenuBarState(attentionCount: 0)
        let row = entry(state, .attention)
        XCTAssertEqual(row?.title, "等你回答…")
        XCTAssertEqual(row?.enabled, false)
        XCTAssertEqual(row?.accessibilityLabel, "当前没有等你回答的 Agent")

        state.attentionCount = 3
        let present = entry(state, .attention)
        XCTAssertEqual(present?.title, "等你回答（3）…")
        XCTAssertEqual(present?.enabled, true)
    }

    // D81: the row is the shared queue's; stuck or finished-unseen alone
    // enable it, a question count alone does not.
    func testNextAttentionRowIsEnabledByTheQueue() {
        XCTAssertEqual(entry(MenuBarState(), .nextAttention)?.enabled, false)
        XCTAssertEqual(entry(MenuBarState(queued: 1), .nextAttention)?.enabled, true)
        XCTAssertEqual(entry(MenuBarState(attentionCount: 1), .nextAttention)?.enabled, false)
        XCTAssertEqual(menuCommands(MenuBarState()).firstIndex(of: .nextAttention),
                       menuCommands(MenuBarState()).firstIndex(of: .attention).map { $0 + 1 },
                       "the row sits right after 「等你回答…」")
    }

    func testKillSwitchOnlyAppearsWhileAMacCapabilityIsEnabled() {
        let off = MenuBarState(macActivity: .off)
        XCTAssertFalse(menuCommands(off).contains(.disableAll))
        XCTAssertFalse(off.macCapabilitiesEnabled)

        let on = MenuBarState(macActivity: .on)
        XCTAssertTrue(menuCommands(on).contains(.disableAll))
        XCTAssertTrue(on.macCapabilitiesEnabled)

        let explicitlyOff = MenuBarState(macActivity: .working, macCapabilitiesEnabled: false)
        XCTAssertFalse(menuCommands(explicitlyOff).contains(.disableAll))
    }

    // MARK: Icon and tooltip

    func testFaultStatusesMarkTheIconIndependentlyOfAttention() {
        let faults: [MenuBarHostStatus] = [
            .reconnectStopped(attempt: 3, max: 3),
            .needsPairing,
            .failed(reason: "x"),
        ]
        for status in faults {
            var state = MenuBarState(hosts: [host(status)])
            XCTAssertEqual(state.hostFaults, 1, "\(status)")
            XCTAssertTrue(state.needsHostFaultBadge, "\(status)")
            XCTAssertFalse(state.needsAttentionBadge, "\(status)")
            state.attentionCount = 1
            XCTAssertTrue(state.needsAttentionBadge, "both marks can coexist")
        }
        let benign: [MenuBarHostStatus] = [
            .connected, .connecting, .offline, .reconnecting(attempt: 1, max: 3), .deferred, .unknown(reason: "x"),
        ]
        for status in benign {
            let state = MenuBarState(hosts: [host(status)])
            XCTAssertEqual(state.hostFaults, 0, "\(status)")
            XCTAssertFalse(state.needsHostFaultBadge, "\(status)")
        }
    }

    func testTooltipKeepsCountsUnknownHostsActivityAndFaultsTogether() {
        let state = MenuBarState(hosts: [
            host(.connected, name: "Alpha", waiting: 7, errors: 3),
            host(.reconnectStopped(attempt: 3, max: 3), name: "Beta", waiting: 99, errors: 99),
        ], attentionCount: 5, macActivity: .foreground)
        XCTAssertEqual(state.waiting, 7)
        XCTAssertEqual(state.errors, 3)
        XCTAssertEqual(state.disconnected, 1)
        XCTAssertEqual(state.hostFaults, 1)
        XCTAssertEqual(state.dockBadge, "10?")
        for detail in ["Argo", "7", "3", "1 台主机未连接", "1 台主机需要处理", "5",
                       MacCapabilityActivity.foreground.label] {
            XCTAssertTrue(state.tooltip.contains(detail), state.tooltip)
        }
        XCTAssertFalse(state.tooltip.contains("99"), "stale offline counts stay out of the summary")
    }

    /// Launch leaves a host with a locked keychain alone. Not having tried it
    /// is not a lost link: the Dock badge stays clean until it is opened.
    func testDeferredHostDoesNotMarkTheDockBadgeOrTheTooltip() {
        var state = MenuBarState(hosts: [host(.deferred)])
        XCTAssertEqual(state.disconnected, 0)
        XCTAssertNil(state.dockBadge)
        XCTAssertFalse(state.tooltip.contains("未连接"), state.tooltip)
        state.hosts.append(MenuBarHost(id: beta, name: "Beta", status: .offline))
        XCTAssertEqual(state.disconnected, 1, "a host that was tried and is not connected still counts")
        XCTAssertEqual(state.dockBadge, "?")
    }

    /// UN-L:mh_mac_s §8: the app starts the local runtime at launch. When that start failed no
    /// Argo loomd runs behind it, so the Dock does not call the totals unknown; the fault still
    /// marks the menu-bar icon and its row offers the retry. The same status from the router
    /// (loomd up, route lost) hides real counts and keeps the mark.
    func testALocalRuntimeThatFailedToStartDoesNotMarkTheDockUnknown() {
        var state = MenuBarState(hosts: [
            MenuBarHost(id: alpha, name: "", isLocal: true, status: .failed(reason: "本地 Argo 没有通过状态验证"),
                        notRunning: true),
            MenuBarHost(id: beta, name: "SG", status: .connected, waiting: 2),
        ])
        XCTAssertEqual(state.dockBadge, "2")
        XCTAssertTrue(state.needsHostFaultBadge)
        XCTAssertFalse(state.tooltip.contains("未连接"), state.tooltip)
        state.hosts[0].notRunning = false
        XCTAssertEqual(state.dockBadge, "2?")
    }

    func testOnlyGenuinelyUnknownStatesCountAsUnknown() {
        let state = MenuBarState(hosts: [
            host(.unknown(reason: "通知通道断开"), name: "A"),
            host(.offline, name: "B"),
            host(.reconnectStopped(attempt: 3, max: 3), name: "C"),
            host(.connecting, name: "D"),
            host(.connected, name: "E"),
        ])
        XCTAssertEqual(state.unknown, 1)
        XCTAssertEqual(state.disconnected, 4)
    }

    // MARK: Lifecycle

    func testHostLifecycleKeepsIdentityOrderAndLastCountsAcrossReconnect() {
        var state = MenuBarState()
        state.addHost(id: alpha, name: "Alpha")
        state.addHost(id: beta, name: "Beta")
        XCTAssertEqual(state.dockBadge, "?")
        state.updateHost(alpha, status: .connected, waiting: 2, errors: 1)
        state.updateHost(beta, status: .connected, waiting: 4, errors: 0)
        XCTAssertEqual(state.waiting, 6)
        XCTAssertEqual(state.errors, 1)
        XCTAssertEqual(state.dockBadge, "7")
        state.addHost(id: alpha, name: "Renamed Alpha")
        XCTAssertEqual(state.hosts.map(\.id), [alpha, beta], "repeated open does not duplicate or reorder hosts")
        XCTAssertEqual(state.hosts.first?.name, "Renamed Alpha")
        XCTAssertEqual(state.dockBadge, "7", "reopening preserves confirmed counts")

        state.updateHost(alpha, status: .reconnecting(attempt: 1, max: 3))
        XCTAssertEqual(state.waiting, 4)
        XCTAssertEqual(state.errors, 0)
        XCTAssertEqual(state.disconnected, 1)
        XCTAssertEqual(state.dockBadge, "4?")
        XCTAssertEqual(state.hosts.first?.waiting, 2)
        XCTAssertEqual(state.hosts.first?.errors, 1)
        state.updateHost(alpha, status: .connected)
        XCTAssertEqual(state.dockBadge, "7", "reconnect restores retained counts without waiting for an agent change")
        state.removeHost(beta)
        state.removeHost(beta)
        XCTAssertEqual(state.hosts.map(\.id), [alpha])
        XCTAssertEqual(state.dockBadge, "3")
        state.removeHost(alpha)
        XCTAssertTrue(state.hosts.isEmpty)
        XCTAssertNil(state.dockBadge)
        XCTAssertEqual(state.menuEntries.first, .item(MenuBarEntry(
            title: "打开 Argo", command: .open,
            accessibilityLabel: "打开 Argo 窗口，快捷键 Command-O")))
    }

    func testSessionSyncKeepsPageCountsAndDropsHostsWithoutASession() {
        var state = MenuBarState()
        state.sync(hosts: [host(.connected), MenuBarHost(id: beta, name: "Beta", status: .connected)], savedOrder: [alpha, beta])
        state.updateHost(beta, waiting: 4, errors: 1)
        XCTAssertEqual(state.dockBadge, "5")

        // A later status refresh must not erase what the page reported.
        state.sync(hosts: [host(.reconnecting(attempt: 1, max: 3)),
                           MenuBarHost(id: beta, name: "Beta", status: .connected)], savedOrder: [alpha, beta])
        XCTAssertEqual(state.hosts.first { $0.id == beta }?.waiting, 4)
        XCTAssertEqual(state.hosts.first { $0.id == beta }?.errors, 1)
        XCTAssertEqual(state.dockBadge, "5?", "the reconnecting host marks the total unknown")

        // Beta's session ended: it leaves the list and the badge. A saved host
        // that never had a session was never in it.
        state.sync(hosts: [host(.connected)], savedOrder: [alpha, beta])
        XCTAssertEqual(state.hosts.map(\.id), [alpha])
        XCTAssertNil(state.dockBadge)
    }

    /// OR-015: the menu lists hosts in the user's saved order (HostStore), not
    /// by UUID. The UUIDs here sort the opposite way on purpose.
    func testSyncFollowsTheSavedHostOrderNotTheUUID() {
        let main = UUID(uuidString: "FFFFFFFF-0000-0000-0000-000000000001")!
        let test = UUID(uuidString: "00000000-0000-0000-0000-000000000002")!
        let local = UUID(uuidString: "88888888-0000-0000-0000-000000000003")!
        let stray = UUID(uuidString: "00000000-0000-0000-0000-000000000004")!
        let saved = [local, main, test]
        var state = MenuBarState()
        // Sessions arrive in dictionary order; a session whose host was removed
        // from the saved list goes last.
        state.sync(hosts: [MenuBarHost(id: stray, name: "已删除", status: .connected),
                           MenuBarHost(id: test, name: "开发机-测试", status: .connected),
                           MenuBarHost(id: local, name: "", isLocal: true, status: .connected),
                           MenuBarHost(id: main, name: "开发机-主力", status: .connected)],
                   savedOrder: saved)
        XCTAssertEqual(state.hosts.map(\.id), [local, main, test, stray])
        XCTAssertEqual(entries(state).compactMap { if case .host(let id) = $0.command { return id }; return nil },
                       [local, main, test, stray], "menu rows follow the same order")
        // The user reorders the list: the next sync follows it.
        state.sync(hosts: state.hosts, savedOrder: [test, main, local])
        XCTAssertEqual(state.hosts.map(\.id), [test, main, local, stray])
        // Several unsaved sessions are ordered by name, never by UUID.
        let zeta = UUID(uuidString: "00000000-0000-0000-0000-000000000005")!
        XCTAssertEqual(MenuBarState.ordered([MenuBarHost(id: zeta, name: "b"), MenuBarHost(id: stray, name: "a")],
                                            savedOrder: []).map(\.id), [stray, zeta])
    }

    /// Review L4: the attention panel orders its hosts with the same function,
    /// so the panel and 「下一个」 follow the menu's saved order, not names.
    func testAnyPerHostListFollowsTheSavedOrder() {
        struct Row { let id: UUID; let name: String }
        let a = UUID(uuidString: "FFFFFFFF-0000-0000-0000-00000000000A")!
        let b = UUID(uuidString: "00000000-0000-0000-0000-00000000000B")!
        let c = UUID(uuidString: "77777777-0000-0000-0000-00000000000C")!
        let rows = [Row(id: b, name: "Alpha"), Row(id: c, name: "已删除"), Row(id: a, name: "Zulu")]
        let ordered = MenuBarState.ordered(rows, id: \.id, name: \.name, savedOrder: [a, b])
        XCTAssertEqual(ordered.map(\.id), [a, b, c], "saved order wins over names; unsaved hosts follow")
        let menu = MenuBarState.ordered(rows.map { MenuBarHost(id: $0.id, name: $0.name) }, savedOrder: [a, b])
        XCTAssertEqual(menu.map(\.id), ordered.map(\.id), "the menu and the panel agree")
    }

    func testOfflineHostsNeverBecomeConfirmedZeroAndLateUpdatesDoNotRecreateHosts() {
        var state = MenuBarState()
        state.addHost(id: alpha, name: "Alpha")
        state.updateHost(alpha, status: .connected, waiting: 8, errors: 3)
        state.updateHost(alpha, status: .offline)
        XCTAssertEqual(state.waiting, 0)
        XCTAssertEqual(state.errors, 0)
        XCTAssertEqual(state.disconnected, 1)
        XCTAssertEqual(state.dockBadge, "?")
        XCTAssertEqual(state.emphasis, .normal, "stale counts do not become actionable attention")
        state.updateHost(alpha, status: .connected, waiting: -1, errors: -2)
        XCTAssertEqual(state.waiting, 0)
        XCTAssertEqual(state.errors, 0)
        XCTAssertEqual(state.disconnected, 0)
        XCTAssertNil(state.dockBadge)
        state.removeHost(alpha)
        state.updateHost(alpha, status: .connected, waiting: 99, errors: 99)
        XCTAssertTrue(state.hosts.isEmpty)
    }

    func testHostMenuActionsRetainUUIDDespiteDuplicateNamesAndStatusChanges() {
        var state = MenuBarState(hosts: [
            MenuBarHost(id: beta, name: "Same", status: .offline, waiting: 50, errors: 20),
            MenuBarHost(id: alpha, name: "Same", status: .connected, waiting: 2, errors: 1),
        ], attentionCount: 3)
        let commands = menuCommands(state)
        XCTAssertEqual(commands, [
            .open, .host(beta), .host(alpha), .addHost, .checkUpdate, .attention,
            .nextAttention, .leave, .macCapabilities, .presentation, .quit,
        ])
        let hostEntries = entries(state).filter { if case .host = $0.command { return true }; return false }
        XCTAssertNotEqual(hostEntries[0].title, hostEntries[1].title)
        XCTAssertTrue(hostEntries[1].title.contains("Same"))
        XCTAssertTrue(hostEntries[1].title.contains("2"))
        XCTAssertTrue(hostEntries[1].title.contains("1"))
        XCTAssertTrue(entry(state, .attention)?.title.contains("3") == true)
        state.updateHost(beta, status: .reconnectStopped(attempt: 3, max: 3), waiting: 0, errors: 0)
        XCTAssertEqual(menuCommands(state), [
            .open, .reconnectHost(beta), .host(alpha), .addHost, .checkUpdate, .attention,
            .nextAttention, .leave, .macCapabilities, .presentation, .quit,
        ], "the reconnect action appears without changing the host identity or position")
        XCTAssertEqual(menuCommands(state).filter { $0 == .disableAll }.count, 0,
                       "the kill switch stays hidden while Mac capabilities are off")
    }

    // MARK: Mac activity

    func testMacActivityPreemptsAttentionAndFallsBackWhenWorkEnds() {
        let activities: [(Bool, Int, Bool, MacCapabilityActivity)] = [
            (false, 0, false, .off), (true, 0, false, .on),
            (false, 1, false, .working), (true, 2, false, .working),
            (false, 0, true, .foreground), (true, 0, true, .foreground),
            (false, 1, true, .foreground), (true, 2, true, .foreground),
        ]
        for (enabled, working, foreground, expected) in activities {
            XCTAssertEqual(MacCapabilityActivity(enabled: enabled, working: working, foreground: foreground), expected)
        }
        var state = MenuBarState(attentionCount: 2)
        XCTAssertEqual(state.emphasis, .attention)
        state.macActivity = MacCapabilityActivity(enabled: true, working: 2, foreground: false)
        XCTAssertEqual(state.emphasis, .working)
        XCTAssertEqual(state.macActivity.protocolActivity, "working")
        state.macActivity = MacCapabilityActivity(enabled: true, working: 2, foreground: true)
        XCTAssertEqual(state.emphasis, .foreground)
        XCTAssertEqual(state.macActivity.protocolActivity, "foreground")
        XCTAssertTrue(state.tooltip.contains("2"), "attention count remains in the detailed summary during foreground control")
        state.macActivity = MacCapabilityActivity(enabled: true, working: 1, foreground: false)
        XCTAssertEqual(state.emphasis, .working)
        state.macActivity = MacCapabilityActivity(enabled: true, working: 0, foreground: false)
        XCTAssertEqual(state.macActivity, .on)
        XCTAssertEqual(state.macActivity.protocolActivity, "idle")
        XCTAssertEqual(state.emphasis, .attention)
        state.attentionCount = 0
        XCTAssertEqual(state.emphasis, .normal)
        state.macActivity = MacCapabilityActivity(enabled: false, working: 0, foreground: false)
        XCTAssertEqual(state.macActivity, .off)
        XCTAssertEqual(state.macActivity.protocolActivity, "idle")
        XCTAssertEqual(state.emphasis, .normal)
    }

    func testLegacyHostAttentionAndErrorsAlsoSignalWhileNoNativeQuestionsExist() {
        var state = MenuBarState(hosts: [host(.connected, waiting: 1)])
        XCTAssertEqual(state.attentionCount, 0)
        XCTAssertEqual(state.emphasis, .attention)
        state.updateHost(alpha, status: .connected, waiting: 0, errors: 2)
        XCTAssertEqual(state.emphasis, .attention)
        state.macActivity = .foreground
        XCTAssertEqual(state.emphasis, .foreground)
        state.macActivity = .working
        XCTAssertEqual(state.emphasis, .working)
        state.macActivity = .off
        XCTAssertEqual(state.emphasis, .attention)
        state.updateHost(alpha, status: .offline)
        XCTAssertEqual(state.emphasis, .normal)
        XCTAssertEqual(state.dockBadge, "?")
    }

    func testUpdateRowsAppearOnlyWhenThereIsSomethingToReport() {
        var state = MenuBarState(hosts: [host(.connected)], update: .checking)
        XCTAssertEqual(entry(state, .checkUpdate)?.title, "正在检查更新…")
        XCTAssertFalse(entry(state, .checkUpdate)?.enabled ?? true)
        XCTAssertEqual(entries(state).filter { $0.command == .updateNow }.count, 0)
        XCTAssertEqual(entries(state).filter { $0.command == .checkUpdate }.count, 1)

        state.update = .available(build: "150", host: "SG 开发机")
        XCTAssertEqual(entry(state, .updateNow)?.title, "有新版本 build 150 · 更新并重启")
        XCTAssertEqual(entry(state, .updateNow)?.symbolName, "arrow.down.circle.fill")
        XCTAssertTrue(entry(state, .checkUpdate)?.enabled ?? false)
        XCTAssertEqual(entry(state, .updateNow)?.accessibilityLabel,
                       "有新版本 build 150，来自 SG 开发机；点击确认后更新并重启")

        // D50 Q2: the same build with different commits is explained, not
        // installed. The row is a view action for the conflict text.
        state.update = .conflict(build: "150")
        XCTAssertEqual(entry(state, .updateNow)?.title, "更新冲突（build 150）· 查看")
        XCTAssertEqual(entry(state, .updateNow)?.symbolName, "exclamationmark.triangle")
        XCTAssertTrue(entry(state, .updateNow)?.accessibilityLabel.contains("不会安装") ?? false)

        // K-2: all sources failed the signature requirement. No install row,
        // but the manual check stays available for after a republish.
        state.update = .rejected(build: "150")
        XCTAssertNil(entry(state, .updateNow), "a rejected build must not be offered for install")
        XCTAssertEqual(entry(state, .checkUpdate)?.title, "更新不可用：build 150 的签名者不一致")
        XCTAssertFalse(entry(state, .checkUpdate)?.enabled ?? true)
        XCTAssertEqual(entries(state).filter { $0.command == .checkUpdate }.count, 2,
                       "the disabled explanation plus an enabled re-check row")

        state.update = .downloading(progress: 0.42)
        XCTAssertEqual(entry(state, .updateNow)?.title, "正在下载更新… 42%")
        XCTAssertFalse(entry(state, .updateNow)?.enabled ?? true)
        XCTAssertEqual(entries(state).filter { $0.command == .checkUpdate }.count, 0)

        state.update = .installing
        XCTAssertEqual(entry(state, .updateNow)?.title, "正在安装更新…")
        XCTAssertFalse(entry(state, .updateNow)?.enabled ?? true)
        XCTAssertEqual(entries(state).filter { $0.command == .checkUpdate }.count, 0)

        // S-13: installed but the relaunch failed. No row offers that build
        // again, and no manual check row appears either.
        state.update = .installed(build: "150")
        XCTAssertNil(entry(state, .updateNow), "the installed build is not offered as an update again")
        XCTAssertEqual(entry(state, .checkUpdate)?.title, "新版本已安装（build 150）")
        XCTAssertFalse(entry(state, .checkUpdate)?.enabled ?? true)
        XCTAssertEqual(entries(state).filter { $0.command == .checkUpdate }.count, 1)

        state.update = nil
        XCTAssertNil(entry(state, .updateNow))
        XCTAssertTrue(entry(state, .checkUpdate)?.enabled ?? false)

        state.update = .unavailable(reason: "当前 Argo 缺少 build 号")
        XCTAssertEqual(entry(state, .checkUpdate)?.title, "更新不可用：当前 Argo 缺少 build 号")
        XCTAssertFalse(entry(state, .checkUpdate)?.enabled ?? true)
        XCTAssertEqual(entries(state).filter { $0.command == .checkUpdate }.count, 1)
    }
}
