import Foundation
import LoomKit
import WebKit

/// Owns Dark Reader for one host's browser views. Agent automation remains in
/// `loom-agent`; this separate world exposes no bridge and only changes the
/// page's rendered theme. The page-owned global setting is mirrored locally so
/// the first document-start script already has the latest known configuration.
@MainActor
final class BrowserDarkModeController {
    static let world = WKContentWorld.world(name: "loom-dark-mode")
    private static let marker = "// Argo browser dark mode: managed WKUserScript\n"

    private let settings: BrowserDarkModeSettings
    private(set) var configuration: BrowserDarkModeConfiguration

    init(settings: BrowserDarkModeSettings = BrowserDarkModeSettings()) {
        self.settings = settings
        configuration = settings.configuration
    }

    func install(into configuration: WKWebViewConfiguration) {
        replaceScript(in: configuration.userContentController)
    }

    /// Observation recording rebuilds its controller's scripts when it stops;
    /// put the current dark-mode script back with the other base scripts.
    func reinstallAfterBaseReset(in content: WKUserContentController) {
        replaceScript(in: content)
    }

    func update(_ next: BrowserDarkModeConfiguration, views: [LoomBrowserView], persist: Bool) {
        // A retry with the same configuration may still need to commit the
        // cache after an earlier page-storage failure (persist=false).
        if persist { settings.configuration = next }
        guard next != configuration else { return }
        // Argo's look flipping under 始终暗色 / 跟随网站 changes nothing a page shows.
        let repaint = !next.rendersAs(configuration)
        configuration = next
        guard repaint else { return }
        var controllers: [WKUserContentController] = []
        for view in views {
            let content = view.configuration.userContentController
            if !controllers.contains(where: { $0 === content }) { controllers.append(content) }
            apply(to: view)
        }
        for content in controllers { replaceScript(in: content) }
    }

    private func apply(to view: LoomBrowserView) {
        guard let json = Self.json(configuration.json) else { return }
        view.evaluateJavaScript("globalThis.__argoDarkMode?.set(\(json));0", in: nil,
                                in: Self.world, completionHandler: nil)
    }

    private func replaceScript(in content: WKUserContentController) {
        let others = content.userScripts.filter { !$0.source.hasPrefix(Self.marker) }
        content.removeAllUserScripts()
        for script in others { content.addUserScript(script) }
        guard let script = Self.script(configuration) else {
            NSLog("Argo: 网页暗色资源不完整，已保持网站原主题")
            return
        }
        content.addUserScript(script)
    }

    private static func script(_ configuration: BrowserDarkModeConfiguration) -> WKUserScript? {
        guard let json = json(configuration.json),
              let darkReader = BrowserResources.darkReader,
              let detector = BrowserResources.darkDetector,
              let glue = BrowserResources.darkMode else { return nil }
        let seed = marker + "globalThis.__argoDarkConfig=\(json);\n"
        return WKUserScript(source: seed + darkReader + "\n;\n" + detector + "\n;\n" + glue,
                            injectionTime: .atDocumentStart, forMainFrameOnly: true, in: world)
    }

    private static func json(_ object: [String: Any]) -> String? {
        guard let data = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }
}
