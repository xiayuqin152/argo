import LoomKit
import SwiftUI

struct HostTransportFields: View {
    @Binding var transport: GatewayTransport
    @Binding var code: String

    var body: some View {
        Picker("连接方式", selection: $transport) {
            Text("直连网关").tag(GatewayTransport.direct)
            Text("Tailcat").tag(GatewayTransport.tailcat)
        }
        if transport == .tailcat {
            SecureField("Tailcat 连接码", text: $code, prompt: Text("argotc1:…（留空保留已有凭据）"))
            Text("在远程执行 argo tailcat code，将连接码粘贴到此处。凭据保存在本地凭据存储；保存后重新连接即可，现有工作区与终端保留。")
                .font(.caption).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}
