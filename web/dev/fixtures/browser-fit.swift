import Foundation
import LoomKit

/// Drives the production LoomKit fit with measurements collected by Playwright WebKit.
@main
enum BrowserFitFixture {
    struct Sample: Decodable {
        let level: Double
        let contentWidth: Double
        let viewportWidth: Double
        let clipsHorizontally: Bool
    }

    enum Failure: Error { case missingLevel, didNotSettle }

    static func main() throws {
        if CommandLine.arguments.dropFirst().first == "--script" {
            print(BrowserFitMeasure.script)
            return
        }
        let samples = try JSONDecoder().decode([Sample].self, from: FileHandle.standardInput.readDataToEndOfFile())
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        var levels = [zoom.level]
        for _ in 0..<6 {
            guard let sample = samples.first(where: { abs($0.level - zoom.level) < 0.001 }) else { throw Failure.missingLevel }
            let measure = BrowserFitMeasure(contentWidth: sample.contentWidth, viewportWidth: sample.viewportWidth,
                                            clipsHorizontally: sample.clipsHorizontally)
            guard let next = zoom.measured(measure) else {
                print(String(decoding: try JSONEncoder().encode(levels), as: UTF8.self))
                return
            }
            levels.append(next)
        }
        throw Failure.didNotSettle
    }
}
