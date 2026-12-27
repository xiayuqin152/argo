package notify

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"slices"
	"strings"

	"loom/internal/statefile"
)

const configVersion = 1

type config struct {
	Version   int      `json:"version"`
	PublicURL string   `json:"publicUrl,omitempty"`
	Targets   []Target `json:"targets"`
	// foreign are targets of a kind a newer build added and extra its
	// top-level members: kept verbatim, never used (BG54-02).
	foreign []json.RawMessage
	extra   map[string]json.RawMessage
}

func newConfig() config { return config{Version: configVersion, Targets: []Target{}} }

func (c config) foreignIDs() map[string]bool {
	if len(c.foreign) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(c.foreign))
	for _, b := range c.foreign {
		var t struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(b, &t) == nil && t.ID != "" {
			ids[t.ID] = true
		}
	}
	return ids
}

// configKind is notify.json (D68).
var configKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "notify", Class: "notify", Label: "通知目标配置",
	Root: statefile.ConfigRoot, Glob: "notify.json", Current: configVersion, Legacy: 1,
})

// readConfig loads the private target file. A missing file is an empty
// configuration. Unreadable bytes are set aside, a target that fails
// validation is set aside on its own (the others keep sending), and a newer
// build's file is used read-only; nothing is ever silently reset. Values a
// newer build added without a version bump (an event name, a target kind,
// a member) are not errors: they are ignored here and written back as they
// were.
func readConfig(path string) (config, error) {
	doc, err := configKind.Load(path)
	if err != nil || doc.Data == nil {
		return newConfig(), err
	}
	var raw struct {
		Version   int               `json:"version"`
		PublicURL string            `json:"publicUrl"`
		Targets   []json.RawMessage `json:"targets"`
	}
	var all map[string]json.RawMessage
	if doc.Data[0] != '{' {
		err = fmt.Errorf("需要 JSON 对象")
	} else if err = json.Unmarshal(doc.Data, &raw); err == nil {
		err = json.Unmarshal(doc.Data, &all)
	}
	if err != nil {
		_, err = configKind.Reject(path, doc, err)
		return newConfig(), err
	}
	c := config{Version: raw.Version, PublicURL: raw.PublicURL, Targets: []Target{}}
	for k, v := range all {
		if k != "version" && k != "publicUrl" && k != "targets" {
			if c.extra == nil {
				c.extra = map[string]json.RawMessage{}
			}
			c.extra[k] = v
		}
	}
	var bad []json.RawMessage
	var reasons []string
	for _, b := range raw.Targets {
		var t Target
		err := json.Unmarshal(b, &t)
		switch {
		case err == nil && validID(t.ID) && !validKind(t.Kind):
			c.foreign = append(c.foreign, b)
			continue
		case err == nil:
			err = validateStored(t)
		}
		if err != nil {
			bad = append(bad, b)
			reasons = append(reasons, fmt.Sprintf("通知目标 %s 无效：%v", t.ID, err))
			continue
		}
		c.Targets = append(c.Targets, t)
	}
	if len(c.foreign) > 0 {
		msg := fmt.Sprintf("通知目标配置里有 %d 个本版本不认识类型的目标（由更新版本的 Argo 写入），本版本不向它们发送，文件里原样保留", len(c.foreign))
		if statefile.Report(statefile.Warning{Component: configKind.Name, Reason: "newer-targets", Message: msg}) {
			log.Print(msg)
		}
	}
	if len(bad) > 0 && !doc.ReadOnly {
		if _, err := configKind.QuarantineItems(path, bad, strings.Join(reasons, "；")); err != nil {
			return config{}, err
		}
		if err := writeConfig(path, c); err != nil {
			return config{}, err
		}
	}
	return c, nil
}

// writeConfig replaces path atomically with a private 0600 file. A failed
// write never leaves a partial configuration.
func writeConfig(path string, c config) error {
	targets := make([]json.RawMessage, 0, len(c.Targets)+len(c.foreign))
	for _, t := range c.Targets {
		b, err := json.Marshal(t)
		if err != nil {
			return err
		}
		targets = append(targets, b)
	}
	targets = append(targets, c.foreign...)
	doc := map[string]any{"version": configVersion, "targets": targets}
	if c.PublicURL != "" {
		doc["publicUrl"] = c.PublicURL
	}
	for k, v := range c.extra {
		if _, ok := doc[k]; !ok {
			doc[k] = v
		}
	}
	return configKind.Write(path, doc)
}

func validKind(kind string) bool { return kind == KindLark || kind == KindJSON || kind == KindAPNS }

// validTargetURL requires https, or plain http only for a loopback host so
// tests and local receivers never send credentials in the clear off-machine.
func validTargetURL(raw string) error {
	if raw == "" {
		return errors.New("URL 不能为空")
	}
	if len(raw) > maxURL {
		return fmt.Errorf("URL 过长（上限 %d 字节）", maxURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("URL 无效：%v", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("URL 只接受 https；本地回环地址可用 http")
	}
	if u.Host == "" {
		return errors.New("URL 缺少主机名")
	}
	if u.User != nil {
		return errors.New("URL 不能包含用户名或密码")
	}
	if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
		return errors.New("http 只允许本地回环地址；外部地址必须使用 https")
	}
	return nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validPublicURL accepts the optional externally reachable base address. It is
// only used to build a link back to an Agent terminal; an empty value means no
// link. Query strings and fragments would make the Agent parameters ambiguous.
func validPublicURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("外部地址必须是完整的 http(s) URL")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("外部地址不能包含查询参数或片段")
	}
	if u.User != nil {
		return errors.New("外部地址不能包含用户名或密码")
	}
	return nil
}

// validateEvents checks a requested event list. kept are the names a newer
// build added that the target already had: the page sends them back.
func validateEvents(events []string, kept ...string) error {
	if len(events) == 0 {
		return errors.New("至少选择一个事件")
	}
	seen := map[string]bool{}
	for _, e := range events {
		if !knownEvent(e) && !slices.Contains(kept, e) && e != "" {
			return fmt.Errorf("未知事件 %q", e)
		}
		if e == "" {
			return errors.New("事件名为空")
		}
		if seen[e] {
			return fmt.Errorf("事件 %q 重复", e)
		}
		seen[e] = true
	}
	return nil
}

// validateStored checks a target read from disk. Disabled targets keep their
// event list and URL; only their IDs/fields must still be well formed.
func validateStored(t Target) error {
	if isPush(t) {
		if !validID(t.ID) {
			return errors.New("APNs 目标 id 无效")
		}
		return validPush(t)
	}
	if t.Push != nil {
		return errors.New("webhook 不能携带 APNs 注册")
	}
	if !validID(t.ID) {
		return fmt.Errorf("id %q 无效", t.ID)
	}
	if strings.TrimSpace(t.Name) == "" {
		return errors.New("名称不能为空")
	}
	if !validKind(t.Kind) {
		return fmt.Errorf("类型 %q 无效", t.Kind)
	}
	if err := validTargetURL(t.URL); err != nil {
		return err
	}
	if err := validateEvents(t.Events, t.Events...); err != nil { // a newer build's event is not an error
		return err
	}
	if len(t.Secret) > maxSecret {
		return fmt.Errorf("密文过长（上限 %d 字节）", maxSecret)
	}
	return nil
}

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func newID() string {
	var b [9]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The process cannot produce a safe identifier; failing here would
		// surface as an explicit API error instead of a guessable id.
		return ""
	}
	return "nt_" + hex.EncodeToString(b[:])
}

// redactedURL is safe for logs and error text: no userinfo, path or query.
// Feishu bot tokens live in the path, so even the path is omitted.
func redactedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "（无效地址）"
	}
	return u.Scheme + "://" + u.Host + "/…"
}
