// Compiled against the old, single-host LoomKit API.
import Foundation
import LoomKit

func layoutBootstrap(hostID: UUID, layouts: HostLayoutStore, hosts: [LoomHost], connected: Set<UUID>) -> String {
    HostLayoutBootstrap.script(hostID: hostID, snapshotJSON: layouts.bootstrapJSON(hostID: hostID),
                               titlebarHeight: 0, titlebarLeftInset: 0)
}
