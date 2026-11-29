import AppKit
import LoomKit
import SwiftUI
import Vision

/// 「添加远程」 (api.md v1.14): paste the code `loomd pair` printed, or copy
/// its terminal QR code as an image and read it from the clipboard.
struct PairingSheet: View {
    /// The host being paired again; nil to add one (or to re-pair the
    /// saved host with the same gateway address).
    let existing: LoomHost?
    let done: (LoomHost) -> Void
    let cancel: () -> Void

    @State private var name = ""
    @State private var code = ""
    @State private var error: String?
    @State private var busy = false
    @State private var pairingTask: Task<Void, Never>?
    @State private var sshHost = ""
    @State private var copiedInstall = false

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(existing == nil ? "添加远程" : "重新配对「\(existing?.displayName ?? "")」").font(.headline)
            Text("在远程终端执行 \(RemoteHint.command("pair"))；使用 Tailcat 则加上 --transport tailcat（Argo 没在运行会自动启动），把打印的配对码粘贴到下面；"
                 + "也可以把终端里的二维码截图拷贝到剪贴板，再点「从剪贴板读取」。配对码 10 分钟内有效，只能用一次。")
                .font(.caption)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            // IN-01: a new dev machine gets the loomd this package carries;
            // no Go, source build or GitHub access. Setup prints the code.
            Text("远程还没装 Argo：填它的 SSH 地址，复制安装命令到 Mac 的终端执行。命令把这个 Argo 自带的 Argo 拷到远程并运行 argo setup，最后打印配对码。")
                .font(.caption)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            HStack {
                TextField("SSH 地址", text: $sshHost, prompt: Text("例如 me@devbox"))
                    .textFieldStyle(.roundedBorder)
                    .font(.body.monospaced())
                    .accessibilityLabel("远程 SSH 地址")
                    .onChange(of: sshHost) { _, _ in copiedInstall = false }
                Button(copiedInstall ? "已复制" : "复制安装命令") { copyInstallCommand() }
                    .disabled(installCommand == nil)
                    .help(installCommandHelp)
            }
            Link("安装指引", destination: URL(string: "https://github.com/xiayuqin152/loom#连接远程")!)
                .font(.caption)
            Form {
                TextField("名称", text: $name, prompt: Text("例如：主远程（可不填）"))
                SecureField("配对码", text: $code, prompt: Text("argo1:… 或 argotc1:…"))
                    .font(.body.monospaced())
                    .accessibilityLabel("配对码")
            }
            HStack {
                Button("从剪贴板读取") { readClipboard() }
                    .disabled(busy)
                Spacer()
                if busy { ProgressView().controlSize(.small).accessibilityLabel("正在配对") }
            }
            if let error {
                Text(error)
                    .font(.callout)
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityLabel("错误：\(error)")
            }
            HStack {
                Spacer()
                Button("取消", action: cancel).keyboardShortcut(.cancelAction)
                Button("配对") { pair() }
                    .keyboardShortcut(.defaultAction)
                    .disabled(busy || code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(20)
        .frame(width: 480)
        .onAppear { if let existing { name = existing.name } }
        .onDisappear { pairingTask?.cancel() }
    }

    private var installCommand: String? {
        guard let bundle = RemoteBundle(resources: Bundle.main.resourceURL) else { return nil }
        return InstallCommand.make(remote: bundle.root, host: sshHost)
    }

    private var installCommandHelp: String {
        if RemoteBundle(resources: Bundle.main.resourceURL) == nil { return "这个 Argo 安装包没有自带远程的 Argo" }
        if installCommand == nil { return "填写 SSH 地址，例如 me@devbox 或 ~/.ssh/config 里的别名" }
        return "命令不含任何密钥；配对码由远程上的 argo setup 打印"
    }

    private func copyInstallCommand() {
        guard let command = installCommand else { return }
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(command, forType: .string)
        copiedInstall = true
    }

    private func readClipboard() {
        error = nil
        let board = NSPasteboard.general
        if let text = board.string(forType: .string), (PairingCode.appearsIn(text) || text.contains(TailcatCode.prefix)) {
            code = text.trimmingCharacters(in: .whitespacesAndNewlines)
            return
        }
        guard let image = (board.readObjects(forClasses: [NSImage.self]) as? [NSImage])?.first,
              let cg = image.cgImage(forProposedRect: nil, context: nil, hints: nil) else {
            error = "剪贴板里没有配对码，也没有二维码图片。"
            return
        }
        busy = true
        Task {
            let found = await Task.detached(priority: .userInitiated) { PairingQR.read(cg) }.value
            busy = false
            if let found { code = found } else { error = "剪贴板里的图片没有识别出 Argo 配对二维码。" }
        }
    }

    private func pair() {
        error = nil
        // D50 Q6: refuse a name another saved host already shows before the
        // gateway issues a device credential for nothing. The same address is
        // the same host being paired again, not a clash.
        let wanted = name.trimmingCharacters(in: .whitespacesAndNewlines)
        if !wanted.isEmpty {
            let parsed = try? PairingCode(parsing: code)
            var probe = LoomHost(name: wanted, address: parsed?.host ?? "", gatewayPort: parsed?.port ?? 0, fingerprint: "", deviceID: "")
            if let existing { probe.id = existing.id }
            else if let parsed, let same = HostStore.shared.host(address: parsed.host, port: parsed.port) { probe.id = same.id }
            if let other = HostNames.clash(probe, in: HostStore.shared.hosts) {
                error = HostNames.clashMessage(other.displayName)
                return
            }
        }
        busy = true
        let deviceName = Host.current().localizedName ?? "Mac"
        pairingTask = Task {
            defer { busy = false }
            do {
                let (parsed, credential, tailcatAddress) = try await GatewayPairing.pair(text: code, name: deviceName)
                try Task.checkCancellation()
                let store = HostStore.shared
                // Same host again: keep its id so the page origin and layout stay.
                var host = existing ?? store.host(address: parsed.host, port: parsed.port)
                    ?? LoomHost(name: "", address: parsed.host, gatewayPort: parsed.port, fingerprint: "", deviceID: "")
                let trimmed = name.trimmingCharacters(in: .whitespacesAndNewlines)
                if !trimmed.isEmpty || existing != nil { host.name = trimmed }
                host.address = parsed.host
                host.gatewayPort = parsed.port
                host.fingerprint = Base64URL.encode(parsed.fingerprint)
                host.deviceID = credential.device
                host.target = ""
                host.transport = tailcatAddress == nil ? .direct : .tailcat
                if let tailcatAddress { try TailcatCredentialStore.save(tailcatAddress, for: host.id) }
                try store.savePairing(host, token: credential.token)
                done(store.host(host.id) ?? host)
            } catch {
                self.error = PairingReachability.message(for: error, code: code)
            }
        }
    }
}

enum PairingQR {
    /// The first QR payload in the image that holds a Loom pairing code.
    static func read(_ image: CGImage) -> String? {
        let request = VNDetectBarcodesRequest()
        request.symbologies = [.qr]
        let handler = VNImageRequestHandler(cgImage: image, options: [:])
        do { try handler.perform([request]) } catch { return nil }
        return request.results?
            .compactMap { $0.payloadStringValue }
            .first { PairingCode.appearsIn($0) || $0.contains(TailcatCode.prefix) }?
            .trimmingCharacters(in: .whitespacesAndNewlines)
    }
}
