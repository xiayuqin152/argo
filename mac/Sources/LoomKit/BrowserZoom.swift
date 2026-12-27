import Foundation

/// Page zoom of a native browser tab (U148, LD decision D42).
///
/// A tab view is as wide as its pane, and a pane beside an Agent terminal is
/// often 800 px: a desktop page with a 1200 px minimum width is then cut off.
/// The shell zooms the page out (WKWebView.pageZoom, which relayouts like
/// Chrome's zoom) to the largest standard level at which it fits, never below
/// 67% and never above 100%, and the user can take over per host with
/// ⌘= / ⌘- / ⌘0. Everything that decides lives here so Linux tests lock it;
/// the AppKit side only measures the page, applies the level and persists.
public enum BrowserZoomLevels {
    /// Chrome's levels between 100% and the floor, largest first.
    public static let adaptive: [Double] = [1.0, 0.9, 0.8, 0.75, 0.67]
    /// Below this the text is too small to read; a page that still overflows
    /// there scrolls horizontally.
    public static let floor: Double = adaptive[adaptive.count - 1]
    /// Chrome's manual zoom levels (⌘= and ⌘- step through these).
    public static let presets: [Double] = [0.25, 0.33, 0.5, 0.67, 0.75, 0.8, 0.9, 1.0, 1.1, 1.25, 1.5, 1.75, 2.0, 2.5, 3.0, 4.0, 5.0]

    /// Float noise from AppKit is not a zoom.
    public static func isActual(_ level: Double) -> Bool { abs(level - 1) < 0.005 }

    /// A level that may be stored or applied: finite and inside the presets' range.
    public static func valid(_ level: Double) -> Bool {
        level.isFinite && level >= presets[0] - 0.005 && level <= presets[presets.count - 1] + 0.005
    }

    /// The next preset above (`up`) or below the level, staying at the end of
    /// the table. A level between two presets moves to the nearer one in that
    /// direction.
    public static func stepped(from level: Double, up: Bool) -> Double {
        if up { return presets.first { $0 > level + 0.005 } ?? presets[presets.count - 1] }
        return presets.last { $0 < level - 0.005 } ?? presets[0]
    }

    /// The adaptive level one step above `level`, nil at 100%.
    static func adaptiveAbove(_ level: Double) -> Double? {
        adaptive.last { $0 > level + 0.005 }
    }

    /// The adaptive level one step below `level`, nil at the floor.
    static func adaptiveBelow(_ level: Double) -> Double? {
        adaptive.first { $0 < level - 0.005 }
    }

    /// "80%".
    public static func label(_ level: Double) -> String { "\(Int((level * 100).rounded()))%" }
}

/// What the page reports about its width, in CSS pixels at the zoom it was
/// measured at (`scrollingElement.scrollWidth` and `.clientWidth`).
public struct BrowserFitMeasure: Equatable, Sendable {
    public var contentWidth: Double
    public var viewportWidth: Double
    /// The viewport's CSS overflow is hidden/clip: a leftover cannot be read by scrolling.
    public var clipsHorizontally: Bool
    /// The AppKit view's width in points (`view.bounds.width`), when known.
    /// Unaffected by classic vertical scrollbars appearing or disappearing on zoom.
    public var paneWidth: Double?

    public init(contentWidth: Double, viewportWidth: Double, clipsHorizontally: Bool = false, paneWidth: Double? = nil) {
        self.contentWidth = contentWidth
        self.viewportWidth = viewportWidth
        self.clipsHorizontally = clipsHorizontally
        self.paneWidth = paneWidth
    }

    /// Body overflow either propagates to the viewport or clips its contents before
    /// the root sees them. Measure that direct clipping boundary too, without
    /// including the contents of independent nested scrollers or frames.
    public static let script = """
    const root = document.documentElement;
    const e = document.scrollingElement || root;
    const body = document.body;
    const clips = value => value === 'hidden' || value === 'clip';
    const bodyClips = !!body && clips(getComputedStyle(body).overflowX);
    const width = Math.max(e.scrollWidth, bodyClips ? body.scrollWidth : 0);
    return [width, root.clientWidth, clips(getComputedStyle(root).overflowX) || bodyClips];
    """

    var usable: Bool { contentWidth.isFinite && viewportWidth.isFinite && contentWidth > 0 && viewportWidth > 0 }
    var overflows: Bool { contentWidth > viewportWidth + BrowserFit.tolerance }
}

/// What the fit has learned about the current document.
public struct BrowserFitState: Equatable, Sendable {
    /// The content width at the last overflow: how wide the page needs to be.
    /// A larger level is tried only when this says it fits, with a margin.
    public var minWidth: Double?
    /// The pane's width in points (`viewportWidth × level`), the same at every
    /// zoom. A different one is a different pane, and a fit that did not work
    /// before is worth trying again.
    var room: Double?
    /// Some overflows follow the viewport instead of a fixed page width — a
    /// `100vw` row behind a classic scrollbar, a drawer positioned off the right
    /// edge, a negative-margin row. Zooming out cannot shrink those, so the
    /// document is left at its level until it navigates or the pane is resized.
    var viewportBound = false
    /// The small overflow left after a zoom-out that did reduce the rest: it follows
    /// the viewport. `fixedWidth` is what a larger level has to hold to be complete
    /// (`contentWidth − residual` at the level where the page first became complete).
    var residual: Double?
    var fixedWidth: Double?
    /// A zoom-out whose effect has not been measured yet.
    struct Trial: Equatable, Sendable {
        var from: Double
        var to: Double
        var overflow: Double
    }
    var trial: Trial?

    public init(minWidth: Double? = nil) { self.minWidth = minWidth }

    /// The document's load finished. An overflow judged while it was still loading may have
    /// been a loading artifact (a skeleton `100vw` row, then the real fixed-width content),
    /// so a viewport-bound document gets one more try; a second failure bounds it again.
    mutating func finishedLoading() {
        guard viewportBound else { return }
        viewportBound = false
        trial = nil
    }
}

public enum BrowserFit {
    /// `scrollWidth` is an integer; one pixel of it is not an overflow.
    public static let tolerance = 1.0
    /// A larger level is tried only when the page would fit with this much room
    /// to spare. Going down needs no margin: the page is cut off. The gap
    /// between the two is what keeps a pane that is resized a few pixels, or a
    /// page that relayouts when zoomed, from flipping between two levels.
    public static let hysteresis = 0.03
    /// A pane whose width changed by less than this is the same pane (the page's
    /// integer scrollWidth and rounding move `viewportWidth × level` by a point).
    static let sameRoom = 1.0
    /// Classic macOS vertical scrollbars are 15–17 pt wide; when only `clientWidth * level`
    /// is available (without an AppKit `paneWidth`), a scrollbar toggling across zoom steps
    /// shifts `viewportWidth * level` by up to ~18 pt without any actual pane resize.
    static let scrollbarRoom = 20.0
    /// A viewport-following overflow up to this share of the viewport is not worth a
    /// visible trial: a `100vw` row behind a classic scrollbar is 1–2% of the width.
    public static let smallOverflowShare = 0.02

    /// Whether an overflow is small enough to assume it follows the viewport and skip
    /// the zoom-out trial. `max(1, viewport × 2%)`, per the LD's finding 4.
    static func isSmallOverflow(viewport: Double, overflow: Double) -> Bool {
        overflow <= max(tolerance, viewport * smallOverflowShare)
    }

    /// The level to switch to, or nil to stay at `level`. `measure` was taken at
    /// `level`; `state` remembers the page's width between measurements.
    public static func decide(level: Double, measure: BrowserFitMeasure, state: inout BrowserFitState) -> Double? {
        guard measure.usable, level.isFinite, level > 0 else { return nil }
        // The width the pane gives the page, in points.
        let room = measure.viewportWidth * level
        let validPane = measure.paneWidth.flatMap { $0.isFinite && $0 > 0 ? $0 : nil }
        let trackRoom = validPane ?? room
        let roomThreshold = validPane != nil ? sameRoom : scrollbarRoom
        if let last = state.room {
            if abs(trackRoom - last) > roomThreshold {
                // The pane was resized: retry even a document that did not respond to zoom.
                state.viewportBound = false
                state.trial = nil
                state.room = trackRoom
            }
        } else {
            state.room = trackRoom
        }
        let overflow = measure.contentWidth - measure.viewportWidth

        var probePassed = false
        if let trial = state.trial {
            state.trial = nil
            if abs(level - trial.to) < 0.005 {
                // The probe level is measured now: did the zoom-out reduce the overflow?
                // If it did not, the overflow follows the viewport and no level will help.
                if trial.overflow - max(0, overflow) < tolerance {
                    state.viewportBound = true
                    state.residual = nil
                    state.fixedWidth = nil
                    return trial.from
                }
                // Only a scrollable leftover can remain at this level. A clipped
                // fixed width still needs to fit, even when just a few pixels remain.
                let leftover = max(0, overflow)
                if !measure.clipsHorizontally, leftover > 0, isSmallOverflow(viewport: measure.viewportWidth, overflow: leftover) {
                    state.residual = leftover
                    state.fixedWidth = measure.contentWidth - leftover
                } else {
                    state.residual = nil
                    state.fixedWidth = nil
                }
                probePassed = true
            }
        }
        guard !state.viewportBound else { return nil }
        return next(level: level, measure: measure, overflow: overflow, room: room, probePassed: probePassed, state: &state)
    }

    /// The normal decision at a measured level. The first zoom-out is a one-level probe
    /// and a `Trial`; once the probe shows the overflow really shrinks, the next step
    /// jumps straight to the level that should hold the page (or the floor) and is
    /// confirmed by one more measurement. A failed trial reverts and bounds the document.
    private static func next(level: Double, measure: BrowserFitMeasure, overflow: Double, room: Double,
                             probePassed: Bool, state: inout BrowserFitState) -> Double? {
        if measure.overflows {
            // A page complete except for a small viewport-following leftover can step
            // up when a larger level still holds its fixed part (finding 3). Without
            // this it would stay zoomed out forever: it never reaches the "fits" branch.
            if !measure.clipsHorizontally, let residual = state.residual, let fixed = state.fixedWidth,
               overflow <= residual + tolerance,
               let above = BrowserZoomLevels.adaptiveAbove(level),
               room / above >= fixed * (1 + hysteresis) {
                return above
            }
            let need = measure.contentWidth
            state.minWidth = need
            // Small scrollable overflows keep the existing no-flash policy.
            // Hidden/clip content cannot be read by scrolling, so probe the fit.
            if !measure.clipsHorizontally, isSmallOverflow(viewport: measure.viewportWidth, overflow: overflow) { return nil }
            if probePassed {
                // The probe proved a zoom-out works: go straight to the largest level that
                // holds the page, not one level at a time (each step is a visible reflow).
                let target = min(level, BrowserZoomLevels.adaptive.first { room / $0 >= need } ?? BrowserZoomLevels.floor)
                guard abs(target - level) >= 0.005 else { return nil }
                state.trial = BrowserFitState.Trial(from: level, to: target, overflow: overflow)
                return target
            }
            // The first step is a single-level probe: it proves the overflow shrinks with
            // the zoom without committing to the full jump.
            guard let below = BrowserZoomLevels.adaptiveBelow(level) else { return nil }
            state.trial = BrowserFitState.Trial(from: level, to: below, overflow: overflow)
            return below
        }
        state.residual = nil
        state.fixedWidth = nil
        // It fits. Never zoom in past 100%, and only one step at a time, and
        // only when the width measured at the last overflow says it fits.
        guard !BrowserZoomLevels.isActual(level),
              let above = BrowserZoomLevels.adaptiveAbove(level),
              let need = state.minWidth,
              room / above >= need * (1 + hysteresis) else { return nil }
        return above
    }
}

/// When the shell measures the page. Not a resident timer: each list is one
/// `scheduleFit` task, replaced by the next navigation or measurement request.
public enum BrowserFitSchedule {
    /// A pane drag: measure once it stops.
    public static let debounce = 0.3
    /// The page's first layout after a change.
    public static let settle = 0.4
    /// After the load: the document's first layout, or only the settled one when a trial is
    /// still waiting to be verified (finding 6).
    public static let afterFinish: [Double] = [0, settle]
    public static func afterFinish(trialInFlight: Bool) -> [Double] {
        trialInFlight ? Array(afterFinish.dropFirst()) : afterFinish
    }

    /// One-shot checks after the load for an SPA that renders its real width late
    /// (finding 7). Navigations and a closed tab cancel them; nothing repeats.
    public static let lateChecks: [Double] = [1.5, 4.0]
}

/// Which Agent commands must hold a tab's zoom. Coordinates, screenshot slices
/// and element boxes are read at one zoom, but commands that read no geometry
/// would freeze the fit for their whole run — `ask-user` waits for a person, up
/// to an hour (finding 5).
public enum BrowserZoomHoldPolicy {
    /// Commands that never convert a page position into native coordinates. `press` and
    /// `scroll` are only free without a ref (a `press @eN` focuses through an element box);
    /// `upload` is not listed because it clicks the element when the picker is not direct.
    public static let geometryFree: Set<String> = [
        "ask-user", "wait", "console", "network", "history",
        "goto", "back", "forward", "reload", "stop", "close",
        "dialog", "text", "eval", "type", "find", "locate",
    ]

    /// Whether running `op` must freeze the tab's zoom. `ref` is whether the command names
    /// an element (`@eN`) rather than only operating on the page or the keyboard.
    public static func holds(_ op: String, ref: Bool = false) -> Bool {
        if op == "press" { return ref }
        if op == "scroll" { return false } // page-side scrolling, also with a ref
        return !geometryFree.contains(op)
    }

    /// Acquires the hold, runs `body`, and always releases it — there is no `end()` to
    /// forget (F-M3). A geometry-free command gets no hold at all.
    ///
    /// `@MainActor`: the closures are main-actor isolated (they mutate `BrowserTabZoom`,
    /// `fitTask` and, for a deferred command, `WKWebView.pageZoom`), and this helper is
    /// called from a main-actor caller. Without the annotation Swift 5's SE-0338 runs the
    /// body on the global executor and calls them from a background thread (F-N1).
    @MainActor
    public static func withZoomHold<T>(op: String, ref: Bool = false,
                                       hold: () -> T?, release: (T?) -> Void,
                                       _ body: () async throws -> Void) async rethrows {
        let acquired = holds(op, ref: ref)
        let held = acquired ? hold() : nil
        defer { if acquired { release(held) } }
        try await body()
    }
}

/// The page's per-tab zoom map must be re-sent on the first `browserFrame` after Argo's
/// page (re)loaded (finding 1). This owns the one-shot flag so the shell cannot forget to
/// clear or consume it (F-M3).
public struct BrowserZoomRepushState: Equatable, Sendable {
    public private(set) var pending = false
    public init() {}

    /// Argo's page loaded: the zoom events sent right now arrive before it knows its
    /// workspace and are dropped.
    public mutating func pageLoaded() { pending = true }

    /// A `browserFrame` arrived. Returns whether the zooms must be re-sent; the loaded
    /// flag is consumed exactly once either way. A workspace change needs a re-send on
    /// its own (the page cleared its map).
    public mutating func consume(workspaceMoved: Bool) -> Bool {
        let firstFrameAfterLoad = pending
        pending = false
        return BrowserZoomRepush.needed(workspaceMoved: workspaceMoved, firstFrameAfterLoad: firstFrameAfterLoad)
    }
}

/// What a `browserFrame` makes the shell do. Kept here so the decision — in particular
/// the zoom re-send after a workspace change or a page load — is testable; the shell
/// switches on the returned actions (F-M3).
public enum BrowserFrameAction: Equatable, Sendable {
    case layout
    case pushTabs
    case pushAssistance
    case pushZooms
}

public enum BrowserFramePlan {
    public static func actions(panesChanged: Bool, workspaceMoved: Bool, repushZooms: Bool) -> [BrowserFrameAction] {
        var out: [BrowserFrameAction] = []
        if panesChanged { out.append(.layout) }
        if repushZooms {
            if workspaceMoved {
                out.append(.pushTabs)
                out.append(.pushAssistance)
            }
            out.append(.pushZooms)
        }
        return out
    }
}

/// The one-shot checks a load owes, as absolute seconds from `didFinish`. A new
/// measurement request may restart the shell's fit loop; these offsets stay on the view,
/// so only navigation, closing the tab or leaving adaptive mode drops them (F-M1).
public struct BrowserLateChecks: Equatable, Sendable {
    public private(set) var offsets: [Double]
    public init(_ offsets: [Double] = BrowserFitSchedule.lateChecks) { self.offsets = offsets.sorted() }

    public var isEmpty: Bool { offsets.isEmpty }

    /// Seconds to wait from `elapsed` (since `didFinish`) for the next check; nil when done.
    public func wait(elapsed: Double) -> Double? { offsets.first.map { max(0, $0 - elapsed) } }

    /// The next check has been measured.
    public mutating func consumed() { if !offsets.isEmpty { offsets.removeFirst() } }

    /// Nothing more is owed (navigation, close, or a manual zoom).
    public mutating func cancel() { offsets.removeAll() }
}

/// The next thing the shell's fit loop does. The shell only sleeps and measures; every
/// decision (relative delays, the settle after a level change, the post-load checks) is
/// made here so `swift test` drives the same machine (F-N2).
public enum BrowserFitLoopStep: Equatable, Sendable {
    case sleep(Double)
    /// Measure now. `late` says this consumes the next post-load check.
    case measure(late: Bool)
    case done
}

/// One run of the fit loop. A new measurement request creates a new loop with the new
/// delays; `BrowserFitCoordinator` carries the owed post-load checks across restarts.
public struct BrowserFitLoop: Equatable, Sendable {
    public private(set) var delays: [Double]
    public private(set) var late: BrowserLateChecks
    public let lateStartedAt: Double
    public let maxChanges: Int
    public let settle: Double
    public private(set) var changes = 0
    private var pendingSleep = false
    private var pendingLate = false
    private var measuringLate = false

    public init(delays: [Double], late: BrowserLateChecks = BrowserLateChecks(),
                lateStartedAt: Double = 0, maxChanges: Int = 6,
                settle: Double = BrowserFitSchedule.settle) {
        self.delays = delays
        self.late = late
        self.lateStartedAt = lateStartedAt
        self.maxChanges = maxChanges
        self.settle = settle
    }

    public mutating func next(now: Double) -> BrowserFitLoopStep {
        if pendingSleep {
            pendingSleep = false
            measuringLate = pendingLate
            pendingLate = false
            return .measure(late: measuringLate)
        }
        if let delay = delays.first {
            if delay > 0 {
                pendingSleep = true
                pendingLate = false
                return .sleep(delay)
            }
            measuringLate = false
            return .measure(late: false)
        }
        guard let wait = late.wait(elapsed: now - lateStartedAt) else { return .done }
        if wait > 0 {
            pendingSleep = true
            pendingLate = true
            return .sleep(wait)
        }
        measuringLate = true
        return .measure(late: true)
    }

    /// The shell measured at `now`; `changed` says the level moved to another.
    public mutating func measured(changed: Bool) {
        if measuringLate {
            late.consumed()
            measuringLate = false
        } else if !delays.isEmpty {
            delays.removeFirst()
        }
        if changed {
            changes += 1
            if changes < maxChanges { delays.append(settle) }
        }
    }
}

/// The state that outlives one loop run: the one-shot post-load checks. A `restart`
/// (a URL change, a pane resize, a release remeasure) keeps them; only navigation,
/// closing and a manual zoom cancel them (F-M1/F-N2).
public struct BrowserFitCoordinator: Equatable, Sendable {
    public private(set) var late = BrowserLateChecks([])
    public private(set) var lateStartedAt: Double = 0

    public init() {}

    /// `didFinish`: this document owes the post-load checks from now.
    public mutating func loaded(now: Double) {
        lateStartedAt = now
        late = BrowserLateChecks()
    }

    /// Navigation or closing the tab.
    public mutating func cancelled() { late.cancel() }

    /// A new measurement request. A manual zoom cancels the owed checks; an adaptive
    /// one starts a loop that still owes them.
    public mutating func restart(delays: [Double], mode: BrowserTabZoom.Mode) -> BrowserFitLoop? {
        guard mode == .adaptive else {
            late.cancel()
            return nil
        }
        return BrowserFitLoop(delays: delays, late: late, lateStartedAt: lateStartedAt)
    }

    /// Persist what the loop consumed.
    public mutating func adopt(_ loop: BrowserFitLoop) { late = loop.late }

    public var owesLateChecks: Bool { !late.isEmpty }
}


/// When the page's per-tab zoom map must be re-sent to the Web side (finding 1):
/// a workspace change, or the first `browserFrame` after Argo's page (re)loaded.
/// The page starts with an empty map, and the zoom events sent from `push()` at
/// `didFinish` arrive before the page knows its workspace, so they are dropped.
public enum BrowserZoomRepush {
    public static func needed(workspaceMoved: Bool, firstFrameAfterLoad: Bool) -> Bool {
        workspaceMoved || firstFrameAfterLoad
    }
}


/// Zoom levels the user chose, per host name like Chrome. Kept for each Loom
/// host in the Mac's preferences; bounded so it cannot grow forever.
public struct BrowserZoomPrefs: Equatable, Sendable, Codable {
    public struct Entry: Equatable, Sendable, Codable {
        public var host: String
        public var level: Double
    }

    public private(set) var entries: [Entry]
    public static let maxHosts = 256

    public init(entries: [Entry] = []) {
        var seen = Set<String>()
        // Oldest first on disk; a damaged or hand-edited file keeps what is valid.
        self.entries = entries.filter { Self.valid($0) && seen.insert($0.host).inserted }
        if self.entries.count > Self.maxHosts { self.entries.removeFirst(self.entries.count - Self.maxHosts) }
    }

    private static func valid(_ e: Entry) -> Bool { !e.host.isEmpty && e.host.count <= 253 && BrowserZoomLevels.valid(e.level) }

    private enum CodingKeys: String, CodingKey { case entries }

    /// Decoding goes through the validating initializer too.
    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        self.init(entries: try c.decode([Entry].self, forKey: .entries))
    }

    /// The host a zoom belongs to: the lowercased host of an http(s) URL.
    public static func host(of url: URL?) -> String? {
        guard let url, let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let host = url.host?.lowercased(), !host.isEmpty else { return nil }
        return host
    }

    public func level(for host: String?) -> Double? {
        guard let host else { return nil }
        return entries.first { $0.host == host }?.level
    }

    public mutating func set(_ level: Double, for host: String) {
        let entry = Entry(host: host, level: level)
        guard Self.valid(entry) else { return }
        entries.removeAll { $0.host == host }
        entries.append(entry)
        if entries.count > Self.maxHosts { entries.removeFirst(entries.count - Self.maxHosts) }
    }

    public mutating func clear(host: String) { entries.removeAll { $0.host == host } }

    /// The entries of hosts that a user-confirmed purge named, removed (finding 10).
    /// The same domain match as the old tab archive: the host itself or a subdomain.
    public func removing(domains: [String]) -> (prefs: BrowserZoomPrefs, removed: Int) {
        let kept = entries.filter { !DomainCleanupRequest.matches($0.host, domains: domains) }
        return (BrowserZoomPrefs(entries: kept), entries.count - kept.count)
    }
}

/// One tab's zoom: adaptive until the user picks a level, then that level for
/// the host. Pure state; the shell applies what these return.
public struct BrowserTabZoom: Equatable, Sendable {
    public enum Mode: Equatable, Sendable { case adaptive, manual }
    /// What the user can ask for (menu entries and ⌘= ⌘- ⌘0).
    public enum Action: Equatable, Sendable { case zoomIn, zoomOut, adaptive, actualSize }

    public private(set) var mode: Mode = .adaptive
    /// The level the tab's view is at.
    public private(set) var level: Double = 1
    public private(set) var fit = BrowserFitState()
    private var holds = 0
    private var skipped = false
    /// The host of the current document, so a navigation across sites can tell that a
    /// command pressed on the old page must not be written to the new site's levels.
    private var currentHost: String?
    /// User commands that arrived while an Agent held the tab, in the order pressed
    /// (F-M5). They survive a navigation to the same host; one that changes the host is
    /// discarded rather than written to the new site (F-N3).
    private var deferred: [Action] = []
    /// Another tab changed the site's level while this one was held (F-N4).
    private var missedHostChange = false
    /// What a released hold leaves the shell to do.
    public struct Release: Equatable, Sendable {
        /// A measurement was skipped while held: measure again.
        public var remeasure: Bool
        /// The user's commands that waited for the hold, oldest first.
        public var deferred: [Action]
        /// A sibling changed the site's level meanwhile: follow it (`hostChanged`)
        /// before the deferred commands, which then step from the site's level.
        public var catchUp: Bool = false
    }

    public init() {}

    /// A main-frame document committed. Returns the level to apply: the host's
    /// remembered one, else 100% to be measured (adaptive never starts zoomed).
    /// A command pressed during a hold is kept for a navigation within the same host
    /// (F-M5); a cross-host navigation drops it: the user pressed it for the old site
    /// and it must not be written into the new site's levels (F-N3).
    public mutating func navigated(host: String?, prefs: BrowserZoomPrefs) -> Double {
        fit = BrowserFitState()
        skipped = false
        missedHostChange = false // the new document reads the site's current level
        if let old = currentHost, old != host { deferred.removeAll() }
        currentHost = host
        return adopt(prefs.level(for: host))
    }

    /// Another tab of the same host changed the host's zoom, or this tab moved
    /// to a host with one. Returns the level to apply, nil when nothing changes.
    /// A tab an Agent holds ignores the change (finding 9): its coordinates are
    /// being read at the zoom the command started with. The release asks for a
    /// catch-up instead (F-N4).
    public mutating func hostChanged(host: String?, prefs: BrowserZoomPrefs) -> Double? {
        guard holds == 0 else { missedHostChange = true; return nil }
        let wasLevel = level, wasMode = mode
        fit = BrowserFitState()
        currentHost = host
        let next = adopt(prefs.level(for: host))
        return next == wasLevel && mode == wasMode ? nil : next
    }

    private mutating func adopt(_ remembered: Double?) -> Double {
        if let remembered {
            mode = .manual
            level = remembered
        } else {
            mode = .adaptive
            level = 1
        }
        return level
    }

    /// The user's command. Writes the host's entry (⌘0 and "adaptive" remove
    /// it) and returns the level to apply. From adaptive, the step starts at
    /// the level shown. Without a host (a blank page) nothing is remembered.
    /// While an Agent holds the tab the command is remembered and applied when
    /// the hold is released: nil means it was deferred (finding 9).
    public mutating func user(_ action: Action, host: String?, prefs: inout BrowserZoomPrefs) -> Double? {
        guard holds == 0 else {
            deferred.append(action)
            return nil
        }
        let next: Double?
        switch action {
        case .zoomIn: next = BrowserZoomLevels.stepped(from: level, up: true)
        case .zoomOut: next = BrowserZoomLevels.stepped(from: level, up: false)
        case .actualSize: next = 1
        case .adaptive: next = nil
        }
        fit = BrowserFitState()
        skipped = false
        if let next {
            mode = .manual
            level = next
            if let host { prefs.set(next, for: host) }
        } else {
            mode = .adaptive
            level = 1
            if let host { prefs.clear(host: host) }
        }
        return level
    }

    /// The page was measured. Returns the level to apply, nil to stay. Manual
    /// zoom, a held tab, a pinched view and a page measured while the Agent is
    /// working on it are left alone (a held tab is fitted when it is released).
    /// `magnification` is the trackpad's pinch/smart zoom: adaptive is paused
    /// while it is not 1, because the page is the user's to look at then.
    public mutating func measured(_ measure: BrowserFitMeasure, magnification: Double = 1) -> Double? {
        guard mode == .adaptive else { return nil }
        guard abs(magnification - 1) < 0.001 else { return nil }
        guard holds == 0 else { skipped = true; return nil }
        guard let target = BrowserFit.decide(level: level, measure: measure, state: &fit) else { return nil }
        level = target
        return target
    }

    /// The document's load finished. Returns true when a trial proposed before
    /// the load ended is still waiting to be measured, so the shell can let the
    /// page settle first (finding 6). A viewport-bound document gets one more try;
    /// the next measurement either fits the real document or bounds it again.
    @discardableResult
    public mutating func finishedLoading() -> Bool {
        let trialInFlight = fit.trial != nil
        fit.finishedLoading()
        return trialInFlight
    }

    /// An Agent command is working on this tab: its coordinates, screenshot
    /// slices and element positions must not change under it.
    public mutating func hold() { holds += 1 }

    /// The command finished. Says whether a measurement was skipped meanwhile,
    /// which user commands waited for the hold, in order (F-M5), and whether the
    /// site's level changed under it (F-N4).
    public mutating func release() -> Release {
        holds = max(0, holds - 1)
        guard holds == 0 else { return Release(remeasure: false, deferred: []) }
        let out = Release(remeasure: skipped, deferred: deferred, catchUp: missedHostChange)
        skipped = false
        missedHostChange = false
        deferred.removeAll()
        return out
    }

    public var isHeld: Bool { holds > 0 }

    /// How wide the current page needs to be, in CSS px, once it overflowed.
    public var fitMinWidth: Double? { fit.minWidth }
}

/// The stored levels of one Loom host (the Mac's preferences, like the
/// third-party cookie switch). A damaged value is no levels, not an error.
public struct BrowserZoomSettings {
    public static let didChangeNotification = Notification.Name("Argo.BrowserZoomSettings.didChange")

    private let host: UUID
    private let defaults: UserDefaults
    private let key: String

    /// The preferences key of one Loom host. Also what deleting that host clears
    /// (finding 10).
    public static func defaultsKey(host: UUID) -> String {
        "loom.browser.zoom." + host.uuidString.lowercased()
    }

    public init(host: UUID, defaults: UserDefaults = .standard) {
        self.host = host
        self.defaults = defaults
        key = Self.defaultsKey(host: host)
    }

    public var prefs: BrowserZoomPrefs {
        get {
            CorruptPreference.decode(BrowserZoomPrefs.self, raw: defaults.data(forKey: key),
                                     key: key, defaults: defaults) ?? BrowserZoomPrefs()
        }
        nonmutating set { write(newValue, notify: true, sender: nil) }
    }

    func write(_ value: BrowserZoomPrefs, notify: Bool, sender: ObjectIdentifier?) {
        defaults.set(try? JSONEncoder().encode(value), forKey: key)
        if notify { Self.notifyChange(host: host, sender: sender) }
    }

    /// Deletes this host's site levels, e.g. when the dev machine is deleted.
    public static func remove(host: UUID, defaults: UserDefaults = .standard) {
        defaults.removeObject(forKey: defaultsKey(host: host))
        // K-5: a damaged value's backup belongs to the same host.
        defaults.removeObject(forKey: defaultsKey(host: host) + ".corrupt")
        notifyChange(host: host, sender: nil)
    }

    static func notifyChange(host: UUID, sender: ObjectIdentifier?) {
        var info: [AnyHashable: Any] = ["host": host]
        if let sender { info["sender"] = sender }
        NotificationCenter.default.post(name: didChangeNotification, object: nil, userInfo: info)
    }
}

/// In-memory cache over `BrowserZoomSettings` so every page `didCommit` reads
/// zoom levels without re-decoding UserDefaults JSON. Invalidates automatically
/// when `BrowserZoomSettings` is mutated externally (e.g. DomainCleanup or host deletion).
public final class BrowserZoomCache: @unchecked Sendable {
    private let host: UUID
    private let settings: BrowserZoomSettings
    private let lock = NSLock()
    private var cached: BrowserZoomPrefs?
    private var observer: NSObjectProtocol?
    private(set) var decodeCount = 0

    public init(host: UUID, defaults: UserDefaults = .standard) {
        self.host = host
        self.settings = BrowserZoomSettings(host: host, defaults: defaults)
        let selfID = ObjectIdentifier(self)
        self.observer = NotificationCenter.default.addObserver(
            forName: BrowserZoomSettings.didChangeNotification,
            object: nil,
            queue: nil
        ) { [weak self] note in
            guard let self,
                  (note.userInfo?["host"] as? UUID) == host,
                  (note.userInfo?["sender"] as? ObjectIdentifier) != selfID else { return }
            self.invalidate()
        }
    }

    deinit {
        if let observer { NotificationCenter.default.removeObserver(observer) }
    }

    public var prefs: BrowserZoomPrefs {
        get {
            lock.lock(); defer { lock.unlock() }
            if let cached { return cached }
            decodeCount += 1
            let loaded = settings.prefs
            cached = loaded
            return loaded
        }
        set {
            let selfID = ObjectIdentifier(self)
            lock.lock()
            cached = newValue
            settings.write(newValue, notify: false, sender: selfID)
            lock.unlock()
            BrowserZoomSettings.notifyChange(host: host, sender: selfID)
        }
    }

    public func invalidate() {
        lock.lock()
        cached = nil
        lock.unlock()
    }
}

extension BrowserTabZoom.Action {
    /// The page's `zoom` command: "in" (⌘=), "out" (⌘-), "adaptive" (⌘0 and the
    /// menu's Adaptive) or "actual" (the menu's 100%).
    public init?(command: Any?) {
        switch command as? String {
        case "in": self = .zoomIn
        case "out": self = .zoomOut
        case "adaptive": self = .adaptive
        case "actual": self = .actualSize
        default: return nil
        }
    }
}

extension BrowserFrames {
    /// A tab's zoom for the toolbar's pill (`window.loom.browser`).
    public static func zoom(tab: String, ws: String, level: Double, mode: BrowserTabZoom.Mode) -> [String: Any] {
        ["type": "zoom", "tab": tab, "ws": ws, "level": level, "mode": mode == .manual ? "manual" : "adaptive"]
    }
}
