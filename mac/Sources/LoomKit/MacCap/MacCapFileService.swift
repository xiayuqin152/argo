import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// `loomd mac fs …` on the Mac (L0: no GUI). Every path goes through
/// `MacCapFilePolicy`; the resolved path is then opened one component at a
/// time with O_NOFOLLOW (`MacCapNoFollow`), so a symlink swapped in after the
/// check — at the last component or any folder above it (SEC-L4) — is not followed. There is no delete; overwriting an
/// existing file needs an explicit `overwrite: true` and is audited as such.
///
/// One service lives for one host connection: `fs.write` chunks are collected
/// by upload id there, so a new connection cannot inherit or complete another
/// connection's partial file.
public final class MacCapFileService: @unchecked Sendable {
    private struct Owner: Equatable {
        let caller: String
        let run: String?
        let terminal: String?
    }

    private final class Upload {
        let id: String
        let epoch: Int
        let rawPath: String
        let path: String
        let dirPath: String
        let targetName: String
        let dirDev: UInt64
        let dirIno: UInt64
        let total: Int
        let overwrite: Bool
        let owner: Owner
        let existingMode: mode_t?
        let tempName: String
        var dirFD: Int32
        var fd: Int32
        var received: Int
        var lastUsed: Date

        init(id: String, epoch: Int, rawPath: String, path: String, dirPath: String, targetName: String,
             dirDev: UInt64, dirIno: UInt64, total: Int, overwrite: Bool, owner: Owner,
             existingMode: mode_t?, tempName: String, dirFD: Int32, fd: Int32) {
            self.id = id
            self.epoch = epoch
            self.rawPath = rawPath
            self.path = path
            self.dirPath = dirPath
            self.targetName = targetName
            self.dirDev = dirDev
            self.dirIno = dirIno
            self.total = total
            self.overwrite = overwrite
            self.owner = owner
            self.existingMode = existingMode
            self.tempName = tempName
            self.dirFD = dirFD
            self.fd = fd
            self.received = 0
            self.lastUsed = Date()
        }
    }

    private let lock = NSLock()
    private let epochLock = NSLock()
    private let cleanupQueue = DispatchQueue(label: "loom.maccap.file-cleanup", qos: .utility)
    private var idleTimer: DispatchSourceTimer?
    private var epoch = 0
    private var uploads: [String: Upload] = [:]

    public init() {}

    public var currentEpoch: Int {
        epochLock.lock()
        defer { epochLock.unlock() }
        return epoch
    }

    public func run(_ op: String, _ r: MacCapRequest, policy: MacCapFilePolicy,
                    epoch: Int? = nil) throws -> [String: Any] {
        switch op {
        case "fs.ls": return try list(r.requiredString("path"), policy: policy)
        case "fs.stat": return try stat(r.requiredString("path"), policy: policy)
        case "fs.read":
            return try read(r.requiredString("path"), offset: r.int("offset") ?? 0, length: r.int("length"), policy: policy)
        case "fs.write":
            let owner = Owner(caller: r.caller, run: r.run, terminal: r.terminal)
            let writeEpoch = epoch ?? currentEpoch
            let upload = r.string("upload")
            func malformed(_ message: String) -> MacCapError {
                let error = MacCapError.usage(message)
                guard let upload, !upload.isEmpty else { return error }
                return rejectMalformed(upload, owner, writeEpoch, error)
            }
            guard let path = r.string("path"), !path.isEmpty else { throw malformed("缺少参数 path") }
            guard let encoded = r.string("data") else { throw malformed("缺少参数 data（base64）") }
            guard let offset = r.int("offset") else { throw malformed("缺少参数 offset") }
            guard let total = r.int("total") else { throw malformed("缺少参数 total") }
            guard let upload, !upload.isEmpty else { throw MacCapError.usage("缺少参数 upload") }
            return try write(path, base64: encoded, offset: offset, total: total,
                             upload: upload, overwrite: r.bool("overwrite"), owner: owner,
                             policy: policy, epoch: writeEpoch)
        case "fs.find":
            return try find(r.requiredString("path"), name: r.string("name") ?? "*",
                            maxDepth: r.int("maxDepth") ?? 6, maxResults: r.int("maxResults") ?? 200,
                            policy: policy)
        default: throw MacCapError.usage("不支持的文件命令：\(op)")
        }
    }

    /// Runs between the policy check and the open; tests swap a folder for a
    /// symlink here to reproduce the race (SEC-L4).
    var afterResolve: ((String) -> Void)?

    /// Tests can overwrite the open file between its initial stat and read.
    var testBeforeRead: (() throws -> Void)?

    public func list(_ raw: String, policy: MacCapFilePolicy) throws -> [String: Any] {
        let dir = try policy.resolve(raw)
        guard kind(dir) == "dir" else { throw MacCapError.usage("不是文件夹：\(raw)") }
        afterResolve?(dir)
        let fd = MacCapNoFollow.open(dir, O_RDONLY | O_DIRECTORY)
        guard fd >= 0 else { throw posix("打开文件夹", raw) }
        let dirFD = fcntl(fd, F_DUPFD_CLOEXEC, Int32(0))
        defer { if dirFD >= 0 { close(dirFD) } }
        guard let names = MacCapNoFollow.names(fd)?.sorted() else {
            let error = posix("读取文件夹", raw)
            throw error
        }
        var entries: [[String: Any]] = []
        var hidden = 0
        for name in names {
            let path = dir == "/" ? "/" + name : dir + "/" + name
            // Excluded entries are not even listed by name.
            if policy.excluded(path) != nil { hidden += 1; continue }
            if entries.count >= MacCapLimits.maxListEntries { break }
            entries.append(entry(name: name, path: path, stat: statEntry(name: name, path: path, dirFD: dirFD)))
        }
        return ["path": dir, "entries": entries, "truncated": entries.count + hidden < names.count, "hidden": hidden]
    }

    public func stat(_ raw: String, policy: MacCapFilePolicy) throws -> [String: Any] {
        let path = try policy.resolve(raw)
        var out = entry(name: (path as NSString).lastPathComponent, path: path)
        out["path"] = path
        return out
    }

    public func read(_ raw: String, offset: Int, length: Int?, policy: MacCapFilePolicy) throws -> [String: Any] {
        let path = try policy.resolve(raw)
        let want = min(length ?? MacCapLimits.maxFileRead, MacCapLimits.maxFileRead)
        guard offset >= 0, want >= 0 else { throw MacCapError.usage("offset/length 不能为负") }
        // O_NONBLOCK makes open() of a FIFO return at once instead of waiting
        // for a writer; the S_ISREG check below then rejects it. It has no
        // effect on regular files. The other opens in this file are a
        // directory (O_DIRECTORY fails on a FIFO) and a fresh temp file
        // (O_CREAT|O_EXCL), neither of which can block.
        afterResolve?(path)
        let fd = MacCapNoFollow.open(path, O_RDONLY | O_NONBLOCK)
        guard fd >= 0 else { throw posix("打开", raw) }
        defer { close(fd) }
        let (size, version) = try regularFileInfo(fd, raw)
        let remaining = offset < size ? size - offset : 0
        let toRead = min(want, remaining)
        if toRead > 0, offset > 0 {
            guard lseek(fd, off_t(offset), SEEK_SET) >= 0 else { throw posix("定位", raw) }
        }
        var data = Data(count: toRead)
        var done = 0
        try testBeforeRead?()
        while done < toRead {
            let n = data.withUnsafeMutableBytes { buf in
                Glue.read(fd, buf.baseAddress!.advanced(by: done), toRead - done)
            }
            if n < 0 { if errno == EINTR { continue }; throw posix("读取", raw) }
            if n == 0 { break }
            done += n
        }
        // A write after the initial fstat can otherwise label new bytes with
        // the old version, even on the last (or only) chunk of the file.
        if toRead > 0, try regularFileInfo(fd, raw) != (size, version) {
            throw MacCapError(.failed, "文件在读取过程中变了，请重试")
        }
        data.count = done
        return ["path": path, "data": data.base64EncodedString(), "offset": offset, "size": size,
                "version": version, "eof": offset + done >= size]
    }

    /// Collects one upload by id. Chunks are written to a private temp file in
    /// the resolved target directory; only the last exact chunk atomically
    /// publishes the target. No whole-file buffer is kept in memory.
    private func write(_ raw: String, base64: String, offset: Int, total: Int,
                       upload id: String, overwrite: Bool, owner: Owner,
                       policy: MacCapFilePolicy, epoch: Int) throws -> [String: Any] {
        guard Self.validUploadID(id) else { throw MacCapError.usage("upload id 不合法") }
        guard base64.utf8.count <= (MacCapLimits.maxFileChunk / 3 + 1) * 4 + 4,
              let data = Data(base64Encoded: base64) else {
            throw rejectMalformed(id, owner, epoch,
                                  MacCapError.usage("data 不是合法 base64，或超过 \(MacCapLimits.maxFileChunk >> 20) MiB"))
        }
        guard data.count <= MacCapLimits.maxFileChunk else {
            throw rejectMalformed(id, owner, epoch,
                                  MacCapError(.tooLarge, "每段写入超过 \(MacCapLimits.maxFileChunk >> 20) MiB"))
        }
        guard total >= 0, total <= MacCapLimits.maxFileWrite else {
            throw rejectMalformed(id, owner, epoch,
                                  MacCapError(.tooLarge, "写入内容超过 \(MacCapLimits.maxFileWrite >> 20) MiB"))
        }
        guard offset >= 0, offset <= total, offset + data.count <= total else {
            throw rejectMalformed(id, owner, epoch, MacCapError.usage("分段超出 total"))
        }
        guard !(data.isEmpty && offset != total) else {
            throw rejectMalformed(id, owner, epoch, MacCapError.usage("空分段只能是最后一段"))
        }

        lock.lock()
        defer { lock.unlock() }
        pruneExpiredLocked()
        pruneOldEpochLocked(epoch)
        if Task.isCancelled || !isCurrent(epoch) {
            if let existing = uploads[id], existing.owner == owner, existing.epoch == epoch {
                cleanupLocked(existing)
            }
            throw MacCapError(.aborted, "文件上传已取消或连接已重连")
        }

        let upload: Upload
        if let existing = uploads[id] {
            guard existing.owner == owner else {
                throw MacCapError.usage("upload \(id) 属于另一个 caller")
            }
            guard existing.epoch == epoch else {
                throw MacCapError(.aborted, "旧连接的文件上传不能作用于新连接")
            }
            guard existing.rawPath == raw, existing.total == total,
                  existing.overwrite == overwrite else {
                cleanupLocked(existing)
                throw MacCapError.usage("upload \(id) 已绑定到另一组 path/total/overwrite")
            }
            guard offset == existing.received else {
                cleanupLocked(existing)
                throw MacCapError.usage("上传分段顺序错误：期望 offset \(existing.received)，收到 \(offset)")
            }
            do { try validateScopeLocked(existing, policy: policy) }
            catch {
                cleanupLocked(existing)
                throw error
            }
            upload = existing
        } else {
            guard offset == 0 else { throw MacCapError.usage("上传分段必须从 offset 0 开始") }
            guard uploads.count < MacCapLimits.maxUploads else {
                throw MacCapError(.tooLarge, "同时进行的文件上传过多（最多 \(MacCapLimits.maxUploads) 个）")
            }
            upload = try createLocked(id: id, raw: raw, total: total, overwrite: overwrite, owner: owner,
                                      policy: policy, epoch: epoch)
            uploads[id] = upload
            scheduleIdleCleanupLocked()
        }

        if Task.isCancelled || !isCurrent(epoch) {
            cleanupLocked(upload)
            throw MacCapError(.aborted, "文件上传已取消或连接已重连")
        }
        do {
            try writeAll(data, to: upload.fd, raw: raw)
        } catch {
            cleanupLocked(upload)
            throw error
        }
        if Task.isCancelled || !isCurrent(epoch) {
            cleanupLocked(upload)
            throw MacCapError(.aborted, "文件上传已取消或连接已重连")
        }
        upload.received += data.count
        upload.lastUsed = Date()
        if upload.received == upload.total {
            return try finishLocked(upload, policy: policy)
        }
        return ["path": upload.path, "offset": upload.received, "total": upload.total,
                "upload": upload.id, "complete": false]
    }

    /// A malformed follow-up from the owning caller abandons that partial
    /// upload immediately. A different caller cannot delete someone else's
    /// state by guessing an id.
    private func rejectMalformed(_ id: String, _ owner: Owner, _ epoch: Int,
                                 _ error: MacCapError) -> MacCapError {
        lock.lock()
        if let existing = uploads[id], existing.owner == owner, existing.epoch == epoch {
            cleanupLocked(existing)
        }
        lock.unlock()
        return error
    }

    private func createLocked(id: String, raw: String, total: Int, overwrite: Bool, owner: Owner,
                              policy: MacCapFilePolicy, epoch: Int) throws -> Upload {
        let path = try policy.resolve(raw, mustExist: false)
        let dirPath = (path as NSString).deletingLastPathComponent
        var dirStat = Glue.statBuffer()
        guard lstat(dirPath, &dirStat) == 0, (dirStat.st_mode & S_IFMT) == S_IFDIR else {
            throw MacCapError(.notFound, "上级目录不存在或不是文件夹：\(dirPath)")
        }
        afterResolve?(dirPath)
        let dirFD = MacCapNoFollow.open(dirPath, O_RDONLY | O_DIRECTORY)
        guard dirFD >= 0 else { throw posix("打开目录", raw) }
        var opened = Glue.statBuffer()
        guard fstat(dirFD, &opened) == 0, (opened.st_mode & S_IFMT) == S_IFDIR else {
            let error = posix("检查目录", raw)
            close(dirFD)
            throw error
        }
        let targetName = (path as NSString).lastPathComponent
        var target = Glue.statBuffer()
        var existingMode: mode_t?
        let targetFound = targetName.withCString {
            fstatat(dirFD, $0, &target, AT_SYMLINK_NOFOLLOW) == 0
        }
        if targetFound {
            guard (target.st_mode & S_IFMT) == S_IFREG else {
                close(dirFD)
                throw MacCapError.usage("目标已存在且不是普通文件：\(raw)")
            }
            guard overwrite else {
                close(dirFD)
                throw MacCapError(.denied, "文件已存在：\(raw)。覆盖已有文件需要 overwrite: true")
            }
            existingMode = target.st_mode & 0o777
        } else if errno != ENOENT {
            let error = posix("检查", raw)
            close(dirFD)
            throw error
        }
        let tempName = ".loom-write-\(UUID().uuidString).tmp"
        let fd = tempName.withCString {
            openat(dirFD, $0, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0o600)
        }
        guard fd >= 0 else {
            let error = posix("创建", raw)
            close(dirFD)
            throw error
        }
        return Upload(id: id, epoch: epoch, rawPath: raw, path: path, dirPath: dirPath,
                      targetName: targetName, dirDev: UInt64(opened.st_dev), dirIno: UInt64(opened.st_ino),
                      total: total, overwrite: overwrite, owner: owner, existingMode: existingMode,
                      tempName: tempName, dirFD: dirFD, fd: fd)
    }

    /// Aborts every partial upload and advances the connection epoch. The
    /// cleanup runs off the caller (often MainActor) and cannot block on disk.
    @discardableResult
    public func abortAll() -> Task<Void, Never> {
        let next = bumpEpoch()
        return Task.detached(priority: .utility) {
            self.cleanupBefore(next)
        }
    }

    /// Internal test hook: pause immediately before publication to exercise
    /// cancellation/epoch races deterministically.
    var testBeforePublish: (() -> Void)?

    private func finishLocked(_ upload: Upload, policy: MacCapFilePolicy) throws -> [String: Any] {
        do { try validateScopeLocked(upload, policy: policy) }
        catch {
            cleanupLocked(upload)
            throw error
        }
        if Task.isCancelled || !isCurrent(upload.epoch) {
            cleanupLocked(upload)
            throw MacCapError(.aborted, "文件上传已取消或连接已重连")
        }
        let mode = upload.existingMode ?? 0o644
        guard fchmod(upload.fd, mode) == 0 else {
            let error = posix("写入", upload.rawPath)
            cleanupLocked(upload)
            throw error
        }
        guard fsync(upload.fd) == 0 else {
            let error = posix("写入", upload.rawPath)
            cleanupLocked(upload)
            throw error
        }
        close(upload.fd)
        upload.fd = -1
        testBeforePublish?()

        epochLock.lock()
        if Task.isCancelled || epoch != upload.epoch {
            epochLock.unlock()
            cleanupLocked(upload)
            throw MacCapError(.aborted, "文件上传已取消或连接已重连")
        }
        do { try validateScopeLocked(upload, policy: policy) }
        catch {
            epochLock.unlock()
            cleanupLocked(upload)
            throw error
        }
        var st = Glue.statBuffer()
        var targetExisted = false
        let found = upload.targetName.withCString {
            fstatat(upload.dirFD, $0, &st, AT_SYMLINK_NOFOLLOW) == 0
        }
        if found {
            targetExisted = true
            let type = st.st_mode & S_IFMT
            guard type == S_IFREG || type == S_IFLNK else {
                epochLock.unlock()
                cleanupLocked(upload)
                throw MacCapError.usage("目标已存在且不是普通文件：\(upload.rawPath)")
            }
        } else if errno != ENOENT {
            let error = posix("检查", upload.rawPath)
            epochLock.unlock()
            cleanupLocked(upload)
            throw error
        }

        if !upload.overwrite {
            // linkat is an atomic no-replace publication. If another writer
            // created the target after the first chunk, it wins and is intact.
            let linked = upload.tempName.withCString { temp in
                upload.targetName.withCString { target in
                    linkat(upload.dirFD, temp, upload.dirFD, target, 0)
                }
            }
            guard linked == 0 else {
                let code = errno
                epochLock.unlock()
                cleanupLocked(upload)
                if code == EEXIST {
                    throw MacCapError(.denied, "文件已存在：\(upload.rawPath)。覆盖已有文件需要 overwrite: true")
                }
                throw posix("保存", upload.rawPath)
            }
            _ = upload.tempName.withCString { unlinkat(upload.dirFD, $0, 0) }
        } else {
            let renamed = upload.tempName.withCString { temp in
                upload.targetName.withCString { target in
                    renameat(upload.dirFD, temp, upload.dirFD, target)
                }
            }
            guard renamed == 0 else {
                let error = posix("保存", upload.rawPath)
                epochLock.unlock()
                cleanupLocked(upload)
                throw error
            }
        }
        epochLock.unlock()
        uploads[upload.id] = nil
        close(upload.dirFD)
        upload.dirFD = -1
        rescheduleIdleLocked()
        return ["path": upload.path, "size": upload.total,
                "overwrote": upload.existingMode != nil || targetExisted]
    }

    private func validateScopeLocked(_ upload: Upload, policy: MacCapFilePolicy) throws {
        let current = try policy.resolve(upload.rawPath, mustExist: false)
        guard current == upload.path else {
            throw MacCapError(.denied, "文件目标在写入期间发生变化：\(upload.rawPath)")
        }
        var st = Glue.statBuffer()
        guard lstat(upload.dirPath, &st) == 0, (st.st_mode & S_IFMT) == S_IFDIR,
              UInt64(st.st_dev) == upload.dirDev, UInt64(st.st_ino) == upload.dirIno else {
            throw MacCapError(.denied, "文件目录在写入期间发生变化：\(upload.rawPath)")
        }
    }

    private func bumpEpoch() -> Int {
        epochLock.lock()
        defer { epochLock.unlock() }
        epoch += 1
        return epoch
    }

    private func isCurrent(_ value: Int) -> Bool {
        epochLock.lock()
        defer { epochLock.unlock() }
        return value == epoch
    }

    private func cleanupBefore(_ through: Int) {
        lock.lock()
        var stale: [Upload] = []
        for upload in Array(uploads.values) where upload.epoch < through {
            uploads[upload.id] = nil
            stale.append(upload)
        }
        rescheduleIdleLocked()
        lock.unlock()
        for upload in stale { cleanup(upload) }
    }

    private func pruneOldEpochLocked(_ current: Int) {
        for upload in Array(uploads.values) where upload.epoch < current { cleanupLocked(upload) }
    }

    private func writeAll(_ data: Data, to fd: Int32, raw: String) throws {
        var done = 0
        while done < data.count {
            let n = data.withUnsafeBytes { buf in
                Glue.write(fd, buf.baseAddress!.advanced(by: done), data.count - done)
            }
            if n < 0 { if errno == EINTR { continue }; throw posix("写入", raw) }
            if n == 0 { throw MacCapError(.failed, "写入没有进展：\(raw)") }
            done += n
        }
    }

    private func pruneExpiredLocked(now: Date = Date()) {
        let cutoff = now.addingTimeInterval(-MacCapLimits.uploadIdleTimeout)
        for upload in Array(uploads.values) where upload.lastUsed < cutoff { cleanupLocked(upload) }
        rescheduleIdleLocked()
    }

    /// Internal test entry for the same expiry used by the idle timer.
    func expireIdle(now: Date) {
        lock.lock()
        pruneExpiredLocked(now: now)
        lock.unlock()
    }

    private func scheduleIdleCleanupLocked() {
        guard idleTimer == nil, !uploads.isEmpty else { return }
        let timer = DispatchSource.makeTimerSource(queue: cleanupQueue)
        timer.schedule(deadline: .now() + MacCapLimits.uploadIdleTimeout)
        timer.setEventHandler { [weak self] in
            guard let self else { return }
            self.lock.lock()
            self.idleTimer = nil
            self.pruneExpiredLocked()
            self.lock.unlock()
        }
        idleTimer = timer
        timer.resume()
    }

    private func rescheduleIdleLocked() {
        if uploads.isEmpty {
            idleTimer?.cancel()
            idleTimer = nil
        } else {
            scheduleIdleCleanupLocked()
        }
    }

    private func cleanupLocked(_ upload: Upload) {
        uploads[upload.id] = nil
        cleanup(upload)
        rescheduleIdleLocked()
    }

    private func cleanup(_ upload: Upload) {
        if upload.fd >= 0 {
            close(upload.fd)
            upload.fd = -1
        }
        if upload.dirFD >= 0 {
            _ = upload.tempName.withCString { unlinkat(upload.dirFD, $0, 0) }
            close(upload.dirFD)
            upload.dirFD = -1
        }
    }

    private static func validUploadID(_ id: String) -> Bool {
        guard !id.isEmpty, id.utf8.count <= 64 else { return false }
        return id.utf8.allSatisfy { byte in
            (byte >= 48 && byte <= 57) || (byte >= 65 && byte <= 90)
                || (byte >= 97 && byte <= 122) || byte == 46 || byte == 95 || byte == 45
        }
    }

    public func find(_ raw: String, name pattern: String, maxDepth: Int, maxResults: Int,
                     policy: MacCapFilePolicy) throws -> [String: Any] {
        let start = try policy.resolve(raw)
        guard kind(start) == "dir" else { throw MacCapError.usage("不是文件夹：\(raw)") }
        guard pattern.utf8.count <= 256 else { throw MacCapError.usage("name 太长") }
        let depthLimit = max(0, min(maxDepth, MacCapLimits.maxFindDepth))
        let limit = max(1, min(maxResults, MacCapLimits.maxFindResults))
        let glob = pattern.lowercased()
        let matchAll = glob == "*"
        var results: [[String: Any]] = []
        var visited = 0
        var truncated = false
        // Breadth first, never following symlinked folders.
        var queue: [(String, Int)] = [(start, 0)]
        var head = 0
        glob.withCString { globCStr in
            walk: while head < queue.count {
                let (dir, depth) = queue[head]
                head += 1
                let fd = MacCapNoFollow.open(dir, O_RDONLY | O_DIRECTORY)
                guard fd >= 0 else { continue }
                let dirFD = fcntl(fd, F_DUPFD_CLOEXEC, Int32(0))
                defer { if dirFD >= 0 { close(dirFD) } }
                guard let names = MacCapNoFollow.names(fd) else { continue }
                let canDescend = depth < depthLimit
                for name in names.sorted() {
                    visited += 1
                    if visited > MacCapLimits.maxFindVisited { truncated = true; break walk }
                    let path = dir == "/" ? "/" + name : dir + "/" + name
                    if policy.excluded(path) != nil { continue }
                    let matched = matchAll || name.lowercased().withCString { fnmatch(globCStr, $0, 0) == 0 }
                    if !matched && !canDescend { continue }
                    let st = statEntry(name: name, path: path, dirFD: dirFD)
                    if matched {
                        results.append(entry(name: name, path: path, stat: st))
                        if results.count >= limit { truncated = true; break walk }
                    }
                    if canDescend, let st, (st.st_mode & S_IFMT) == S_IFDIR {
                        queue.append((path, depth + 1))
                    }
                }
            }
        }
        return ["path": start, "results": results, "truncated": truncated]
    }

    // MARK: Helpers

    private func statEntry(name: String, path: String, dirFD: Int32) -> Glue.Stat? {
        var st = Glue.statBuffer()
        let ok: Bool
        if dirFD >= 0 {
            ok = name.withCString { fstatat(dirFD, $0, &st, AT_SYMLINK_NOFOLLOW) == 0 }
        } else {
            ok = lstat(path, &st) == 0
        }
        return ok ? st : nil
    }

    private func entry(name: String, path: String) -> [String: Any] {
        var st = Glue.statBuffer()
        let found = lstat(path, &st) == 0 ? st : nil
        return entry(name: name, path: path, stat: found)
    }

    private func entry(name: String, path: String, stat st: Glue.Stat?) -> [String: Any] {
        var out: [String: Any] = ["name": name, "path": path]
        guard let st else { out["type"] = "unknown"; return out }
        out["type"] = Self.kind(st.st_mode)
        out["size"] = Int(st.st_size)
        out["mtime"] = Int(Glue.fileTimes(st).mtime.tv_sec)
        out["mode"] = String(Int(st.st_mode & 0o7777), radix: 8)
        return out
    }

    private func kind(_ path: String) -> String {
        var st = Glue.statBuffer()
        guard lstat(path, &st) == 0 else { return "unknown" }
        return Self.kind(st.st_mode)
    }

    static func kind(_ mode: mode_t) -> String {
        switch mode & S_IFMT {
        case S_IFREG: return "file"
        case S_IFDIR: return "dir"
        case S_IFLNK: return "link"
        default: return "other"
        }
    }

    private func regularFileInfo(_ fd: Int32, _ raw: String) throws -> (size: Int, version: String) {
        var st = Glue.statBuffer()
        guard fstat(fd, &st) == 0 else { throw posix("读取", raw) }
        guard (st.st_mode & S_IFMT) == S_IFREG else { throw MacCapError.usage("不是普通文件：\(raw)") }
        // Each chunk reopens the path. Identify the descriptor that supplies
        // these bytes even if a rename replaces the path during the read.
        let (mtime, ctime) = Glue.fileTimes(st)
        let version = "\(st.st_dev):\(st.st_ino):\(mtime.tv_sec):\(mtime.tv_nsec):\(ctime.tv_sec):\(ctime.tv_nsec)"
        return (Int(st.st_size), version)
    }

    private func posix(_ what: String, _ raw: String) -> MacCapError {
        let code = errno
        let text = String(cString: strerror(code))
        if code == ENOENT { return MacCapError(.notFound, "\(what)失败（不存在）：\(raw)") }
        if code == ELOOP { return MacCapError(.denied, "\(what)失败：\(raw) 是符号链接") }
        if code == EACCES || code == EPERM {
            return MacCapError(.permission, "\(what)失败（macOS 没有授予 Argo 访问这个位置的权限）：\(raw)")
        }
        return MacCapError(.failed, "\(what)失败：\(raw)：\(text)")
    }
}

/// Small platform differences between Darwin and Glibc.
enum Glue {
    typealias Stat = stat

    static func statBuffer() -> Stat { Stat() }

    static func fileTimes(_ st: Stat) -> (mtime: timespec, ctime: timespec) {
        #if canImport(Darwin)
        return (st.st_mtimespec, st.st_ctimespec)
        #else
        return (st.st_mtim, st.st_ctim)
        #endif
    }

    static func read(_ fd: Int32, _ buf: UnsafeMutableRawPointer, _ count: Int) -> Int {
        #if canImport(Darwin)
        return Darwin.read(fd, buf, count)
        #else
        return Glibc.read(fd, buf, count)
        #endif
    }

    static func write(_ fd: Int32, _ buf: UnsafeRawPointer, _ count: Int) -> Int {
        #if canImport(Darwin)
        return Darwin.write(fd, buf, count)
        #else
        return Glibc.write(fd, buf, count)
        #endif
    }
}
