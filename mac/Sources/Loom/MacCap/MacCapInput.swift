import AppKit
import Carbon.HIToolbox
import CoreGraphics
import LoomKit

/// 仅生成后台键盘事件；投递与用户输入检查集中在 MacCapBackgroundInput。
enum MacCapInput {
    static let stamp: Int64 = 0x4C4F_4F4D_4D41_4331 // "LOOMMAC1"

    /// True while any app has a password field focused (Secure Event Input).
    static func secureInputActive() -> Bool { IsSecureEventInputEnabled() }

    /// Seconds since the user's last keyboard or mouse input (hardware events
    /// only, so Loom's own synthetic events do not count). Needs no permission.
    static func idleSeconds() -> Double {
        let types: [CGEventType] = [.keyDown, .keyUp, .flagsChanged, .leftMouseDown, .leftMouseUp, .rightMouseDown, .rightMouseUp, .otherMouseDown, .otherMouseUp,
                                    .mouseMoved, .leftMouseDragged, .rightMouseDragged, .otherMouseDragged, .scrollWheel]
        return types.map { CGEventSource.secondsSinceLastEventType(.hidSystemState, eventType: $0) }.min() ?? 0
    }

    private static func source() -> CGEventSource? {
        let source = CGEventSource(stateID: .privateState)
        source?.userData = stamp
        return source
    }

    private static func stamped(_ event: CGEvent?) -> CGEvent? {
        event?.setIntegerValueField(.eventSourceUserData, value: stamp)
        return event
    }

    static func keyEvents(_ combo: MacCapKeyCombo) -> [CGEvent] {
        let src = source()
        let flags = CGEventFlags(rawValue: combo.flags)
        return [true, false].compactMap { down in
            let event = stamped(CGEvent(keyboardEventSource: src, virtualKey: CGKeyCode(combo.keyCode), keyDown: down))
            event?.flags = flags
            return event
        }
    }

    /// Unicode text as key events, 16 UTF-16 units per event (the documented
    /// limit of CGEventKeyboardSetUnicodeString is 20).
    static func textEvents(_ text: String) throws -> [CGEvent] {
        let src = source()
        let units = Array(text.utf16)
        var events: [CGEvent] = []
        var i = 0
        while i < units.count {
            var end = min(i + 16, units.count)
            // Never split a surrogate pair.
            if end < units.count, UTF16.isLeadSurrogate(units[end - 1]) { end -= 1 }
            let chunk = Array(units[i..<end])
            for down in [true, false] {
                guard let event = stamped(CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: down)) else { throw MacCapError(.failed, "输入事件生成失败，未执行输入") }
                event.flags = []
                chunk.withUnsafeBufferPointer { buf in
                    event.keyboardSetUnicodeString(stringLength: buf.count, unicodeString: buf.baseAddress)
                }
                events.append(event)
            }
            i = end
        }
        return events
    }

    /// Refuses typing when a password field could receive it: Secure Event
    /// Input is on, or the target element (or the app's focused element) is
    /// a secure text field.
    static func checkNotSecure(element: AXUIElement?, pid: pid_t?) throws {
        if secureInputActive() {
            throw MacCapError(.secureInput, "有密码输入框处于激活状态（安全输入已开启），Argo 不会向密码框输入")
        }
        if let element, AX.isSecure(element) {
            throw MacCapError(.secureInput, "目标是密码输入框，Argo 不会向密码框输入")
        }
        if let pid, let focused = AX.focused(app: pid) {
            if let element, CFEqual(focused, element) { return }
            if AX.isSecure(focused) {
                throw MacCapError(.secureInput, "目标 App 当前焦点在密码输入框，Argo 不会向密码框输入")
            }
        }
    }
}
