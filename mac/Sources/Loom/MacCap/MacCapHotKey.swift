import Carbon.HIToolbox
import Foundation

/// The global kill switch ⌃⌥⌘⎋. Carbon's RegisterEventHotKey delivers just
/// this one combination to Loom, so it needs no Input Monitoring permission
/// and Loom never sees any other keystroke.
@MainActor
enum MacCapHotKey {
    private static var hotKey: EventHotKeyRef?
    private static var handler: EventHandlerRef?
    private static var action: (@MainActor () -> Void)?

    static let display = "⌃⌥⌘⎋"

    static func register(_ onPress: @escaping @MainActor () -> Void) {
        guard hotKey == nil else { action = onPress; return }
        action = onPress
        var spec = EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyPressed))
        let status = InstallEventHandler(GetApplicationEventTarget(), { _, event, _ in
            var key = EventHotKeyID()
            guard let event,
                  GetEventParameter(event, EventParamName(kEventParamDirectObject), EventParamType(typeEventHotKeyID), nil,
                                    MemoryLayout<EventHotKeyID>.size, nil, &key) == noErr,
                  key.signature == OSType(0x4C4D_4143), key.id == 1 else { return OSStatus(eventNotHandledErr) }
            Task { @MainActor in MacCapHotKey.action?() }
            return noErr
        }, 1, &spec, nil, &handler)
        guard status == noErr else { return }
        // "LMAC"
        let id = EventHotKeyID(signature: OSType(0x4C4D_4143), id: 1)
        let modifiers = UInt32(controlKey | optionKey | cmdKey)
        var ref: EventHotKeyRef?
        if RegisterEventHotKey(UInt32(kVK_Escape), modifiers, id, GetApplicationEventTarget(), 0, &ref) == noErr {
            hotKey = ref
        }
    }

    static func unregister() {
        if let hotKey { UnregisterEventHotKey(hotKey) }
        if let handler { RemoveEventHandler(handler) }
        hotKey = nil; handler = nil; action = nil
    }

    static var registered: Bool { hotKey != nil }
}
