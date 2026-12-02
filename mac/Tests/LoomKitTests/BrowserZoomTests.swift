import Foundation
import XCTest
@testable import LoomKit

final class BrowserZoomTests: XCTestCase {
    // MARK: The decision

    private func decide(_ level: Double = 1, content: Double, viewport: Double, minWidth: Double? = nil) -> (level: Double?, state: BrowserFitState) {
        var state = BrowserFitState(minWidth: minWidth)
        let next = BrowserFit.decide(level: level, measure: BrowserFitMeasure(contentWidth: content, viewportWidth: viewport), state: &state)
        return (next, state)
    }

    // U148: the pane beside an Agent terminal is 815 px, the console needs about 1250.
    func testTheScreenshotCaseGoesToTheFloorAndScrolls() {
        var zoom = freshZoom()
        let visited = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(visited, [1, 0.9, 0.67], "one probe, then straight to the floor: two reflows, not four")
        XCTAssertEqual(zoom.level, 0.67, "1250 does not fit at 67% (1216 px of room), so the floor")
        // At the floor the page still overflows by 34 px: it scrolls, it does not shrink further.
        let viewport = 815 / 0.67
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 1250, viewportWidth: viewport)))
    }

    func testTheFirstProbeIsOneLevelThenTheJumpGoesStraightToTheTarget() {
        // The probe only proves that zooming works; the second step covers the rest.
        let cases: [(pane: Double, content: Double, visited: [Double])] = [
            (815, 1250, [1, 0.9, 0.67]),
            (1000, 1200, [1, 0.9, 0.8]),
            (1000, 1300, [1, 0.9, 0.75]),
        ]
        for c in cases {
            var zoom = freshZoom()
            XCTAssertEqual(settle(&zoom, pane: c.pane, page: { _ in c.content }), c.visited, "content \(c.content)")
            XCTAssertEqual(zoom.level, c.visited.last)
        }
        // A viewport-following overflow still fails its one-level probe and goes back.
        var drawer = freshZoom()
        XCTAssertEqual(settle(&drawer, pane: 1000, page: { $0 + 300 }), [1, 0.9, 1])
        XCTAssertEqual(drawer.level, 1)
    }

    func testAPageThatFitsStaysAtOneHundred() {
        XCTAssertNil(decide(content: 800, viewport: 815).level)
        XCTAssertNil(decide(content: 815, viewport: 815).level, "exactly fitting is not an overflow")
        XCTAssertNil(decide(content: 816, viewport: 815).level, "scrollWidth is an integer: one pixel is not an overflow")
        XCTAssertNil(decide(content: 815, viewport: 815).state.minWidth, "a page that fits has no minimum to remember")
    }

    func testTheFinalLevelIsTheLargestOneThePageFitsAt() {
        // A pane of 1000 pt: one probe proves a zoom-out works, then the fit jumps to the
        // level that should hold the fixed width; the result is still that largest level.
        let cases: [(content: Double, level: Double)] = [
            (1000, 1), (1100, 0.9), (1200, 0.8), (1300, 0.75), (1400, 0.67), (1600, 0.67),
        ]
        for c in cases {
            var zoom = freshZoom()
            _ = settle(&zoom, pane: 1000, page: { _ in c.content })
            XCTAssertEqual(zoom.level, c.level, "content \(c.content)")
        }
    }

    func testTheFloorHoldsForAnyWidth() {
        XCTAssertEqual(BrowserZoomLevels.floor, 0.67)
        XCTAssertEqual(BrowserZoomLevels.adaptive.min(), 0.67)
        for content in [1217.0, 1250, 1600, 3000, 20_000] {
            var zoom = freshZoom()
            let visited = settle(&zoom, pane: 815, page: { _ in content })
            XCTAssertEqual(zoom.level, BrowserZoomLevels.floor, "content \(content): \(visited)")
        }
        // A narrower pane never goes below it either.
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 815, page: { _ in 3000 })
        _ = settle(&zoom, pane: 500, page: { _ in 3000 })
        XCTAssertEqual(zoom.level, BrowserZoomLevels.floor)
    }

    func testNeverZoomsInPastOneHundred() {
        // Plenty of room at 100%: nothing to do, whatever was learned before.
        XCTAssertNil(decide(content: 500, viewport: 2000, minWidth: 300).level)
        XCTAssertNil(decide(content: 500, viewport: 2000).level)
        // From 90%, with a lot of room: back to 100% and stop there.
        let up = decide(0.9, content: 1000, viewport: 2000 / 0.9, minWidth: 1000)
        XCTAssertEqual(up.level, 1)
        XCTAssertNil(decide(1, content: 1000, viewport: 2000, minWidth: 1000).level)
    }

    func testOverflowMeasuredAtAZoomUsesThePointsThePaneGives() {
        // Measured at 80% the viewport is 1018.75 CSS px (815 pt / 0.8); the next check is
        // 75% (1086 px), which takes 1050.
        XCTAssertEqual(decide(0.8, content: 1050, viewport: 815 / 0.8).level, 0.75)
        // A page that needs 1130 ends at the floor after the stepwise walk.
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 815, page: { _ in 1130 })
        XCTAssertEqual(zoom.level, 0.67, "815 / 0.75 = 1086 does not take 1130")
        XCTAssertNil(decide(0.8, content: 1000, viewport: 815 / 0.8).level, "it fits, and nothing says a larger level would")
    }

    // MARK: Hysteresis

    func testALargerLevelNeedsRoomToSpare() {
        // The page needs 1250. At 75% a pane of 1000 pt shows 1333: 80% would show 1250, exactly
        // enough, which is inside the dead band, so no step up.
        XCTAssertNil(decide(0.75, content: 1250, viewport: 1000 / 0.75, minWidth: 1250).level)
        // 1% of room to spare is still inside it.
        XCTAssertNil(decide(0.75, content: 1250, viewport: 1008 / 0.75, minWidth: 1250).level)
        // 3% and more: step up.
        XCTAssertEqual(decide(0.75, content: 1250, viewport: 1040 / 0.75, minWidth: 1250).level, 0.8)
    }

    func testWideningStepsUpOneLevelAtATimeOnlyWhenItFits() {
        // The pane grows from 815 to 1300 pt; the page needs 1250.
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 0.67)
        // 1000 pt: 75% would show 1333, which fits 1250 + 3%.
        _ = settle(&zoom, pane: 1000, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 0.75, "80% shows exactly 1250 at 1000 pt: no room to spare")
        // 1300 pt: 90% shows 1444, 100% shows 1300 (above 1250 * 1.03 = 1287).
        _ = settle(&zoom, pane: 1300, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 1)
    }

    func testNarrowingGoesDownWithoutAMargin() {
        // At 100% in a pane of 1260 pt with a page of 1250 (fits), then 1240: cut off.
        XCTAssertNil(decide(content: 1250, viewport: 1260).level)
        XCTAssertNil(decide(content: 1250, viewport: 1249).level, "one pixel is inside the tolerance")
        // 60 px is 4.8%: over the small-overflow gate, so it steps down at once.
        XCTAssertEqual(decide(content: 1300, viewport: 1240).level, 0.9)
        // 10 px is under 2%: a trial cannot fix it and would only flash (finding 4).
        XCTAssertNil(decide(content: 1250, viewport: 1240).level)
    }

    // MARK: Overflow that zoom cannot fix

    // A page can overflow by something that follows the viewport instead of its own fixed width:
    // `width: 100vw` behind a classic scrollbar (about 15 px), a drawer at `right: -300px`, a
    // negative-margin row. Zooming out only makes the viewport bigger in CSS px, so it never
    // shrinks the overflow and must not be applied. The next measurement at the proposed level
    // is the test: a real fixed width loses overflow, a viewport-bound one does not.

    private func freshZoom() -> BrowserTabZoom {
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        return zoom
    }

    func testAFixedMinimumWidthStillZoomsOut() {
        // The existing U148 case: a console page that needs 1200 px in a pane of 1000 pt.
        var zoom = freshZoom()
        let visited = settle(&zoom, pane: 1000, page: { _ in 1200 })
        XCTAssertEqual(visited, [1, 0.9, 0.8], "probe at 90%, then the jump to the level that holds it")
        XCTAssertEqual(zoom.level, 0.8)
    }

    func testAClippedFixedWidthFitsPastASmallResidual() {
        var zoom = freshZoom()
        // 90% leaves 9 CSS px clipped and the middle of a fixed-column table squeezed shut.
        let visited = settle(&zoom, pane: 1000, clipsHorizontally: true, page: { _ in 1120 })
        XCTAssertEqual(visited, [1, 0.9, 0.8])
        XCTAssertEqual(zoom.level, 0.8)
        XCTAssertNil(zoom.fit.residual, "clipped fixed content is not a viewport-following residual")
    }

    func testSmallClippedWidthsAreProbedWhileScrollableWidthsStayAtActualSize() {
        for width in [1001.0, 1002, 1010, 1020] {
            var clipped = freshZoom(), scrollable = freshZoom()
            let expected = width <= 1001 ? [1.0] : [1, 0.9]
            XCTAssertEqual(settle(&clipped, pane: 1000, clipsHorizontally: true, page: { _ in width }), expected)
            XCTAssertEqual(settle(&scrollable, pane: 1000, page: { _ in width }), [1], "scrollable small overflow keeps the existing policy")
        }
    }

    func testClippedViewportFollowingOverflowRevertsItsProbe() {
        var zoom = freshZoom()
        XCTAssertEqual(settle(&zoom, pane: 1000, clipsHorizontally: true, page: { $0 + 15 }), [1, 0.9, 1])
        XCTAssertEqual(zoom.level, 1, "zoom cannot fix viewport-following clipping")
    }

    func testClippedFitKeepsTheReadableFloor() {
        var zoom = freshZoom()
        XCTAssertEqual(settle(&zoom, pane: 1000, clipsHorizontally: true, page: { _ in 2000 }), [1, 0.9, 0.67])
        XCTAssertEqual(zoom.level, BrowserZoomLevels.floor)
    }

    func testClippedMeasurementsKeepManualPinchAndAgentHolds() {
        let measure = BrowserFitMeasure(contentWidth: 1120, viewportWidth: 1000, clipsHorizontally: true)
        var manual = freshZoom(), prefs = BrowserZoomPrefs()
        XCTAssertEqual(manual.user(.actualSize, host: nil, prefs: &prefs), 1)
        XCTAssertNil(manual.measured(measure))
        XCTAssertEqual(manual.mode, .manual)
        XCTAssertEqual(manual.level, 1)

        var pinched = freshZoom()
        XCTAssertNil(pinched.measured(measure, magnification: 1.5))
        XCTAssertEqual(pinched.level, 1)
        XCTAssertEqual(pinched.measured(measure), 0.9)

        var held = freshZoom()
        held.hold()
        XCTAssertNil(held.measured(measure))
        XCTAssertEqual(held.level, 1)
        XCTAssertTrue(held.release().remeasure)
        XCTAssertEqual(held.measured(measure), 0.9)
    }

    func testClippedWidthsFitAcrossPaneResizeAndNavigation() {
        var zoom = freshZoom()
        XCTAssertEqual(settle(&zoom, pane: 1000, clipsHorizontally: true, page: { _ in 1120 }), [1, 0.9, 0.8])
        XCTAssertEqual(settle(&zoom, pane: 1200, clipsHorizontally: true, page: { _ in 1120 }), [0.8, 0.9, 1])
        XCTAssertEqual(settle(&zoom, pane: 800, clipsHorizontally: true, page: { _ in 1120 }), [1, 0.9, 0.67])
        XCTAssertEqual(zoom.navigated(host: "other.example", prefs: BrowserZoomPrefs()), 1)
        XCTAssertEqual(settle(&zoom, pane: 800, clipsHorizontally: true, page: { _ in 790 }), [1])
    }

    func testClippedBrowserPanesKeepIndependentFitState() {
        var left = freshZoom(), right = freshZoom()
        XCTAssertEqual(settle(&left, pane: 1000, clipsHorizontally: true, page: { _ in 1120 }), [1, 0.9, 0.8])
        XCTAssertEqual(settle(&right, pane: 700, clipsHorizontally: true, page: { _ in 1120 }), [1, 0.9, 0.67])
        XCTAssertEqual(settle(&left, pane: 1200, clipsHorizontally: true, page: { _ in 1120 }), [0.8, 0.9, 1])
        XCTAssertEqual(right.level, 0.67)
        XCTAssertEqual(right.fit.minWidth, 1120)
    }

    func testAScrollbarWideViewportRowStaysAtOneHundred() {
        // contentWidth == viewport + 15 at every zoom: a 100vw row with a classic scrollbar.
        // 15 px is under the 2% gate, so no visible trial at all (finding 4).
        for pane in [815.0, 1000, 1400] {
            var zoom = freshZoom()
            let visited = settle(&zoom, pane: pane, page: { $0 + 15 })
            XCTAssertEqual(visited, [1], "\(pane) pt: a 1–2% overflow is not worth a trial")
            XCTAssertEqual(zoom.level, 1)
        }
        // Even repeated measurements at the same width do not try.
        var zoom = freshZoom()
        for _ in 0..<6 {
            let viewport = 1000.0
            XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: viewport + 15, viewportWidth: viewport)))
        }
        XCTAssertEqual(zoom.level, 1)
    }

    func testAnOffscreenDrawerStaysAtOneHundred() {
        // A drawer at right: -300px widens scrollWidth by 300 CSS px at any zoom. One step
        // down is tried (10%, not the 67% the old code jumped to); it does not help.
        for pane in stride(from: 700.0, through: 1000, by: 50) {
            var zoom = freshZoom()
            let visited = settle(&zoom, pane: pane, page: { $0 + 300 })
            XCTAssertEqual(visited, [1, 0.9, 1], "\(pane) pt: one level, then back")
            XCTAssertEqual(zoom.level, 1)
        }
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 1000, page: { $0 + 300 })
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 1000 + 300, viewportWidth: 1000)))
        XCTAssertEqual(zoom.level, 1)
    }

    func testAPaneWidthChangeRetriesAViewportBoundFit() {
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 1000, page: { $0 + 300 })
        XCTAssertEqual(zoom.level, 1)
        // Same pane width again: still bound.
        let same = 1000 / zoom.level
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: same + 300, viewportWidth: same)))
        // The pane is resized: the fit tries again at the new width, and rejects it again.
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1200 + 300, viewportWidth: 1200)), 0.9)
        let at90 = 1200 / 0.9
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: at90 + 300, viewportWidth: at90)), 1)
        XCTAssertEqual(zoom.level, 1)
    }

    func testANewDocumentRetriesAViewportBoundFit() {
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 1000, page: { $0 + 300 })
        XCTAssertEqual(zoom.level, 1)
        // Each navigation resets what the fit learned about the previous document.
        XCTAssertEqual(zoom.navigated(host: nil, prefs: BrowserZoomPrefs()), 1)
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1000 + 300, viewportWidth: 1000)), 0.9)
    }

    func testALoadingArtifactGetsOneMoreTryWhenTheLoadFinishes() {
        // The skeleton at didCommit is viewport-bound, so the early fit reverts and bounds it.
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 1000, page: { $0 + 300 })
        XCTAssertEqual(zoom.level, 1)
        XCTAssertFalse(zoom.finishedLoading(), "no trial was in flight; the bound document is retried")
        // didFinish: the real document needs 1200 px and is fitted now.
        _ = settle(&zoom, pane: 1000, page: { _ in 1200 })
        XCTAssertEqual(zoom.level, 0.8)
    }

    func testAViewportBoundDocumentIsBoundedAgainAfterTheLoadFinishes() {
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 1000, page: { $0 + 300 })
        XCTAssertEqual(zoom.level, 1)
        zoom.finishedLoading()
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1300, viewportWidth: 1000)), 0.9, "one more try")
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1000 / 0.9 + 300, viewportWidth: 1000 / 0.9)), 1)
        // The second failure is final: no more attempts at this width.
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 1300, viewportWidth: 1000)))
        XCTAssertEqual(zoom.level, 1)
    }

    // F-M1: the three SPA timings the review simulated. This mirrors the shell's fit loop:
    // didFinish's first layouts at 0 / 0.4 s, the one-shot checks at +1.5 s and +4 s from
    // didFinish, a settle measurement after every level change (max 6), and a route change
    // that restarts the loop at 0.5 s without dropping the owed checks. Driven by the same
    // BrowserFitCoordinator / BrowserFitLoop the shell executes (F-N2).
    private func lateRenderLevel(pane: Double, content: Double, renderAt: Double, routeAt: Double? = nil) -> Double {
        var zoom = freshZoom()
        var coordinator = BrowserFitCoordinator()
        coordinator.loaded(now: 0)
        var loop = coordinator.restart(delays: BrowserFitSchedule.afterFinish(trialInFlight: false), mode: .adaptive)!
        var t = 0.0
        var routeDone = false
        func measure() {
            let viewport = pane / zoom.level
            let width = t >= renderAt ? content : 600 // the skeleton fits the pane
            let changed = zoom.measured(BrowserFitMeasure(contentWidth: max(viewport, width), viewportWidth: viewport)) != nil
            loop.measured(changed: changed)
            coordinator.adopt(loop)
        }
        while true {
            switch loop.next(now: t) {
            case .done:
                return zoom.level
            case .sleep(let seconds):
                if let r = routeAt, !routeDone, t + seconds > r {
                    t = r
                    coordinator.adopt(loop)
                    loop = coordinator.restart(delays: [0.4], mode: .adaptive)!
                    routeDone = true
                } else {
                    t += seconds
                }
            case .measure:
                if let r = routeAt, !routeDone, t >= r {
                    coordinator.adopt(loop)
                    loop = coordinator.restart(delays: [0.4], mode: .adaptive)!
                    routeDone = true
                    continue
                }
                measure()
            }
        }
    }

    func testAWideLayoutThatAppearsLateStillGetsTheIdealLevel() {
        // 1000 pt pane, the real page needs 1300 px (ideal 75%), the skeleton 600.
        for renderAt in [0.8, 1.2, 2.0, 3.0] {
            XCTAssertEqual(lateRenderLevel(pane: 1000, content: 1300, renderAt: renderAt), 0.75,
                           "wide layout at \(renderAt) s")
        }
        // The same, plus a pushState 0.5 s after load (which restarts the fit loop).
        for renderAt in [0.8, 2.5] {
            XCTAssertEqual(lateRenderLevel(pane: 1000, content: 1300, renderAt: renderAt, routeAt: 0.5), 0.75,
                           "wide layout at \(renderAt) s with a route change at 0.5 s")
        }
    }

    func testARealOverflowIsAcceptedEvenWithSomeLeftover() {
        // The page needs a fixed 1215 px: the zoom-out removes 215 px, so it is kept.
        var zoom = freshZoom()
        let visited = settle(&zoom, pane: 1000, page: { _ in 1215 })
        XCTAssertEqual(visited, [1, 0.9, 0.8], "80% shows 1250 px, which holds the 1215 px page")
        XCTAssertEqual(zoom.level, 0.8)
    }

    func testAResidualOverflowDoesNotTrapThePageAtTheFloor() {
        // Finding 3: a fixed 1000 px plus a 15 px viewport-following row. Once the zoom-out
        // reaches a width that shows the fixed part, a wider pane must walk back up to 100%.
        let page: (Double) -> Double = { max(1000, $0 + 15) }
        var zoom = freshZoom()
        _ = settle(&zoom, pane: 700, page: page)
        XCTAssertEqual(zoom.level, 0.67, "700 pt needs the zoom-out for the 1000 px content")
        var levels: [Double] = []
        for pane in stride(from: 700.0, through: 1600, by: 5) {
            _ = settle(&zoom, pane: pane, page: page)
            levels.append(zoom.level)
        }
        XCTAssertEqual(levels, levels.sorted(), "widening never zooms out: \(levels)")
        XCTAssertEqual(zoom.level, 1, "the 15 px leftover does not stop the fixed part from showing at 100%")
    }

    func testAFinishWithATrialInFlightDelaysTheFirstMeasurement() {
        // Finding 6: a trial proposed just before didFinish must be verified after the layout.
        var zoom = freshZoom()
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1250, viewportWidth: 815)), 0.9)
        XCTAssertTrue(zoom.finishedLoading(), "a trial was in flight")
        XCTAssertEqual(BrowserFitSchedule.afterFinish(trialInFlight: true), [0.4],
                       "the immediate check would verify the trial against the pre-finish layout")
        XCTAssertEqual(BrowserFitSchedule.afterFinish(trialInFlight: false), [0, 0.4])
        XCTAssertEqual(BrowserFitSchedule.lateChecks, [1.5, 4.0], "one-shot SPA checks after the load")
    }

    // A page that relayouts when the zoom changes must settle, not flip. `page` is the width the
    // page reports for a CSS viewport.
    private func settle(_ zoom: inout BrowserTabZoom, pane: Double, clipsHorizontally: Bool = false, page: (Double) -> Double) -> [Double] {
        var visited = [zoom.level]
        for _ in 0..<12 {
            let viewport = pane / zoom.level
            let measure = BrowserFitMeasure(contentWidth: max(viewport, page(viewport)), viewportWidth: viewport,
                                            clipsHorizontally: clipsHorizontally)
            guard let next = zoom.measured(measure) else { return visited }
            visited.append(next)
        }
        XCTFail("did not settle at pane \(pane): \(visited)")
        return visited
    }

    func testAPageThatGrowsWhenZoomedInDoesNotFlip() {
        // 1250 px wide, but 12 px wider (a scrollbar gutter, rounding) once the viewport is 1260 or more.
        let page: (Double) -> Double = { viewport in viewport >= 1260 ? 1262 : 1250 }
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        let toFloor = settle(&zoom, pane: 815, page: page)
        XCTAssertEqual(toFloor.last, 0.67)
        // 1008 pt: 80% would show 1260, enough only by the margin hysteresis exists to keep.
        let visited = settle(&zoom, pane: 1008, page: page)
        XCTAssertEqual(zoom.level, 0.75, "visited \(visited)")
        XCTAssertFalse(visited.contains(0.8), "stepping up to 80% and back is the flip: \(visited)")
    }

    func testNoPageWidthEverLeavesTheLevelFlipping() {
        let pages: [(name: String, page: (Double) -> Double)] = [
            ("fixed 1250", { _ in 1250 }),
            ("fixed 1010", { _ in 1010 }),
            ("fixed 1300", { _ in 1300 }),
            ("responsive: mobile layout below 1000, desktop 1250 above", { $0 < 1000 ? 400 : 1250 }),
            ("responsive: desktop layout needs 1100 at 1000+, 1180 at 1200+", { $0 < 1000 ? 600 : ($0 < 1200 ? 1100 : 1180) }),
            ("scrollbar gutter", { 1200 + ($0 >= 1215 ? 15 : 0) }),
        ]
        for (name, page) in pages {
            for pane in stride(from: 400.0, through: 1800, by: 11) {
                var zoom = BrowserTabZoom()
                _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
                let visited = settle(&zoom, pane: pane, page: page)
                XCTAssertEqual(Set(visited).count, visited.count, "\(name) at \(pane): flipped through \(visited)")
                // Measuring a settled page again changes nothing.
                let viewport = pane / zoom.level
                XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: max(viewport, page(viewport)), viewportWidth: viewport)),
                             "\(name) at \(pane) is not stable at \(zoom.level)")
            }
        }
    }

    func testDraggingThePaneWiderAndNarrowerMovesMonotonically() {
        let page: (Double) -> Double = { _ in 1250 }
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        var levels: [Double] = []
        for pane in stride(from: 500.0, through: 1500, by: 5) {
            _ = settle(&zoom, pane: pane, page: page)
            levels.append(zoom.level)
        }
        XCTAssertEqual(levels, levels.sorted(), "widening only ever zooms in: \(levels)")
        XCTAssertEqual(levels.first, 0.67)
        XCTAssertEqual(levels.last, 1)
        levels = []
        for pane in stride(from: 1500.0, through: 500, by: -5) {
            _ = settle(&zoom, pane: pane, page: page)
            levels.append(zoom.level)
        }
        XCTAssertEqual(levels, levels.sorted(by: >), "narrowing only ever zooms out: \(levels)")
        XCTAssertEqual(levels.last, 0.67)
    }

    // MARK: Per host and by hand

    private let console = "console.example.com"

    func testANewDocumentStartsAtOneHundredUnlessTheHostHasALevel() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        XCTAssertEqual(zoom.navigated(host: console, prefs: prefs), 1)
        XCTAssertEqual(zoom.mode, .adaptive)
        _ = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 0.67)
        // Navigating again forgets what was learned and measures from 100% again.
        XCTAssertEqual(zoom.navigated(host: console, prefs: prefs), 1)
        XCTAssertNil(zoom.fitMinWidth)

        _ = zoom.user(.zoomOut, host: console, prefs: &prefs)
        var other = BrowserTabZoom()
        XCTAssertEqual(other.navigated(host: console, prefs: prefs), 0.9, "another tab of the host opens at its level")
        XCTAssertEqual(other.mode, .manual)
        var elsewhere = BrowserTabZoom()
        XCTAssertEqual(elsewhere.navigated(host: "docs.example.com", prefs: prefs), 1, "another host is unaffected")
        XCTAssertEqual(elsewhere.mode, .adaptive)
    }

    func testAManualLevelIsPerHostAndTurnsAdaptiveOff() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        XCTAssertEqual(zoom.user(.zoomOut, host: console, prefs: &prefs), 0.9)
        XCTAssertEqual(zoom.mode, .manual)
        XCTAssertEqual(prefs.level(for: console), 0.9)
        XCTAssertNil(prefs.level(for: "docs.example.com"))
        // An overflowing page does not move a manual level.
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 2000, viewportWidth: 815)))
        XCTAssertEqual(zoom.level, 0.9)
        // Steps follow Chrome's table.
        XCTAssertEqual(zoom.user(.zoomOut, host: console, prefs: &prefs), 0.8)
        XCTAssertEqual(zoom.user(.zoomIn, host: console, prefs: &prefs), 0.9)
        XCTAssertEqual(zoom.user(.zoomIn, host: console, prefs: &prefs), 1.0)
        XCTAssertEqual(zoom.user(.zoomIn, host: console, prefs: &prefs), 1.1)
        XCTAssertEqual(prefs.level(for: console), 1.1)
    }

    func testAStepStartsAtTheLevelTheAdaptiveFitShows() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        _ = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 0.67)
        XCTAssertEqual(zoom.user(.zoomIn, host: console, prefs: &prefs), 0.75, "one step up from what is on screen")
        zoom = BrowserTabZoom()
        _ = zoom.navigated(host: "b.example.com", prefs: BrowserZoomPrefs())
        _ = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(zoom.user(.zoomOut, host: "b.example.com", prefs: &prefs), 0.5)
    }

    func testResetGoesBackToAdaptiveForTheHost() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        _ = zoom.user(.zoomIn, host: console, prefs: &prefs)
        XCTAssertEqual(prefs.level(for: console), 1.1)
        // ⌘0 and the menu's "Adaptive".
        XCTAssertEqual(zoom.user(.adaptive, host: console, prefs: &prefs), 1)
        XCTAssertEqual(zoom.mode, .adaptive)
        XCTAssertNil(prefs.level(for: console))
        // Adaptive again: the page is fitted.
        _ = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 0.67)
        var next = BrowserTabZoom()
        XCTAssertEqual(next.navigated(host: console, prefs: prefs), 1)
        XCTAssertEqual(next.mode, .adaptive, "a new tab of the host is adaptive again")
    }

    func testHundredPercentFromTheMenuIsManual() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        XCTAssertEqual(zoom.user(.actualSize, host: console, prefs: &prefs), 1)
        XCTAssertEqual(zoom.mode, .manual)
        XCTAssertEqual(prefs.level(for: console), 1)
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 2000, viewportWidth: 815)), "chosen 100% stays")
    }

    func testAPageWithoutAHostRemembersNothing() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: prefs)
        XCTAssertEqual(zoom.user(.zoomOut, host: nil, prefs: &prefs), 0.9)
        XCTAssertEqual(prefs, BrowserZoomPrefs())
        XCTAssertEqual(zoom.user(.adaptive, host: nil, prefs: &prefs), 1)
    }

    func testAnotherTabChangingTheHostsLevelReachesThisTab() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        XCTAssertNil(zoom.hostChanged(host: console, prefs: prefs), "nothing changed")
        prefs.set(0.8, for: console)
        XCTAssertEqual(zoom.hostChanged(host: console, prefs: prefs), 0.8)
        XCTAssertEqual(zoom.mode, .manual)
        XCTAssertNil(zoom.hostChanged(host: console, prefs: prefs))
        prefs.clear(host: console)
        XCTAssertEqual(zoom.hostChanged(host: console, prefs: prefs), 1)
        XCTAssertEqual(zoom.mode, .adaptive)
    }

    // MARK: The Agent

    func testAnAgentCommandHoldsTheZoomStillAndAMissedFitRunsAfter() {
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        zoom.hold()
        XCTAssertTrue(zoom.isHeld)
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 1250, viewportWidth: 815)))
        XCTAssertEqual(zoom.level, 1, "the Agent's coordinates stay at the zoom it observed")
        zoom.hold()
        XCTAssertFalse(zoom.release().remeasure, "still held by the other command")
        let released = zoom.release()
        XCTAssertTrue(released.remeasure, "released with a measurement skipped: measure again")
        XCTAssertEqual(released.deferred, [])
        XCTAssertFalse(zoom.isHeld)
        _ = settle(&zoom, pane: 815, page: { _ in 1250 })
        XCTAssertEqual(zoom.level, 0.67)
        // A hold with nothing skipped asks for nothing.
        zoom.hold()
        XCTAssertFalse(zoom.release().remeasure)
        XCTAssertFalse(zoom.release().remeasure, "an extra release is harmless")
        XCTAssertFalse(zoom.isHeld)
    }

    func testAUserCommandDuringAHoldWaitsForTheRelease() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        zoom.hold()
        // Finding 9: the command is remembered, not applied, while the Agent reads coordinates.
        XCTAssertNil(zoom.user(.zoomOut, host: console, prefs: &prefs))
        XCTAssertEqual(zoom.level, 1)
        XCTAssertNil(prefs.level(for: console))
        let released = zoom.release()
        XCTAssertEqual(released.deferred, [.zoomOut])
        XCTAssertFalse(released.remeasure)
        for action in released.deferred { _ = zoom.user(action, host: console, prefs: &prefs) }
        XCTAssertEqual(zoom.level, 0.9, "the shell applies the queue from release()")
        XCTAssertEqual(prefs.level(for: console), 0.9)
    }

    func testUserCommandsDuringAHoldQueueInOrder() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        zoom.hold()
        // F-M5: three ⌘= presses are three steps, not one.
        for _ in 0..<3 { XCTAssertNil(zoom.user(.zoomIn, host: console, prefs: &prefs)) }
        let released = zoom.release()
        XCTAssertEqual(released.deferred, [.zoomIn, .zoomIn, .zoomIn])
        for action in released.deferred { _ = zoom.user(action, host: console, prefs: &prefs) }
        XCTAssertEqual(zoom.level, 1.5, "1 -> 1.1 -> 1.25 -> 1.5")
        XCTAssertEqual(prefs.level(for: console), 1.5)
    }

    func testAQueuedCommandSurvivesTheNavigationItCaused() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        zoom.hold()
        XCTAssertNil(zoom.user(.zoomOut, host: console, prefs: &prefs))
        // The Agent's goto navigates while the hold is still on: the pressed command is
        // for the page the user was looking at, so it applies to the new document by its
        // host's rules (F-M5).
        _ = zoom.navigated(host: console, prefs: prefs)
        let released = zoom.release()
        XCTAssertEqual(released.deferred, [.zoomOut])
        for action in released.deferred { _ = zoom.user(action, host: console, prefs: &prefs) }
        XCTAssertEqual(prefs.level(for: console), 0.9)
    }

    func testACrossHostNavigationDropsQueuedCommands() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: "a.example.com", prefs: prefs)
        zoom.hold()
        XCTAssertNil(zoom.user(.zoomIn, host: "a.example.com", prefs: &prefs))
        // F-N3: the Agent's click jumped to another site; the key the user pressed while
        // looking at A must not be written into B's levels (nor A's, since it never ran).
        _ = zoom.navigated(host: "b.example.com", prefs: prefs)
        let released = zoom.release()
        XCTAssertEqual(released.deferred, [])
        XCTAssertNil(prefs.level(for: "a.example.com"))
        XCTAssertNil(prefs.level(for: "b.example.com"))
    }

    func testAHeldTabIgnoresAnotherTabsHostChange() {
        var prefs = BrowserZoomPrefs()
        prefs.set(0.8, for: console)
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: BrowserZoomPrefs())
        zoom.hold()
        XCTAssertNil(zoom.hostChanged(host: console, prefs: prefs), "the Agent is holding this tab")
        XCTAssertEqual(zoom.level, 1)
        XCTAssertTrue(zoom.release().catchUp, "the sibling's change waits for the release")
        XCTAssertEqual(zoom.hostChanged(host: console, prefs: prefs), 0.8)
    }

    /// F-N4: only a sibling's change missed during the hold asks for a catch-up, and a
    /// navigation inside the hold already read the site's current level.
    func testOnlyAMissedSiblingChangeAsksForACatchUp() {
        var prefs = BrowserZoomPrefs()
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: console, prefs: prefs)
        zoom.hold()
        XCTAssertFalse(zoom.release().catchUp, "nothing missed")
        zoom.hold()
        zoom.hold()
        prefs.set(0.8, for: console)
        XCTAssertNil(zoom.hostChanged(host: console, prefs: prefs))
        XCTAssertFalse(zoom.release().catchUp, "still held by the other command")
        XCTAssertTrue(zoom.release().catchUp)
        XCTAssertFalse(zoom.release().catchUp, "asked once")
        zoom.hold()
        XCTAssertNil(zoom.hostChanged(host: console, prefs: prefs))
        _ = zoom.navigated(host: console, prefs: prefs)
        XCTAssertFalse(zoom.release().catchUp, "the navigation adopted the site's level")
        XCTAssertEqual(zoom.level, 0.8)
    }

    func testAdaptivePausesWhileThePageIsPinched() {
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        let measure = BrowserFitMeasure(contentWidth: 1250, viewportWidth: 815)
        XCTAssertNil(zoom.measured(measure, magnification: 1.5), "the user is pinching: the page is theirs")
        XCTAssertEqual(zoom.level, 1)
        XCTAssertEqual(zoom.measured(measure, magnification: 1), 0.9, "when the pinch ends the fit resumes")
    }

    // MARK: Which commands hold the fit (finding 5/13, F-M2)

    func testGeometryFreeCommandsDoNotHoldTheZoom() {
        // These never convert a page position into native coordinates (F-M2).
        for op in ["ask-user", "wait", "console", "network", "history",
                   "goto", "back", "forward", "reload", "stop", "close",
                   "dialog", "text", "eval", "type", "find", "locate"] {
            XCTAssertFalse(BrowserZoomHoldPolicy.holds(op), op)
        }
        // These do (click/hover/fill/select read an element box; snapshot --viewport,
        // screenshot, pdf and drag read the viewport; upload may click; press @eN focuses
        // through an element box).
        for op in ["click", "hover", "fill", "select", "snapshot", "screenshot", "pdf", "drag", "upload", "batch", ""] {
            XCTAssertTrue(BrowserZoomHoldPolicy.holds(op), op)
        }
        // The op alone is not enough for press/scroll: only press with a target reads one.
        XCTAssertTrue(BrowserZoomHoldPolicy.holds("press", ref: true))
        XCTAssertFalse(BrowserZoomHoldPolicy.holds("press", ref: false))
        XCTAssertFalse(BrowserZoomHoldPolicy.holds("scroll", ref: true), "scrolling is page-side even with a ref")
        XCTAssertFalse(BrowserZoomHoldPolicy.holds("scroll", ref: false))
    }

    @MainActor
    func testTheHoldLifecycleStaysOnTheMainActor() async {
        // F-N1: with a non-isolated async helper, SE-0338 runs the body on the global
        // executor and the hold/release closures on a background thread; this traps.
        await BrowserZoomHoldPolicy.withZoomHold(op: "click",
                                                 hold: { MainActor.preconditionIsolated(); return 1 },
                                                 release: { _ in MainActor.preconditionIsolated() }) {
            MainActor.preconditionIsolated()
            await Task.yield()
            MainActor.preconditionIsolated()
        }
    }

    func testTheHoldIsReleasedEvenWhenTheCommandThrows() async {
        var log: [String] = []
        await BrowserZoomHoldPolicy.withZoomHold(op: "click",
                                                 hold: { log.append("hold"); return 7 },
                                                 release: { log.append("release:\($0 ?? -1)") }) {
            log.append("body")
        }
        XCTAssertEqual(log, ["hold", "body", "release:7"])
        log.removeAll()
        struct Boom: Error {}
        do {
            try await BrowserZoomHoldPolicy.withZoomHold(op: "screenshot",
                                                         hold: { log.append("hold"); return 1 },
                                                         release: { _ in log.append("release") }) {
                throw Boom()
            }
            XCTFail("the command should have thrown")
        } catch {}
        XCTAssertEqual(log, ["hold", "release"], "a throwing command still releases")
    }

    func testAGeometryFreeCommandNeverTouchesTheHold() async {
        var touched = false
        await BrowserZoomHoldPolicy.withZoomHold(op: "ask-user",
                                                 hold: { touched = true; return 1 },
                                                 release: { _ in touched = true }) {
            await Task.yield()
        }
        XCTAssertFalse(touched, "ask-user waits for a person and reads no page geometry")
    }

    func testZoomRepushIsConsumedExactlyOnce() {
        var state = BrowserZoomRepushState()
        XCTAssertFalse(state.consume(workspaceMoved: false), "nothing to send")
        state.pageLoaded()
        XCTAssertTrue(state.consume(workspaceMoved: false), "the first frame after a load re-sends")
        XCTAssertFalse(state.consume(workspaceMoved: false), "and only that one")
        // A workspace change needs a re-send on its own, whether or not a load is pending.
        XCTAssertTrue(state.consume(workspaceMoved: true))
        XCTAssertFalse(state.consume(workspaceMoved: false))
        state.pageLoaded()
        XCTAssertTrue(state.consume(workspaceMoved: true))
        XCTAssertFalse(state.consume(workspaceMoved: false), "the loaded flag was consumed too")
    }

    func testAFramePlanResendsZoomsAfterAWorkspaceChangeOrALoad() {
        XCTAssertEqual(BrowserFramePlan.actions(panesChanged: false, workspaceMoved: false, repushZooms: false), [])
        XCTAssertEqual(BrowserFramePlan.actions(panesChanged: true, workspaceMoved: false, repushZooms: false), [.layout])
        XCTAssertEqual(BrowserFramePlan.actions(panesChanged: false, workspaceMoved: false, repushZooms: true), [.pushZooms])
        XCTAssertEqual(BrowserFramePlan.actions(panesChanged: true, workspaceMoved: true, repushZooms: true),
                       [.layout, .pushTabs, .pushAssistance, .pushZooms])
    }

    func testTheLateChecksAreAbsoluteFromTheLoad() {
        var checks = BrowserLateChecks()
        XCTAssertEqual(checks.wait(elapsed: 0), 1.5)
        checks.consumed()
        XCTAssertEqual(checks.wait(elapsed: 2), 2.0, "the second check is at +4 s, not +2.5 s after the first")
        XCTAssertEqual(checks.wait(elapsed: 5), 0, "a missed check runs immediately")
        checks.consumed()
        XCTAssertTrue(checks.isEmpty)
        XCTAssertNil(checks.wait(elapsed: 10))
        checks.cancel()
        XCTAssertTrue(checks.isEmpty)
    }

    func testALoopRestartKeepsTheOwedLateChecks() {
        // F-N2: the shell can restart the loop (URL change, pane resize); the coordinator
        // is the state that must not drop the checks. The scenario test drives this too.
        var coordinator = BrowserFitCoordinator()
        coordinator.loaded(now: 0)
        XCTAssertTrue(coordinator.owesLateChecks)
        var first = coordinator.restart(delays: [0, 0.4], mode: .adaptive)!
        // Drive the first layout; the checks are still owed.
        switch first.next(now: 0) { case .measure: first.measured(changed: false); default: XCTFail("expected measure") }
        coordinator.adopt(first)
        XCTAssertTrue(coordinator.owesLateChecks)
        let restarted = coordinator.restart(delays: [0.4], mode: .adaptive)!
        XCTAssertEqual(restarted.late, first.late, "a restart keeps the owed checks")
        // A manual zoom cancels them; navigation/close call cancelled().
        XCTAssertNil(coordinator.restart(delays: [0.4], mode: .manual))
        XCTAssertFalse(coordinator.owesLateChecks)
        coordinator.loaded(now: 1)
        coordinator.cancelled()
        XCTAssertFalse(coordinator.owesLateChecks)
    }

    func testALoopReturnsSleepMeasureThenDone() {
        var loop = BrowserFitLoop(delays: [0, 0.4], late: BrowserLateChecks([]), lateStartedAt: 0)
        XCTAssertEqual(loop.next(now: 0), .measure(late: false))
        loop.measured(changed: false)
        XCTAssertEqual(loop.next(now: 0), .sleep(0.4))
        XCTAssertEqual(loop.next(now: 0.4), .measure(late: false))
        loop.measured(changed: true)
        XCTAssertEqual(loop.changes, 1)
        XCTAssertEqual(loop.delays, [0.4], "a change appends one settle measurement")
        XCTAssertEqual(loop.next(now: 0.4), .sleep(0.4))
        XCTAssertEqual(loop.next(now: 0.8), .measure(late: false))
        loop.measured(changed: false)
        XCTAssertEqual(loop.next(now: 0.8), .done)
    }

    func testAnUnusableMeasureIsIgnored() {
        for bad in [(0.0, 815.0), (1250, 0), (.nan, 815), (1250, .infinity), (-5, 815)] {
            XCTAssertNil(decide(content: bad.0, viewport: bad.1).level, "\(bad)")
        }
    }

    // MARK: Levels

    func testStepsFollowChromesTable() {
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 1, up: true), 1.1)
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 1, up: false), 0.9)
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 0.67, up: false), 0.5)
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 0.7, up: false), 0.67, "between two presets: the nearer one in that direction")
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 0.7, up: true), 0.75)
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 5, up: true), 5)
        XCTAssertEqual(BrowserZoomLevels.stepped(from: 0.25, up: false), 0.25)
        XCTAssertEqual(BrowserZoomLevels.label(0.67), "67%")
        XCTAssertEqual(BrowserZoomLevels.label(1.1), "110%")
        XCTAssertEqual(BrowserZoomLevels.label(0.8), "80%")
        XCTAssertTrue(BrowserZoomLevels.isActual(1.0004))
        XCTAssertFalse(BrowserZoomLevels.isActual(0.99))
    }

    // MARK: Stored levels

    func testHostOfAnURL() {
        XCTAssertEqual(BrowserZoomPrefs.host(of: URL(string: "https://Console.Example.com/path?q=1")), "console.example.com")
        XCTAssertEqual(BrowserZoomPrefs.host(of: URL(string: "http://localhost:5173/")), "localhost")
        XCTAssertNil(BrowserZoomPrefs.host(of: URL(string: "about:blank")))
        XCTAssertNil(BrowserZoomPrefs.host(of: URL(string: "file:///tmp/a.html")))
        XCTAssertNil(BrowserZoomPrefs.host(of: nil))
    }

    func testPrefsKeepTheNewestHostsWithinTheBound() {
        var prefs = BrowserZoomPrefs()
        for i in 0..<(BrowserZoomPrefs.maxHosts + 20) { prefs.set(0.8, for: "h\(i).example.com") }
        XCTAssertEqual(prefs.entries.count, BrowserZoomPrefs.maxHosts)
        XCTAssertNil(prefs.level(for: "h0.example.com"), "the oldest went")
        XCTAssertEqual(prefs.level(for: "h\(BrowserZoomPrefs.maxHosts + 19).example.com"), 0.8)
        // Setting a host again moves it to the newest and keeps one entry.
        prefs.set(0.9, for: "h30.example.com")
        XCTAssertEqual(prefs.entries.filter { $0.host == "h30.example.com" }.count, 1)
        XCTAssertEqual(prefs.entries.last?.host, "h30.example.com")
        XCTAssertEqual(prefs.level(for: "h30.example.com"), 0.9)
    }

    func testAPurgeRemovesTheMatchingSiteLevels() {
        var prefs = BrowserZoomPrefs()
        prefs.set(0.8, for: "example.com")
        prefs.set(0.9, for: "console.example.com")
        prefs.set(1.1, for: "notexample.com")
        let result = prefs.removing(domains: ["example.com"])
        XCTAssertEqual(result.removed, 2, "the host and its subdomain")
        XCTAssertEqual(result.prefs.entries.map(\.host), ["notexample.com"])
    }

    func testDeletingADevMachineRemovesItsSiteLevels() throws {
        let suite = "loom.test.zoom.delete.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let host = UUID()
        var prefs = BrowserZoomPrefs()
        prefs.set(0.8, for: console)
        BrowserZoomSettings(host: host, defaults: defaults).prefs = prefs
        XCTAssertEqual(BrowserZoomSettings.defaultsKey(host: host), "loom.browser.zoom." + host.uuidString.lowercased())
        BrowserZoomSettings.remove(host: host, defaults: defaults)
        XCTAssertEqual(BrowserZoomSettings(host: host, defaults: defaults).prefs, BrowserZoomPrefs())
    }

    func testPrefsRefuseWhatCannotBeAZoom() {
        var prefs = BrowserZoomPrefs()
        for level in [0.0, -1, 0.1, 9, .nan, .infinity] { prefs.set(level, for: "a.example.com") }
        prefs.set(0.8, for: "")
        XCTAssertEqual(prefs, BrowserZoomPrefs())
        prefs.set(0.8, for: "a.example.com")
        prefs.clear(host: "b.example.com")
        XCTAssertEqual(prefs.entries.count, 1)
    }

    func testPrefsRoundTripAndSurviveADamagedFile() throws {
        var prefs = BrowserZoomPrefs()
        prefs.set(0.8, for: "a.example.com")
        prefs.set(1.25, for: "b.example.com")
        let decoded = try JSONDecoder().decode(BrowserZoomPrefs.self, from: JSONEncoder().encode(prefs))
        XCTAssertEqual(decoded, prefs)

        let damaged = Data("""
        {"entries":[{"host":"a.example.com","level":0.8},{"host":"","level":0.8},{"host":"c.example.com","level":99},
                    {"host":"a.example.com","level":0.5},{"host":"d.example.com","level":0.9}]}
        """.utf8)
        let kept = try JSONDecoder().decode(BrowserZoomPrefs.self, from: damaged)
        XCTAssertEqual(kept.entries.map(\.host), ["a.example.com", "d.example.com"])
        XCTAssertEqual(kept.level(for: "a.example.com"), 0.8, "the first of a repeated host wins")
        XCTAssertThrowsError(try JSONDecoder().decode(BrowserZoomPrefs.self, from: Data("{}".utf8)))
    }

    func testSettingsKeepEachHostsLevelsSeparately() throws {
        let suite = "loom.test.zoom.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let a = UUID(), b = UUID()
        XCTAssertEqual(BrowserZoomSettings(host: a, defaults: defaults).prefs, BrowserZoomPrefs())
        var prefs = BrowserZoomPrefs()
        prefs.set(0.8, for: console)
        BrowserZoomSettings(host: a, defaults: defaults).prefs = prefs
        XCTAssertEqual(BrowserZoomSettings(host: a, defaults: defaults).prefs.level(for: console), 0.8)
        XCTAssertNil(BrowserZoomSettings(host: b, defaults: defaults).prefs.level(for: console), "another Argo host has its own")
        // Cleared levels are gone, and a damaged value is no levels.
        BrowserZoomSettings(host: a, defaults: defaults).prefs = BrowserZoomPrefs()
        XCTAssertNil(BrowserZoomSettings(host: a, defaults: defaults).prefs.level(for: console))
        defaults.set(Data("not json".utf8), forKey: "loom.browser.zoom." + a.uuidString.lowercased())
        XCTAssertEqual(BrowserZoomSettings(host: a, defaults: defaults).prefs, BrowserZoomPrefs())
    }

    func testThePagesZoomCommandAndEvent() {
        XCTAssertEqual(BrowserTabZoom.Action(command: "in"), .zoomIn)
        XCTAssertEqual(BrowserTabZoom.Action(command: "out"), .zoomOut)
        XCTAssertEqual(BrowserTabZoom.Action(command: "adaptive"), .adaptive)
        XCTAssertEqual(BrowserTabZoom.Action(command: "actual"), .actualSize)
        for bad: Any? in [nil, "", "IN", "zoom", 3, ["in"]] { XCTAssertNil(BrowserTabZoom.Action(command: bad), "\(String(describing: bad))") }
        let event = BrowserFrames.zoom(tab: "t1", ws: "ws", level: 0.67, mode: .adaptive)
        let sent = BrowserFrames.decode(BrowserFrames.encode(event) ?? "")
        XCTAssertEqual(sent?["type"] as? String, "zoom")
        XCTAssertEqual(sent?["tab"] as? String, "t1")
        XCTAssertEqual(sent?["ws"] as? String, "ws")
        XCTAssertEqual(sent?["level"] as? Double, 0.67)
        XCTAssertEqual(sent?["mode"] as? String, "adaptive")
        XCTAssertEqual(BrowserFrames.zoom(tab: "t1", ws: "ws", level: 1, mode: .manual)["mode"] as? String, "manual")
    }

    func testZoomCacheAvoidsRepeatedDecodesAndInvalidatesOnExternalMutation() throws {
        let suite = "loom.test.zoom.cache.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let host = UUID()
        var seeded = BrowserZoomPrefs()
        seeded.set(1.25, for: console)
        let settings = BrowserZoomSettings(host: host, defaults: defaults)
        settings.prefs = seeded

        let cache = BrowserZoomCache(host: host, defaults: defaults)
        XCTAssertEqual(cache.prefs.level(for: console), 1.25)
        XCTAssertEqual(cache.prefs.level(for: console), 1.25)
        XCTAssertEqual(cache.decodeCount, 1, "subsequent reads must hit memory cache")

        var updated = cache.prefs
        updated.set(0.9, for: "docs.example.com")
        cache.prefs = updated
        XCTAssertEqual(cache.prefs.level(for: "docs.example.com"), 0.9)
        XCTAssertEqual(cache.decodeCount, 1)
        XCTAssertEqual(settings.prefs.level(for: "docs.example.com"), 0.9)

        // External DomainCleanup or host removal invalidates the cache.
        BrowserZoomSettings.remove(host: host, defaults: defaults)
        XCTAssertNil(cache.prefs.level(for: console))
        XCTAssertEqual(cache.decodeCount, 2)
        XCTAssertEqual(BrowserZoomSettings.didChangeNotification.rawValue, "Argo.BrowserZoomSettings.didChange")
    }
}
