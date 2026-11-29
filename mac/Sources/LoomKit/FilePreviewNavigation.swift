import Foundation

/// FilePane loads repository HTML/PDF in blob child frames with an empty
/// sandbox. Trust belongs to the initiating UI page, never to the file content
/// or to a blob URL alone. Downloads retain their separate navigation policy.
public enum FilePreviewNavigation {
    public static func allowsBlobFrame(url: URL, pageOrigin: String,
                                       sourceOrigin: String?, sourceIsMainFrame: Bool,
                                       targetIsMainFrame: Bool, shouldPerformDownload: Bool) -> Bool {
        guard !targetIsMainFrame, sourceIsMainFrame, !shouldPerformDownload,
              let local = EditorOrigins.canonical(pageOrigin), sourceOrigin == local,
              url.scheme == "blob" else { return false }
        return url.absoluteString.hasPrefix("blob:\(local)/")
    }
}
