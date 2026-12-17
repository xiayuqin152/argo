import LoomKit
import SwiftUI

/// Edits a paired dev machine's name, transport and network settings. It
/// opens as a sheet of the Argo window from the dev machine settings page.
struct HostEditor: View {
    @State var host: LoomHost
    let done: (LoomHost, Bool) -> Void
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
                Toggle("浏览器经远程出网", isOn: $host.browserViaDevMachine)
                    .help("浏览器标签经远程网关访问网络：localhost 指远程，内网域名在远程解析。关掉后直接走 Mac 自己的网络。")
                Toggle("允许从这台远程下载 Mac 更新", isOn: $host.providesAppUpdates)
                    .help("打开后，检查更新时会从这台远程下载发布的 Argo 安装包；安装包还要和当前 Argo 是同一个签名证书。只对你信任的远程打开。")
            }
            Text("连接不会更改远程服务版本。远程重装或证书变化后，请重新配对。")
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
                        let credentialsChanged = host.transport == .tailcat && !transportCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                        if host.transport == .tailcat {
                            if credentialsChanged {
                                let code = try TailcatCode(parsing: transportCode)
                                try code.validateSwitch(to: host)
                                try TailcatCredentialStore.save(code.address, for: host.id)
                            } else if try TailcatCredentialStore.read(host.id) == nil {
                                throw LoomError.message("请粘贴 argo tailcat code 的连接码")
                            }
                        }
                        try HostStore.shared.save(host)
                        done(HostStore.shared.host(host.id) ?? host, credentialsChanged)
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
