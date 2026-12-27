import Foundation

/// Agent downloads (api.md v1.42): a download in a tab the Agent controls
/// (BrowserDialogRoute decides, at the moment the download starts) skips the
/// save panel, lands in a private Mac temp file and is then streamed to the
/// dev machine (FileTransferRelay.uploadAgentDownload). Downloads in tabs
/// the user operates keep the save panel.
public enum BrowserAgentDownload {
    public static let maxFileBytes: Int64 = 200 * 1024 * 1024
    public static let revoked = "授权已撤销或已切换 workspace，下载已取消"
    public static let cancelled = "下载已取消"

    /// Why the download must stop: the announced or received size is over
    /// the per-file limit.
    public static func overLimit(expected: Int64, received: Int64) -> String? {
        expected > maxFileBytes || received > maxFileBytes ? "超过 200 MiB" : nil
    }

    /// The temp file name for WebKit's suggested name.
    public static func fileName(_ suggested: String) -> String {
        BrowserUploadFile.cleanName((suggested as NSString).lastPathComponent)
    }

    /// When `WKDownload.cancel(_:)` loses the async IPC race against
    /// `downloadDidFinish(_:)`, decide the terminal state/error instead of
    /// uploading or saving the already-cancelled/failed download.
    public static func abortedFinishDisposition(
        isAgent: Bool,
        cancelled: Bool,
        failure: String?
    ) -> (state: String, error: String?)? {
        guard cancelled || failure != nil else { return nil }
        if isAgent {
            return ("failed", failure ?? Self.cancelled)
        }
        if let failure {
            return ("failed", failure)
        }
        return ("canceled", nil)
    }

    /// Error message when an in-flight Agent upload task is cancelled.
    public static func uploadCancellationError(userCancelled: Bool) -> String {
        userCancelled ? cancelled : revoked
    }

    /// Whether a download notice should be forwarded to loomd. Closed tabs only
    /// forward terminal Agent `failed`/`canceled` notices (matching loomd's
    /// `handleEvent` fallback) so closed-tab `inProgress` ticks and non-Agent
    /// notices stay filtered out.
    public static func shouldForwardEvent(agent: Bool, state: String, tabExists: Bool) -> Bool {
        if tabExists { return true }
        return agent && (state == "failed" || state == "canceled")
    }

    /// Resolves the workspace for uploading a finished Agent download. Prefers
    /// the live tab's workspace when present, falling back to the workspace
    /// captured when the download started if the tab closed in flight.
    public static func uploadWorkspace(tabWorkspace: String?, capturedWorkspace: String) -> String? {
        if let ws = tabWorkspace, !ws.isEmpty { return ws }
        return capturedWorkspace.isEmpty ? nil : capturedWorkspace
    }
}
