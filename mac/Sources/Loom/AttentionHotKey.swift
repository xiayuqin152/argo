import Carbon.HIToolbox
import Foundation

/// Fixed global ⌃⌥Space. Carbon observes only the registered combination;
/// this needs neither Accessibility nor Input Monitoring permission.
@MainActor
enum AttentionHotKey {
    static let display = "⌃⌥Space"
    private static var hotKey: EventHotKeyRef?
    private static var handler: EventHandlerRef?
    private static var action: (() -> Void)?

    @discardableResult static func register(_ onPress: @escaping () -> Void) -> OSStatus {
        guard hotKey == nil else { action = onPress; return noErr }
        action = onPress
        var spec = EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyPressed))
        let installed = InstallEventHandler(GetApplicationEventTarget(), { _, event, _ in
            var key = EventHotKeyID()
            guard let event,
                  GetEventParameter(event, EventParamName(kEventParamDirectObject), EventParamType(typeEventHotKeyID), nil,
                                    MemoryLayout<EventHotKeyID>.size, nil, &key) == noErr,
                  key.signature == OSType(0x4C41_5454), key.id == 1 else { return OSStatus(eventNotHandledErr) }
            Task { @MainActor in AttentionHotKey.action?() }
            return noErr
        }, 1, &spec, nil, &handler)
        guard installed == noErr else { action = nil; return installed }
        let id = EventHotKeyID(signature: OSType(0x4C41_5454), id: 1) // "LATT"
        let registered = RegisterEventHotKey(UInt32(kVK_Space), UInt32(controlKey | optionKey), id, GetApplicationEventTarget(), 0, &hotKey)
        if registered != noErr { unregister() }
        return registered
    }

    static func unregister() {
        if let hotKey { UnregisterEventHotKey(hotKey) }
        if let handler { RemoveEventHandler(handler) }
        hotKey = nil; handler = nil; action = nil
    }
}
