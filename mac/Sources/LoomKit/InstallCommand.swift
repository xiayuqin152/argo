import Foundation

/// IN-01: the pairing sheet's 「复制安装命令」. The Mac package already carries a
/// static loomd per Linux architecture (Resources/remote/linux-<arch>/loomd),
/// and `loomd setup` installs itself from any path, so a new dev machine needs
/// no Go toolchain, GitHub access or source build. The command runs in the
/// Mac's Terminal: it asks the dev machine for its architecture over ssh,
/// copies the matching binary to the home directory, runs `setup` there (which
/// prints the one-time pairing code) and removes the copy. It carries no
/// credential; the pairing code only ever comes from setup's own output.
public enum InstallCommand {
    /// A plain ssh destination (`host`, `user@host`, an ssh_config alias or an
    /// IPv4 address; use an alias for IPv6). Anything a shell would interpret
    /// is refused instead of escaped, so what the user typed is exactly what
    /// ssh receives.
    public static func isValidHost(_ host: String) -> Bool {
        !host.isEmpty && host.count <= 255 && !host.hasPrefix("-")
            && host.range(of: #"^[A-Za-z0-9._@-]+\z"#, options: .regularExpression) != nil
    }

    /// The command for `host`, or nil for an invalid host. `remote` is the
    /// bundle's remote/ directory.
    public static func make(remote: URL, host: String) -> String? {
        let host = host.trimmingCharacters(in: .whitespacesAndNewlines)
        guard isValidHost(host) else { return nil }
        let root = quote(remote.standardizedFileURL.path)
        return [
            "H=\(host)",
            #"A=$(ssh "$H" uname -m)"#,
            #"case "$A" in x86_64|amd64) A=amd64;; aarch64|arm64) A=arm64;; *) echo "远程架构 $A 不受支持" >&2; false;; esac"#,
            #"scp \#(root)/linux-"$A"/argo "$H":argo-setup"#,
            #"ssh -t "$H" './argo-setup setup; rc=$?; rm -f argo-setup; exit $rc'"#,
        ].joined(separator: " && ")
    }

    /// POSIX single quoting: the bundle path may contain spaces (「Argo 2.app」).
    static func quote(_ s: String) -> String {
        "'" + s.replacingOccurrences(of: "'", with: #"'\''"#) + "'"
    }
}
