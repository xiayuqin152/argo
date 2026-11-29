import Foundation
import XCTest
@testable import LoomKit

final class GatewayHelloWaitersTests: XCTestCase {
    private let hello = GatewayHello(version: "test", commit: nil, ptyd: 1, arch: "arm64")

    func testInitialWaitSurvivesAllThreeFailedAttempts() async {
        let queue = DispatchQueue(label: "hello-cycle")
        let waiters = GatewayHelloWaiters(queue: queue)
        let cycle = ReconnectCycle(queue: queue)
        queue.sync { waiters.begin() }
        for i in 1...3 {
            queue.asyncAfter(deadline: .now() + Double(i) * 0.04) {
                waiters.disconnected()
                let failure = cycle.recordFailure()
                if failure.exhausted { waiters.finish(GatewayError.network("three failed attempts")) }
            }
        }
        do {
            _ = try await waiters.wait()
            XCTFail("expected exhaustion")
        } catch {
            XCTAssertEqual(error as? GatewayError, .network("three failed attempts"))
            XCTAssertEqual(queue.sync { cycle.failureCount }, 3, "the outer wait must not truncate the recovery cycle")
        }
    }

    func testHelloIsCachedOnlyForTheCurrentConnection() async throws {
        let queue = DispatchQueue(label: "hello-current")
        let waiters = GatewayHelloWaiters(queue: queue)
        queue.sync { waiters.begin(); waiters.received(hello) }
        let cached = try await waiters.wait()
        XCTAssertEqual(cached, hello)
        queue.sync { waiters.disconnected() }
        queue.asyncAfter(deadline: .now() + 0.04) { waiters.received(self.hello) }
        let next = try await waiters.wait()
        XCTAssertEqual(next, hello)
        queue.sync { waiters.finish(GatewayError.network("stopped")) }
        do { _ = try await waiters.wait(); XCTFail("late caller must see stop") }
        catch { XCTAssertEqual(error as? GatewayError, .network("stopped")) }
    }

    func testCancellationResumesPromptlyWithoutCancellingOtherWaiters() async throws {
        let queue = DispatchQueue(label: "hello-cancel")
        let waiters = GatewayHelloWaiters(queue: queue)
        queue.sync { waiters.begin() }
        // The explicit deadline is also a watchdog if cancellation regresses.
        let first = Task { try await waiters.wait(timeout: 0.4) }
        try await Task.sleep(nanoseconds: 20_000_000)
        let start = Date()
        first.cancel()
        do { _ = try await first.value; XCTFail("cancelled waiter succeeded") }
        catch { XCTAssertTrue(error is CancellationError) }
        XCTAssertLessThan(Date().timeIntervalSince(start), 0.2)
        queue.sync { waiters.received(hello) }
        let other = try await waiters.wait()
        XCTAssertEqual(other, hello)
        let cancelled = Task { try await waiters.wait() }
        cancelled.cancel()
        do { _ = try await cancelled.value; XCTFail("pre-cancelled waiter succeeded") }
        catch { XCTAssertTrue(error is CancellationError) }
    }

    func testExplicitDeadlineDoesNotConsumeTheSharedCycle() async throws {
        let queue = DispatchQueue(label: "hello-deadline")
        let waiters = GatewayHelloWaiters(queue: queue)
        queue.sync { waiters.begin() }
        do { _ = try await waiters.wait(timeout: 0.01); XCTFail("expected deadline") }
        catch { if case GatewayError.timeout = error {} else { XCTFail("unexpected error: \(error)") } }
        queue.sync { waiters.received(hello) }
        let value = try await waiters.wait()
        XCTAssertEqual(value, hello)
    }
}
