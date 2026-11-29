import Foundation

/// A shell request that needs the page after its boot, not only after its
/// document finished loading. The menu-bar host row, a notification click and
/// 「管理远程…」 can all arrive while the window is being created; the page
/// registers its `loom:native` listeners during boot, so an event delivered
/// before that is lost. The window keeps the newest request of each kind here
/// and hands them over once the page says it is ready.
public struct PendingShellNavigation: Equatable {
    public struct Focus: Equatable {
        public let hostID: UUID
        public let ws: String?

        public init(hostID: UUID, ws: String? = nil) {
            self.hostID = hostID
            self.ws = ws
        }
    }

    public private(set) var focus: Focus?
    public private(set) var settings: String?

    public init() {}

    /// A later request wins: the user's last click is the one to honour.
    public mutating func focusHost(_ hostID: UUID, ws: String? = nil) {
        focus = Focus(hostID: hostID, ws: ws)
    }

    public mutating func openSettings(_ section: String) {
        settings = section
    }

    public var isEmpty: Bool { focus == nil && settings == nil }

    /// Everything that was waiting, in the order the page should apply it:
    /// switch hosts first, then open the settings category. Clears the queue.
    public mutating func take() -> (focus: Focus?, settings: String?) {
        defer { focus = nil; settings = nil }
        return (focus, settings)
    }

    /// A delivery failed (the page navigated before its boot): put the request
    /// back for the next `didFinish`. A newer request of the same kind wins.
    public mutating func restoreFocus(_ request: Focus) {
        guard focus == nil else { return }
        focus = request
    }

    public mutating func restoreSettings(_ section: String) {
        guard settings == nil else { return }
        settings = section
    }
}
