import AppKit
import ApplicationServices
import Darwin
import LoomKit

/// SkyLight字段/签名参考Cua Driver（MIT），完整许可见Resources/cua-driver-LICENSE.txt。
/// 唯一的后台输入出口。没有 HID tap、光标 warp、App 激活或焦点写入。
@MainActor
enum MacCapBackgroundInput {
    private final class FrontmostPidBox: @unchecked Sendable {
        static let shared = FrontmostPidBox()
        private let lock = NSLock()
        private var pid: pid_t?

        func set(_ pid: pid_t?) {
            lock.lock()
            self.pid = pid
            lock.unlock()
        }

        func get() -> pid_t? {
            lock.lock()
            defer { lock.unlock() }
            return pid
        }
    }

    static func refreshFrontmostPid() {
        FrontmostPidBox.shared.set(NSWorkspace.shared.frontmostApplication?.processIdentifier)
    }

    nonisolated static func currentFrontmostPid() -> pid_t? {
        FrontmostPidBox.shared.get()
    }

    static func authorize(_ pid: pid_t) throws {
        let front = NSWorkspace.shared.frontmostApplication?.processIdentifier
        FrontmostPidBox.shared.set(front)
        try MacCapBackgroundPolicy.authorizeTarget(
            pid, hostPid: ProcessInfo.processInfo.processIdentifier,
            frontmostPid: front,
            idleSeconds: MacCapInput.idleSeconds(), cancelled: Task.isCancelled)
    }

    static func post(_ pairs: [(down: CGEvent, up: CGEvent)], pid: pid_t,
                     validate: @escaping @Sendable () throws -> Void) async throws {
        guard CGPreflightPostEventAccess() else {
            throw MacCapError(.permission, "Argo 没有发送输入事件的权限，请在系统设置里检查「辅助功能」授权")
        }
        var sent = false
        do {
            try await MacCapInputSequence.sendPairs(pairs, send: {
                $0.postToPid(pid)
                sent = true
            }, beforePair: {
                refreshFrontmostPid()
                try await Task.detached(priority: .userInitiated) {
                    try validate()
                }.value
                // AX读回可能阻塞；最后再检查用户输入，随后才投递。
                try authorize(pid)
            }, afterPair: {
                try authorize(pid)
                try await Task.sleep(nanoseconds: 10_000_000)
            })
        } catch {
            throw partial(error, sent: sent)
        }
    }

    /// 实验功能按本次Argo启动开关；关闭时不加载私有框架。
    static func click(info: MacCapWindows.Info, point: CGPoint,
                      button: MacCapClickButton, count: Int) async throws {
        guard MacCapCenter.shared.backgroundClickEnabled else {
            throw MacCapError(.unavailable, "后台像素点击尚未开启；可在 Mac 能力设置里开启本次实验，或请你在 Mac 上点击")
        }
        guard let spi else {
            throw MacCapError(.unavailable, "当前 macOS 缺少后台像素点击接口，这一步请你在 Mac 上点击")
        }
        guard CGPreflightPostEventAccess() else {
            throw MacCapError(.permission, "Argo 没有发送输入事件的权限，请在系统设置里检查「辅助功能」授权")
        }
        let plan = try MacCapBackgroundClick.plan(point: point, bounds: info.bounds, button: button,
            count: count, macOSMajor: ProcessInfo.processInfo.operatingSystemVersion.majorVersion)
        let source = CGEventSource(stateID: .privateState)
        let group = Int64.random(in: 1...Int64.max)
        // 全部事件准备好才开始投递；缺任一符号或事件时不发半个手势。
        let events = try plan.map { step -> CGEvent in
            let type: CGEventType
            switch step.kind { case .move: type = .mouseMoved; case .down: type = .leftMouseDown; case .up: type = .leftMouseUp }
            guard let event = CGEvent(mouseEventSource: source, mouseType: type,
                                       mouseCursorPosition: step.screen, mouseButton: .left) else {
                throw MacCapError(.failed, "后台点击事件生成失败")
            }
            event.flags = []
            event.setIntegerValueField(.eventSourceUserData, value: MacCapInput.stamp)
            for (field, value): (UInt32, Int64) in [
                (0, step.phase), (1, step.clickState), (3, 0), (7, 3), (40, Int64(info.pid)),
                (51, Int64(info.id)), (58, group), (91, Int64(info.id)), (92, Int64(info.id))] {
                spi.setInteger(event, field, value)
            }
            spi.setLocation(event, step.windowLocation.x, step.windowLocation.y)
            return event
        }
        let front = NSWorkspace.shared.frontmostApplication?.processIdentifier
        func validate() throws {
            guard MacCapCenter.shared.backgroundClickEnabled,
                  NSWorkspace.shared.frontmostApplication?.processIdentifier == front,
                  let current = MacCapWindows.window(info.id), current.pid == info.pid,
                  current.bounds == info.bounds, current.onScreen else {
                throw MacCapError(.aborted, "目标窗口、前台或后台点击设置已变化，已暂停")
            }
            try authorize(info.pid)
        }
        var sent = false
        do {
            try validate()
            spi.post(info.pid, events[0]); sent = true
            try await Task.sleep(nanoseconds: 15_000_000)
            var completed = 0
            try await MacCapInputSequence.sendPairs(
                [(events[1], events[2]), (events[3], events[4])],
                send: { spi.post(info.pid, $0) }, beforePair: { try validate() },
                betweenPair: { try await Task.sleep(nanoseconds: 1_000_000) },
                afterPair: {
                    completed += 1
                    try validate()
                    if completed == 1 { try await Task.sleep(nanoseconds: 100_000_000) }
                })
        } catch {
            throw partial(error, sent: sent)
        }
    }

    private static func partial(_ error: Error, sent: Bool) -> MacCapError {
        let failure = error as? MacCapError ?? MacCapError(.aborted, "电脑操作已取消")
        guard sent else { return failure }
        return MacCapError(failure.code, failure.message + "；已有事件投递，请先观察窗口，不要自动重试")
    }

    private struct SPI {
        typealias Post = @convention(c) (pid_t, CGEvent) -> Void
        typealias SetLocation = @convention(c) (CGEvent, CGFloat, CGFloat) -> Void
        typealias SetInteger = @convention(c) (CGEvent, UInt32, Int64) -> Void
        let post: Post
        let setLocation: SetLocation
        let setInteger: SetInteger
    }

    /// 不静态链接私有符号，不退回其他投递路线。句柄随进程保留。
    private static let spi: SPI? = {
        // 与参考驱动一致，让下面 RTLD_DEFAULT 的位置符号查找可见。
        guard let handle = dlopen("/System/Library/PrivateFrameworks/SkyLight.framework/SkyLight", RTLD_LAZY | RTLD_GLOBAL) else { return nil }
        guard let post = dlsym(handle, "SLEventPostToPid"),
              let location = dlsym(UnsafeMutableRawPointer(bitPattern: -2), "CGEventSetWindowLocation"),
              let integer = dlsym(handle, "SLEventSetIntegerValueField") else {
            dlclose(handle)
            return nil
        }
        return SPI(post: unsafeBitCast(post, to: SPI.Post.self),
                   setLocation: unsafeBitCast(location, to: SPI.SetLocation.self),
                   setInteger: unsafeBitCast(integer, to: SPI.SetInteger.self))
    }()
}
