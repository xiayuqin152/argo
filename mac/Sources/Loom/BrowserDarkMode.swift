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

    // Shared immutable 379 KB Dark Reader library, loaded lazily only when dark mode is enabled.
    private static let librarySource: String? = {
        guard let darkReader = BrowserResources.darkReader,
              let detector = BrowserResources.darkDetector,
              let glue = BrowserResources.darkMode else { return nil }
        return marker + darkReader + "\n;\n" + detector + "\n;\n" + glue
    }()
    private static let libraryScript: WKUserScript? = {
        guard let source = librarySource else { return nil }
        return WKUserScript(source: source, injectionTime: .atDocumentStart, forMainFrameOnly: true, in: world)
    }()

    private let settings: BrowserDarkModeSettings
    private(set) var configuration: BrowserDarkModeConfiguration
    private var cachedConfig: BrowserDarkModeConfiguration?
    private var cachedConfigScript: WKUserScript?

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
        let previous = configuration
        let repaint = !next.rendersAs(configuration)
        configuration = next
        guard repaint else { return }
        var controllers: [WKUserContentController] = []
        for view in views {
            let content = view.configuration.userContentController
            if !controllers.contains(where: { $0 === content }) { controllers.append(content) }
            if next.needsApply(for: view.url, after: previous) {
                apply(to: view)
            }
        }
        for content in controllers { replaceScript(in: content) }
    }

    private func apply(to view: LoomBrowserView) {
        guard let json = Self.json(configuration.json) else { return }
        if !configuration.darkens {
            view.evaluateJavaScript("globalThis.__argoDarkMode?.set(\(json));0", in: nil,
                                    in: Self.world, completionHandler: nil)
            return
        }
        Task { @MainActor [weak self, weak view] in
            guard let self, let view else { return }
            let setJS = "globalThis.__argoDarkMode ? (globalThis.__argoDarkMode?.set(\(json)), true) : false"
            let applied: Bool
            do {
                applied = (try await view.evaluateJavaScript(setJS, in: nil, contentWorld: Self.world)) as? Bool == true
            } catch {
                return
            }
            guard !applied,
                  self.configuration.darkens,
                  let latestJSON = Self.json(self.configuration.json),
                  let library = Self.librarySource else { return }
            let bootstrap = "if (globalThis.__argoDarkMode) { globalThis.__argoDarkMode.set(\(latestJSON)); } else { globalThis.__argoDarkConfig=\(latestJSON);\n\(library)\n } 0"
            _ = try? await view.evaluateJavaScript(bootstrap, in: nil, contentWorld: Self.world)
        }
    }

    private func replaceScript(in content: WKUserContentController) {
        let existing = content.userScripts
        let hadManaged = existing.contains { $0.source.hasPrefix(Self.marker) }
        guard configuration.darkens else {
            guard hadManaged else { return }
            let others = existing.filter { !$0.source.hasPrefix(Self.marker) }
            content.removeAllUserScripts()
            for script in others { content.addUserScript(script) }
            return
        }
        if hadManaged {
            let others = existing.filter { !$0.source.hasPrefix(Self.marker) }
            content.removeAllUserScripts()
            for script in others { content.addUserScript(script) }
        }
        guard let seed = currentConfigScript(), let library = Self.libraryScript else {
            NSLog("Argo: 网页暗色资源不完整，已保持网站原主题")
            return
        }
        content.addUserScript(seed)
        content.addUserScript(library)
    }

    private func currentConfigScript() -> WKUserScript? {
        if cachedConfig == configuration, let cachedConfigScript { return cachedConfigScript }
        guard let json = Self.json(configuration.json) else { return nil }
        let seed = Self.marker + "globalThis.__argoDarkConfig=\(json);\n"
        let script = WKUserScript(source: seed, injectionTime: .atDocumentStart, forMainFrameOnly: true, in: Self.world)
        cachedConfig = configuration
        cachedConfigScript = script
        return script
    }

    private static func json(_ object: [String: Any]) -> String? {
        guard let data = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }
}
