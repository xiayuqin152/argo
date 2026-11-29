import AppKit
import LoomKit
import SwiftUI

/// Mac capabilities per host: the one-click switch, the optional advanced
/// grants and folders, and the audit log.
struct MacCapSettingsView: View {
    @ObservedObject var center: MacCapCenter
    @ObservedObject private var store = HostStore.shared
    @State private var selected: UUID?

    var body: some View {
        NavigationSplitView {
            List(store.hosts, id: \.id, selection: $selected) { host in
                HStack {
                    Text(host.displayName)
                    Spacer()
                    if center.policy(host.id).enabled {
                        Image(systemName: "hand.raised.fill").foregroundStyle(.orange).accessibilityLabel("已开启")
                    }
                }
            }
            .navigationSplitViewColumnWidth(min: 180, ideal: 200)
        } detail: {
            if let id = selected ?? store.hosts.first?.id, let host = store.host(id) {
                HostDetail(center: center, host: host).id(id)
            } else {
                Text("先在「连接…」里添加远程").foregroundStyle(.secondary)
            }
        }
    }
}

private struct HostDetail: View {
    @ObservedObject var center: MacCapCenter
    let host: LoomHost
    @State private var advanced = false
    @State private var prefixJSON = "[]"
    /// SEC-L3: a new rule allows exactly these arguments unless the user opts out.
    @State private var exactArgs = true
    @State private var toolError = ""
    @State private var entries: [MacCapAuditEntry] = []

    private var policy: MacCapHostPolicy { center.policy(host.id) }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                if center.unreadablePolicies.contains(host.id) {
                    // D68: the stored grants are kept, not replaced by the defaults.
                    VStack(alignment: .leading, spacing: 6) {
                        Label("保存的授权无法读取", systemImage: "exclamationmark.triangle").font(.headline)
                        Text("这台远程保存的 Mac 能力授权读不出来（记录损坏，或由更新版本的 Argo 保存）。原记录保持不变，现在按全部关闭运行，这里的改动只在本次运行有效。")
                            .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                        Button("备份并重置") { center.resetUnreadablePolicy(host.id) }
                    }
                    .padding(10)
                    .background(.orange.opacity(0.12), in: RoundedRectangle(cornerRadius: 6))
                }
                Toggle(isOn: Binding(get: { policy.enabled }, set: { center.setEnabled($0, for: host.id) })) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Mac 能力").font(.title3.weight(.semibold))
                        Text("默认全部开启、一直允许。\(host.displayName) 上的 Agent 可使用文件、App 操作、浏览器、手机、端口通道、剪贴板、通知和 Mac 工具。随时 \(MacCapHotKey.display) 一键全关；再打开时保留高级设置中的授权档位（「本次会话允许」回到「每次询问」）。")
                            .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                    }
                }
                .toggleStyle(.switch)

                Text("电脑操作只在后台执行，不接管鼠标或前台；你在输入时会暂停。后台做不了的步骤请你操作，远程 TCP 端口仍单独确认；密码框输入不开放。")
                    .font(.caption).foregroundStyle(.secondary)

                DisclosureGroup("高级设置", isExpanded: $advanced) {
                    VStack(alignment: .leading, spacing: 10) {
                        Toggle(isOn: Binding(get: { center.backgroundClickEnabled }, set: { center.setBackgroundClickEnabled($0) })) {
                            VStack(alignment: .leading, spacing: 4) {
                                Text("后台像素点击（实验）").font(.system(.body, weight: .medium))
                                Text("默认关闭，开启只持续到本次 Argo 退出，对各远程生效。使用 macOS 私有接口发送窗口内左键单击；系统不支持就停下，请你操作。")
                                    .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                            }
                        }
                        .toggleStyle(.switch)

                        ForEach(MacCapability.allCases, id: \.self) { cap in
                            Picker(cap.title, selection: Binding(get: { policy.grant(cap) },
                                                                 set: { grant in center.update(host.id) { $0.setGrant(grant, for: cap) } })) {
                                ForEach(MacCapGrant.allCases, id: \.self) { Text($0.title).tag($0) }
                            }
                            .frame(maxWidth: 360)
                        }
                        Divider()
                        Text("Mac 工具").font(.headline)
                        Toggle("允许所有 Mac 工具", isOn: Binding(get: { policy.allowAllTools }, set: { v in center.update(host.id) { $0.allowAllTools = v } }))
                            .toggleStyle(.switch)
                        Text(policy.allowAllTools ? "默认允许所有已安装的工具，可直接使用 top、vm_stat 等名称或绝对路径，无需逐个添加。参数逐项传递。" : "仅允许下面的工具和参数；授权档位由上方「Mac 工具执行」决定。")
                            .font(.caption).foregroundStyle(.secondary)
                        if !policy.allowAllTools {
                            ForEach(Array(policy.toolRules.enumerated()), id: \.offset) { index, rule in
                                HStack {
                                    VStack(alignment: .leading, spacing: 2) {
                                        Text(rule.path + (rule.prefix.isEmpty ? "" : " · " + rule.prefix.joined(separator: " ")) + (rule.exact ? "（只允许这些参数）" : "")).font(.system(.caption, design: .monospaced)).textSelection(.enabled)
                                        if let risk = rule.risk { Text(risk).font(.caption2).foregroundStyle(.orange) }
                                    }
                                    Spacer()
                                    Button("移除") { center.update(host.id) { $0.toolRules.remove(at: index) } }
                                }
                            }
                            TextField(exactArgs ? "允许的参数（JSON 数组，如 [\"simctl\", \"list\"]）" : "参数前缀（JSON 数组，如 [\"simctl\"]；[] 允许任意参数）", text: $prefixJSON)
                            Toggle("只允许这些参数（不能在后面追加）", isOn: $exactArgs)
                            if !exactArgs { Text("前缀规则允许 Agent 在后面追加任意参数；对 python3、sh 这类能执行代码的程序，等于允许在 Mac 上运行任意程序。").font(.caption).foregroundStyle(.orange).fixedSize(horizontal: false, vertical: true) }
                            Button("添加工具…", action: addTool)
                            if !toolError.isEmpty { Text(toolError).font(.caption).foregroundStyle(.red) }
                        }
                        Divider()
                        Text("可访问的文件夹").font(.headline)
                        ForEach(policy.fileRoots, id: \.self) { root in
                            HStack {
                                Text(root).font(.system(.body, design: .monospaced))
                                Spacer()
                                Button("移除") { center.update(host.id) { $0.fileRoots.removeAll { $0 == root } } }
                                    .accessibilityLabel("移除文件夹 \(root)")
                            }
                        }
                        HStack {
                            Button("添加文件夹…", action: addFolder)
                            Button("恢复为主目录") { center.update(host.id) { $0.fileRoots = MacCapHostPolicy.defaultRoots } }
                        }
                        Text("文件接口始终排除以下位置（软链接解析后比对）：~/Library、~/.ssh、~/.gnupg、钥匙串、云凭据目录、.env 与密钥类文件。")
                            .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                    }
                    .padding(.top, 8)
                }

                Divider()
                HStack {
                    Text("审计记录").font(.headline)
                    Spacer()
                    Button("刷新", action: reload)
                    Button("在访达中显示") {
                        NSWorkspace.shared.activateFileViewerSelecting([center.audit.fileURL(host: host.id.uuidString)])
                    }
                }
                AuditTable(entries: entries)
            }
            .padding(20)
        }
        .onAppear(perform: reload)
    }

    private func addTool() {
        guard let data = prefixJSON.data(using: .utf8), let prefix = try? JSONDecoder().decode([String].self, from: data),
              prefix.count <= 256, prefix.allSatisfy({ !$0.contains("\0") }) else { toolError = "参数前缀必须是 JSON 字符串数组"; return }
        let picker = NSOpenPanel()
        picker.canChooseDirectories = false; picker.canChooseFiles = true; picker.allowsMultipleSelection = false
        picker.message = "选择允许 Agent 执行的 Mac 工具（请核对参数前缀）"
        guard picker.runModal() == .OK, let url = picker.url else { return }
        let path = url.resolvingSymlinksInPath().path
        guard FileManager.default.isExecutableFile(atPath: path) else { toolError = "所选文件不可执行"; return }
        let rule = MacCapToolRule(path: path, prefix: prefix, exact: exactArgs)
        center.update(host.id) { if !$0.toolRules.contains(rule) { $0.toolRules.append(rule) } }
        toolError = ""
    }

    private func reload() {
        let log = center.audit
        let id = host.id.uuidString
        Task {
            let loaded = await Task.detached { log.recent(host: id, limit: 500) }.value
            entries = loaded
        }
    }

    private func addFolder() {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.allowsMultipleSelection = true
        panel.prompt = "授权给 Agent"
        guard panel.runModal() == .OK else { return }
        let paths = panel.urls.map(\.path)
        center.update(host.id) { policy in
            for path in paths where !policy.fileRoots.contains(path) { policy.fileRoots.append(path) }
        }
    }
}

private struct AuditTable: View {
    let entries: [MacCapAuditEntry]

    private static let time: DateFormatter = {
        let f = DateFormatter()
        f.dateFormat = "MM-dd HH:mm:ss"
        return f
    }()

    var body: some View {
        if entries.isEmpty {
            Text("还没有记录").foregroundStyle(.secondary)
        } else {
            Table(entries.indices.map { IndexedEntry(index: $0, entry: entries[$0]) }) {
                TableColumn("时间") { Text(Self.time.string(from: $0.entry.at)).monospacedDigit() }.width(110)
                TableColumn("调用方") { Text($0.entry.caller) }.width(90)
                TableColumn("动作") { Text($0.entry.op) }.width(80)
                TableColumn("目标") { Text($0.entry.target).lineLimit(1).help($0.entry.target) }
                TableColumn("方式") { Text([$0.entry.level, $0.entry.via].compactMap { $0 }.joined(separator: " ")) }.width(130)
                TableColumn("结果") { row in
                    Text(row.entry.result).foregroundStyle(row.entry.result.hasPrefix("ok") ? Color.primary : Color.orange)
                        .help(row.entry.error ?? "")
                }.width(80)
            }
            .frame(minHeight: 260)
        }
    }
}

private struct IndexedEntry: Identifiable {
    let index: Int
    let entry: MacCapAuditEntry
    var id: Int { index }
}
