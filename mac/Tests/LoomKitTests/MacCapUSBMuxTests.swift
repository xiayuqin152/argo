import Foundation
import XCTest
@testable import LoomKit

final class MacCapUSBMuxTests: XCTestCase {
    private func frame(_ op: String, extra: String = "") -> Data {
        let text = "<?xml version=\"1.0\"?><plist version=\"1.0\"><dict><key>MessageType</key><string>\(op)</string><key>PairRecordID</key><string>phone-1</string>\(extra)</dict></plist>"
        let payload = Data(text.utf8)
        var data = Data()
        for n: UInt32 in [UInt32(payload.count + 16), 1, 8, 17] { var v = n.littleEndian; withUnsafeBytes(of: &v) { data.append(contentsOf: $0) } }
        return data + payload
    }
    func testPairReadAfterListOnPersistentFragmentedConnection() throws {
        let guarder = MacCapUSBMuxGuard()
        let list = frame("ListDevices")
        XCTAssertTrue(try guarder.ingest(list.prefix(9)).isEmpty)
        XCTAssertNil(try guarder.ingest(list.dropFirst(9)).first?.pairRecordID)
        let pair = try guarder.ingest(frame("ReadPairRecord"))
        XCTAssertEqual(pair.first?.pairRecordID, "phone-1")
        XCTAssertThrowsError(try guarder.ingest(frame("SavePairRecord")))
    }
    func testFailedConnectNeverBecomesRawPairRecordAccess() throws {
        let guarder = MacCapUSBMuxGuard()
        _ = try guarder.ingest(frame("Connect"))
        let payload = try PropertyListSerialization.data(fromPropertyList: ["MessageType": "Result", "Number": 2], format: .xml, options: 0)
        var response = Data()
        for n: UInt32 in [UInt32(payload.count + 16), 1, 8, 17] { var v = n.littleEndian; withUnsafeBytes(of: &v) { response.append(contentsOf: $0) } }
        response.append(payload)
        XCTAssertThrowsError(try guarder.receive(response))
        XCTAssertThrowsError(try guarder.ingest(frame("ReadPairRecord")))
    }
    func testConnectSwitchesToRawDeviceProtocolAndBoundsFrames() throws {
        let guarder = MacCapUSBMuxGuard()
        let raw = Data([1, 0, 255, 3])
        XCTAssertThrowsError(try MacCapUSBMuxGuard().ingest(frame("Connect") + raw))
        _ = try guarder.ingest(frame("Connect"))
        XCTAssertThrowsError(try guarder.ingest(raw))
        let result: [String: Any] = ["MessageType": "Result", "Number": 0]
        let payload = try PropertyListSerialization.data(fromPropertyList: result, format: .xml, options: 0)
        var response = Data()
        for n: UInt32 in [UInt32(payload.count + 16), 1, 8, 17] { var v = n.littleEndian; withUnsafeBytes(of: &v) { response.append(contentsOf: $0) } }
        response.append(payload)
        _ = try guarder.receive(response)
        XCTAssertEqual(try guarder.ingest(raw).first?.data, raw)
        var huge = Data(repeating: 0, count: 16)
        huge[3] = 127
        XCTAssertThrowsError(try MacCapUSBMuxGuard().ingest(huge))
        XCTAssertThrowsError(try MacCapUSBMuxGuard().ingest(frame("ReadPairRecord", extra: "<key>MessageType</key><string>ListDevices</string>")))
    }
}
