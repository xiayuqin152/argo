import Dispatch
import Foundation
#if canImport(Darwin)
import Darwin
#endif

/// Read-only local Mac resource sample for the status bar. This is separate
/// from `HostResourceSnapshot`: the page already shows every dev machine's
/// remote numbers, and this describes the Mac running the shell. It needs no
/// remote-control permission and never starts a process or scans files.
public struct LocalResourceSnapshot: Codable, Sendable, Equatable {
    public struct CPU: Codable, Sendable, Equatable {
        /// Percent of all logical cores, 0–100. Nil until a second interval
        /// sample exists (first read, a long hidden gap, or failed counters).
        public var percent: Double?

        public init(percent: Double? = nil) { self.percent = percent }
    }

    public struct Memory: Codable, Sendable, Equatable {
        public var totalBytes: UInt64?
        /// free + inactive, clamped to the physical total. The SDK documents
        /// that speculative pages are already part of free_count.
        public var availableBytes: UInt64?
        /// Physical total - available, never negative.
        public var usedBytes: UInt64?
        public var usedPercent: Double?

        public init(totalBytes: UInt64? = nil, availableBytes: UInt64? = nil,
                    usedBytes: UInt64? = nil, usedPercent: Double? = nil) {
            self.totalBytes = totalBytes; self.availableBytes = availableBytes
            self.usedBytes = usedBytes; self.usedPercent = usedPercent
        }
    }

    public struct Argo: Codable, Sendable, Equatable {
        public var pid: Int?
        /// Percent of one core; may exceed 100 on a multi-core Mac.
        public var cpuPercent: Double?
        /// Resident size of the Argo main process only. Public WebKit API does
        /// not expose the WKWebView WebContent process, so this is not a sum.
        public var rssBytes: UInt64?

        public init(pid: Int? = nil, cpuPercent: Double? = nil, rssBytes: UInt64? = nil) {
            self.pid = pid; self.cpuPercent = cpuPercent; self.rssBytes = rssBytes
        }
    }

    public var cpu: CPU?
    public var memory: Memory?
    public var argo: Argo?

    public init(cpu: CPU? = nil, memory: Memory? = nil, argo: Argo? = nil) {
        self.cpu = cpu; self.memory = memory; self.argo = argo
    }

    public var isEmpty: Bool { cpu == nil && memory == nil && argo == nil }
}

/// One raw read from the platform. Each field is optional so a partial Mach
/// failure does not turn into a fabricated zero.
public struct LocalResourceReading: Sendable, Equatable {
    public struct HostCPUTicks: Sendable, Equatable {
        public var busy: UInt64
        public var total: UInt64

        public init(busy: UInt64, total: UInt64) { self.busy = busy; self.total = total }
    }

    public struct MemoryCounters: Sendable, Equatable {
        public var totalBytes: UInt64
        /// `vm_statistics64.free_count`; the SDK documents that speculative
        /// pages are already included here, so they are not added again.
        public var freeBytes: UInt64
        public var inactiveBytes: UInt64

        public init(totalBytes: UInt64, freeBytes: UInt64, inactiveBytes: UInt64) {
            self.totalBytes = totalBytes; self.freeBytes = freeBytes
            self.inactiveBytes = inactiveBytes
        }
    }

    public struct ProcessCounters: Sendable, Equatable {
        public var pid: Int
        public var cpuMicroseconds: UInt64
        public var residentBytes: UInt64

        public init(pid: Int, cpuMicroseconds: UInt64, residentBytes: UInt64) {
            self.pid = pid; self.cpuMicroseconds = cpuMicroseconds; self.residentBytes = residentBytes
        }
    }

    public var hostCPU: HostCPUTicks?
    public var memory: MemoryCounters?
    public var process: ProcessCounters?

    public init(hostCPU: HostCPUTicks? = nil, memory: MemoryCounters? = nil, process: ProcessCounters? = nil) {
        self.hostCPU = hostCPU; self.memory = memory; self.process = process
    }
}

/// Turns raw Mach readings into interval deltas. The reader and clock are
/// injected so the interval/CPU/gap rules are deterministic in Linux tests;
/// production defaults read Darwin and use the monotonic uptime clock.
public final class LocalResourceSampler {
    public typealias Reader = () -> LocalResourceReading?
    public typealias Clock = () -> UInt64

    private let read: Reader
    private let now: Clock
    private let minimumInterval: TimeInterval
    private let maxCPUInterval: TimeInterval

    private var lastHost: (busy: UInt64, total: UInt64, at: UInt64)?
    private var lastProcess: (microseconds: UInt64, at: UInt64)?
    private var cached: (snapshot: LocalResourceSnapshot, at: UInt64)?

    public init(read: @escaping Reader = DarwinLocalResourceReader.read,
                now: @escaping Clock = { DispatchTime.now().uptimeNanoseconds },
                minimumInterval: TimeInterval = 2,
                maxCPUInterval: TimeInterval = 90) {
        self.read = read
        self.now = now
        self.minimumInterval = max(0, minimumInterval)
        self.maxCPUInterval = max(0, maxCPUInterval)
    }

    /// True when the newest snapshot has no CPU although a baseline now
    /// exists: the first read, the first one after a long hidden gap or after
    /// `reset()`. One more read a moment later completes it, so the status bar
    /// does not show 「CPU —」 for a whole refresh period.
    public var needsCPUPrime: Bool {
        guard let cached else { return false }
        return cached.snapshot.cpu?.percent == nil && lastHost != nil
    }

    /// One shared read for every visible window. Two callers within `maxAge`
    /// (default `minimumInterval`) receive the same snapshot, so a burst of
    /// window requests cannot multiply Mach work. The priming read passes a
    /// shorter `maxAge` than the interval so it is not served from the cache.
    public func sample(maxAge: TimeInterval? = nil) -> LocalResourceSnapshot? {
        let at = now()
        if let cached, at >= cached.at,
           Double(at - cached.at) / 1_000_000_000 < (maxAge ?? minimumInterval) {
            return cached.snapshot
        }
        guard let reading = read() else {
            reset()
            return nil
        }
        let snapshot = makeSnapshot(reading, at: at)
        guard !snapshot.isEmpty else {
            reset()
            return nil
        }
        cached = (snapshot, at)
        return snapshot
    }

    /// Drop both the cached sample and the CPU baseline. Used when the last
    /// window closes or the app terminates so a later sample never averages
    /// across an unobserved period.
    public func reset() {
        cached = nil
        lastHost = nil
        lastProcess = nil
    }

    private func makeSnapshot(_ reading: LocalResourceReading, at: UInt64) -> LocalResourceSnapshot {
        var cpu: LocalResourceSnapshot.CPU?
        if let host = reading.hostCPU {
            if let last = lastHost, at >= last.at,
               host.busy >= last.busy, host.total > last.total {
                let elapsed = Double(at - last.at) / 1_000_000_000
                if elapsed > 0, elapsed <= maxCPUInterval {
                    let busy = Double(host.busy - last.busy)
                    let total = Double(host.total - last.total)
                    if total > 0 {
                        cpu = .init(percent: min(100, max(0, busy / total * 100)))
                    }
                }
            }
            lastHost = (host.busy, host.total, at)
        } else {
            lastHost = nil
        }

        var argo: LocalResourceSnapshot.Argo?
        if let process = reading.process {
            var percent: Double?
            if let last = lastProcess, at >= last.at,
               process.cpuMicroseconds >= last.microseconds {
                let elapsed = Double(at - last.at) / 1_000_000_000
                if elapsed > 0, elapsed <= maxCPUInterval {
                    let used = Double(process.cpuMicroseconds - last.microseconds)
                    percent = max(0, used / (elapsed * 1_000_000) * 100)
                }
            }
            lastProcess = (process.cpuMicroseconds, at)
            argo = .init(pid: process.pid, cpuPercent: percent, rssBytes: process.residentBytes)
        } else {
            lastProcess = nil
        }

        let memory = reading.memory.map { counters -> LocalResourceSnapshot.Memory in
            let available = min(counters.totalBytes, saturatingAdd(counters.freeBytes, counters.inactiveBytes))
            let used = counters.totalBytes > available ? counters.totalBytes - available : 0
            let percent = counters.totalBytes > 0 ? Double(used) / Double(counters.totalBytes) * 100 : nil
            return .init(totalBytes: counters.totalBytes, availableBytes: available,
                         usedBytes: used, usedPercent: percent)
        }

        return LocalResourceSnapshot(cpu: cpu, memory: memory, argo: argo)
    }
}

/// Public Darwin/Foundation reads. Nothing here shells out, scans the disk,
/// asks for Accessibility, or enumerates unrelated processes.
public enum DarwinLocalResourceReader {
    public static func read() -> LocalResourceReading? {
        #if canImport(Darwin)
        let hostPort = mach_host_self()
        defer {
            if hostPort != mach_port_t(MACH_PORT_NULL) {
                _ = mach_port_deallocate(mach_task_self_, hostPort)
            }
        }
        let host = hostPort != mach_port_t(MACH_PORT_NULL) ? readHostCPU(hostPort: hostPort) : nil
        let memory = hostPort != mach_port_t(MACH_PORT_NULL) ? readMemory(hostPort: hostPort) : nil
        let process = readProcess()
        guard host != nil || memory != nil || process != nil else { return nil }
        return LocalResourceReading(hostCPU: host, memory: memory, process: process)
        #else
        return nil
        #endif
    }

    #if canImport(Darwin)
    private static func readHostCPU(hostPort: mach_port_t) -> LocalResourceReading.HostCPUTicks? {
        var info = host_cpu_load_info_data_t()
        var count = mach_msg_type_number_t(MemoryLayout<host_cpu_load_info_data_t>.stride / MemoryLayout<integer_t>.stride)
        let result = withUnsafeMutablePointer(to: &info) { pointer in
            pointer.withMemoryRebound(to: integer_t.self, capacity: Int(count)) { rebound in
                host_statistics(hostPort, HOST_CPU_LOAD_INFO, rebound, &count)
            }
        }
        guard result == KERN_SUCCESS else { return nil }
        // CPU_STATE_USER, SYSTEM, IDLE, NICE in the public host_cpu_load_info.
        let user = UInt64(info.cpu_ticks.0)
        let system = UInt64(info.cpu_ticks.1)
        let idle = UInt64(info.cpu_ticks.2)
        let nice = UInt64(info.cpu_ticks.3)
        let busy = saturatingAdd(user, system, nice)
        let total = saturatingAdd(busy, idle)
        guard total > 0, total >= busy else { return nil }
        return .init(busy: busy, total: total)
    }

    private static func readMemory(hostPort: mach_port_t) -> LocalResourceReading.MemoryCounters? {
        var stats = vm_statistics64_data_t()
        var count = mach_msg_type_number_t(MemoryLayout<vm_statistics64_data_t>.stride / MemoryLayout<integer_t>.stride)
        let result = withUnsafeMutablePointer(to: &stats) { pointer in
            pointer.withMemoryRebound(to: integer_t.self, capacity: Int(count)) { rebound in
                host_statistics64(hostPort, HOST_VM_INFO64, rebound, &count)
            }
        }
        guard result == KERN_SUCCESS else { return nil }
        var pageSize: vm_size_t = 0
        guard host_page_size(hostPort, &pageSize) == KERN_SUCCESS, pageSize > 0 else { return nil }
        let total = ProcessInfo.processInfo.physicalMemory
        guard total > 0 else { return nil }
        let unit = UInt64(pageSize)
        return .init(totalBytes: total,
                     freeBytes: UInt64(stats.free_count) * unit,
                     inactiveBytes: UInt64(stats.inactive_count) * unit)
    }

    private static func readProcess() -> LocalResourceReading.ProcessCounters? {
        // SDK mach/task_info.h documents MACH_TASK_BASIC_INFO.user_time and
        // system_time as "terminated threads" only, so they miss our active
        // UI/main threads. getrusage(RUSAGE_SELF) is the live cumulative
        // process CPU time; keep task_info only for the resident size.
        var usage = rusage()
        guard getrusage(RUSAGE_SELF, &usage) == 0 else { return nil }
        let user = UInt64(usage.ru_utime.tv_sec) * 1_000_000 + UInt64(usage.ru_utime.tv_usec)
        let system = UInt64(usage.ru_stime.tv_sec) * 1_000_000 + UInt64(usage.ru_stime.tv_usec)

        var info = mach_task_basic_info_data_t()
        var count = mach_msg_type_number_t(MemoryLayout<mach_task_basic_info_data_t>.stride / MemoryLayout<natural_t>.stride)
        let result = withUnsafeMutablePointer(to: &info) { pointer in
            pointer.withMemoryRebound(to: integer_t.self, capacity: Int(count)) { rebound in
                task_info(mach_task_self_, task_flavor_t(MACH_TASK_BASIC_INFO), rebound, &count)
            }
        }
        guard result == KERN_SUCCESS else { return nil }
        return .init(pid: Int(getpid()),
                     cpuMicroseconds: saturatingAdd(user, system),
                     residentBytes: UInt64(info.resident_size))
    }
    #endif
}

private func saturatingAdd(_ values: UInt64...) -> UInt64 {
    var total: UInt64 = 0
    for value in values {
        let (sum, overflow) = total.addingReportingOverflow(value)
        if overflow { return UInt64.max }
        total = sum
    }
    return total
}
