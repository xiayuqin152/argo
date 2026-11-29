#!/usr/bin/env python3
"""Run D41 fault-injection checks in a tar copy inside this worktree.

Invoke through /tmp/argo-feedback-20261101/sandbox.sh. No mutation is applied
to the source checkout; each copied file is restored before the next case.
Only assertion failures count as killed mutants, not build errors/timeouts.
"""

import argparse
import json
import subprocess
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
D = "internal/desktop/"
CASES = []


def case(name, file, old, new, test, package="./internal/desktop", extra=()):
    CASES.append((name, file, old, new, test, package, extra))


case("remote_namespace", "internal/server/server.go", "if desktop.IsPath(r.URL.Path) {", "if false && desktop.IsPath(r.URL.Path) {", "TestDesktopNamespaceIsAbsentFromRemoteServe", "./internal/server")
case("local_serve_wiring", "cmd/loomd/serve.go", "newServer = server.NewLocal", "newServer = server.New", "TestDesktopNamespaceFollowsServeMode", "./cmd/loomd")
case("local_in_process_path", D+"desktop.go", 'request.URL.Path = "/api" + rest', 'request.URL.Path = "/api/health"', "TestSelfAndExplicitLocalRoute")
case("native_bearer_only", D+"register.go", 'if !sameToken(strings.TrimSpace(token), d.o.Token) || r.URL.Query().Has("t") {', 'if false && (!sameToken(strings.TrimSpace(token), d.o.Token) || r.URL.Query().Has("t")) {', "TestRegistrationRequiresNativeBearer")
case("literal_loopback", D+"desktop.go", 'host != "127.0.0.1"', '(false && host != "127.0.0.1")', "TestRegistrationRequiresNativeBearer")
case("uuid_identity", D+"register.go", 'if !uuid.MatchString(m.HostID) {', 'if false && !uuid.MatchString(m.HostID) {', "TestRegistrationRequiresNativeBearer")
case("public_directory_no_token", D+"proxy.go", 'Name: rt.name, Kind:', 'Name: rt.bearer, Kind:', "TestRemoteRoutingHeadersAndBusinessErrors")
case("no_local_fallback", D+"desktop.go", 'rt := d.hosts[id]', 'rt := d.hosts[d.localID]', "TestRemoteRoutingHeadersAndBusinessErrors")
case("cookie_stripping", D+"proxy.go", 'lower == "cookie" || lower == "authorization"', '(false && lower == "cookie") || lower == "authorization"', "TestRemoteRoutingHeadersAndBusinessErrors")
case("forwarded_stripping", D+"proxy.go", 'stripCredentials(pr.Out)', 'stripCredentials(pr.Out)\n\t\t\tpr.Out.Header.Set("Forwarded", pr.In.Header.Get("Forwarded"))', "TestRemoteRoutingHeadersAndBusinessErrors")
case("x_forwarded_stripping", D+"proxy.go", 'strings.HasPrefix(lower, "x-forwarded-")', '(false && strings.HasPrefix(lower, "x-forwarded-"))', "TestRemoteRoutingHeadersAndBusinessErrors")
case("target_bearer", D+"proxy.go", 'pr.Out.Header.Set("Authorization", "Bearer "+bearer)', 'pr.Out.Header.Set("Authorization", "Bearer "+bearer[:0]+strings.TrimPrefix(pr.In.Header.Get("Authorization"), "Bearer "))', "TestRemoteRoutingHeadersAndBusinessErrors")
case("target_host", D+"proxy.go", 'pr.Out.Host = address', 'pr.Out.Host = pr.In.Host', "TestRemoteRoutingHeadersAndBusinessErrors")
case("target_origin", D+"proxy.go", 'pr.Out.Header.Set("Origin", "http://"+address)', 'pr.Out.Header.Set("Origin", pr.In.Header.Get("Origin"))', "TestRemoteRoutingHeadersAndBusinessErrors")
case("query_token_stripping", D+"proxy.go", 'q := r.URL.Query()\n\tq.Del("t")', 'q := r.URL.Query()\n\tq.Del("unused")', "TestRemoteRoutingHeadersAndBusinessErrors")
case("set_cookie_stripping", D+"proxy.go", 'resp.Header.Del("Set-Cookie")', 'resp.Header.Del("Unused-Set-Cookie")', "TestRemoteRoutingHeadersAndBusinessErrors")
case("absolute_location", D+"proxy.go", 'u.IsAbs() || u.Host != ""', '(false && u.IsAbs()) || (false && u.Host != "")', "TestProxyRedirectsStayWithinHost")
case("cross_host_location", D+"proxy.go", '!strings.HasPrefix(path, "/api/") || IsPath(path)', '!strings.HasPrefix(path, "/api/") || (false && IsPath(path))', "TestProxyRedirectsStayWithinHost")
case("nested_registration_block", D+"desktop.go", 'rest == "/hosts" || strings.HasPrefix(rest, "/hosts/")', '(false && rest == "/hosts") || (false && strings.HasPrefix(rest, "/hosts/"))', "TestRemoteRoutingHeadersAndBusinessErrors")
case("business_error_passthrough", D+"proxy.go", 'ModifyResponse: func(resp *http.Response) error {', 'ModifyResponse: func(resp *http.Response) error {\n\t\t\tif resp.StatusCode >= 400 { return errors.New("business error rewritten") }', "TestRemoteRoutingHeadersAndBusinessErrors")
case("sse_not_buffered", D+"proxy.go", 'ModifyResponse: func(resp *http.Response) error {', 'ModifyResponse: func(resp *http.Response) error {\n\t\t\tif strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") { if _, err := httputil.DumpResponse(resp, true); err != nil { return err } }', "TestSSEAndDownloadFlushBeforeCompletion/sse")
case("immediate_download_flush", D+"proxy.go", 'FlushInterval: -1', 'FlushInterval: 0', "TestSSEAndDownloadFlushBeforeCompletion/download")
case("connection_reuse", D+"proxy.go", 'DisableKeepAlives: false', 'DisableKeepAlives: true', "TestProxyConnectionPoolAndRevocation")
case("bounded_idle_pool", D+"proxy.go", 'MaxIdleConns: 8, MaxIdleConnsPerHost: 8', 'MaxIdleConns: 32, MaxIdleConnsPerHost: 32', "TestProxyIdlePoolIsBounded")
case("idle_connections_tracked", D+"proxy.go", 'return rt.track(conn)', 'return conn, nil', "TestProxyConnectionPoolAndRevocation")
case("no_request_replay", D+"proxy.go", 'if acquisitions.Add(1) > 1 {', 'if false && acquisitions.Add(1) > 1 {', "TestRequestIsNotReplayed")
case("no_zero_write_replay", D+"proxy.go", 'if acquisitions.Add(1) > 1 {', 'if false && acquisitions.Add(1) > 1 {', "TestRequestIsNotReplayedAfterZeroWrite")
case("slow_reads_exempt", D+"timeout.go", 'p := r.URL.Path', 'p := r.URL.Path[:0]', "TestSlowBusinessResponseKeepsLeafStatus")
case("slow_writes_exempt", D+"timeout.go", '(r.Method != http.MethodGet && r.Method != http.MethodHead)', '(false && r.Method != http.MethodGet && r.Method != http.MethodHead)', "TestSlowBusinessResponseKeepsLeafStatus")
case("slow_upload_exempt", D+"proxy.go", 'if slowResponse(r, isEditor) {', 'if false && slowResponse(r, isEditor) {', "TestSlowUploadAndHandshake")
case("slow_editor_exempt", D+"timeout.go", 'if editor ||', 'if (false && editor) ||', "TestSlowEditorColdStart")
case("no_transport_header_deadline", D+"proxy.go", 'Proxy: nil, DisableKeepAlives: false,', 'Proxy: nil, DisableKeepAlives: false, ResponseHeaderTimeout: d.o.Timeout,', "TestSlowBusinessResponseKeepsLeafStatus")
case("fast_headers_not_exempt", D+"proxy.go", 'if slowResponse(r, isEditor) {', 'if true || slowResponse(r, isEditor) {', "TestOneDeadlineCoversDialAndResponseHeaders")
case("slow_connection_deadline", D+"proxy.go", 'headerTimer := time.AfterFunc(rt.headerTimeout,', 'headerTimer := time.AfterFunc(10*rt.headerTimeout,', "TestSlowAPIStillBoundsConnectionAndCancels")
case("registration_missing_origin", "internal/auth/auth.go", 'if upgrade && origin == "" {', 'if false && upgrade && origin == "" {', "TestRegistrationRequiresExactOrigin")
# Mismatched Origin is checked twice: the outer guard and websocket.Accept.
# Removing both must make the registration test fail; neither alone is a bypass.
case("registration_wrong_origin", "internal/auth/auth.go", 'if origin != "" && origin != "http://"+r.Host {', 'if false && origin != "" && origin != "http://"+r.Host {', "TestRegistrationRequiresExactOrigin", extra=[(D+"register.go", 'websocket.Accept(w, r, nil)', 'websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})')])
case("unreachable_error", D+"proxy.go", '502, "host_unreachable", "无法连接目标宿主"', '500, "host_unreachable", "无法连接目标宿主"', "TestHostErrorsNeverFallBack")
case("timeout_error", D+"proxy.go", '504, "host_timeout", "目标宿主响应超时"', '502, "host_timeout", "目标宿主响应超时"', "TestHostErrorsNeverFallBack")
case("one_attempt_deadline", D+"proxy.go", 'headerTimer := time.AfterFunc(rt.headerTimeout,', 'headerTimer := time.AfterFunc(2*rt.headerTimeout,', "TestOneDeadlineCoversDialAndResponseHeaders")
case("stream_has_no_total_deadline", D+"proxy.go", 'ModifyResponse: func(resp *http.Response) error {\n\t\t\theaderTimer.Stop()', 'ModifyResponse: func(resp *http.Response) error {\n\t\t\t/* keep deadline active during streaming */', "TestStreamOutlivesHeaderDeadline")
case("offline_error", D+"desktop.go", 'if !rt.online() {\n\t\tfail(w, 503, id, "host_offline",', 'if !rt.online() {\n\t\tfail(w, 502, id, "host_offline",', "TestHostErrorsNeverFallBack")
case("disconnect_removes_routes", D+"register.go", 'delete(d.hosts, id)', '/* keep stale registration */', "TestDisconnectRevokesStreamsAndOldPort")
case("disconnect_closes_streams", D+"register.go", 'if rt.owner == s {\n\t\t\trt.close()', 'if rt.owner == s {\n\t\t\t/* skip stream revocation */', "TestDisconnectRevokesStreamsAndOldPort")
case("session_ownership", D+"register.go", 'if old != nil && old.owner != s {', 'if false && old != nil && old.owner != s {', "TestNativeSessionOwnership")
case("local_declaration_first", D+"register.go", '} else if d.localID == "" || d.localID == m.HostID {', '} else if false && (d.localID == "" || d.localID == m.HostID) {', "TestNativeSessionOwnership")
case("editor_path_only", D+"editor.go", 'if !strings.HasPrefix(r.URL.Path, "/vscode/") || path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/") {', 'if false && (!strings.HasPrefix(r.URL.Path, "/vscode/") || path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/")) {', "TestEditorOriginIsolationAndFraming")
case("editor_exact_host", D+"editor.go", 'if r.Host != ed.host {', 'if false && r.Host != ed.host {', "TestEditorOriginIsolationAndFraming")
case("editor_exact_origin", D+"editor.go", 'if len(origins) > 1 || (origin != "" && origin != ed.origin) ||\n\t\t(origin == "" && (upgrade || (r.Method != http.MethodGet && r.Method != http.MethodHead))) {', 'if false && (len(origins) > 1 || (origin != "" && origin != ed.origin) ||\n\t\t(origin == "" && (upgrade || (r.Method != http.MethodGet && r.Method != http.MethodHead)))) {', "TestEditorOriginIsolationAndFraming")
case("editor_cookie_required", D+"editor.go", 'if err != nil || !time.Now().Before(expires) || !sameToken(cookie.Value, token) || r.URL.Query().Has("t") {', 'if false && (err != nil || !time.Now().Before(expires) || !sameToken(cookie.Value, token) || r.URL.Query().Has("t")) {', "TestEditorOriginIsolationAndFraming")
case("editor_cookie_expiry", D+"editor.go", '!time.Now().Before(expires)', '(false && !time.Now().Before(expires))', "TestEditorExpiryAndRenewal")
case("editor_independent_cookie", D+"editor.go", 'ed.token = hex.EncodeToString(raw[:])', 'ed.token = hex.EncodeToString(raw[:])\n\t\ted.token = d.o.Token', "TestEditorOriginIsolationAndFraming")
case("editor_cookie_native_only", D+"desktop.go", 'writeJSON(w, 200, info)', 'writeJSON(w, 200, map[string]any{"origin": info.Origin, "cookie": rt.editor.token})', "TestEditorOriginIsolationAndFraming")
case("editor_no_conflicting_xfo", D+"editor.go", 'headers.Del("X-Frame-Options")', 'headers.Del("Unused-X-Frame-Options")', "TestEditorOriginIsolationAndFraming")
case("editor_exact_ancestors", D+"editor.go", '!strings.EqualFold(fields[0], "frame-ancestors")', '(true || !strings.EqualFold(fields[0], "frame-ancestors"))', "TestEditorOriginIsolationAndFraming")
case("editor_other_csp_preserved", D+"editor.go", 'directives = append(directives, strings.TrimSpace(directive))', 'directives = append(directives, "default-src \'none\'")', "TestEditorOriginIsolationAndFraming")
case("editor_listener_teardown", D+"proxy.go", 'if ed != nil {\n\t\ted.close()\n\t}', 'if false && ed != nil {\n\t\ted.close()\n\t}', "TestRegistrationDisconnectClosesEditor")
case("local_csp_editor_frames", "internal/server/static.go", 'if s.desktop {', 'if false && s.desktop {', "TestLocalDesktopIntegrationAndCSP", "./internal/server")
case("main_rejects_editor_cookie", "internal/auth/auth.go", 'session := g.valid(cookie)', 'session := cookie != ""', "TestEditorOriginIsolationAndFraming")


def raw_frame_case(name, condition, change):
    wrapper = """
type mutationConn struct { net.Conn }
func (c *mutationConn) Read(b []byte) (int, error) {
    n, err := c.Conn.Read(b)
    if CONDITION { CHANGE }
    return n, err
}
""".replace("CONDITION", condition).replace("CHANGE", change)
    case(name, D+"proxy.go", 'return rt.track(conn)', 'return rt.track(&mutationConn{Conn: conn})', "TestProxyBinaryWebSocketAndCloseCode")
    return name, wrapper


APPEND = dict([
    raw_frame_case("binary_frames_verbatim", 'n >= 3 && b[0] == 0x82', 'b[n-1] ^= 1'),
    raw_frame_case("close_code_verbatim", 'n >= 4 && b[0] == 0x88 && b[2] == 0x0f && b[3] == 0xa1', 'b[3] = 0xa0'),
])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--work-dir", required=True)
    args = parser.parse_args()
    work = Path(args.work_dir).resolve()
    if not work.is_relative_to(ROOT) or work == ROOT:
        parser.error("--work-dir must be a new directory inside this worktree")
    work.mkdir(parents=True, exist_ok=False)
    archive, copy = work/"source.tar", work/"source"
    copy.mkdir()
    paths = subprocess.check_output(["git", "ls-files", "-co", "--exclude-standard", "-z", "--", ".", ":(exclude).p1-go-validation"], cwd=ROOT).split(b"\0")
    paths = [p for p in paths if p and not p.startswith(b".p1-go-validation/") and not (ROOT/p.decode()).resolve().is_relative_to(work)]
    subprocess.run(["tar", "-cf", str(archive), "--null", "-T", "-"], cwd=ROOT, input=b"\0".join(paths)+b"\0", check=True)
    subprocess.run(["tar", "-xf", str(archive), "-C", str(copy)], check=True)

    def run(label, package, test):
        log = work/(label+".log")
        cmd = ["go", "test", "-count=1", "-timeout=25s", package, "-run", "^"+test+"$"]
        with log.open("w") as out:
            result = subprocess.run(cmd, cwd=copy, stdout=out, stderr=subprocess.STDOUT, timeout=40)
        return result.returncode, log.read_text()

    tests = "Test(SelfAndExplicit.*|Registration.*|RemoteRouting.*|Proxy.*|SSE.*|HostErrors.*|Disconnect.*|ConcurrentRouting.*|RequestIsNot.*|Editor.*|NativeSession.*|Desktop.*|LocalDesktop.*|OneDeadline.*|StreamOutlives.*|Slow.*)"
    baseline = work/"baseline.log"
    with baseline.open("w") as out:
        result = subprocess.run(["go", "test", "-count=1", "./internal/desktop", "./internal/server", "./cmd/loomd", "-run", "^"+tests+"$"], cwd=copy, stdout=out, stderr=subprocess.STDOUT, timeout=120)
    if result.returncode:
        raise SystemExit("tar-copy baseline failed: " + str(baseline))
    files = {file for _, file, *_ in CASES}
    files.update(file for *_, extra in CASES for file, _, _ in extra)
    originals = {file: (copy/file).read_text() for file in files}
    results = []
    for name, file, old, new, test, package, extra in CASES:
        changes = [(file, old, new), *extra]
        for changed, before, _ in changes:
            if originals[changed].count(before) != 1:
                raise SystemExit(f"mutation {name}: expected one source match in {changed}, got {originals[changed].count(before)}")
        try:
            for changed, before, after in changes:
                (copy/changed).write_text(originals[changed].replace(before, after)+APPEND.get(name, ""))
            code, output = run(name, package, test)
            verdict = "killed" if code != 0 and "--- FAIL:" in output and "[build failed]" not in output and "panic: test timed out" not in output else "SURVIVED_OR_INVALID"
            results.append({"mutation": name, "file": file, "test": test, "exit": code, "result": verdict})
            print(f"{name}: {verdict}", flush=True)
        finally:
            for changed, _, _ in changes:
                (copy/changed).write_text(originals[changed])
    (work/"results.json").write_text(json.dumps(results, ensure_ascii=False, indent=2)+"\n")
    failed = [r for r in results if r["result"] != "killed"]
    print(f"mutations: {len(results)-len(failed)}/{len(results)} killed; copy restored; results: {work/'results.json'}", flush=True)
    raise SystemExit(bool(failed))


if __name__ == "__main__":
    main()
