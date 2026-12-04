import Dispatch
import Foundation
import XCTest
#if canImport(Darwin)
import Darwin
#endif
@testable import LoomKit

final class LocalResourcesTests: XCTestCase {
    private func reading(
        hostBusy: UInt64? = nil,
        hostTotal: UInt64? = nil,
        free: UInt64 = 0,
        inactive: UInt64 = 0,
        total: UInt64 = 1000,
        processMicros: UInt64? = nil,
        rss: UInt64 = 12345,
        pid: Int = 4242
    ) -> LocalResourceReading {
        LocalResourceReading(
            hostCPU: hostBusy.flatMap { busy in hostTotal.map { .init(busy: busy, total: $0) } },
            memory: .init(totalBytes: total, freeBytes: free, inactiveBytes: inactive),
            process: processMicros.map { .init(pid: pid, cpuMicroseconds: $0, residentBytes: rss) })
    }

    func testFirstSampleHasMemoryAndRSSButNoInventedCPU() throws {
        var now: UInt64 = 0
        let sampler = LocalResourceSampler(
            read: { self.reading(hostBusy: 100, hostTotal: 200, free: 100, inactive: 200,
                                 total: 1000, processMicros: 2_000_000) },
            now: { now },
            minimumInterval: 0)

        let snapshot = try XCTUnwrap(sampler.sample())
        XCTAssertNil(snapshot.cpu?.percent, "the first interval has no previous counter")
        XCTAssertEqual(snapshot.memory?.totalBytes, 1000)
        XCTAssertEqual(snapshot.memory?.availableBytes, 300, "free + inactive; speculative is already in free")
        XCTAssertEqual(snapshot.memory?.usedBytes, 700)
        XCTAssertEqual(try XCTUnwrap(snapshot.memory?.usedPercent), 70, accuracy: 0.001)
        XCTAssertEqual(snapshot.argo?.pid, 4242)
        XCTAssertEqual(snapshot.argo?.rssBytes, 12345)
        XCTAssertNil(snapshot.argo?.cpuPercent)
    }

    func testSecondSampleUsesTheElapsedIntervalForBothCPUs() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return reads == 1
                    ? self.reading(hostBusy: 100, hostTotal: 200, processMicros: 1_000_000)
                    : self.reading(hostBusy: 150, hostTotal: 300, processMicros: 2_000_000)
            },
            now: { now },
            minimumInterval: 0)

        _ = sampler.sample()
        now = 10_000_000_000 // 10 s
        let second = try XCTUnwrap(sampler.sample())
        XCTAssertEqual(try XCTUnwrap(second.cpu?.percent), 50, accuracy: 0.001)
        XCTAssertEqual(try XCTUnwrap(second.argo?.cpuPercent), 10, accuracy: 0.001)
    }

    func testLongGapDropsTheCPUBaselineInsteadOfAveragingAcrossHiddenTime() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return self.reading(hostBusy: UInt64(100 + reads * 10),
                                    hostTotal: UInt64(200 + reads * 20),
                                    processMicros: UInt64(reads) * 1_000_000)
            },
            now: { now },
            minimumInterval: 0,
            maxCPUInterval: 60)

        _ = sampler.sample()
        now = 100_000_000_000 // hidden/long gap, beyond maxCPUInterval
        let afterGap = try XCTUnwrap(sampler.sample())
        XCTAssertNil(afterGap.cpu?.percent)
        XCTAssertNil(afterGap.argo?.cpuPercent)
        XCTAssertNotNil(afterGap.memory, "memory and RSS remain current")

        now = 110_000_000_000 // a fresh 10 s interval starts at the gap sample
        let next = try XCTUnwrap(sampler.sample())
        XCTAssertNotNil(next.cpu?.percent)
        XCTAssertNotNil(next.argo?.cpuPercent)
    }

    func testAReadSoonAfterTheBaselineCompletesCPUWithoutWaitingARefreshPeriod() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return self.reading(hostBusy: UInt64(reads * 10), hostTotal: UInt64(reads * 40),
                                    processMicros: UInt64(reads) * 100_000)
            },
            now: { now },
            minimumInterval: 2)

        XCTAssertFalse(sampler.needsCPUPrime, "nothing sampled yet")
        let first = try XCTUnwrap(sampler.sample())
        XCTAssertNil(first.cpu?.percent)
        XCTAssertTrue(sampler.needsCPUPrime, "a baseline exists now, the next read gives a CPU")

        now = 500_000_000 // 0.5 s: inside minimumInterval, so only a prime may bypass the cache
        XCTAssertEqual(sampler.sample(), first, "an ordinary request is still served from the cache")
        XCTAssertEqual(reads, 1)
        let primed = try XCTUnwrap(sampler.sample(maxAge: 0.25))
        XCTAssertEqual(reads, 2)
        XCTAssertEqual(try XCTUnwrap(primed.cpu?.percent), 25, accuracy: 0.001)
        XCTAssertNotNil(primed.argo?.cpuPercent)
        XCTAssertFalse(sampler.needsCPUPrime, "a complete sample never asks for another read")
    }

    func testTheFirstReadAfterALongGapAndAfterResetNeedsAPrime() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return self.reading(hostBusy: UInt64(reads * 10), hostTotal: UInt64(reads * 40))
            },
            now: { now },
            minimumInterval: 2,
            maxCPUInterval: 90)

        _ = sampler.sample()
        now = 30_000_000_000
        XCTAssertNotNil(try XCTUnwrap(sampler.sample()).cpu?.percent)
        XCTAssertFalse(sampler.needsCPUPrime)

        now = 200_000_000_000 // hidden for longer than maxCPUInterval
        XCTAssertNil(try XCTUnwrap(sampler.sample()).cpu?.percent)
        XCTAssertTrue(sampler.needsCPUPrime)
        now = 200_500_000_000
        XCTAssertNotNil(try XCTUnwrap(sampler.sample(maxAge: 0.25)).cpu?.percent)
        XCTAssertFalse(sampler.needsCPUPrime)

        sampler.reset()
        XCTAssertFalse(sampler.needsCPUPrime, "no snapshot, nothing to complete")
        now = 300_000_000_000
        XCTAssertNil(try XCTUnwrap(sampler.sample()).cpu?.percent)
        XCTAssertTrue(sampler.needsCPUPrime)
    }

    func testNoPrimeWhenTheHostCountersCannotBeRead() throws {
        var now: UInt64 = 0
        let sampler = LocalResourceSampler(
            read: { self.reading() }, // memory only: host CPU counters failed
            now: { now },
            minimumInterval: 2)
        XCTAssertNil(try XCTUnwrap(sampler.sample()).cpu?.percent)
        XCTAssertFalse(sampler.needsCPUPrime, "a failing counter must not trigger a read per request")
        now = 10_000_000_000
        XCTAssertNil(try XCTUnwrap(sampler.sample()).cpu?.percent)
        XCTAssertFalse(sampler.needsCPUPrime)
    }

    func testSharedSamplerCoalescesWindowRequestsWithinTheMinimumInterval() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return self.reading(hostBusy: UInt64(reads * 100), hostTotal: UInt64(reads * 200),
                                    processMicros: UInt64(reads) * 1_000_000)
            },
            now: { now },
            minimumInterval: 2)

        let first = try XCTUnwrap(sampler.sample()) // window A
        now = 1_000_000_000
        let second = try XCTUnwrap(sampler.sample()) // window B, same shared sample
        XCTAssertEqual(reads, 1, "two windows inside the interval must not read twice")
        XCTAssertEqual(first, second)

        now = 3_000_000_000
        _ = try XCTUnwrap(sampler.sample())
        XCTAssertEqual(reads, 2, "a later window refreshes once")
    }

    func testResetDropsTheBaselineForCloseOrQuit() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return self.reading(hostBusy: UInt64(100 + reads * 10), hostTotal: UInt64(200 + reads * 20),
                                    processMicros: UInt64(reads) * 1_000_000)
            },
            now: { now },
            minimumInterval: 0)

        _ = sampler.sample()
        now = 10_000_000_000
        XCTAssertNotNil(try XCTUnwrap(sampler.sample()).cpu?.percent)

        sampler.reset()
        now = 20_000_000_000
        let afterReset = try XCTUnwrap(sampler.sample())
        XCTAssertNil(afterReset.cpu?.percent, "a reset sample must not average across the unobserved gap")
        XCTAssertNil(afterReset.argo?.cpuPercent)
    }

    func testUnavailableReadReturnsNilInsteadOfZeroOrStaleValues() {
        var now: UInt64 = 0
        var available = true
        let sampler = LocalResourceSampler(
            read: { available ? self.reading(hostBusy: 100, hostTotal: 200, processMicros: 1) : nil },
            now: { now },
            minimumInterval: 0)

        XCTAssertNotNil(sampler.sample())
        available = false
        now = 10_000_000_000
        XCTAssertNil(sampler.sample())
        XCTAssertNil(sampler.sample(), "a failed read never reuses the previous sample")
    }

    func testPartialReadKeepsAvailableFieldsAndLeavesCPUUnknown() throws {
        var now: UInt64 = 0
        let sampler = LocalResourceSampler(
            read: { self.reading(free: 10, inactive: 20, total: 100, processMicros: nil) },
            now: { now },
            minimumInterval: 0)
        let snapshot = try XCTUnwrap(sampler.sample())
        XCTAssertNil(snapshot.cpu)
        XCTAssertNil(snapshot.argo, "no process counters means no fabricated Argo row")
        XCTAssertEqual(snapshot.memory?.availableBytes, 30)
        XCTAssertEqual(snapshot.memory?.usedBytes, 70)
    }

    func testMemoryIsClampedToThePhysicalTotal() throws {
        var now: UInt64 = 0
        let sampler = LocalResourceSampler(
            read: { self.reading(free: 900, inactive: 900, total: 1000, processMicros: 1) },
            now: { now },
            minimumInterval: 0)
        let memory = try XCTUnwrap(try XCTUnwrap(sampler.sample()).memory)
        XCTAssertEqual(memory.availableBytes, 1000)
        XCTAssertEqual(memory.usedBytes, 0)
        XCTAssertEqual(try XCTUnwrap(memory.usedPercent), 0, accuracy: 0.001)
    }

    func testCounterRegressionDoesNotProduceANegativeCPU() throws {
        var now: UInt64 = 0
        var reads = 0
        let sampler = LocalResourceSampler(
            read: {
                reads += 1
                return reads == 1
                    ? self.reading(hostBusy: 500, hostTotal: 900, processMicros: 5_000_000)
                    : self.reading(hostBusy: 100, hostTotal: 200, processMicros: 1_000_000)
            },
            now: { now },
            minimumInterval: 0)

        _ = sampler.sample()
        now = 10_000_000_000
        let second = try XCTUnwrap(sampler.sample())
        XCTAssertNil(second.cpu?.percent)
        XCTAssertNil(second.argo?.cpuPercent)
    }

    #if canImport(Darwin)
    /// This is the real Mac CI check for the review finding: MACH_TASK_BASIC_INFO
    /// user/system times only cover terminated threads, so a live busy thread
    /// would not move them. getrusage(RUSAGE_SELF) must advance while that
    /// thread is still running.
    func testDarwinCountsCPUFromAnActiveThread() throws {
        final class Spinner: @unchecked Sendable {
            private let lock = NSLock()
            private var stopped = false
            private let started = DispatchSemaphore(value: 0)
            private let done = DispatchSemaphore(value: 0)

            func start() {
                let thread = Thread { [self] in
                    started.signal()
                    while !isStopped() {
                        var value = 0.0
                        for i in 0..<5_000 { value += sin(Double(i)) }
                        if value.isNaN { break }
                    }
                    done.signal()
                }
                thread.name = "LocalResourcesActiveCPU"
                thread.start()
            }

            func waitUntilStarted() {
                _ = started.wait(timeout: .now() + 2)
            }

            private func isStopped() -> Bool {
                lock.lock(); defer { lock.unlock() }
                return stopped
            }

            func stopAndWait() {
                lock.lock(); stopped = true; lock.unlock()
                _ = done.wait(timeout: .now() + 5)
            }
        }

        let spinner = Spinner()
        spinner.start()
        defer { spinner.stopAndWait() }
        spinner.waitUntilStarted()
        Thread.sleep(forTimeInterval: 0.1)
        let before = try XCTUnwrap(DarwinLocalResourceReader.read()?.process?.cpuMicroseconds)
        Thread.sleep(forTimeInterval: 0.3)
        let after = try XCTUnwrap(DarwinLocalResourceReader.read()?.process?.cpuMicroseconds)
        guard after > before else {
            XCTFail("live process CPU time did not advance: \(before) -> \(after)")
            return
        }
        XCTAssertGreaterThan(after - before, 20_000,
                             "getrusage must count active threads; terminated-thread-only time would stay flat")
    }
    #endif

    #if os(macOS)
    func testDarwinReadDoesNotLeakHostPortSendRights() throws {
        let probePort = mach_host_self()
        XCTAssertNotEqual(probePort, mach_port_t(MACH_PORT_NULL))
        defer { _ = mach_port_deallocate(mach_task_self_, probePort) }

        var before: mach_port_urefs_t = 0
        XCTAssertEqual(
            mach_port_get_refs(mach_task_self_, probePort, mach_port_right_t(MACH_PORT_RIGHT_SEND), &before),
            KERN_SUCCESS
        )

        for _ in 0..<25 {
            XCTAssertNotNil(DarwinLocalResourceReader.read())
        }

        var after: mach_port_urefs_t = 0
        XCTAssertEqual(
            mach_port_get_refs(mach_task_self_, probePort, mach_port_right_t(MACH_PORT_RIGHT_SEND), &after),
            KERN_SUCCESS
        )
        XCTAssertEqual(after, before, "repeated DarwinLocalResourceReader.read() calls must not leak mach_host_self() send rights")
    }
    #endif

    func testDarwinReaderAcquiresAndDeallocatesSingleHostPortPerSample() throws {
        let source = try LoomSource.read("LocalResources.swift", target: "LoomKit")
        let reader = try LoomSource.slice(source, from: "public enum DarwinLocalResourceReader", to: "private static func readProcess()")
        XCTAssertEqual(reader.components(separatedBy: "mach_host_self()").count - 1, 1,
                       "acquire mach_host_self() once per sample:\n\(reader)")
        XCTAssertTrue(reader.contains("mach_port_deallocate(mach_task_self_, hostPort)"), reader)
        XCTAssertTrue(reader.contains("readHostCPU(hostPort: hostPort)"), reader)
        XCTAssertTrue(reader.contains("readMemory(hostPort: hostPort)"), reader)
        XCTAssertTrue(reader.contains("host_statistics(hostPort,"), reader)
        XCTAssertTrue(reader.contains("host_statistics64(hostPort,"), reader)
        XCTAssertTrue(reader.contains("host_page_size(hostPort,"), reader)
    }
}
