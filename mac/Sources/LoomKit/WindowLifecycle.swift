import Foundation

/// Where a host window comes back (MAC-09). The frame is saved per host by
/// AppKit's autosave; full screen is not part of it, and a frame saved on an
/// external display that is gone may lie entirely off every screen.
public enum WindowPlacement {
    /// The title bar strip the user must be able to grab.
    public static let titleBar: CGFloat = 28
    /// How much of that strip has to be on a screen for the window to count as reachable.
    public static let minimumGrab: CGFloat = 80

    public static func fullScreenKey(host: UUID) -> String { "loom.window.\(host.uuidString).fullscreen" }

    /// nil when `frame` can stay; otherwise the frame to use instead: the
    /// same size (at most the target screen's visible area), centred on the
    /// main screen's visible area. `screens` are the visible frames of every
    /// screen, `main` the one with the menu bar (the first when nil).
    /// AppKit coordinates: y grows upwards, so the title bar is at maxY.
    public static func rescue(frame: CGRect, screens: [CGRect], main: CGRect? = nil) -> CGRect? {
        guard let target = main ?? screens.first, frame.width > 0, frame.height > 0 else { return nil }
        let strip = CGRect(x: frame.minX, y: frame.maxY - titleBar, width: frame.width, height: titleBar)
        let reachable = screens.contains { screen in
            let hit = screen.intersection(strip)
            return !hit.isNull && hit.width >= min(minimumGrab, frame.width) && hit.height > 0
        }
        if reachable { return nil }
        let width = min(frame.width, target.width), height = min(frame.height, target.height)
        return CGRect(x: (target.midX - width / 2).rounded(), y: (target.midY - height / 2).rounded(),
                      width: width, height: height)
    }
}

/// MAC-10: a closed host window is put away instead of torn down for a
/// while, so opening it again shows the same page at once (no reload, no
/// terminal reconnects). The window still ends after `keep`, on sustained
/// critical memory pressure, on Quit and on 「重新载入」.
public enum WindowRetention {
    /// Default retention duration (`.high`: 24 hours; `.eco`: 10 minutes).
    public static let keep: TimeInterval = PerformanceMode.default.windowRetentionKeep

    public static func keep(for mode: PerformanceMode) -> TimeInterval {
        mode.windowRetentionKeep
    }

    public enum CloseAction: Equatable { case hide, close }

    /// `forced`: the shell itself closes it (Quit, host removed, rebuild,
    /// retention ended). A full-screen window owns its own Space; hiding it
    /// would leave an empty Space behind, so it closes as before. A page that
    /// never loaded has nothing worth keeping. In `.high` mode transient
    /// `.warning` pressure hides normally (only `.critical` closes); in `.eco`
    /// mode any non-normal pressure closes immediately.
    public static func onClose(forced: Bool, fullScreen: Bool, pageLoaded: Bool,
                               memoryPressure: MemoryPressureLevel,
                               mode: PerformanceMode = .default) -> CloseAction {
        let pressureClose = mode.closeHiddenWindowOnWarning
            ? memoryPressure != .normal
            : memoryPressure == .critical
        return forced || fullScreen || !pageLoaded || pressureClose ? .close : .hide
    }
}
