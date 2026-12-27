import AppKit
import LoomKit
import SwiftUI
import Vision

/// 「添加远程」 (api.md v1.14): paste the code `argo pair` printed, or copy
/// its terminal QR code as an image and read it from the clipboard.
struct PairingSheet: View {
    /// The host being paired again; nil to add one (or to re-pair the
    /// saved host with the same gateway address).
    let existing: LoomHost?
    let done: (LoomHost, Bool) -> Void
    let cancel: () -> Void

    @State private var name = ""
    @State private var code = ""
    @State private var error: String?
    @State private var busy = false
    @State private var pairingTask: Task<Void, Never>?
    @State private var tailcat = false
    @State private var copied = false

    private var pairCommand: String { tailcat ? "argo pair --transport tailcat" : "argo pair" }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(existing == nil ? "添加远程" : "重新配对「\(existing?.displayName ?? "")」").font(.headline)
            HStack {
                Text("在远程终端执行").font(.subheadline.weight(.medium))
                Spacer()
                Picker("连接方式", selection: $tailcat) {
                    Text("直连").tag(false)
                    Text("Tailcat").tag(true)
                }
                .labelsHidden()
                .pickerStyle(.segmented)
                .fixedSize()
                .onChange(of: tailcat) { _, _ in copied = false }
            }
            HStack {
                Text(pairCommand).font(.body.monospaced()).textSelection(.enabled)
                Spacer()
                Button(copied ? "已复制" : "复制命令") {
                    NSPasteboard.general.clearContents()
                    copied = NSPasteboard.general.setString(pairCommand, forType: .string)
                }
            }
            .padding(10)
            .background(.quaternary, in: RoundedRectangle(cornerRadius: 9))
            HStack {
                Text(tailcat ? "两台设备无法直连时使用中继。" : "适用于 Mac 可直接访问的主机。")
                Spacer()
                Link("首次安装 Linux 服务", destination: URL(string: "https://github.com/xiayuqin152/argo#连接远程")!)
            }
            .font(.caption)
            .foregroundStyle(.secondary)
            Divider()
            Text("粘贴一次性配对码，或从剪贴板读取二维码截图。配对码在 10 分钟内有效。")
                .font(.callout)
                .fixedSize(horizontal: false, vertical: true)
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
        let parsed = PairingCode.extract(from: code)
        var probe = existing
            ?? parsed.flatMap { HostStore.shared.host(address: $0.host, port: $0.port) }
            ?? LoomHost(name: "", address: parsed?.host ?? "", gatewayPort: parsed?.port ?? 0, fingerprint: "", deviceID: "")
        if !wanted.isEmpty || existing != nil { probe.name = wanted }
        if let parsed {
            probe.address = parsed.host
            probe.gatewayPort = parsed.port
        }
        if let other = HostNames.clash(probe, in: HostStore.shared.hosts) {
            error = HostNames.clashMessage(other.displayName)
            return
        }
        busy = true
        let deviceName = Host.current().localizedName ?? "Mac"
        pairingTask = Task {
            defer { busy = false }
            do {
                let (parsed, credential, tailcatAddress) = try await GatewayPairing.pair(text: code, name: deviceName)
                try Task.checkCancellation()
                let store = HostStore.shared
                let isExisting = existing != nil || store.host(address: parsed.host, port: parsed.port) != nil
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
                try store.savePairing(host, token: credential.token, tailcatAddress: tailcatAddress)
                done(store.host(host.id) ?? host, isExisting)
            } catch is CancellationError {
                return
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
