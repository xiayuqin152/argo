import LoomKit
import SwiftUI

/// Edits a paired dev machine's name, transport and upgrade/egress switches. It
/// opens as a sheet of the Argo window from the dev machine settings page.
struct HostEditor: View {
    @State var host: LoomHost
    let done: (LoomHost) -> Void
    let repair: () -> Void
    let cancel: () -> Void
    @State private var error: String?
    @State private var transportCode = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("编辑远程").font(.headline)
            Form {
                TextField("名称", text: $host.name, prompt: Text("例如：主远程"))
                LabeledContent("网关", value: host.isPaired ? host.gatewayLabel : "未配对")
                if let print = host.fingerprintData {
                    LabeledContent("证书指纹", value: Fingerprint.short(print) + "…")
                }
                HostTransportFields(transport: $host.transport, code: $transportCode)
                Toggle("自动升级远程上的 Argo", isOn: $host.autoInstall)
                Toggle("浏览器经远程出网", isOn: $host.browserViaDevMachine)
                    .help("浏览器标签经远程网关访问网络：localhost 指远程，内网域名在远程解析。关掉后直接走 Mac 自己的网络。")
                Toggle("这台远程可以提供 Argo 更新", isOn: $host.providesAppUpdates)
                    .help("打开后，检查更新时会从这台远程下载发布的 Argo 安装包；安装包还要和当前 Argo 是同一个签名证书。只对你信任的远程打开。")
            }
            Text("连接时，远程上的 Argo 版本和 Argo 自带的不同就自动推送升级；关闭时只使用远程上已有的 Argo。"
                 + "远程重装或证书变化后需要重新配对。")
                .font(.caption)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            if let error {
                Text(error)
                    .font(.callout)
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
            }
            HStack {
                Button("重新配对…", action: repair)
                Spacer()
                Button("取消", action: cancel).keyboardShortcut(.cancelAction)
                Button("保存") {
                    do {
                        if host.transport == .tailcat {
                            if !transportCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                                let code = try TailcatCode(parsing: transportCode)
                                try code.validateSwitch(to: host)
                                try TailcatCredentialStore.save(code.address, for: host.id)
                            } else if try TailcatCredentialStore.read(host.id) == nil {
                                throw LoomError.message("请粘贴 argo tailcat code 的连接码")
                            }
                        }
                        try HostStore.shared.save(host)
                        done(HostStore.shared.host(host.id) ?? host)
                    } catch {
                        self.error = error.localizedDescription
                    }
                }
                .keyboardShortcut(.defaultAction)
                .disabled(!host.isPaired)
            }
        }
        .padding(20)
        .frame(width: 460)
    }
}
