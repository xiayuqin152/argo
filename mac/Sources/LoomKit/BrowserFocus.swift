import Foundation

/// One window shows one host's workspace, and a host's native browser views
/// are real AppKit siblings above the page. When the page reports another
/// focused host, every other host's views must leave the screen even if the
/// page never sent that host a `visible:false` frame. This is the rule; the
/// AppKit side only calls `yieldPage()` on the returned hosts.
public enum BrowserFocus {
    /// Every host except the one the page now shows, in the order given.
    public static func hostsToYield(focused: UUID, all: [UUID]) -> [UUID] {
        all.filter { $0 != focused }
    }
}
