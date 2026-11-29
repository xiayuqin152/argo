import Foundation

struct BrowserError: Error {
    let code: String
    let message: String
    init(_ code: String, _ message: String) { self.code = code; self.message = message }
}

// PRODUCTION_GATE

@MainActor
final class RecoveryView {
    var crashPending = true
    var commits = 0
    var isLoading = true
}

@MainActor
final class RecoveryProbe {
    let original = RecoveryView()
    var views: [String: RecoveryView] = [:]
    var checks = 0
    var safetyStop = false
    var reloads = 0
    var gateError: String?
    let limit: Int
    let ready: AsyncStream<Void>.Continuation

    init(limit: Int, ready: AsyncStream<Void>.Continuation) {
        self.limit = limit
        self.ready = ready
        views["tab"] = original
    }

    // Bound a broken implementation without running its full 30-second loop.
    // Cancellation must finish before this test-only stop is needed.
    var closed: Bool {
        checks += 1
        if checks > limit { safetyStop = true }
        return safetyStop
    }

    func reloadAfterCrash(_ view: RecoveryView, tellAgent: Bool) {
        reloads += 1
        ready.yield(())
    }

    // PRODUCTION_RECOVERY_METHOD
}

@main
struct RecoveryScenarios {
    @MainActor
    static func scenario(_ name: String) async -> [String: Any] {
        let (stream, ready) = AsyncStream<Void>.makeStream()
        let probe = RecoveryProbe(limit: name.contains("cancel") ? 1000 : 4, ready: ready)
        defer { ready.finish() }
        if name == "not-crashed" { probe.original.crashPending = false }
        let deadline = name == "expired" ? DispatchTime.now().uptimeNanoseconds + 100_000_000 : nil
        let gate = BrowserGate(deadline: deadline) {
            try Task.checkCancellation()
            if let code = probe.gateError { throw BrowserError(code, "fixture revocation") }
        }
        let started = DispatchTime.now().uptimeNanoseconds
        let command = Task { @MainActor () -> String in
            do { try await probe.recoverCrashed("tab", gate: gate); return "" }
            catch is CancellationError { return "cancelled" }
            catch let error as BrowserError { return error.code }
            catch { return "unexpected" }
        }
        if name == "pre-cancelled" {
            command.cancel()
        } else if name != "not-crashed" {
            var messages = stream.makeAsyncIterator()
            _ = await messages.next()
            switch name {
            case "cancelled": command.cancel()
            case "removed": probe.views.removeValue(forKey: "tab")
            case "replaced": probe.views["tab"] = RecoveryView()
            case "revoked": probe.gateError = "control_revoked"
            case "expired": break
            default:
                probe.original.commits += 1
                probe.original.isLoading = false
            }
        }
        let error = await command.value
        let noWork = name == "pre-cancelled" || name == "not-crashed"
        let expectedError = name.contains("cancel") ? "cancelled" : name == "revoked" ? "control_revoked" : name == "expired" ? "timeout" : ""
        let ok = !probe.safetyStop && probe.reloads == (noWork ? 0 : 1) && error == expectedError
        return ["case": name, "ok": ok, "reloads": probe.reloads,
                "error": error,
                "checks": probe.checks, "safetyStop": probe.safetyStop,
                "elapsedMs": Double(DispatchTime.now().uptimeNanoseconds - started) / 1_000_000]
    }

    static func main() async throws {
        for name in ["pre-cancelled", "cancelled", "removed", "replaced", "revoked", "expired", "completed", "not-crashed"] {
            let result = await scenario(name)
            let data = try JSONSerialization.data(withJSONObject: result, options: [.sortedKeys])
            print(String(decoding: data, as: UTF8.self))
        }
    }
}
