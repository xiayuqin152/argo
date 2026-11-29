// Compiled when LoomKit has no AgentNotificationSettingsStore: the page owned
// the notification switch (loom.settings.notify) and the shell stored nothing.
import Foundation

let notifyStorePresent = false

func notifyWrite(_ defaults: UserDefaults, _ host: UUID, needsYou: Bool, done: Bool) {}

func notifyDump(_ defaults: UserDefaults, _ host: UUID) -> Any { NSNull() }

func notifyAdopt(_ defaults: UserDefaults, _ host: UUID, needsYou: Bool, done: Bool) -> Any { NSNull() }
