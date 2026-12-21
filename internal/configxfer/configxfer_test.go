package configxfer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func entry(key, value string, paths ...string) Entry {
	return Entry{Key: key, Label: key, Value: json.RawMessage(value), Paths: paths}
}

func TestPlanAndChosen(t *testing.T) {
	dir := t.TempDir()
	odd := filepath.Join(dir, "re[p]o*?") // glob characters are plain names here
	if err := os.Mkdir(odd, 0700); err != nil {
		t.Fatal(err)
	}
	current := []Entry{entry("same", `{"a":1,"b":"二"}`), entry("differs", `{"a":1}`), entry("blocked", `1`)}
	incoming := []Entry{
		entry("new", `true`),
		entry("same", "{ \"b\": \"二\", \"a\": 1 }"), // other formatting, same content
		entry("differs", `{"a":2}`),
		entry("gone", `1`, filepath.Join(dir, "missing")),
		entry("odd", `1`, odd),
		entry("blocked", `2`),
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	skip := func(e Entry) string {
		if e.Key == "blocked" {
			return "已跳过：不行"
		}
		return ""
	}
	got := map[string]Item{}
	for _, it := range Plan(incoming, current, exists, skip, nil) {
		got[it.Key] = it
	}
	want := map[string]string{"new": StatusNew, "same": StatusSame, "differs": StatusDiffers, "gone": StatusSkipped, "odd": StatusNew, "blocked": StatusSkipped}
	for k, st := range want {
		if got[k].Status != st {
			t.Errorf("%s: %s, want %s (%s)", k, got[k].Status, st, got[k].Reason)
		}
	}
	if !strings.Contains(got["gone"].Reason, "路径不存在") || string(got["differs"].Current) != `{"a":1}` {
		t.Fatalf("reason/current: %+v %+v", got["gone"], got["differs"])
	}
	items := Plan(incoming, current, exists, skip, nil)
	if c := Chosen(items, false); len(c) != 2 || !c["new"] || !c["odd"] {
		t.Fatalf("skip same names: %v", c)
	}
	if c := Chosen(items, true); len(c) != 3 || !c["differs"] {
		t.Fatalf("overwrite: %v", c)
	}
}

func TestToken(t *testing.T) {
	a := []Entry{entry("x", `{"a":1,"b":2}`), entry("y", `1`)}
	b := []Entry{entry("y", `1`), entry("x", `{"b":2,"a":1}`)}
	if Token(a) != Token(b) {
		t.Fatal("token depends on order or formatting")
	}
	if Token(a) == Token([]Entry{entry("x", `{"a":1,"b":3}`), entry("y", `1`)}) {
		t.Fatal("token ignores a value change")
	}
}

func TestSecretFilters(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"export GITHUB_TOKEN=abc", true},
		{`curl -H "Authorization: Bearer abcdefghijkl" x`, true},
		{"sk-0123456789abcdefghij", true},
		{"git clone https://u:p4ss@example.com/r", true},
		{`{"password": "x"}`, true},
		{"make test && npm run 构建", false},
		{"echo token 令牌说明", false},
		{"https://example.com/a", false},
	} {
		if got := SecretText(tc.text); got != tc.want {
			t.Errorf("SecretText(%q) = %v", tc.text, got)
		}
	}
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--api-key", "abc"}, true},
		{[]string{"--token=abc"}, true},
		{[]string{"-c", "model_provider.api_key=sk-0123456789abcdefghij"}, true},
		{[]string{"--model", "opus", "--dangerously-skip-permissions"}, false},
		{[]string{"--max-tokens", "100"}, false},
	} {
		if got := SecretArgs(tc.args); got != tc.want {
			t.Errorf("SecretArgs(%q) = %v", tc.args, got)
		}
	}
}

func TestSecretFiltersCoverRedactPatterns(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want bool
	}{
		{"empty-username url", "redis://:s3cr3t@redis.local:6379", true},
		{"curl -u", "curl -u admin:hunter2 https://api.example.com", true},
		{"redis-cli -a", "redis-cli -a mysecret ping", true},
		{"mysql -p", "mysql -u root -phunter2 db", true},
		{"sshpass -p", "sshpass -p mysecret ssh host.example", true},
		{"github fine-grained pat", "github_pat_1234567890abcdefghij123456", true},
		{"gitlab pat", "glpat-1234567890abcdefghij", true},
		{"aws access key", "AKIAIOSFODNN7EXAMPLE", true},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.signature123456", true},
		{"feishu bot webhook", "https://open.feishu.cn/open-apis/bot/v2/hook/12345678-1234-1234-1234-1234567890ab", true},
		{"pem private key", "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQ\n-----END PRIVATE KEY-----", true},
		{"short DB_PASS", "DB_PASS=hunter2pass ./deploy.sh", true},
		{"short MYSQL_PWD", "MYSQL_PWD=hunter2pass mysql db", true},
		{"chinese password", "密码：hunter2pass", true},
		{"short query token ?t=", "https://metrics.example/m?t=supersecret123", true},
		{"query ?pass=", "https://metrics.example/m?pass=hunter2pass", true},
		{"query ?auth=", "https://metrics.example/m?auth=hunter2pass", true},
		{"clean claude -p", "claude -p summarize the diff", false},
		{"clean ssh -p", "ssh -p 2222 dev.example.com", false},
		{"clean metrics url", "https://gw.example.com/metrics?timeout=3", false},
	} {
		if got := SecretText(tc.text); got != tc.want {
			t.Errorf("%s: SecretText(%q) = %v, want %v", tc.name, tc.text, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"curl -u multi-arg", []string{"curl", "-u", "admin:hunter2", "https://api.example.com"}, true},
		{"leading -u profile args", []string{"-u", "admin:hunter2", "https://api.example.com"}, true},
		{"leading --user=", []string{"--user=admin:hunter2", "https://api.example.com"}, true},
		{"redis-cli -a multi-arg", []string{"redis-cli", "-a", "mysecret"}, true},
		{"mysql -p multi-arg", []string{"mysql", "-u", "root", "-phunter2", "db"}, true},
		{"sshpass -p multi-arg", []string{"sshpass", "-p", "mysecret", "ssh", "host.example"}, true},
		{"docker login -p multi-arg", []string{"docker", "login", "-u", "bot", "-p", "mysecret", "registry.example"}, true},
		{"vendor token in arg", []string{"--extra", "github_pat_1234567890abcdefghij123456"}, true},
		{"empty-username url in arg", []string{"redis-cli", "-u", "redis://:s3cr3t@redis.local:6379"}, true},
		{"clean model args", []string{"--model", "claude-3-5-sonnet"}, false},
		{"clean claude -p args", []string{"claude", "-p", "summarize"}, false},
		{"clean ssh -p args", []string{"ssh", "-p", "2222", "host.example"}, false},
		{"empty args", nil, false},
	} {
		if got := SecretArgs(tc.args); got != tc.want {
			t.Errorf("%s: SecretArgs(%q) = %v, want %v", tc.name, tc.args, got, tc.want)
		}
	}
}

func TestSecretURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{"query access token", "https://metrics.example/metrics?access_token=query-secret-123", true},
		{"query api key", "https://h.example/m?api_key=abc", true},
		{"query hyphen key", "https://h.example/m?X-API-Key=abc", true},
		{"query password", "http://h.example/m?password=p", true},
		{"query cookie", "https://h.example/m?cookie=sid%3D1", true},
		{"query authorization", "https://h.example/m?authorization=Bearer%20x", true},
		{"bare key parameter", "https://h.example/m?key=AIza123", true},
		{"second parameter is the secret", "https://h.example/m?timeout=3&secret=s", true},
		{"userinfo password", "https://user:pw-XYZ@h.example:7890/m", true},
		{"userinfo name only", "https://user@h.example/m", true},
		{"camelCase access token", "https://gw.example/metrics?accessToken=abc", true},
		{"camelCase auth token", "https://gw.example/metrics?authToken=abc", true},
		{"camelCase refresh token", "https://gw.example/metrics?refreshToken=abc", true},
		{"camelCase client secret", "https://gw.example/metrics?clientSecret=abc", true},
		{"camelCase session token", "https://gw.example/metrics?sessionToken=abc", true},
		{"camelCase api key", "https://gw.example/metrics?apiKey=abc", true},
		{"acronym then word", "https://gw.example/metrics?APIKey=abc", true},
		{"camelCase after a plain parameter", "https://gw.example/metrics?timeout=3&accessToken=abc", true},
		{"presigned URL signature", "https://gw.example/metrics?X-Amz-Signature=abc", true},
		{"fragment access token", "https://gw.example/metrics#access_token=abc", true},
		{"fragment camelCase token", "https://gw.example/metrics#accessToken=abc&token_type=bearer", true},
		{"fragment after a clean query", "https://gw.example/metrics?format=prometheus#id_token=abc", true},
		{"clean url", "https://gw.example.com/metrics", false},
		{"clean query parameters", "https://h.example/m?timeout=3&format=prometheus", false},
		{"token-like word is not a credential", "https://h.example/m?tokenize=1&keychain=2", false},
		{"camelCase words that only contain a credential word", "https://h.example/m?tokenizerName=1&keyboardLayout=2&monkeyPatch=3&secretary=4&signal=5&designer=6", false},
		{"clean fragment", "https://h.example/m#section-2", false},
		{"clean fragment parameters", "https://h.example/m#tab=metrics&tokenize=1", false},
		{"empty url", "", false},
		{"relative path", "/metrics?access_token=x", false},
		{"garbage", "://not a url", false},
	} {
		if got := SecretURL(tc.raw); got != tc.want {
			t.Errorf("%s: SecretURL(%q) = %v, want %v", tc.name, tc.raw, got, tc.want)
		}
	}
}

func TestRedactURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"userinfo password", "https://oauth2:TOKEN@host.example/repo.git", "https://host.example/repo.git"},
		{"userinfo name only", "https://user@host.example/m", "https://host.example/m"},
		{"query token keeps others", "https://h.example/m?timeout=3&access_token=secret", "https://h.example/m?timeout=3"},
		{"fragment keeps ordinary parameter", "https://h.example/m#section=docs&access_token=abc", "https://h.example/m#section=docs"},
		{"fragment token-type shares the SecretURL vocabulary", "https://h.example/m#access_token=abc&token_type=bearer", "https://h.example/m"},
		{"fragment token alone", "https://h.example/m#token=abc&format=prometheus", "https://h.example/m#format=prometheus"},
		{"clean url unchanged", "https://h.example/m?timeout=3#section-2", "https://h.example/m?timeout=3#section-2"},
		{"relative path unchanged", "/data/u/repo", "/data/u/repo"},
		{"empty unchanged", "", ""},
		{"garbage unchanged", "://not a url", "://not a url"},
	} {
		if got := RedactURL(tc.raw); got != tc.want {
			t.Errorf("%s: RedactURL(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}
}

func TestCamelWords(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"accessToken", []string{"access", "Token"}},
		{"clientSecret", []string{"client", "Secret"}},
		{"APIKey", []string{"API", "Key"}},
		{"apiKEY", []string{"api", "KEY"}},
		{"oauth2Token", []string{"oauth2", "Token"}},
		{"token", []string{"token"}},
		{"ACCESSTOKEN", []string{"ACCESSTOKEN"}},
	} {
		if got := camelWords(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("camelWords(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func backups(t *testing.T, root string) []string {
	t.Helper()
	list, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range list {
		out = append(out, d.Name())
	}
	return out
}

func TestBackupCopiesKeepsFiveAndLeavesNothingOnFailure(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "backups")
	a := filepath.Join(dir, "a.json")
	if err := os.WriteFile(a, []byte("{\"a\":\"多字节\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "absent.json")
	start := time.Date(2026, 11, 6, 1, 2, 3, 0, time.UTC)
	got, err := Backup(root, []string{a, missing}, map[string][]byte{"page.json": []byte(`{"x":1}`)}, start)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(got, "a.json")); string(b) != "{\"a\":\"多字节\"}\n" {
		t.Fatalf("copy: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(got, "page.json")); string(b) != `{"x":1}` {
		t.Fatalf("page: %q", b)
	}
	var m struct {
		Files []struct {
			Path   string
			Absent bool
		}
	}
	b, _ := os.ReadFile(filepath.Join(got, "manifest.json"))
	if json.Unmarshal(b, &m) != nil || len(m.Files) != 2 || !m.Files[1].Absent || m.Files[1].Path != missing {
		t.Fatalf("manifest: %s", b)
	}

	// A file that cannot be read fails the backup and leaves no directory.
	if _, err := Backup(root, []string{dir}, nil, start.Add(time.Second)); err == nil {
		t.Fatal("a directory read as a file did not fail")
	}
	if names := backups(t, root); len(names) != 1 {
		t.Fatalf("failed backup left %v", names)
	}

	for i := 2; i <= 7; i++ {
		if _, err := Backup(root, []string{a}, nil, start.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	names := backups(t, root)
	if len(names) != BackupKeep || !strings.HasPrefix(names[0], "20261106T010503") {
		t.Fatalf("kept %v", names)
	}
}

func TestValidate(t *testing.T) {
	for _, m := range []Machine{
		{Sections: map[string][]Entry{"x": {entry("", `1`)}}},
		{Sections: map[string][]Entry{"x": {entry("k", `1`), entry("k", `2`)}}},
		{Sections: map[string][]Entry{"x": {entry("k", `{`)}}},
		{Sections: map[string][]Entry{"x": {entry("k", `1`, "relative/path")}}},
	} {
		if m.Validate() == nil {
			t.Errorf("accepted %+v", m)
		}
	}
}

func TestChangesByField(t *testing.T) {
	got := Changes(json.RawMessage(`{"item":{"command":"a","cwd":{"kind":"p"}},"x":[1],"gone":true}`),
		json.RawMessage(`{"item":{"command":"b","cwd":{"kind":"p"}},"x":[2],"y":"新"}`))
	var paths []string
	for _, c := range got {
		paths = append(paths, c.Path)
	}
	if strings.Join(paths, ",") != "gone,item.command,x,y" || string(got[1].Incoming) != `"b"` {
		t.Fatalf("changes: %+v", got)
	}
	// Identical raw JSON fast path yields no changes.
	same := json.RawMessage(`{"nested":{"a":1,"b":[2,3]},"flag":true}`)
	if diff := Changes(same, same); len(diff) != 0 {
		t.Fatalf("identical raw JSON produced changes: %+v", diff)
	}
	// Identical sub-object with different sibling yields only the changed sibling.
	curObj := json.RawMessage(`{"same":{"x":1,"y":2},"diff":"old"}`)
	incObj := json.RawMessage(`{"same":{"x":1,"y":2},"diff":"new"}`)
	diff := Changes(curObj, incObj)
	if len(diff) != 1 || diff[0].Path != "diff" {
		t.Fatalf("sub-object fast path: %+v", diff)
	}
}

func TestPlanWithTokenParity(t *testing.T) {
	dir := t.TempDir()
	okPath := filepath.Join(dir, "exists")
	if err := os.Mkdir(okPath, 0o700); err != nil {
		t.Fatal(err)
	}
	current := []Entry{
		entry("dup", `{"k":1}`),
		entry("dup", `{"k":2}`), // last-wins map semantics
		entry("same-bytes", `{"a":1,"b":"x"}`, okPath),
		entry("same-canon", `{"a":1,"b":"x"}`),
		entry("differs", `{"cmd":"old","keep":{"nested":1}}`),
		entry("blocked", `1`),
	}
	incoming := []Entry{
		entry("new", `{"cmd":"run"}`),
		entry("same-bytes", `{"a":1,"b":"x"}`, okPath),
		entry("same-canon", "{ \"b\": \"x\", \"a\": 1 }"),
		entry("differs", `{"cmd":"new","keep":{"nested":1}}`),
		entry("dup", `{"k":2}`),
		entry("missing", `1`, filepath.Join(dir, "nope")),
		entry("blocked", `2`),
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	skip := func(e Entry) string {
		if e.Key == "blocked" {
			return "已跳过：不行"
		}
		return ""
	}
	runsCalls := 0
	runs := func(e Entry) []Run {
		runsCalls++
		return []Run{{Label: "cmd", Text: string(e.Value)}}
	}

	wantItems := Plan(incoming, current, exists, skip, runs)
	wantToken := Token(current)

	runsCalls = 0
	gotItems, gotToken := PlanWithToken(incoming, current, exists, skip, runs, true)
	if gotToken != wantToken {
		t.Fatalf("token = %q, want %q", gotToken, wantToken)
	}
	if !reflect.DeepEqual(gotItems, wantItems) {
		t.Fatalf("detail=true items mismatch:\n got %+v\nwant %+v", gotItems, wantItems)
	}
	if runsCalls == 0 {
		t.Fatal("detail=true did not invoke runs")
	}

	// detail=false: identical token, statuses, reasons, current, incoming; omits Changes and Runs.
	runsCalls = 0
	briefItems, briefToken := PlanWithToken(incoming, current, exists, skip, runs, false)
	if briefToken != wantToken {
		t.Fatalf("brief token = %q, want %q", briefToken, wantToken)
	}
	if runsCalls != 0 {
		t.Fatalf("detail=false invoked runs %d times, want 0", runsCalls)
	}
	if len(briefItems) != len(wantItems) {
		t.Fatalf("brief len = %d, want %d", len(briefItems), len(wantItems))
	}
	for i := range wantItems {
		w := wantItems[i]
		w.Changes = nil
		w.Runs = nil
		if !reflect.DeepEqual(briefItems[i], w) {
			t.Fatalf("brief[%d] = %+v, want %+v", i, briefItems[i], w)
		}
	}
	if !reflect.DeepEqual(Chosen(briefItems, false), Chosen(wantItems, false)) ||
		!reflect.DeepEqual(Chosen(briefItems, true), Chosen(wantItems, true)) {
		t.Fatal("Chosen differs between detail=false and Plan")
	}
}

func TestSecretCurrentEntryDiffersRedactsAndUpdatesToken(t *testing.T) {
	const rawSecret = "sk-topsecret1234567890abcdef"
	secA := SecretEntry("corp", "Corp CLI", json.RawMessage(`{"args":["--api-key","`+rawSecret+`"]}`))
	secASameCanon := SecretEntry("corp", "Corp CLI", json.RawMessage(`{ "args" : [ "--api-key" , "`+rawSecret+`" ] }`))
	secB := SecretEntry("corp", "Corp CLI", json.RawMessage(`{"args":["--api-key","sk-rotated9876543210fedcba"]}`))
	plainSame := entry("corp", `{"args":["--api-key","`+rawSecret+`"]}`)

	// SecretEntry never serializes secret metadata or raw secret bytes into JSON.
	if b, err := json.Marshal(secA); err != nil || strings.Contains(string(b), rawSecret) || strings.Contains(string(b), "SecretDigest") {
		t.Fatalf("SecretEntry leaked into JSON: %s (err=%v)", b, err)
	}

	// Token is canonical-invariant for SecretEntry, changes on secret edits, and differs from non-secret entries.
	if Token([]Entry{secA}) != Token([]Entry{secASameCanon}) {
		t.Fatal("secret token depended on JSON formatting")
	}
	if Token([]Entry{secA}) == Token([]Entry{secB}) {
		t.Fatal("secret token ignored secret value edit")
	}
	if Token([]Entry{secA}) == Token([]Entry{plainSame}) {
		t.Fatal("secret entry collided with non-secret entry token")
	}
	if Token([]Entry{secA}) == Token(nil) {
		t.Fatal("secret entry ignored in token")
	}

	// Even when incoming carries clean values or matches raw JSON, cur.Secret forces StatusDiffers with no leaked current bytes.
	incoming := []Entry{
		entry("corp", `{"args":["--model","opus"]}`),
		entry("newItem", `{"args":["--fast"]}`),
	}
	current := []Entry{secA}
	runs := func(e Entry) []Run {
		return []Run{{Label: "启动命令", Text: string(e.Value)}}
	}
	exists := func(string) bool { return true }

	planItems := Plan(incoming, current, exists, nil, runs)
	detailItems, detailToken := PlanWithToken(incoming, current, exists, nil, runs, true)
	briefItems, briefToken := PlanWithToken(incoming, current, exists, nil, runs, false)

	wantToken := Token(current)
	if detailToken != wantToken || briefToken != wantToken {
		t.Fatalf("tokens mismatch: detail=%q brief=%q want=%q", detailToken, briefToken, wantToken)
	}
	if !reflect.DeepEqual(detailItems, planItems) {
		t.Fatalf("PlanWithToken(detail=true) != Plan:\n got=%+v\nwant=%+v", detailItems, planItems)
	}

	corp := detailItems[0]
	if corp.Status != StatusDiffers || corp.Reason != SecretCurrentReason {
		t.Fatalf("corp item = %+v, want StatusDiffers with SecretCurrentReason", corp)
	}
	if len(corp.Current) != 0 || len(corp.Changes) != 0 {
		t.Fatalf("corp item leaked Current/Changes: %+v", corp)
	}
	if len(corp.Runs) != 1 || corp.Runs[0].Text != `{"args":["--model","opus"]}` || corp.Runs[0].Current != "" {
		t.Fatalf("corp runs = %+v, want incoming run with empty Current", corp.Runs)
	}
	if b, _ := json.Marshal(detailItems); strings.Contains(string(b), rawSecret) {
		t.Fatalf("preview JSON leaked raw secret: %s", b)
	}

	if briefItems[0].Status != StatusDiffers || briefItems[0].Reason != SecretCurrentReason || len(briefItems[0].Runs) != 0 || len(briefItems[0].Changes) != 0 {
		t.Fatalf("brief corp item = %+v", briefItems[0])
	}
	if chosen := Chosen(briefItems, false); chosen["corp"] || !chosen["newItem"] {
		t.Fatalf("overwrite=false selected secret-backed key: %v", chosen)
	}
	if chosen := Chosen(briefItems, true); !chosen["corp"] || !chosen["newItem"] {
		t.Fatalf("overwrite=true omitted secret-backed key: %v", chosen)
	}
}
