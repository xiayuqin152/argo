import Foundation

/// K-3: the user declined downgrading one dev machine at one pair of builds.
/// The same pair is not asked again; any change asks afresh. Persisted per host
/// in UserDefaults so relaunching Argo does not repeat the dialog either.
/// IN-05: a declined same-build replacement also names both commits, because
/// the build pair alone (N, N) would hide a third commit at the same build.
public struct DowngradeDecline: Equatable, Sendable {
    public var runningBuild: Int
    public var bundledBuild: Int
    /// Only for a same-build replacement; nil for a downgrade.
    public var commits: (running: String, bundled: String)?

    public init(runningBuild: Int, bundledBuild: Int) {
        self.runningBuild = runningBuild
        self.bundledBuild = bundledBuild
    }

    /// The decision this skew asks for.
    public init(_ skew: LoomdSkew) {
        self.init(runningBuild: skew.runningBuild, bundledBuild: skew.bundledBuild)
        if skew.isSameBuildConflict {
            commits = (skew.runningCommit ?? "", skew.bundledCommit ?? "")
        }
    }

    /// "<running>-<bundled>" or "<running>-<bundled>@<running commit>@<bundled
    /// commit>"; nil for a malformed stored value.
    public init?(rawValue: String) {
        let fields = rawValue.split(separator: "@", omittingEmptySubsequences: false)
        guard fields.count == 1 || fields.count == 3 else { return nil }
        let parts = fields[0].split(separator: "-", omittingEmptySubsequences: false)
        guard parts.count == 2, let running = Int(parts[0]), let bundled = Int(parts[1]),
              running >= 0, bundled >= 0 else { return nil }
        runningBuild = running
        bundledBuild = bundled
        if fields.count == 3 { commits = (String(fields[1]), String(fields[2])) }
    }

    public var rawValue: String {
        let builds = "\(runningBuild)-\(bundledBuild)"
        guard let commits else { return builds }
        return "\(builds)@\(commits.running)@\(commits.bundled)"
    }

    public static func == (a: Self, b: Self) -> Bool { a.rawValue == b.rawValue }
}

public struct DowngradeDeclineStore {
    private let defaults: UserDefaults
    private let key: String

    public static func defaultsKey(hostID: UUID) -> String {
        "loom.update.declinedDowngrade." + hostID.uuidString.lowercased()
    }

    public init(hostID: UUID, defaults: UserDefaults = .standard) {
        self.defaults = defaults
        key = Self.defaultsKey(hostID: hostID)
    }

    public func decline() -> DowngradeDecline? {
        guard let raw = defaults.string(forKey: key) else { return nil }
        return DowngradeDecline(rawValue: raw)
    }

    public func remember(_ decline: DowngradeDecline) {
        defaults.set(decline.rawValue, forKey: key)
    }

    public func clear() {
        defaults.removeObject(forKey: key)
    }
}

public enum DowngradeDecision {
    /// True when this exact (host, running build, bundled build) was not
    /// declined yet. A changed build on either side asks again.
    public static func shouldAsk(remembered: DowngradeDecline?, current: DowngradeDecline) -> Bool {
        remembered != current
    }
}
