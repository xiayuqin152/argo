import AppKit
import ObjectiveC
import Darwin
import LoomKit

/// Adapted from serve-sim 0.1.47 HIDInjector.swift / FrameCapture.swift,
/// Copyright Evan Bacon, Apache-2.0. See mac/Resources/simulator/NOTICE.
/// All messages go to one SimDevice's HID client. No CGEvent, desktop cursor,
/// screen capture, global pasteboard, window activation or real iPhone input.
actor MacSimulatorInput: SimulatorInputDriver {
    private struct Client {
        let device: NSObject
        let hid: NSObject
        let udid: String
    }
    private var clients: [String: Client] = [:]
    private typealias Mouse = @convention(c) (UnsafePointer<CGPoint>, UnsafePointer<CGPoint>?, UInt32, Int32, CGFloat, CGFloat, UInt32) -> UnsafeMutableRawPointer?
    private typealias Button = @convention(c) (Int32, Int32, Int32) -> UnsafeMutableRawPointer?
    private typealias Keyboard = @convention(c) (UInt32, UInt32) -> UnsafeMutableRawPointer?
    private var mouse: Mouse?
    private var button: Button?
    private var keyboard: Keyboard?
    private let sendSelector = NSSelectorFromString("sendWithMessage:freeWhenDone:completionQueue:completion:")

    func prepare(session: String, udid: String, developerDir: String) async throws {
        guard SimulatorProtocol.uuid(session), SimulatorProtocol.uuid(udid) else { throw MacCapError.usage("模拟器标识无效") }
        // Apple moved SimulatorKit in Xcode 27. These are Xcode's own known
        // framework locations, also used by upstream; no PATH/library search.
        for path in ["/Library/Developer/PrivateFrameworks/CoreSimulator.framework/CoreSimulator",
                     developerDir + "/Library/PrivateFrameworks/CoreSimulator.framework/CoreSimulator",
                     developerDir + "/../SharedFrameworks/SimulatorKit.framework/SimulatorKit",
                     developerDir + "/Library/PrivateFrameworks/SimulatorKit.framework/SimulatorKit"] {
            _ = dlopen(path, RTLD_NOW | RTLD_GLOBAL)
        }
        guard let contextClass = NSClassFromString("SimServiceContext") as? NSObject.Type,
              class_getClassMethod(contextClass, NSSelectorFromString("sharedServiceContextForDeveloperDir:error:")) != nil,
              let context = contextClass.perform(NSSelectorFromString("sharedServiceContextForDeveloperDir:error:"), with: developerDir, with: nil)?.takeUnretainedValue() as? NSObject,
              context.responds(to: NSSelectorFromString("defaultDeviceSetWithError:")),
              let set = context.perform(NSSelectorFromString("defaultDeviceSetWithError:"), with: nil)?.takeUnretainedValue() as? NSObject,
              set.responds(to: NSSelectorFromString("devices")),
              let devices = set.value(forKey: "devices") as? [NSObject],
              let device = devices.first(where: { ($0.value(forKey: "UDID") as? NSUUID)?.uuidString.uppercased() == udid.uppercased() }) else {
            throw MacCapError(.unavailable, "CoreSimulator 无法访问当前 Mac 用户的设备 \(udid)。请检查 Xcode 和 iOS runtime。")
        }
        if let type = device.value(forKey: "deviceType") as? NSObject,
           let id = type.value(forKey: "identifier") as? String, id.contains("iPhone-Duo") {
            throw MacCapError(.unavailable, "当前输入后端尚未支持此折叠模拟器，请选择普通 iPhone 或 iPad。")
        }
        let symbols = UnsafeMutableRawPointer(bitPattern: -2)
        let allocSelector = NSSelectorFromString("alloc")
        let initSelector = NSSelectorFromString("initWithDevice:error:")
        guard let m = dlsym(symbols, "IndigoHIDMessageForMouseNSEvent"),
              let b = dlsym(symbols, "IndigoHIDMessageForButton"),
              let k = dlsym(symbols, "IndigoHIDMessageForKeyboardArbitrary"),
              let hidClass = NSClassFromString("_TtC12SimulatorKit24SimDeviceLegacyHIDClient"),
              let allocMethod = class_getClassMethod(hidClass, allocSelector),
              let initializer = class_getInstanceMethod(hidClass, initSelector),
              class_getInstanceMethod(hidClass, sendSelector) != nil else {
            throw MacCapError(.unavailable, "此 Xcode 缺少 Simulator 设备 HID 接口，无法安全连接输入。请使用受支持的 Xcode iPhone/iPad runtime。")
        }
        mouse = unsafeBitCast(m, to: Mouse.self); button = unsafeBitCast(b, to: Button.self); keyboard = unsafeBitCast(k, to: Keyboard.self)
        typealias Alloc = @convention(c) (AnyClass, Selector) -> UnsafeMutableRawPointer?
        typealias Initialize = @convention(c) (UnsafeMutableRawPointer, Selector, AnyObject, AutoreleasingUnsafeMutablePointer<NSError?>) -> UnsafeMutableRawPointer?
        let alloc = unsafeBitCast(method_getImplementation(allocMethod), to: Alloc.self)
        let initialize = unsafeBitCast(method_getImplementation(initializer), to: Initialize.self)
        guard let allocated = alloc(hidClass, allocSelector) else {
            throw MacCapError(.failed, "分配设备 HID 客户端失败：\(udid)")
        }
        var error: NSError?
        guard let raw = initialize(allocated, initSelector, device, &error) else {
            throw MacCapError(.failed, "创建设备 HID 连接失败：\(error?.localizedDescription ?? udid)")
        }
        guard let hid = Unmanaged<AnyObject>.fromOpaque(raw).takeRetainedValue() as? NSObject else {
            throw MacCapError(.failed, "创建设备 HID 连接失败：\(error?.localizedDescription ?? udid)")
        }
        if let error { throw error }
        try Task.checkCancellation()
        clients[session] = Client(device: device, hid: hid, udid: udid)
    }

    func release(session: String) { clients[session] = nil }

    func send(session: String, udid: String, input: SimulatorInput) async throws {
        guard let client = clients[session], client.udid == udid else { throw MacCapError(.notFound, "模拟器 HID 连接已结束") }
        try Task.checkCancellation()
        switch input {
        case let .tap(x, y): try await gesture(client, x, y, x, y, 60)
        case let .swipe(x, y, x2, y2, ms): try await gesture(client, x, y, x2, y2, ms)
        case let .text(text):
            var pressed = Set<UInt32>()
            do {
                for event in try SimulatorKeyboard.events(text) {
                    try Task.checkCancellation()
                    if event.down { pressed.insert(event.usage) }
                    try await key(client, event.usage, event.down)
                    if !event.down { pressed.remove(event.usage) }
                    try await Task.sleep(nanoseconds: 4_000_000)
                }
            } catch {
                for usage in pressed { try? await key(client, usage, false) }
                throw error
            }
        case let .button(name):
            switch name {
            case "home": try await gesture(client, 0.5, 0.995, 0.5, 0.35, 300, edge: 3)
            case "enter": try await keyPress(client, 0x28)
            case "backspace": try await keyPress(client, 0x2a)
            case "keyboard": try await hardware(client, 0x3f0)
            case "lock": try await hardware(client, 1)
            default: throw MacCapError.usage("不支持的模拟器按键")
            }
        }
    }

    private func touch(_ client: Client, _ down: Bool, _ x: Double, _ y: Double, edge: UInt32) async throws {
        var point = CGPoint(x: x, y: y)
        guard let message = mouse?(&point, nil, 0x32, down ? 1 : 2, 1, 1, edge) else { throw MacCapError(.failed, "Indigo 未能创建设备触摸消息") }
        try await emit(client, message)
    }
    private func gesture(_ client: Client, _ x: Double, _ y: Double, _ x2: Double, _ y2: Double, _ ms: Int, edge: UInt32 = 0) async throws {
        var lastX = x, lastY = y
        do {
            try await touch(client, true, x, y, edge: edge)
            let steps = max(1, ms / 16)
            for i in 1...steps {
                try await Task.sleep(nanoseconds: UInt64(ms) * 1_000_000 / UInt64(steps))
                lastX = x + (x2 - x) * Double(i) / Double(steps); lastY = y + (y2 - y) * Double(i) / Double(steps)
                if x != x2 || y != y2 { try await touch(client, true, lastX, lastY, edge: edge) }
            }
            try await touch(client, false, lastX, lastY, edge: edge)
        } catch {
            try? await touch(client, false, lastX, lastY, edge: edge)
            throw error
        }
    }
    private func key(_ client: Client, _ usage: UInt32, _ down: Bool) async throws {
        guard let message = keyboard?(usage, down ? 1 : 2) else { throw MacCapError(.failed, "Indigo 未能创建设备键盘消息") }
        try await emit(client, message)
    }
    private func keyPress(_ client: Client, _ usage: UInt32) async throws {
        do { try await key(client, usage, true); try await key(client, usage, false) }
        catch { try? await key(client, usage, false); throw error }
    }
    private func hardware(_ client: Client, _ source: Int32) async throws {
        func message(_ down: Bool) throws -> UnsafeMutableRawPointer {
            guard let m = button?(source, down ? 1 : 2, 0x33) else { throw MacCapError(.failed, "Indigo 未能创建设备按键消息") }; return m
        }
        do { try await emit(client, message(true)); try await emit(client, message(false)) }
        catch { if let up = try? message(false) { try? await emit(client, up) }; throw error }
    }

    private func emit(_ client: Client, _ message: UnsafeMutableRawPointer) async throws {
        typealias Send = @convention(c) (AnyObject, Selector, UnsafeMutableRawPointer, ObjCBool, AnyObject?, AnyObject?) -> Void
        guard client.hid.responds(to: sendSelector), let imp = class_getMethodImplementation(object_getClass(client.hid), sendSelector) else { free(message); throw MacCapError(.unavailable, "Simulator HID 发送接口不可用") }
        let send = unsafeBitCast(imp, to: Send.self)
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            let reply = SimulatorHIDReply(continuation)
            let callback: @convention(block) (NSError?) -> Void = { error in reply.finish(error) }
            send(client.hid, sendSelector, message, ObjCBool(true), DispatchQueue.global(qos: .userInteractive), callback as AnyObject)
            DispatchQueue.global().asyncAfter(deadline: .now() + 5) { reply.finish(MacCapError(.timeout, "Simulator HID 未确认输入，请重新连接")) }
        }
    }
}

private final class SimulatorHIDReply: @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Void, Error>?
    init(_ continuation: CheckedContinuation<Void, Error>) { self.continuation = continuation }
    func finish(_ error: Error?) {
        lock.lock(); let c = continuation; continuation = nil; lock.unlock()
        if let error { c?.resume(throwing: error) } else { c?.resume() }
    }
}

enum MacSimulator {
    static let shared = SimulatorHost(registeredXcode: {
        await MainActor.run {
            MacAppLocation.applicationURL(bundleIdentifiers: ["com.apple.dt.Xcode"], names: [])?
                .appendingPathComponent("Contents/Developer").path
        }
    }, input: MacSimulatorInput())
}
