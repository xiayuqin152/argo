// Compiled against the unified page's multi-host LoomKit API. Saved values
// come from HostArchive/HostLayoutStore; only the driver's paired connection
// is online. The other saved hosts have not connected in this private world.
import Foundation
import LoomKit

func layoutBootstrap(hostID: UUID, layouts: HostLayoutStore, hosts: [LoomHost], connected: Set<UUID>) -> String {
    let rows = hosts.map { host in
        NativeHostRow(id: host.id, name: host.name, kind: host.isLocal ? .local : .remote,
                      state: connected.contains(host.id) ? .online : .offline,
                      address: host.isLocal ? "" : host.gatewayLabel)
    }
    let links = hosts.filter { connected.contains($0.id) }.map { NativeLinkSnapshot(hostID: $0.id, state: .live) }
    return HostLayoutBootstrap.script(hostID: hostID, hostLayouts: layouts.bootstrapJSONs(hostIDs: hosts.map(\.id)),
                                      hostsJSON: NativeBridge.hostsJSON(rows), linksJSON: NativeBridge.linksJSON(links),
                                      titlebarHeight: 0, titlebarLeftInset: 0,
                                      layoutState: layouts.fileState(hostID: hostID),
                                      layoutStates: Dictionary(uniqueKeysWithValues: hosts.map { ($0.id, layouts.fileState(hostID: $0.id)) }))
}
