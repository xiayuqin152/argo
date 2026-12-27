import AppKit
import Foundation
import LoomKit
import WebKit

extension WKWebView {
    /// Bounded, cancellation-aware wrapper over `WKWebView.callAsyncJavaScript(_:arguments:in:in:completionHandler:)`.
    /// Never hangs indefinitely on a wedged WebContent process and immediately unwinds on Task cancellation.
    @MainActor
    func callAsyncJavaScript(
        _ functionBody: String,
        arguments: [String: Any] = [:],
        in frame: WKFrameInfo? = nil,
        contentWorld: WKContentWorld,
        timeout: TimeInterval
    ) async throws -> Any? {
        try await BrowserAsyncRace.run(
            timeout: timeout,
            timeoutError: { BrowserError("timeout", "网页脚本响应超时（\(Self.timeoutLabel(timeout))）") }
        ) { box in
            self.callAsyncJavaScript(functionBody, arguments: arguments, in: frame, in: contentWorld) { result in
                switch result {
                case .success(let value):
                    box.finish(.success(BrowserAsyncRace.unwrapJSResult(value)))
                case .failure(let error):
                    box.finish(.failure(error))
                }
            }
        }
    }

    /// Bounded, cancellation-aware wrapper over `WKWebView.evaluateJavaScript(_:in:in:completionHandler:)`.
    @MainActor
    func evaluateJavaScript(
        _ javaScript: String,
        in frame: WKFrameInfo? = nil,
        contentWorld: WKContentWorld,
        timeout: TimeInterval
    ) async throws -> Any? {
        try await BrowserAsyncRace.run(
            timeout: timeout,
            timeoutError: { BrowserError("timeout", "网页脚本执行超时（\(Self.timeoutLabel(timeout))）") }
        ) { box in
            self.evaluateJavaScript(javaScript, in: frame, in: contentWorld) { result in
                switch result {
                case .success(let value):
                    box.finish(.success(BrowserAsyncRace.unwrapJSResult(value)))
                case .failure(let error):
                    box.finish(.failure(error))
                }
            }
        }
    }

    /// Bounded, cancellation-aware wrapper over `WKWebView.takeSnapshot(with:completionHandler:)`.
    @MainActor
    func takeSnapshot(
        configuration: WKSnapshotConfiguration,
        timeout: TimeInterval
    ) async throws -> NSImage {
        try await BrowserAsyncRace.run(
            timeout: timeout,
            timeoutError: { BrowserError("timeout", "网页截图响应超时（\(Self.timeoutLabel(timeout))）") }
        ) { box in
            self.takeSnapshot(with: configuration) { image, error in
                if let error {
                    box.finish(.failure(error))
                } else if let image {
                    box.finish(.success(image))
                } else {
                    box.finish(.failure(BrowserError("screenshot_failed", "截图返回空图像")))
                }
            }
        }
    }

    /// Bounded, cancellation-aware wrapper over `WKWebView.createPDF(configuration:completionHandler:)`.
    @MainActor
    func pdf(
        configuration: WKPDFConfiguration,
        timeout: TimeInterval
    ) async throws -> Data {
        try await BrowserAsyncRace.run(
            timeout: timeout,
            timeoutError: { BrowserError("timeout", "生成 PDF 响应超时（\(Self.timeoutLabel(timeout))）") }
        ) { box in
            self.createPDF(configuration: configuration) { result in
                box.finish(result)
            }
        }
    }

    /// Bounded, cancellation-aware wrapper over `WKWebView.find(_:configuration:completionHandler:)`.
    @MainActor
    func find(
        _ string: String,
        configuration: WKFindConfiguration,
        timeout: TimeInterval
    ) async throws -> WKFindResult {
        try await BrowserAsyncRace.run(
            timeout: timeout,
            timeoutError: { BrowserError("timeout", "页面查找响应超时（\(Self.timeoutLabel(timeout))）") }
        ) { box in
            self.find(string, configuration: configuration) { result in
                box.finish(.success(result))
            }
        }
    }

    private nonisolated static func timeoutLabel(_ seconds: TimeInterval) -> String {
        if seconds < 1 {
            return "\(Int((seconds * 1000).rounded())) ms"
        }
        return String(format: "%.1f 秒", seconds)
    }
}
