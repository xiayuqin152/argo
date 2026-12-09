import Foundation
#if canImport(Darwin)
import Darwin
#endif

/// Detached, bounded, self-cleaning relaunch helper for in-app updates.
///
/// The script body and argument formatting live in LoomKit so Linux tests lock
/// down the shell invariants; `spawnDetached` runs on Darwin using `posix_spawn`
/// with `POSIX_SPAWN_SETSID | POSIX_SPAWN_CLOEXEC_DEFAULT` and `/dev/null`
/// stdio so the relauncher survives parent exit / session teardown and never
/// holds inherited file descriptors open.
public enum AppUpdateRelaunch {
    public static let defaultMaxIterations = 150

    /// Self-cleaning POSIX `/bin/sh` script that ignores `HUP`/`INT`/`TERM`,
    /// deletes itself on exit, waits up to `maxIterations` * 0.2 s for the old
    /// PID (`$1`) to exit, and then launches the replaced bundle (`$2`) with
    /// `/usr/bin/open -n` (falling back to `/usr/bin/open`).
    public static func scriptBody(maxIterations: Int = defaultMaxIterations) -> String {
        let limit = max(1, maxIterations)
        return """
        #!/bin/sh
        trap '' HUP INT TERM
        trap '/bin/rm -f "$0"' EXIT
        i=0
        while /bin/kill -0 "$1" 2>/dev/null; do
          i=$((i + 1))
          if [ "$i" -ge \(limit) ]; then exit 1; fi
          /bin/sleep 0.2
        done
        /bin/sleep 0.4
        /usr/bin/open -n "$2" || /usr/bin/open "$2"

        """
    }

    /// Complete `argv` vector for `posix_spawn` (`argv[0]` is `"/bin/sh"`).
    public static func arguments(scriptPath: String, pid: Int32, appPath: String) -> [String] {
        ["/bin/sh", scriptPath, String(pid), appPath]
    }

    #if canImport(Darwin)
    /// Spawns `executable` in its own session (`POSIX_SPAWN_SETSID`), closing
    /// every inherited descriptor (`POSIX_SPAWN_CLOEXEC_DEFAULT`) and
    /// redirecting stdin/stdout/stderr to `/dev/null`.
    /// `arguments` is the full `argv` vector starting with `argv[0]`.
    @discardableResult
    public static func spawnDetached(executable: String, arguments: [String]) throws -> pid_t {
        guard !executable.isEmpty, !executable.contains("\0"),
              arguments.allSatisfy({ !$0.contains("\0") }) else {
            throw AppUpdateRelaunchFailure(reason: "重启参数无效")
        }

        var actions: posix_spawn_file_actions_t? = nil
        let actionsInit = posix_spawn_file_actions_init(&actions)
        guard actionsInit == 0 else {
            throw AppUpdateRelaunchFailure(reason: "无法初始化重启进程文件描述符：\(String(cString: strerror(actionsInit)))")
        }
        defer { posix_spawn_file_actions_destroy(&actions) }

        for (fd, mode) in [(STDIN_FILENO, O_RDONLY), (STDOUT_FILENO, O_WRONLY), (STDERR_FILENO, O_WRONLY)] {
            let rc = posix_spawn_file_actions_addopen(&actions, fd, "/dev/null", mode, 0)
            guard rc == 0 else {
                throw AppUpdateRelaunchFailure(reason: "无法重定向重启进程输出：\(String(cString: strerror(rc)))")
            }
        }

        var attr: posix_spawnattr_t? = nil
        let attrInit = posix_spawnattr_init(&attr)
        guard attrInit == 0 else {
            throw AppUpdateRelaunchFailure(reason: "无法初始化重启进程属性：\(String(cString: strerror(attrInit)))")
        }
        defer { posix_spawnattr_destroy(&attr) }

        let flags = Int16(POSIX_SPAWN_SETSID | POSIX_SPAWN_CLOEXEC_DEFAULT)
        let flagRC = posix_spawnattr_setflags(&attr, flags)
        guard flagRC == 0 else {
            throw AppUpdateRelaunchFailure(reason: "无法设置重启进程会话属性：\(String(cString: strerror(flagRC)))")
        }

        let argvStrings = arguments.isEmpty ? [executable] : arguments
        let argv: [UnsafeMutablePointer<CChar>?] = argvStrings.map { strdup($0) } + [nil]
        let envStrings = ProcessInfo.processInfo.environment
            .filter { !$0.key.hasPrefix("DYLD_") && !$0.key.contains("\0") && !$0.value.contains("\0") }
            .map { "\($0.key)=\($0.value)" }
        let env: [UnsafeMutablePointer<CChar>?] = envStrings.map { strdup($0) } + [nil]
        defer {
            (argv + env).compactMap { $0 }.forEach { free($0) }
        }

        var child: pid_t = 0
        let rc = argv.withUnsafeBufferPointer { a in
            env.withUnsafeBufferPointer { e in
                posix_spawn(&child, executable, &actions, &attr,
                            UnsafeMutablePointer(mutating: a.baseAddress!),
                            UnsafeMutablePointer(mutating: e.baseAddress!))
            }
        }
        guard rc == 0 else {
            throw AppUpdateRelaunchFailure(reason: String(cString: strerror(rc)))
        }
        return child
    }
    #endif
}
