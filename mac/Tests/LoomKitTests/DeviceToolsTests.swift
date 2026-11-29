import Foundation
import XCTest
@testable import LoomKit

final class DeviceToolsTests: XCTestCase {
    func testNativeBridgeReadsTheSameLocalRuntimePluginConfiguration() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: dir) }
        let paths = LocalRuntimePaths(runtimeRoot: dir)
        let config = paths.config.appendingPathComponent("loom/config.json")
        try FileManager.default.createDirectory(at: config.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data(#"{"deviceTools":{"adb":{"version":"38.0.0","path":"/tools/adb","disabled":true}}}"#.utf8).write(to: config)
        let adb = try XCTUnwrap(DeviceToolSettings.read("adb", paths: paths))
        XCTAssertEqual(adb.version, "38.0.0")
        XCTAssertEqual(adb.path, "/tools/adb")
        XCTAssertEqual(adb.disabled, true)
        XCTAssertNil(try DeviceToolSettings.read("usbmux", paths: paths))
        try Data("{bad".utf8).write(to: config)
        XCTAssertThrowsError(try DeviceToolSettings.read("adb", paths: paths))
    }
}
