// Compiled when LoomKit has AgentNotificationSettingsStore (the shell owns the
// two Agent notification switches per host, D54/N-2).
import Foundation
import LoomKit

let notifyStorePresent = true

func notifyWrite(_ defaults: UserDefaults, _ host: UUID, needsYou: Bool, done: Bool) {
    AgentNotificationSettingsStore(defaults: defaults).set(.init(needsYou: needsYou, done: done), for: host)
}

func notifyDump(_ defaults: UserDefaults, _ host: UUID) -> Any {
    let store = AgentNotificationSettingsStore(defaults: defaults)
    let s = store.settings(for: host)
    return ["stored": store.hasValue(for: host), "needsYou": s.needsYou, "done": s.done]
}

func notifyAdopt(_ defaults: UserDefaults, _ host: UUID, needsYou: Bool, done: Bool) -> Any {
    let s = AgentNotificationSettingsStore(defaults: defaults).adopt(.init(needsYou: needsYou, done: done), for: host)
    return ["needsYou": s.needsYou, "done": s.done]
}
