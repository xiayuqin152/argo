import AppKit
import LoomKit
import SwiftUI

@MainActor
enum DoctorWindow {
    private static var controller: NSWindowController?

    static func show() {
        if controller == nil {
            let window = NSWindow(contentViewController: NSHostingController(rootView: DoctorView()))
            window.title = "Argo 体检"
            window.styleMask = [.titled, .closable, .resizable]
            window.setContentSize(NSSize(width: 740, height: 600))
            window.isReleasedWhenClosed = false
            window.center()
            controller = NSWindowController(window: window)
        }
        controller?.showWindow(nil)
        controller?.window?.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }
}

struct DoctorView: View {
    @ObservedObject private var hosts = HostStore.shared
    @StateObject private var model = DoctorModel()
    @ObservedObject private var diag = DiagExportCenter.shared
    @State private var selected: UUID?
    @State private var refresh = UUID()
    @AppStorage(WebInspectorPreference.key) private var inspectable = false

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack {
                Text("Argo 体检").font(.title2.weight(.semibold))
                Spacer()
                if model.running { ProgressView().controlSize(.small) }
                Button("重新体检") { refresh = UUID() }.disabled(model.running)
                Button("复制报告") {
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(model.text, forType: .string)
                }
                .disabled(model.running || model.timestamp.isEmpty)
                // FT27-01: logs, 体检 and versions of every host in one zip.
                Button("导出诊断包…") { diag.sheet = true }.disabled(diag.running)
            }
            if !diag.status.isEmpty {
                Text(diag.status).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
            }
            Text("检查 Mac 权限与远程环境，报告可直接粘贴到交付说明。网关连通性从这台 Mac 实测。")
                .font(.callout).foregroundStyle(.secondary)
            VStack(alignment: .leading, spacing: 2) {
                Toggle("打开网页检查器", isOn: $inspectable).toggleStyle(.switch).controlSize(.small)
                Text("重开 Argo 窗口后生效：页面里右键「检查元素」，Safari「开发」菜单也能看到 Argo 页面。")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Picker("远程", selection: $selected) {
                Text("仅这台 Mac").tag(nil as UUID?)
                ForEach(hosts.hosts.filter(\.isPaired)) { host in
                    Text(host.displayName).tag(Optional(host.id))
                }
            }
            .disabled(model.running)
            List {
                Section("这台 Mac") {
                    ForEach(model.local) { check in DoctorRow(check: check) }
                }
                if let remote = model.remote {
                    Section("Mac → 远程") {
                        ForEach(remote.checks) { check in DoctorRow(check: check) }
                    }
                    if let report = remote.report {
                        Section("\(report.host) · Argo \(report.version) · \(report.generatedAt)") {
                            ForEach(report.checks) { check in DoctorRow(check: check) }
                        }
                    }
                }
            }
            .listStyle(.inset)
        }
        .padding(20)
        .frame(minWidth: 620, minHeight: 460)
        .sheet(isPresented: $diag.sheet) { DiagExportSheet() }
        .onAppear { if selected == nil { selected = hosts.hosts.first(where: \.isPaired)?.id } }
        .task(id: "\(selected?.uuidString ?? "local")/\(refresh)") {
            await model.run(host: selected.flatMap { hosts.host($0) })
        }
    }
}

private struct DoctorRow: View {
    let check: DoctorCheck

    private var color: Color {
        switch check.status {
        case .ok: return .green
        case .warn: return .orange
        case .error: return .red
        case .unknown: return .secondary
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            VStack(alignment: .leading, spacing: 4) {
                HStack {
                    Text(check.label).font(.body.weight(.medium))
                    Spacer()
                    Text(check.status.label).font(.caption).foregroundStyle(color)
                }
                Text(check.detail).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                if let remedy = check.remedy, !remedy.isEmpty {
                    Text("建议：\(remedy)").font(.caption).textSelection(.enabled)
                }
            }
            .accessibilityElement(children: .combine)
            // Its own elements: the fold and 「复制」 stay operable with VoiceOver.
            if let more = check.more, !more.isEmpty {
                DisclosureGroup("最近几条") {
                    VStack(alignment: .leading, spacing: 6) {
                        Text(more).font(.caption.monospaced()).textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        Button("复制") {
                            NSPasteboard.general.clearContents()
                            NSPasteboard.general.setString(more, forType: .string)
                        }
                        .controlSize(.small)
                    }
                }
                .font(.caption)
            }
        }
        .padding(.vertical, 4)
    }
}

/// The time range of 导出诊断包; the export itself starts on 「导出」.
private struct DiagExportSheet: View {
    @ObservedObject private var diag = DiagExportCenter.shared
    @State private var range = DiagBundle.defaultRange

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("导出诊断包").font(.headline)
            Picker("时间范围", selection: $range) {
                ForEach(DiagBundle.ranges, id: \.seconds) { Text($0.label).tag($0.seconds) }
            }
            Text("包含每台已配对远程的体检、Argo / ptyd / 看护日志和最近的性能诊断，以及这台 Mac 上 Argo 的日志。打包前去掉 token、cookie、密钥和 home 路径，保存到「下载」，不会上传。")
                .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            HStack {
                Spacer()
                Button("取消") { diag.sheet = false }.keyboardShortcut(.cancelAction)
                Button("导出") {
                    diag.sheet = false
                    diag.export(range: range)
                }
                .keyboardShortcut(.defaultAction)
            }
        }
        .padding(20)
        .frame(width: 420)
    }
}
