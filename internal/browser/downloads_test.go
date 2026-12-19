package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/paths"
)

// Agent downloads (v1.42) over the fake Mac host: the host reports the
// download, then streams the file to POST /api/browser/downloads.
func downloadEnv(t *testing.T) (*brokerEnv, *fakeHost, Tab, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	e := newBrokerEnv(t)
	f := e.dial(t)
	t.Cleanup(func() { f.conn.CloseNow() })
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
	dir, err := paths.BrowserDownloads("w1")
	if err != nil {
		t.Fatal(err)
	}
	return e, f, tab, dir
}

func (e *brokerEnv) postDownload(t *testing.T, epoch, tab, id, name, body string, edit func(*http.Request)) (int, map[string]any) {
	t.Helper()
	q := url.Values{"ws": {"w1"}, "tab": {tab}, "id": {id}, "epoch": {epoch}, "name": {name}}
	req, err := http.NewRequest("POST", e.srv.URL+"/api/browser/downloads?"+q.Encode(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/octet-stream")
	if edit != nil {
		edit(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *brokerEnv) downloads(t *testing.T, args string) map[string]any {
	t.Helper()
	v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "downloads", Args: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func TestAgentDownloadStoredPrivatelyWithItsName(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	// a download the Agent did not cause stays on the Mac: no record
	f.send(map[string]any{"type": "download", "tab": tab.ID, "id": "d0", "name": "user.pdf", "state": "inProgress"})
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d1", "name": "report.csv", "state": "inProgress", "receivedBytes": 3, "totalBytes": 9})
	waitFor(t, func() bool { return len(e.downloads(t, `{}`)["downloads"].([]any)) == 1 })
	got := e.downloads(t, `{}`)["downloads"].([]any)[0].(map[string]any)
	if got["state"] != "downloading" || got["name"] != "report.csv" || got["receivedBytes"] != 3.0 {
		t.Fatalf("in progress %+v", got)
	}

	status, out := e.postDownload(t, f.epoch, tab.ID, "d1", "report.csv", "a,b\n1,2\n", nil)
	want := filepath.Join(dir, tab.ID, "report.csv")
	if status != 200 || out["path"] != want || out["size"] != 8.0 || out["seq"] != 1.0 {
		t.Fatalf("store %d %+v", status, out)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != "a,b\n1,2\n" {
		t.Fatalf("file %q %v", b, err)
	}
	for p, mode := range map[string]os.FileMode{want: 0600, filepath.Dir(want): 0700 | os.ModeDir, dir: 0700 | os.ModeDir} {
		if st, err := os.Stat(p); err != nil || st.Mode() != mode {
			t.Errorf("%s mode %v %v", p, st.Mode(), err)
		}
	}
	// same name again (no progress event first): numbered, never replaced;
	// a hostile name stays one element of the tab directory.
	status, out = e.postDownload(t, f.epoch, tab.ID, "d2", "report.csv", "second", nil)
	if status != 200 || out["path"] != filepath.Join(dir, tab.ID, "report (1).csv") {
		t.Fatalf("clash %d %+v", status, out)
	}
	status, out = e.postDownload(t, f.epoch, tab.ID, "d3", "../../‮evil.sh", "x", nil)
	if status != 200 || out["path"] != filepath.Join(dir, tab.ID, "evil.sh") {
		t.Fatalf("hostile name %d %+v", status, out)
	}
	list := e.downloads(t, `{"since":1}`)
	items := list["downloads"].([]any)
	if len(items) != 2 || list["last"] != 3.0 || items[0].(map[string]any)["state"] != "completed" {
		t.Fatalf("since 1: %+v", list)
	}
	text := Format("downloads", list)
	if !strings.Contains(text, "#2 "+tab.ID+" 已完成 report (1).csv 6 B "+filepath.Join(dir, tab.ID, "report (1).csv")) {
		t.Fatalf("format %q", text)
	}
	if text := Format("downloads", e.downloads(t, `{"since":3}`)); text != "（没有 Agent 下载）\n" {
		t.Fatalf("empty %q", text)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// A write whose page starts a download says so; downloads --wait returns
// when it finished.
func TestAgentDownloadHintAndWait(t *testing.T) {
	e, f, tab, _ := downloadEnv(t)
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "click", Tab: tab.ID, Args: json.RawMessage(`{"ref":"e3"}`)})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d7", "name": "导出.xlsx", "state": "inProgress"})
	f.reply(idOf(t, cmd), map[string]any{"page": map[string]any{"url": "https://a.test/", "title": "A", "navigated": false}})
	v := <-done
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatal(v)
	}
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if text := Format("click", out); !strings.Contains(text, "页面开始下载 导出.xlsx（argo browser downloads --since 0 --wait 30）") {
		t.Fatalf("hint %q", text)
	}

	waited := make(chan map[string]any, 1)
	go func() { waited <- e.downloads(t, `{"wait":10,"since":0}`) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case got := <-waited:
		t.Fatalf("returned while downloading: %+v", got)
	default:
	}
	if status, _ := e.postDownload(t, f.epoch, tab.ID, "d7", "导出.xlsx", "xlsx", nil); status != 200 {
		t.Fatal(status)
	}
	select {
	case got := <-waited:
		items := got["downloads"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["state"] != "completed" || got["timedOut"] != nil {
			t.Fatalf("waited %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not return after the download finished")
	}
	// nothing new: --wait ends after its time, saying so
	got := e.downloads(t, `{"wait":0.2,"since":1}`)
	if got["timedOut"] != true || Format("downloads", got) != "[等待 0.2 秒没有新的下载]\n" {
		t.Fatalf("timeout %+v %q", got, Format("downloads", got))
	}
	// a failure the Mac reports is listed with its reason
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d8", "name": "big.iso", "state": "inProgress"})
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d8", "name": "big.iso", "state": "failed", "error": "超过 200 MiB"})
	got = e.downloads(t, `{"wait":5,"since":1}`)
	if text := Format("downloads", got); !strings.Contains(text, "#2 "+tab.ID+" 失败 big.iso：超过 200 MiB") {
		t.Fatalf("failed %q", text)
	}
	// refused before it started: only the failure arrives
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d9", "name": "huge.iso", "state": "failed", "error": "超过 200 MiB"})
	got = e.downloads(t, `{"wait":5,"since":2}`)
	if text := Format("downloads", got); text != "#3 "+tab.ID+" 失败 huge.iso：超过 200 MiB\n" {
		t.Fatalf("refused %q", text)
	}
}

// After a revoke or a grant for another workspace no Agent download is
// accepted; running ones are failed; another connection's epoch is refused.
func TestAgentDownloadNeedsTheCurrentGrant(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	if status, out := e.postDownload(t, "e_other", tab.ID, "d1", "a.txt", "x", nil); status != 409 || out["code"] != "control_revoked" {
		t.Fatalf("other epoch %d %+v", status, out)
	}
	if status, out := e.postDownload(t, f.epoch, "t999", "d1", "a.txt", "x", nil); status != 404 || out["code"] != "tab_not_found" {
		t.Fatalf("other tab %d %+v", status, out)
	}
	for name, edit := range map[string]func(*http.Request){
		"no bearer":   func(r *http.Request) { r.Header.Del("Authorization") },
		"query token": func(r *http.Request) { r.URL.RawQuery += "&t=" + brokerToken },
	} {
		if status, _ := e.postDownload(t, f.epoch, tab.ID, "d1", "a.txt", "x", edit); status != 401 && status != 403 {
			t.Errorf("%s: %d", name, status)
		}
	}
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d2", "name": "slow.bin", "state": "inProgress"})
	waitFor(t, func() bool { return len(e.downloads(t, `{}`)["downloads"].([]any)) == 1 })
	f.send(map[string]any{"type": "grant", "token": "g_other", "workspace": "w2"})
	f.readType("grantState")
	list := e.downloads(t, `{}`)["downloads"].([]any)
	if d := list[0].(map[string]any); d["state"] != "failed" || !strings.Contains(d["error"].(string), "授权已撤销或已切换 workspace") {
		t.Fatalf("running download after switch %+v", d)
	}
	if status, out := e.postDownload(t, f.epoch, tab.ID, "d3", "late.txt", "x", nil); status != 403 || out["code"] != "control_required" {
		t.Fatalf("after switch %d %+v", status, out)
	}
	f.send(map[string]any{"type": "revoke", "token": "g_other", "reason": "user"})
	f.readType("grantState")
	if status, _ := e.postDownload(t, f.epoch, tab.ID, "d4", "late.txt", "x", nil); status != 403 {
		t.Fatalf("after revoke %d", status)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, tab.ID)); len(entries) != 0 {
		t.Fatalf("files written without a grant: %v", entries)
	}
}

// Size limits: one file over 200 MiB, a workspace over 1 GiB; a body
// shorter than its Content-Length is discarded.
func TestAgentDownloadLimits(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	q := url.Values{"ws": {"w1"}, "tab": {tab.ID}, "id": {"d1"}, "epoch": {f.epoch}, "name": {"huge.bin"}}
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /api/browser/downloads?%s HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", q.Encode(), brokerToken, MaxDownloadFileBytes+1)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second)) // refused from the header alone, before any body
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to an oversized download without its body: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	conn.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), "超过 200 MiB") {
		t.Fatalf("too big %d %s", resp.StatusCode, body)
	}

	if err := paths.PrivateDir(filepath.Join(dir, "t9")); err != nil {
		t.Fatal(err)
	}
	full, err := os.Create(filepath.Join(dir, "t9", "earlier.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := full.Truncate(MaxDownloadTotalBytes - 4); err != nil { // sparse
		t.Fatal(err)
	}
	full.Close()
	status, out := e.postDownload(t, f.epoch, tab.ID, "d2", "five.txt", "12345", nil)
	if status != http.StatusInsufficientStorage || !strings.Contains(fmt.Sprint(out["error"]), "Agent 下载目录已满") {
		t.Fatalf("over the workspace cap %d %+v", status, out)
	}
	if status, _ := e.postDownload(t, f.epoch, tab.ID, "d3", "four.txt", "1234", nil); status != 200 {
		t.Fatalf("at the cap %d", status)
	}

	conn, err = net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	q.Set("id", "d4")
	q.Set("name", "short.txt")
	fmt.Fprintf(conn, "POST /api/browser/downloads?%s HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nContent-Length: 10\r\n\r\nabc", q.Encode(), brokerToken)
	conn.(*net.TCPConn).CloseWrite()
	io.Copy(io.Discard, conn)
	conn.Close()
	waitFor(t, func() bool {
		for _, d := range e.downloads(t, `{"since":3}`)["downloads"].([]any) {
			if d.(map[string]any)["state"] == "failed" {
				return true
			}
		}
		return false
	})
	if _, err := os.Stat(filepath.Join(dir, tab.ID, "short.txt")); !os.IsNotExist(err) {
		t.Fatalf("a short body was kept: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, tab.ID))
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".part-") {
			t.Fatalf("temp file left: %s", en.Name())
		}
	}
}

// Files older than DownloadKeep go when the list is read; a deleted
// workspace's files move into its backup and back on restore (FT15-01).
func TestAgentDownloadCleanup(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	if status, _ := e.postDownload(t, f.epoch, tab.ID, "d1", "keep.txt", "new", nil); status != 200 {
		t.Fatal(status)
	}
	old := filepath.Join(dir, tab.ID, "old.txt")
	if err := os.WriteFile(old, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-DownloadKeep - time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	e.downloads(t, `{}`)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old download kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, tab.ID, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	odd := filepath.Join(dir, tab.ID, "报表*?[1].csv") // glob characters and multibyte: moved as is
	if err := os.WriteFile(odd, []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	if sum, err := e.h.Summary(context.Background(), "w1"); err != nil || sum.Count != 2 || sum.Bytes != 5 {
		t.Fatalf("summary %+v %v", sum, err)
	}
	backup := t.TempDir()
	if err := e.h.BackupData("w1", backup, "b1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("workspace downloads kept: %v", err)
	}
	if got := e.downloads(t, `{}`)["downloads"].([]any); len(got) != 0 {
		t.Fatalf("records kept %+v", got)
	}
	if err := e.h.RestoreData("w1", backup); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, tab.ID, "keep.txt")); err != nil || string(b) != "new" {
		t.Fatalf("restored download %q %v", b, err)
	}
	if b, err := os.ReadFile(odd); err != nil || string(b) != "ab" {
		t.Fatalf("restored odd name %q %v", b, err)
	}
	if err := e.h.RestoreData("w1", backup); err != nil {
		t.Fatalf("restoring an empty backup: %v", err)
	}
}

func TestDownloadsArgs(t *testing.T) {
	for _, tc := range []struct{ args, msg string }{
		{`{"wait":301}`, "wait 应为 0..300 秒"},
		{`{"wait":-1}`, "wait 应为 0..300 秒"},
		{`{"since":1.5}`, "since 应为非负整数序号"},
		{`{"limit":3}`, `downloads 不接受参数 "limit"`},
	} {
		if _, err := checkArgs("downloads", ops["downloads"], json.RawMessage(tc.args)); err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s → %v", tc.args, err)
		}
	}
	if !ops["downloads"].readOnly || batchNeedsGrant([]Params{{Op: "downloads"}, {Op: "tabs"}}) {
		t.Fatal("downloads is server-local")
	}
}

// A download still being written blocks the backup: its file would land in
// a directory that moved away.
func TestDownloadBackupRefusesWhileWriting(t *testing.T) {
	e, _, _, dir := downloadEnv(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	e.h.mu.Lock()
	e.h.dl.reserved["w1"] = 10
	e.h.mu.Unlock()
	if err := e.h.BackupData("w1", t.TempDir(), "b1"); err == nil {
		t.Fatal("backup moved a directory being written to")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("downloads moved: %v", err)
	}
}

// Concurrent downloads near the 1 GiB per-workspace cap retry treeSize when
// completedGen advances and never exceed MaxDownloadTotalBytes.
func TestAgentDownloadConcurrentQuotaRetry(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	if err := paths.PrivateDir(filepath.Join(dir, "t9")); err != nil {
		t.Fatal(err)
	}
	base, err := os.Create(filepath.Join(dir, "t9", "base.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := base.Truncate(MaxDownloadTotalBytes - 10); err != nil {
		t.Fatal(err)
	}
	base.Close()

	// Wave 1: 8 concurrent 6-byte downloads compete for 10 remaining bytes.
	// Strictly 1 must succeed (200) and 7 must be rejected (507).
	const workers = 8
	var okCount, fullCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			status, _ := e.postDownload(t, f.epoch, tab.ID, fmt.Sprintf("d%d", i+1), fmt.Sprintf("f%d.txt", i+1), "123456", nil)
			switch status {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusInsufficientStorage:
				fullCount.Add(1)
			default:
				t.Errorf("worker %d: unexpected status %d", i, status)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if okCount.Load() != 1 || fullCount.Load() != workers-1 {
		t.Fatalf("quota enforcement: ok=%d full=%d, want 1 and %d", okCount.Load(), fullCount.Load(), workers-1)
	}
	total, err := treeSize(dir)
	if err != nil {
		t.Fatal(err)
	}
	if total != MaxDownloadTotalBytes-4 {
		t.Fatalf("disk usage = %d, want %d", total, MaxDownloadTotalBytes-4)
	}
	e.h.mu.Lock()
	res := e.h.dl.reserved["w1"]
	gen := e.h.dl.completedGen["w1"]
	e.h.mu.Unlock()
	if res != 0 {
		t.Fatalf("reserved = %d, want 0", res)
	}
	if gen == 0 {
		t.Fatalf("completedGen was not incremented")
	}

	// Wave 2: 4 remaining bytes still fit, 5 bytes rejected.
	if status, _ := e.postDownload(t, f.epoch, tab.ID, "d99", "fit.txt", "1234", nil); status != http.StatusOK {
		t.Fatalf("exact remaining 4 bytes: status=%d, want 200", status)
	}
	if status, _ := e.postDownload(t, f.epoch, tab.ID, "d100", "over.txt", "1", nil); status != http.StatusInsufficientStorage {
		t.Fatalf("over cap by 1 byte: status=%d, want 507", status)
	}
}

// Revoking an AllWorkspaces grant marks running downloads failed across all
// workspaces in a single dirtySeq increment and single downloads.json write.
func TestAllWorkspacesRevokeSingleDownloadsWrite(t *testing.T) {
	e, f, _, _ := downloadEnv(t)
	f.send(map[string]any{"type": "grant", "token": "g_all", "workspace": AllWorkspaces})
	f.readType("grantState")

	e.h.mu.Lock()
	e.h.noteDownloadLocked("w1", "t1", f.epoch+"/d1", "r1", "a.csv")
	e.h.noteDownloadLocked("w2", "t2", f.epoch+"/d2", "r2", "b.csv")
	e.h.noteDownloadLocked("w3", "t3", f.epoch+"/d3", "r3", "c.csv")
	e.h.mu.Unlock()
	e.h.flushDownloads()

	e.h.mu.Lock()
	dirtyBefore := e.h.dl.dirtySeq
	e.h.mu.Unlock()

	f.send(map[string]any{"type": "revoke", "token": "g_all", "reason": "user"})
	f.readType("grantState")

	e.h.dlSaveMu.Lock()
	savedAfter := e.h.dlSavedSeq
	e.h.dlSaveMu.Unlock()

	e.h.mu.Lock()
	dirtyAfter := e.h.dl.dirtySeq
	for _, ws := range []string{"w1", "w2", "w3"} {
		list := e.h.dl.list[ws]
		if len(list) != 1 || list[0].State != "failed" || !strings.Contains(list[0].Error, "授权已撤销") {
			e.h.mu.Unlock()
			t.Fatalf("ws %s downloads after AllWorkspaces revoke: %+v", ws, list)
		}
	}
	e.h.mu.Unlock()

	if dirtyAfter != dirtyBefore+1 {
		t.Fatalf("dirtySeq advanced by %d, want 1 (single batch dirty bump)", dirtyAfter-dirtyBefore)
	}
	if savedAfter != dirtyAfter {
		t.Fatalf("dlSavedSeq=%d != dirtySeq=%d", savedAfter, dirtyAfter)
	}

	raw, err := os.ReadFile(filepath.Join(e.dir, "downloads.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st downloadState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []string{"w1", "w2", "w3"} {
		w := st.Workspaces[ws]
		if w == nil || len(w.Records) != 1 || w.Records[0].State != "failed" {
			t.Fatalf("persisted ws %s: %+v", ws, w)
		}
	}
}

// Verify Hub.mu is unlocked during sweepDownloadsAndSize/treeSize and during
// flushDownloads/WriteRaw so Hub operations never stall behind disk I/O.
func TestHubMutexUnlockedDuringDownloadDiskIO(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)

	// 1. sweepDownloadsAndSize must not touch h.mu (holding h.mu must not deadlock).
	e.h.mu.Lock()
	used, err := e.h.sweepDownloadsAndSize(dir)
	e.h.mu.Unlock()
	if err != nil || used != 0 {
		t.Fatalf("sweepDownloadsAndSize while holding h.mu: used=%d err=%v", used, err)
	}

	// 2. While dlSaveMu blocks flushDownloads inside receiveDownload, h.mu remains
	// unlocked and Hub.Do("tabs") completes without blocking.
	e.h.dlSaveMu.Lock()
	done := make(chan int, 1)
	go func() {
		status, _ := e.postDownload(t, f.epoch, tab.ID, "d1", "io.txt", "payload", nil)
		done <- status
	}()

	// Wait until receiveDownload has noted the download under h.mu and released h.mu
	// to enter flushDownloads (which blocks on dlSaveMu).
	waitFor(t, func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return len(e.h.dl.list["w1"]) == 1 && e.h.dl.reserved["w1"] == int64(len("payload"))
	})

	// While flushDownloads is blocked on dlSaveMu, Hub.mu must be free.
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "tabs"}); err != nil {
		e.h.dlSaveMu.Unlock()
		t.Fatalf("tabs blocked or failed while flushDownloads waited on dlSaveMu: %v", err)
	}
	select {
	case st := <-done:
		e.h.dlSaveMu.Unlock()
		t.Fatalf("receiveDownload finished unexpectedly while dlSaveMu held: %d", st)
	default:
	}

	e.h.dlSaveMu.Unlock()
	select {
	case st := <-done:
		if st != http.StatusOK {
			t.Fatalf("receiveDownload status = %d, want 200", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("receiveDownload did not finish after dlSaveMu released")
	}
}

// Closing the originating tab mid-download must still accept the completed
// upload (preserving its run attribution) and settle terminal failed/canceled
// events on the download's workspace instead of wedging "downloading" forever.
func TestAgentDownloadSurvivesTabClose(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	c := e.window(t)
	c.Subscribe("browser", "w1", nil)
	c.NextData("browser", "tabs", 5*time.Second)

	// Start two Agent downloads on the same tab before the tab closes.
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d10", "name": "after-close.csv", "state": "inProgress", "receivedBytes": 2, "totalBytes": 10})
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d11", "name": "cancel-after-close.bin", "state": "inProgress", "receivedBytes": 1, "totalBytes": 20})
	waitFor(t, func() bool { return len(e.downloads(t, `{}`)["downloads"].([]any)) == 2 })

	// Explicitly close the tab so Hub no longer finds it in h.state.Tabs.
	f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	ack := f.readType("closedAck")
	if !ack.OK {
		t.Fatalf("closedAck: %+v", ack)
	}
	e.h.mu.Lock()
	gone := e.h.findLocked(tab.ID) == nil
	e.h.mu.Unlock()
	if !gone {
		t.Fatalf("tab %s still present after user_close", tab.ID)
	}

	// 1) POST /api/browser/downloads completes d10 using existing.Run.
	status, out := e.postDownload(t, f.epoch, tab.ID, "d10", "after-close.csv", "col1,col2\n", nil)
	wantPath := filepath.Join(dir, tab.ID, "after-close.csv")
	if status != http.StatusOK || out["path"] != wantPath {
		t.Fatalf("upload after tab close: %d %+v", status, out)
	}
	if b, err := os.ReadFile(wantPath); err != nil || string(b) != "col1,col2\n" {
		t.Fatalf("stored file: %q %v", b, err)
	}
	// Unknown tab / unrecorded download on a closed tab still returns 404.
	if st, errOut := e.postDownload(t, f.epoch, "t999", "d99", "nope.txt", "x", nil); st != http.StatusNotFound || errOut["code"] != "tab_not_found" {
		t.Fatalf("unknown tab: %d %+v", st, errOut)
	}
	if st, errOut := e.postDownload(t, f.epoch, tab.ID, "d99", "unstarted.txt", "x", nil); st != http.StatusNotFound || errOut["code"] != "tab_not_found" {
		t.Fatalf("unrecorded download on closed tab: %d %+v", st, errOut)
	}

	// 2) Terminal failed/canceled event for closed tab settles d11 and publishes on d.ws.
	f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d11", "name": "cancel-after-close.bin", "state": "canceled", "error": "网络中断"})
	waitFor(t, func() bool {
		items := e.downloads(t, `{}`)["downloads"].([]any)
		if len(items) != 2 {
			return false
		}
		d10 := items[0].(map[string]any)
		d11 := items[1].(map[string]any)
		return d10["state"] == "completed" && d10["run"] == "r1" &&
			d11["state"] == "failed" && d11["error"] == "网络中断"
	})

	// Confirm the canceled download event was published on workspace w1.
	deadline := time.Now().Add(5 * time.Second)
	foundPublished := false
	for !foundPublished && time.Now().Before(deadline) {
		frame := c.NextData("browser", "download", time.Until(deadline))
		var ev map[string]any
		if err := json.Unmarshal(frame.Data, &ev); err != nil {
			t.Fatal(err)
		}
		if frame.WS == "w1" && ev["id"] == "d11" && ev["state"] == "canceled" && ev["error"] == "网络中断" {
			foundPublished = true
		}
	}
	if !foundPublished {
		t.Fatal("canceled download event for closed tab was not published on d.ws")
	}
}

type downloadUploadResult struct {
	status int
	body   map[string]any
	err    error
}

// startStreamingDownload opens a streaming POST /api/browser/downloads backed by
// an io.Pipe with Expect: 100-continue so tests can deterministically pause an
// upload inside storeDownload after receiveDownload has reserved quota and marked
// the download as uploading.
func (e *brokerEnv) startStreamingDownload(t *testing.T, epoch, tab, id, name string, contentLength int64) (*io.PipeWriter, <-chan downloadUploadResult) {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	q := url.Values{"ws": {"w1"}, "tab": {tab}, "id": {id}, "epoch": {epoch}, "name": {name}}
	req, err := http.NewRequest("POST", e.srv.URL+"/api/browser/downloads?"+q.Encode(), pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = contentLength
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Expect", "100-continue")
	resCh := make(chan downloadUploadResult, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			resCh <- downloadUploadResult{err: err}
			return
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resCh <- downloadUploadResult{status: resp.StatusCode, body: out}
	}()
	return pw, resCh
}

// Revoking grant g1 and immediately re-granting g2 (or replacing g1 with g2 on
// the same workspace) while an upload is in flight must reject the upload with
// 403, write no file, and keep the record failed rather than resurrecting it
// under g2.
func TestAgentDownloadRevokeAndRegrantMidUpload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revoke bool
	}{
		{name: "revoke_and_regrant", revoke: true},
		{name: "same_workspace_regrant", revoke: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, tab, dir := downloadEnv(t)
			f.send(map[string]any{"type": "grant", "token": "g1", "workspace": "w1"})
			f.readType("grantState")

			const part1, part2 = "hello ", "world"
			pw, resCh := e.startStreamingDownload(t, f.epoch, tab.ID, "d1", "revoked.bin", int64(len(part1+part2)))
			// Writing part1 returns once the server has sent 100 Continue inside storeDownload.
			if _, err := pw.Write([]byte(part1)); err != nil {
				t.Fatalf("write part1: %v", err)
			}
			waitFor(t, func() bool {
				e.h.mu.Lock()
				defer e.h.mu.Unlock()
				d := e.h.dl.byKey[f.epoch+"/d1"]
				return d != nil && d.uploading && e.h.dl.reserved["w1"] == int64(len(part1+part2))
			})

			if tc.revoke {
				f.send(map[string]any{"type": "revoke", "token": "g1", "reason": "user"})
				f.readType("grantState")
			}
			f.send(map[string]any{"type": "grant", "token": "g2", "workspace": "w1"})
			f.readType("grantState")

			if _, err := pw.Write([]byte(part2)); err != nil {
				t.Fatalf("write part2: %v", err)
			}
			if err := pw.Close(); err != nil {
				t.Fatalf("close pipe: %v", err)
			}

			res := <-resCh
			if res.err != nil {
				t.Fatalf("upload request error: %v", res.err)
			}
			if res.status != http.StatusForbidden || res.body["code"] != "control_required" {
				t.Fatalf("revoke+regrant upload: status=%d body=%+v, want 403 control_required", res.status, res.body)
			}
			if entries, err := os.ReadDir(filepath.Join(dir, tab.ID)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			} else if len(entries) != 0 {
				t.Fatalf("expected no files written after revoke+regrant, found %v", entries)
			}

			e.h.mu.Lock()
			reserved := e.h.dl.reserved["w1"]
			d := e.h.dl.byKey[f.epoch+"/d1"]
			var got Download
			if d != nil {
				got = *d
			}
			e.h.mu.Unlock()
			if reserved != 0 {
				t.Fatalf("reserved = %d, want 0", reserved)
			}
			if d == nil || got.State != "failed" || got.uploading || got.Path != "" || !strings.Contains(got.Error, "授权已撤销") {
				t.Fatalf("record after revoke+regrant: %+v", got)
			}
		})
	}
}

// A WebSocket download canceled/failed event arriving mid-upload must reject
// the finishing POST with 409, write no file, and preserve the Mac's cancel/fail
// reason on the record.
func TestAgentDownloadTerminalEventMidUpload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  string
		reason string
	}{
		{name: "canceled", state: "canceled", reason: "用户在浏览器取消下载"},
		{name: "failed", state: "failed", reason: "网络连接重置"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, tab, dir := downloadEnv(t)
			const part1, part2 = "chunk1-", "chunk2"
			pw, resCh := e.startStreamingDownload(t, f.epoch, tab.ID, "d1", "cancelled.bin", int64(len(part1+part2)))
			if _, err := pw.Write([]byte(part1)); err != nil {
				t.Fatalf("write part1: %v", err)
			}
			waitFor(t, func() bool {
				e.h.mu.Lock()
				defer e.h.mu.Unlock()
				d := e.h.dl.byKey[f.epoch+"/d1"]
				return d != nil && d.uploading
			})

			f.send(map[string]any{"type": "download", "agent": true, "tab": tab.ID, "id": "d1", "name": "cancelled.bin", "state": tc.state, "error": tc.reason})
			waitFor(t, func() bool {
				e.h.mu.Lock()
				defer e.h.mu.Unlock()
				d := e.h.dl.byKey[f.epoch+"/d1"]
				return d != nil && d.State == "failed" && d.Error == tc.reason
			})

			if _, err := pw.Write([]byte(part2)); err != nil {
				t.Fatalf("write part2: %v", err)
			}
			if err := pw.Close(); err != nil {
				t.Fatalf("close pipe: %v", err)
			}

			res := <-resCh
			if res.err != nil {
				t.Fatalf("upload request error: %v", res.err)
			}
			if res.status != http.StatusConflict || res.body["code"] != "cancelled" {
				t.Fatalf("mid-upload %s: status=%d body=%+v, want 409 cancelled", tc.state, res.status, res.body)
			}
			if entries, err := os.ReadDir(filepath.Join(dir, tab.ID)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			} else if len(entries) != 0 {
				t.Fatalf("expected no files written after %s, found %v", tc.state, entries)
			}

			e.h.mu.Lock()
			reserved := e.h.dl.reserved["w1"]
			d := e.h.dl.byKey[f.epoch+"/d1"]
			var got Download
			if d != nil {
				got = *d
			}
			e.h.mu.Unlock()
			if reserved != 0 {
				t.Fatalf("reserved = %d, want 0", reserved)
			}
			if d == nil || got.State != "failed" || got.uploading || got.Path != "" || got.Error != tc.reason {
				t.Fatalf("record after mid-upload %s: %+v, want error %q", tc.state, got, tc.reason)
			}
		})
	}
}

// Concurrent duplicate POSTs for the same (epoch, id) must reject the second
// upload with 409 while letting the first succeed with a single file and an
// intact completed record.
func TestAgentDownloadConcurrentDuplicatePOSTRejected(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	const part1, part2 = "first-", "payload"
	const fullPayload = part1 + part2
	pw, resCh := e.startStreamingDownload(t, f.epoch, tab.ID, "d1", "report.csv", int64(len(fullPayload)))
	if _, err := pw.Write([]byte(part1)); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	waitFor(t, func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		d := e.h.dl.byKey[f.epoch+"/d1"]
		return d != nil && d.uploading && e.h.dl.reserved["w1"] == int64(len(fullPayload))
	})

	// Duplicate POST for the same (epoch, id) while first is still uploading.
	dupStatus, dupOut := e.postDownload(t, f.epoch, tab.ID, "d1", "report.csv", "duplicate-body", nil)
	if dupStatus != http.StatusConflict || dupOut["code"] != "cancelled" {
		t.Fatalf("duplicate concurrent POST: status=%d body=%+v, want 409 cancelled", dupStatus, dupOut)
	}

	// Duplicate POST for the same (epoch, id) on a different tab must also be rejected.
	otherTab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://b.test/", true)
	otherTabStatus, otherTabOut := e.postDownload(t, f.epoch, otherTab.ID, "d1", "report.csv", "other-tab", nil)
	if otherTabStatus != http.StatusConflict || otherTabOut["code"] != "cancelled" {
		t.Fatalf("duplicate POST on other tab: status=%d body=%+v, want 409 cancelled", otherTabStatus, otherTabOut)
	}

	// Duplicate POST with an oversized Content-Length must also be rejected as 409
	// before size/quota checks can clobber the active record's State.
	q := url.Values{"ws": {"w1"}, "tab": {tab.ID}, "id": {"d1"}, "epoch": {f.epoch}, "name": {"report.csv"}}
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST /api/browser/downloads?%s HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", q.Encode(), brokerToken, MaxDownloadFileBytes+1)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	overResp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		conn.Close()
		t.Fatalf("oversized duplicate response: %v", err)
	}
	overBody, _ := io.ReadAll(overResp.Body)
	_ = overResp.Body.Close()
	conn.Close()
	if overResp.StatusCode != http.StatusConflict || !strings.Contains(string(overBody), `"cancelled"`) {
		t.Fatalf("oversized duplicate POST: status=%d body=%s, want 409 cancelled", overResp.StatusCode, overBody)
	}

	// Finish the original upload.
	if _, err := pw.Write([]byte(part2)); err != nil {
		t.Fatalf("write part2: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	res := <-resCh
	if res.err != nil {
		t.Fatalf("first upload request error: %v", res.err)
	}
	wantPath := filepath.Join(dir, tab.ID, "report.csv")
	if res.status != http.StatusOK || res.body["path"] != wantPath {
		t.Fatalf("first upload: status=%d body=%+v, want 200 path=%s", res.status, res.body, wantPath)
	}

	// Post-completion duplicate POST must also return 409 without clobbering.
	lateStatus, lateOut := e.postDownload(t, f.epoch, tab.ID, "d1", "report.csv", "late-body", nil)
	if lateStatus != http.StatusConflict || lateOut["code"] != "cancelled" {
		t.Fatalf("post-completion duplicate POST: status=%d body=%+v, want 409 cancelled", lateStatus, lateOut)
	}

	entries, err := os.ReadDir(filepath.Join(dir, tab.ID))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "report.csv" {
		t.Fatalf("expected single file report.csv, got %v", entries)
	}
	if b, err := os.ReadFile(wantPath); err != nil || string(b) != fullPayload {
		t.Fatalf("stored file content = %q err=%v, want %q", b, err, fullPayload)
	}

	e.h.mu.Lock()
	reserved := e.h.dl.reserved["w1"]
	d := e.h.dl.byKey[f.epoch+"/d1"]
	var got Download
	if d != nil {
		got = *d
	}
	e.h.mu.Unlock()
	if reserved != 0 {
		t.Fatalf("reserved = %d, want 0", reserved)
	}
	if d == nil || got.State != "completed" || got.uploading || got.Path != wantPath || got.Size != int64(len(fullPayload)) || got.Error != "" {
		t.Fatalf("completed record clobbered: %+v", got)
	}
}

// A 0-byte upload has reserved[ws] == 0 while uploading; BackupData must still
// refuse while inFlight[ws] > 0 so storeDownload cannot recreate a deleted
// workspace's download directory and break RestoreData. Also verifies that a
// download arriving after workspace deletion is rejected by opts.Workspace and
// never recreates the directory.
func TestDownloadBackupRefusesDuringZeroByteUploadAndPostDeleteRejected(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	var deleted atomic.Bool
	e := newBrokerEnvWith(t, func(opts *Options) {
		opts.Workspace = func(ws string) error {
			if ws == "w1" && !deleted.Load() {
				return nil
			}
			return os.ErrNotExist
		}
	})
	f := e.dial(t)
	t.Cleanup(func() { f.conn.CloseNow() })
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
	dir, err := paths.BrowserDownloads("w1")
	if err != nil {
		t.Fatal(err)
	}

	// Seed an earlier download so <downloads>/w1 already exists on disk.
	if status, out := e.postDownload(t, f.epoch, tab.ID, "d1", "prior.txt", "prior", nil); status != http.StatusOK {
		t.Fatalf("prior download: %d %+v", status, out)
	}

	// Hold dlSaveMu so a 0-byte receiveDownload pauses deterministically between
	// h.mu.Unlock() (inFlight["w1"] == 1, reserved["w1"] == 0) and storeDownload().
	e.h.dlSaveMu.Lock()
	done := make(chan int, 1)
	go func() {
		status, _ := e.postDownload(t, f.epoch, tab.ID, "d2", "empty.txt", "", nil)
		done <- status
	}()
	waitFor(t, func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.dl.inFlight["w1"] == 1 && e.h.dl.reserved["w1"] == 0
	})

	backup := t.TempDir()
	if err := e.h.BackupData("w1", backup, "b1"); err == nil || !strings.Contains(err.Error(), "还有 Agent 下载没有完成") {
		e.h.dlSaveMu.Unlock()
		t.Fatalf("BackupData during 0-byte upload = %v, want in-flight refusal", err)
	}
	if _, err := os.Stat(filepath.Join(dir, tab.ID, "prior.txt")); err != nil {
		e.h.dlSaveMu.Unlock()
		t.Fatalf("BackupData moved downloads despite refusal: %v", err)
	}

	e.h.dlSaveMu.Unlock()
	select {
	case st := <-done:
		if st != http.StatusOK {
			t.Fatalf("0-byte upload status = %d, want 200", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("0-byte upload did not finish after dlSaveMu released")
	}
	e.h.mu.Lock()
	inFlightAfter := e.h.dl.inFlight["w1"]
	_, inFlightPresent := e.h.dl.inFlight["w1"]
	e.h.mu.Unlock()
	if inFlightAfter != 0 || inFlightPresent {
		t.Fatalf("inFlight after completion = %d (present=%v), want 0/absent", inFlightAfter, inFlightPresent)
	}
	if info, err := os.Stat(filepath.Join(dir, tab.ID, "empty.txt")); err != nil || info.Size() != 0 {
		t.Fatalf("empty.txt stat: info=%v err=%v", info, err)
	}

	// Now BackupData succeeds cleanly.
	deleted.Store(true)
	if err := e.h.BackupData("w1", backup, "b1"); err != nil {
		t.Fatalf("BackupData after upload completed: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("downloads dir still exists after BackupData: %v", err)
	}

	// Post-deletion uploads (0-byte or non-empty) must be rejected without
	// recreating <downloads>/w1, leaving RestoreData intact.
	for _, tc := range []struct {
		id, name, body string
	}{
		{"d3", "late-empty.txt", ""},
		{"d4", "late-data.txt", "hello"},
	} {
		status, out := e.postDownload(t, f.epoch, tab.ID, tc.id, tc.name, tc.body, nil)
		if status != http.StatusNotFound || out["code"] != "workspace_not_found" {
			t.Fatalf("post-delete upload %s: status=%d body=%+v, want 404 workspace_not_found", tc.id, status, out)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("post-delete upload %s recreated downloads dir: %v", tc.id, err)
		}
	}

	deleted.Store(false)
	if err := e.h.RestoreData("w1", backup); err != nil {
		t.Fatalf("RestoreData failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, tab.ID, "prior.txt")); err != nil || string(b) != "prior" {
		t.Fatalf("restored prior.txt: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, tab.ID, "empty.txt")); err != nil || len(b) != 0 {
		t.Fatalf("restored empty.txt: %q %v", b, err)
	}
}

// Ring-buffer eviction past maxDownloadRecords (200) must neither lose track of
// inFlight[ws] in BackupData nor falsely abort a legitimate slow upload.
func TestDownloadBackupRefusesEvictedActiveUpload(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const part1, part2 = "slow-", "upload"
	pw, resCh := e.startStreamingDownload(t, f.epoch, tab.ID, "d1", "slow.bin", int64(len(part1+part2)))
	if _, err := pw.Write([]byte(part1)); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	waitFor(t, func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.dl.inFlight["w1"] == 1
	})

	// Evict d1 from h.dl.list["w1"] and h.dl.byKey by noting > maxDownloadRecords newer downloads.
	e.h.mu.Lock()
	for i := 2; i <= maxDownloadRecords+5; i++ {
		e.h.noteDownloadLocked("w1", tab.ID, fmt.Sprintf("%s/d%d", f.epoch, i), "r1", fmt.Sprintf("f%d.txt", i))
	}
	evicted := e.h.dl.byKey[f.epoch+"/d1"] == nil
	e.h.dl.reserved["w1"] = 0 // isolate inFlight check even without reserved bytes
	e.h.mu.Unlock()
	if !evicted {
		t.Fatal("expected d1 to be evicted from byKey")
	}

	if err := e.h.BackupData("w1", t.TempDir(), "b1"); err == nil || !strings.Contains(err.Error(), "还有 Agent 下载没有完成") {
		t.Fatalf("BackupData while evicted upload active = %v, want refusal", err)
	}

	e.h.mu.Lock()
	e.h.dl.reserved["w1"] = int64(len(part1 + part2))
	e.h.mu.Unlock()
	if _, err := pw.Write([]byte(part2)); err != nil {
		t.Fatalf("write part2: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	res := <-resCh
	if res.err != nil || res.status != http.StatusOK {
		t.Fatalf("evicted slow upload: status=%d body=%+v err=%v, want 200", res.status, res.body, res.err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, tab.ID, "slow.bin")); err != nil || string(b) != part1+part2 {
		t.Fatalf("stored slow.bin: %q %v", b, err)
	}
}
