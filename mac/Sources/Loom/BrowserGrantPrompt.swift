import AppKit
import LoomKit
import SwiftUI

/// Agents asking the Mac user to allow a workspace's browser (api.md
/// 2026-11-02). Shown as a non-modal card at the top right of the window only
/// while a request waits; never a sheet, never "always allow".
@MainActor
final class BrowserGrantPromptModel: ObservableObject {
    @Published private(set) var prompts: [BrowserGrantPrompt] = []
    private var book = BrowserGrantPrompts()

    /// true when the prompt is new rather than an update.
    @discardableResult
    func upsert(_ p: BrowserGrantPrompt) -> Bool {
        let added = book.upsert(p)
        prompts = book.items
        return added
    }

    @discardableResult
    func remove(id: String) -> BrowserGrantPrompt? {
        let p = book.remove(id: id)
        prompts = book.items
        return p
    }

    func remove(workspace: String) {
        book.remove(workspace: workspace)
        prompts = book.items
    }

    func removeAll() -> [BrowserGrantPrompt] {
        let all = book.removeAll()
        prompts = book.items
        return all
    }
}

struct BrowserGrantBanner: View {
    @ObservedObject var model: BrowserGrantPromptModel
    let allow: (BrowserGrantPrompt) -> Void
    let deny: (BrowserGrantPrompt) -> Void

    var body: some View {
        VStack(alignment: .trailing, spacing: 8) {
            ForEach(model.prompts) { p in
                VStack(alignment: .leading, spacing: 8) {
                    Text("浏览器授权请求").font(.caption).foregroundStyle(.secondary)
                    Text(p.title).font(.subheadline.bold()).fixedSize(horizontal: false, vertical: true)
                    Text(p.detail).font(.caption).fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
                    HStack {
                        Spacer()
                        Button("拒绝") { deny(p) }
                        Button("允许") { allow(p) }
                    }
                }
                .padding(12)
                .frame(width: 340, alignment: .leading)
                .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 8))
                .overlay(RoundedRectangle(cornerRadius: 8).stroke(.separator))
                .accessibilityElement(children: .contain)
                .accessibilityLabel(p.title)
            }
        }
        .fixedSize()
    }
}
