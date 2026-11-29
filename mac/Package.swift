// swift-tools-version:5.9
import PackageDescription

// LoomKit holds the connection logic (gateway protocol, tunnel, ports, remote
// deployment) so its tests also run on Linux; Loom is the AppKit shell.
var targets: [Target] = [
    .target(name: "LoomKit", path: "Sources/LoomKit"),
    .testTarget(name: "LoomKitTests", dependencies: ["LoomKit"], path: "Tests/LoomKitTests", exclude: ["Fixtures"]),
]
#if os(macOS)
targets.append(.executableTarget(name: "Loom", dependencies: ["LoomKit"], path: "Sources/Loom"))
#endif

let package = Package(
    name: "Loom",
    platforms: [.macOS(.v14)],
    targets: targets
)
