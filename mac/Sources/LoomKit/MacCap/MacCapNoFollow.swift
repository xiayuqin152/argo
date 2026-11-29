import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// Opens a path the file policy already resolved with realpath, one component
/// at a time from `/` with O_NOFOLLOW (SEC-L4, like loomd's download.go). The
/// resolved path has no symlinks, so a symlink met here is a folder or file
/// swapped in after the check: the open fails (ELOOP/ENOTDIR) instead of
/// following it out of the allowed folders.
enum MacCapNoFollow {
    /// `flags` apply to the last component; O_NOFOLLOW and O_CLOEXEC are added.
    static func open(_ real: String, _ flags: Int32, _ mode: mode_t = 0) -> Int32 {
        guard real.hasPrefix("/"), !real.contains("\0") else { errno = EINVAL; return -1 }
        let parts = real.split(separator: "/").map(String.init)
        guard !parts.contains("."), !parts.contains("..") else { errno = EINVAL; return -1 }
        var dir = sysOpen("/", O_RDONLY | O_DIRECTORY | O_CLOEXEC)
        guard dir >= 0 else { return -1 }
        if parts.isEmpty {
            // "/" itself: reopen with the caller's flags.
            let fd = sysOpen("/", flags | O_CLOEXEC)
            let saved = errno
            close(dir)
            errno = saved
            return fd
        }
        for (i, part) in parts.enumerated() {
            let last = i == parts.count - 1
            let how = last ? flags | O_NOFOLLOW | O_CLOEXEC : O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
            let fd = part.withCString { openat(dir, $0, how, mode) }
            let saved = errno
            close(dir)
            errno = saved
            guard fd >= 0 else { return -1 }
            dir = fd
        }
        return dir
    }

    /// The entry names of an open folder (without . and ..); takes over `fd`.
    static func names(_ fd: Int32) -> [String]? {
        guard let d = fdopendir(fd) else {
            close(fd)
            return nil
        }
        defer { closedir(d) }
        var out: [String] = []
        while let e = readdir(d) {
            let name = withUnsafePointer(to: &e.pointee.d_name) {
                $0.withMemoryRebound(to: CChar.self, capacity: 256) { String(cString: $0) }
            }
            if name != "." && name != ".." { out.append(name) }
        }
        return out
    }

    private static func sysOpen(_ path: String, _ flags: Int32) -> Int32 {
        #if canImport(Darwin)
        return Darwin.open(path, flags)
        #else
        return Glibc.open(path, flags)
        #endif
    }
}
