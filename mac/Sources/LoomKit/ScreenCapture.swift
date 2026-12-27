import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// FT22-03 「截图发给当前 Agent…」: the shell runs macOS `screencapture` in
/// interactive mode (the user drags a region, Space picks a window, Esc
/// cancels), reads the PNG it wrote and removes it again. Foundation only, so
/// the run, the cleanup and every outcome are tested on Linux with a fake tool.
public enum ScreenCapture {
    public static let tool = URL(fileURLWithPath: "/usr/sbin/screencapture")
    /// The page pastes images up to this size (`pasteImage`).
    public static let maxBytes = ClipboardImage.maxBytes

    public enum Outcome: Equatable {
        case image(Data)
        /// Esc, or nothing selected: the tool wrote no file.
        case cancelled
        case tooLarge
        case failed(String)
    }

    /// `-i` interactive, `-x` no sound, `-t png`, then the output file. Passed
    /// as an argument vector, never through a shell.
    public static func arguments(output: URL) -> [String] { ["-i", "-x", "-t", "png", output.path] }

    /// Runs `tool` into a fresh private directory under `directory` and
    /// removes that directory whatever happens.
    public static func run(tool: URL = tool, directory: URL = FileManager.default.temporaryDirectory) async -> Outcome {
        if Task.isCancelled { return .cancelled }
        let fm = FileManager.default
        let dir = directory.appendingPathComponent("argo-shot-\(UUID().uuidString)", isDirectory: true)
        do {
            try fm.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        } catch {
            return .failed("无法创建临时目录：\(error.localizedDescription)")
        }
        defer { try? fm.removeItem(at: dir) }
        let output = dir.appendingPathComponent("shot.png")
        let process = Process()
        process.executableURL = tool
        process.arguments = arguments(output: output)
        process.standardInput = FileHandle.nullDevice
        process.standardOutput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice
        let box = CaptureProcessBox(dir: dir)
        let launchResult: CaptureProcessBox.LaunchResult = await withTaskCancellationHandler {
            await withCheckedContinuation { done in
                let status = box.launch(process) {
                    done.resume(returning: .launched)
                }
                if status != .launched {
                    done.resume(returning: status)
                }
            }
        } onCancel: {
            box.cancel()
        }
        switch launchResult {
        case .cancelled:
            return .cancelled
        case .failed:
            return .failed("无法启动 screencapture")
        case .launched:
            if box.wasCancelled || Task.isCancelled { return .cancelled }
        }
        // Esc exits without a file; a file is the user's selection whatever
        // the exit status says.
        guard let size = ((try? fm.attributesOfItem(atPath: output.path))?[.size] as? NSNumber)?.intValue, size > 0 else { return .cancelled }
        if size > maxBytes { return .tooLarge }
        guard let data = fm.contents(atPath: output.path) else { return .failed("读不到截图文件") }
        return .image(data)
    }
}

/// Lock-protected handle for an in-flight `screencapture` child process so
/// Swift Task cancellation immediately terminates the child and removes its
/// temporary staging directory without racing `process.run()`.
private final class CaptureProcessBox: @unchecked Sendable {
    enum LaunchResult {
        case launched
        case cancelled
        case failed
    }

    private let lock = NSLock()
    private var cancelled = false
    private var finished = false
    private var process: Process?
    private let dir: URL

    init(dir: URL) {
        self.dir = dir
    }

    var wasCancelled: Bool {
        lock.lock()
        defer { lock.unlock() }
        return cancelled
    }

    private var isFinished: Bool {
        lock.lock()
        defer { lock.unlock() }
        return finished
    }

    func launch(_ process: Process, onTerminate: @escaping @Sendable () -> Void) -> LaunchResult {
        lock.lock()
        if cancelled {
            lock.unlock()
            try? FileManager.default.removeItem(at: dir)
            return .cancelled
        }
        process.terminationHandler = { [weak self] _ in
            self?.markFinished()
            onTerminate()
        }
        do {
            try process.run()
        } catch {
            process.terminationHandler = nil
            finished = true
            lock.unlock()
            return .failed
        }
        self.process = process
        lock.unlock()
        return .launched
    }

    private func markFinished() {
        lock.lock()
        finished = true
        let proc = process
        process = nil
        lock.unlock()
        proc?.terminationHandler = nil
    }

    func cancel() {
        lock.lock()
        cancelled = true
        let proc = finished ? nil : process
        process = nil
        lock.unlock()
        if let proc {
            let pid = proc.processIdentifier
            if proc.isRunning {
                proc.terminate()
                if pid > 1 {
                    DispatchQueue.global().asyncAfter(deadline: .now() + 0.5) { [weak self] in
                        guard let self, !self.isFinished, proc.isRunning else { return }
                        _ = kill(pid, SIGKILL)
                    }
                }
            }
        }
        try? FileManager.default.removeItem(at: dir)
    }
}

/// What a capture request does about the Screen Recording permission. macOS
/// shows its own prompt once (`request`); after that the shell opens the
/// privacy pane instead of asking again.
public enum ScreenCapturePermission: Equatable {
    case capture, request, openSettings

    public static let askedKey = "loom.screenCapture.asked"
    public static let settingsURL = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture")!

    public static func next(granted: Bool, asked: Bool) -> ScreenCapturePermission {
        granted ? .capture : (asked ? .openSettings : .request)
    }
}

extension NativeBridge {
    /// Answer to the page's `{type:"screenCapture", id}`: exactly one of `png`
    /// (base64), `cancelled`, `tooLarge`, `failed`, `denied`, `busy`.
    public enum ScreenCaptureAnswer: Equatable {
        case outcome(ScreenCapture.Outcome)
        case denied
        case busy
    }

    public static func screenCapture(id: Int, _ answer: ScreenCaptureAnswer) -> String {
        var fields: [String: Any] = ["type": "screenCapture", "id": id]
        switch answer {
        case .outcome(.image(let png)): fields["png"] = png.base64EncodedString()
        case .outcome(.cancelled): fields["cancelled"] = true
        case .outcome(.tooLarge): fields["tooLarge"] = true
        case .outcome(.failed(let message)): fields["failed"] = String(message.prefix(300))
        case .denied: fields["denied"] = true
        case .busy: fields["busy"] = true
        }
        let data = (try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]))
            ?? Data("{\"type\":\"screenCapture\",\"id\":\(id),\"failed\":\"内部错误\"}".utf8)
        return script(String(decoding: data, as: UTF8.self))
    }
}
