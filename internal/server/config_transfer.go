package server

// Configuration export and import (FT28-01): 「导出配置…」 reads this host's
// user configuration from each owner, without credentials; 「导入配置…」
// previews a file item by item, then writes only the sections and items the
// user confirmed through each owner's own atomic writer, after a backup of
// every file it is about to change (D68).
//
//	GET  /api/config/export          → configxfer.Machine
//	POST /api/config/import/preview  {machine} → {sections:[{id,label,token,items}]}
//	POST /api/config/import          {machine, apply:{id:{overwrite}}, tokens:{id:token}, page}
//
// The import re-reads the host and refuses (409 config_changed) when a
// selected section is no longer what its preview showed. Sections are
// written in order; the first failure stops the rest, and every section
// written before it stays written. A second import of the same file
// therefore only writes what is still missing.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/configfile"
	"loom/internal/configxfer"
	"loom/internal/fetch"
	"loom/internal/heal"
	"loom/internal/notify"
	"loom/internal/paths"
	"loom/internal/quickcommands"
	"loom/internal/tpsmeter"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

// ConfigSwitch is one on/off setting a feature module owns (「Agent 改文件前
// 要我确认」, automatic checkpoints, the browser and phone Agent tools). File
// is what the import backs up before Set.
type ConfigSwitch struct {
	ID, Label, File string
	Get             func() (bool, error)
	Set             func(bool) error
}

// ConfigNotify is the owner of the notification targets (internal/notify).
type ConfigNotify interface {
	ConfigFile() string
	ExportTargetOptions() []notify.TargetOptions
	ImportTargetOptions([]notify.TargetOptions) error
}

// configSection is one category of the file. export lists the host's
// current entries; skip says why an incoming entry cannot be written here;
// apply writes the chosen incoming entries through the owner.
type configSection struct {
	id, label string
	files     func() []string
	export    func() ([]configxfer.Entry, []configxfer.Omitted, error)
	// current is what an import compares against when it differs from the
	// export (roles: the defaults apply but are not the user's to export).
	current func() ([]configxfer.Entry, error)
	skip    func(configxfer.Entry) string
	// runs lists what an entry makes this host run once written (BG58-01);
	// nil for sections that run nothing.
	runs func(configxfer.Entry) []configxfer.Run
	// localize rewrites an incoming entry to this host's key and path for
	// the same thing when the file names it by another path (a symlink,
	// macOS /tmp is /private/tmp).
	localize func(configxfer.Entry) configxfer.Entry
	apply    func([]configxfer.Entry) error
}

func (s *Server) registerConfigTransfer(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/config/export", s.configExport)
	mux.HandleFunc("POST /api/config/import/preview", s.configImportPreview)
	mux.HandleFunc("POST /api/config/import", s.configImport)
}

func entryOf(key, label string, v any, paths ...string) (configxfer.Entry, error) {
	b, err := json.Marshal(v)
	return configxfer.Entry{Key: key, Label: label, Value: b, Paths: paths}, err
}

func secretEntryOf(key, label string, v any, paths ...string) (configxfer.Entry, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return configxfer.Entry{}, err
	}
	return configxfer.SecretEntry(key, label, b, paths...), nil
}

func statePath(name string) string {
	p, err := paths.State(name)
	if err != nil {
		return ""
	}
	return p
}

func configJSONPath() string {
	p, err := configfile.Path()
	if err != nil {
		return ""
	}
	return p
}

// shellQuote writes argv the way a shell line would read it back.
func shellQuote(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:=@%+,-") == "" {
			out[i] = a
		} else {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

// runIf is one Run, or none for empty text.
func runIf(label, text string) []configxfer.Run {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []configxfer.Run{{Label: label, Text: text}}
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// configSections lists the categories in the order an import writes them.
func (s *Server) configSections() []configSection {
	list := []configSection{
		s.profilesSection(), s.switchesSection(), s.rolesSection(),
		s.quickSection(), s.worktreeSetupSection(),
	}
	if len(s.ConfigSwitches) > 0 {
		list = append(list, s.agentSwitchesSection())
	}
	list = append(list, s.continueSection())
	if s.ConfigNotify != nil {
		list = append(list, s.notifySection())
	}
	return list
}

// ---- CLI profiles (config.json "profiles") ----

func profilePaths(p model.Profile) []string {
	var out []string
	if filepath.IsAbs(p.Command) {
		out = append(out, p.Command)
	}
	if p.NativeHome != "" {
		out = append(out, p.NativeHome)
	}
	return out
}

func (s *Server) profilesSection() configSection {
	return configSection{id: "profiles", label: "CLI 配置",
		files: func() []string { return []string{configJSONPath()} },
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			list, err := providers.ConfiguredProfiles()
			if err != nil {
				return nil, nil, err
			}
			var out []configxfer.Entry
			var omitted []configxfer.Omitted
			for _, p := range list {
				label := p.Name
				if label == "" {
					label = p.Command
				}
				if configxfer.SecretArgs(p.Args) {
					omitted = append(omitted, configxfer.Omitted{Section: "profiles", Label: label, Reason: "参数里有凭据"})
					continue
				}
				e, err := entryOf(providers.ProfileID(p), label, p, profilePaths(p)...)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, e)
			}
			return out, omitted, nil
		},
		current: func() ([]configxfer.Entry, error) {
			list, err := providers.ConfiguredProfiles()
			if err != nil {
				return nil, err
			}
			out := make([]configxfer.Entry, 0, len(list))
			for _, p := range list {
				label := p.Name
				if label == "" {
					label = p.Command
				}
				var (
					e   configxfer.Entry
					err error
				)
				if configxfer.SecretArgs(p.Args) {
					e, err = secretEntryOf(providers.ProfileID(p), label, p, profilePaths(p)...)
				} else {
					e, err = entryOf(providers.ProfileID(p), label, p, profilePaths(p)...)
				}
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			}
			return out, nil
		},
		localize: func(e configxfer.Entry) configxfer.Entry {
			// Older exports keyed unnamed aliases by the bare command.
			var p model.Profile
			if json.Unmarshal(e.Value, &p) == nil && p.Alias && p.Name == "" && e.Key == p.Command {
				e.Key = providers.ProfileID(p)
			}
			return e
		},
		skip: func(e configxfer.Entry) string {
			var p model.Profile
			if err := json.Unmarshal(e.Value, &p); err != nil || providers.ProfileID(p) != e.Key {
				return "已跳过：内容无效"
			}
			if err := providers.ValidateProfiles([]model.Profile{p}); err != nil {
				return "已跳过：" + err.Error()
			}
			for _, need := range profilePaths(p) {
				if !containsPath(e.Paths, need) {
					return "已跳过：内容无效"
				}
			}
			return ""
		},
		runs: func(e configxfer.Entry) []configxfer.Run {
			var p model.Profile
			if json.Unmarshal(e.Value, &p) != nil {
				return nil
			}
			return runIf("启动命令", shellQuote(append([]string{p.Command}, p.Args...)))
		},
		apply: func(entries []configxfer.Entry) error {
			list := make([]model.Profile, 0, len(entries))
			for _, e := range entries {
				var p model.Profile
				if err := json.Unmarshal(e.Value, &p); err != nil {
					return err
				}
				list = append(list, p)
			}
			if err := providers.ImportProfiles(list); err != nil {
				return err
			}
			if s.UsageProfilesChanged != nil {
				s.UsageProfilesChanged()
			}
			s.StartAutoAliases()
			return nil
		}}
}

// containsPath keeps a file from naming a path in a value without listing it
// in Paths, which would skip the existence check.
func containsPath(list []string, p string) bool {
	for _, x := range list {
		if x == p {
			return true
		}
	}
	return false
}

// ExtConfigKey is one boolean switch key in config.json owned by an extension.
type ExtConfigKey struct {
	Key   string
	Label string
	Set   func(bool) error
}

// ---- switches and network (config.json) ----

var switchLabels = map[string]string{
	"network": "远程代理", "tps": "TPS 网关校准", "heal": "上游错误自愈规则",
}

var switchOrder = []string{"network", "tps", "heal"}

// stripProxyPassword drops the password of a proxy URL; ok is false when
// there was one.
func stripProxyPassword(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw, true
	}
	if _, has := u.User.Password(); !has {
		return raw, true
	}
	u.User = url.User(u.User.Username())
	return u.String(), false
}

// keepProxyPassword puts the host's own password back when the imported
// proxy is the same address and user without one (the export removed it).
func keepProxyPassword(imported, current string) string {
	in, err1 := url.Parse(imported)
	cur, err2 := url.Parse(current)
	if err1 != nil || err2 != nil || in.User == nil || cur.User == nil {
		return imported
	}
	if _, has := in.User.Password(); has {
		return imported
	}
	pw, has := cur.User.Password()
	if !has || in.Scheme != cur.Scheme || in.Host != cur.Host || in.User.Username() != cur.User.Username() {
		return imported
	}
	in.User = url.UserPassword(in.User.Username(), pw)
	return in.String()
}

func (s *Server) extConfigKey(key string) (ExtConfigKey, bool) {
	for _, k := range s.ExtConfigKeys {
		if k.Key == key {
			return k, true
		}
	}
	return ExtConfigKey{}, false
}

func (s *Server) switchesSection() configSection {
	read := func(forExport bool) ([]configxfer.Entry, []configxfer.Omitted, error) {
		cfg, _, err := configfile.Read()
		if err != nil {
			return nil, nil, err
		}
		var out []configxfer.Entry
		var omitted []configxfer.Omitted
		order := make([]string, 0, len(s.ExtConfigKeys)+len(switchOrder))
		labels := maps.Clone(switchLabels)
		for _, ek := range s.ExtConfigKeys {
			order = append(order, ek.Key)
			labels[ek.Key] = ek.Label
		}
		order = append(order, switchOrder...)
		for _, key := range order {
			raw, ok := cfg[key]
			if !ok || string(raw) == "null" {
				continue
			}
			var (
				v      any = raw
				secret bool
			)
			switch key {
			case "network":
				st, err := fetch.LoadNetworkSettings()
				if err != nil {
					return nil, nil, err
				}
				var clean bool
				if st.Proxy, clean = stripProxyPassword(st.Proxy); !clean && forExport {
					omitted = append(omitted, configxfer.Omitted{Section: "switches", Label: "远程代理的密码", Reason: "凭据需重新填写"})
				}
				v = st
			case "heal":
				rules, def, _, err := heal.Rules()
				if err != nil {
					return nil, nil, err
				}
				if def {
					continue
				}
				if forExport {
					kept := []heal.Rule{}
					for _, r := range rules {
						if configxfer.SecretArgs(r.Command) {
							omitted = append(omitted, configxfer.Omitted{Section: "switches", Label: "自愈规则 " + r.ID, Reason: "命令里有凭据"})
							continue
						}
						kept = append(kept, r)
					}
					v = kept
				} else {
					if rules == nil {
						rules = []heal.Rule{}
					}
					for _, r := range rules {
						if configxfer.SecretArgs(r.Command) {
							secret = true
							break
						}
					}
					v = rules
				}
			case "tps":
				// The metrics URL is the whole of this item, so one that
				// carries a credential is omitted as an item, not exported
				// under another field name: its query token or userinfo
				// would leave the host with it.
				var g tpsmeter.GatewaySettings
				if err := json.Unmarshal(raw, &g); err != nil {
					return nil, nil, err
				}
				if configxfer.SecretURL(g.MetricsURL) || configxfer.SecretText(g.MetricsURL) {
					if forExport {
						omitted = append(omitted, configxfer.Omitted{Section: "switches", Label: labels["tps"], Reason: "网关指标地址里有凭据"})
						continue
					}
					secret = true
				}
				v = g
			}
			var e configxfer.Entry
			if secret {
				e, err = secretEntryOf(key, labels[key], v)
			} else {
				e, err = entryOf(key, labels[key], v)
			}
			if err != nil {
				return nil, nil, err
			}
			out = append(out, e)
		}
		return out, omitted, nil
	}
	return configSection{id: "switches", label: "开关与网络",
		files:  func() []string { return []string{configJSONPath()} },
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) { return read(true) },
		current: func() ([]configxfer.Entry, error) {
			entries, _, err := read(false)
			return entries, err
		},
		skip: func(e configxfer.Entry) string {
			var err error
			if _, ok := s.extConfigKey(e.Key); ok {
				var b bool
				err = json.Unmarshal(e.Value, &b)
			} else {
				switch e.Key {
				case "network":
					var st fetch.NetworkSettings
					if err = json.Unmarshal(e.Value, &st); err == nil {
						_, err = fetch.NormalizeNetworkSettings(st)
					}
				case "tps":
					var g tpsmeter.GatewaySettings
					if err = json.Unmarshal(e.Value, &g); err == nil {
						err = g.Validate()
					}
				case "heal":
					var rules []heal.Rule
					if err = json.Unmarshal(e.Value, &rules); err == nil {
						err = heal.ValidateRules(rules)
					}
				default:
					return "已跳过：这版 Argo 不认识这一项"
				}
			}
			if err != nil {
				return "已跳过：" + err.Error()
			}
			return ""
		},
		runs: func(e configxfer.Entry) []configxfer.Run {
			var rules []heal.Rule
			if e.Key != "heal" || json.Unmarshal(e.Value, &rules) != nil {
				return nil
			}
			var out []configxfer.Run
			for _, r := range rules {
				out = append(out, runIf("自愈规则 "+r.ID, shellQuote(r.Command))...)
			}
			return out
		},
		apply: func(entries []configxfer.Entry) error {
			for _, e := range entries {
				var err error
				if ek, ok := s.extConfigKey(e.Key); ok {
					var b bool
					if err = json.Unmarshal(e.Value, &b); err == nil && ek.Set != nil {
						err = ek.Set(b)
					}
				} else {
					switch e.Key {
					case "network":
						var st fetch.NetworkSettings
						if err = json.Unmarshal(e.Value, &st); err == nil {
							if cur, cerr := fetch.LoadNetworkSettings(); cerr == nil {
								st.Proxy = keepProxyPassword(st.Proxy, cur.Proxy)
							}
							_, err = fetch.SaveNetworkSettings(st)
						}
					case "tps":
						var g tpsmeter.GatewaySettings
						if err = json.Unmarshal(e.Value, &g); err == nil {
							if err = tpsmeter.SaveGatewaySettings(g); err == nil {
								s.TPS.SetGatewaySettings(g)
							}
						}
					case "heal":
						var rules []heal.Rule
						if err = json.Unmarshal(e.Value, &rules); err == nil {
							err = heal.SaveRules(rules)
						}
					}
				}
				if err != nil {
					return fmt.Errorf("%s：%w", switchLabels[e.Key], err)
				}
			}
			return nil
		}}
}

// ---- roles (roles.json) ----

func (s *Server) rolesSection() configSection {
	return configSection{id: "roles", label: "角色",
		files: func() []string {
			p, _ := providers.RolesPath()
			return []string{p}
		},
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			roles, custom, err := providers.LoadRoles()
			if err != nil || !custom {
				return nil, nil, err
			}
			var out []configxfer.Entry
			var omitted []configxfer.Omitted
			for _, r := range roles {
				if configxfer.SecretText(r.Check) {
					omitted = append(omitted, configxfer.Omitted{Section: "roles", Label: r.Name, Reason: "复核命令里有凭据"})
					continue
				}
				e, err := entryOf(strings.ToLower(r.Name), r.Name, r)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, e)
			}
			return out, omitted, nil
		},
		current: func() ([]configxfer.Entry, error) {
			roles, _, err := providers.LoadRoles()
			if err != nil {
				return nil, err
			}
			out := make([]configxfer.Entry, 0, len(roles))
			for _, r := range roles {
				var (
					e   configxfer.Entry
					err error
				)
				if configxfer.SecretText(r.Check) {
					e, err = secretEntryOf(strings.ToLower(r.Name), r.Name, r)
				} else {
					e, err = entryOf(strings.ToLower(r.Name), r.Name, r)
				}
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			}
			return out, nil
		},
		skip: func(e configxfer.Entry) string {
			var r providers.Role
			if err := json.Unmarshal(e.Value, &r); err != nil || strings.ToLower(r.Name) != e.Key {
				return "已跳过：内容无效"
			}
			if err := providers.ValidateRoles([]providers.Role{r}); err != nil {
				return "已跳过：" + err.Error()
			}
			return ""
		},
		runs: func(e configxfer.Entry) []configxfer.Run {
			var r providers.Role
			if json.Unmarshal(e.Value, &r) != nil {
				return nil
			}
			return runIf("复核命令", r.Check)
		},
		apply: func(entries []configxfer.Entry) error {
			roles, _, err := providers.LoadRoles()
			if err != nil {
				return err
			}
			for _, e := range entries {
				var r providers.Role
				if err := json.Unmarshal(e.Value, &r); err != nil {
					return err
				}
				i := 0
				for i < len(roles) && !strings.EqualFold(roles[i].Name, r.Name) {
					i++
				}
				if i < len(roles) {
					roles[i] = r
				} else {
					roles = append(roles, r)
				}
			}
			return providers.SaveRoles(roles)
		}}
}

// ---- quick commands (quick-commands.json) ----

// quickValue is a command as the file carries it: no id, and the project by
// its directory (ids differ between hosts).
type quickValue struct {
	Project string             `json:"project,omitempty"`
	Item    quickcommands.Item `json:"item"`
}

func (s *Server) quickSection() configSection {
	var (
		projects       []workspace.Project
		projectsLoaded bool
		projectsErr    error
		byCanon        map[string]workspace.Project
		canonCache     map[string]string
	)
	loadProjects := func() ([]workspace.Project, error) {
		if !projectsLoaded {
			projects, projectsErr = s.WS.Projects()
			projectsLoaded = true
		}
		return projects, projectsErr
	}
	lookupProject := func(path string) (workspace.Project, bool) {
		if path == "" {
			return workspace.Project{}, false
		}
		list, err := loadProjects()
		if err != nil {
			return workspace.Project{}, false
		}
		if byCanon == nil {
			byCanon = make(map[string]workspace.Project, len(list))
			canonCache = make(map[string]string, len(list))
			for _, p := range list {
				if p.Path == "" {
					continue
				}
				c := paths.Canonical(p.Path)
				canonCache[p.Path] = c
				if _, exists := byCanon[c]; !exists {
					byCanon[c] = p
				}
			}
		}
		c, ok := canonCache[path]
		if !ok {
			c = paths.Canonical(path)
			canonCache[path] = c
		}
		p, ok := byCanon[c]
		return p, ok
	}
	quickImport := func(e configxfer.Entry) (quickcommands.Imported, error) {
		var v quickValue
		if err := json.Unmarshal(e.Value, &v); err != nil {
			return quickcommands.Imported{}, errors.New("内容无效")
		}
		if v.Project != "" && !containsPath(e.Paths, v.Project) || v.Item.CWD.Path != "" && !containsPath(e.Paths, v.Item.CWD.Path) {
			return quickcommands.Imported{}, errors.New("内容无效")
		}
		projectID := ""
		var preloaded *workspace.Project
		if v.Project != "" {
			proj, ok := lookupProject(v.Project)
			if !ok {
				return quickcommands.Imported{}, fmt.Errorf("这台主机没有目录为 %s 的项目", v.Project)
			}
			projectID = proj.ID
			preloaded = &proj
		}
		it := v.Item
		it.ID = ""
		if err := s.validateQuickCommandWithProject(&it, projectID, preloaded); err != nil {
			return quickcommands.Imported{}, errors.New(strings.TrimPrefix(err.Error(), errInvalid.Error()+"："))
		}
		wantKey := "global/" + it.Name
		if preloaded != nil {
			wantKey = "project:" + preloaded.Path + "/" + it.Name
		}
		if e.Key != wantKey {
			return quickcommands.Imported{}, errors.New("内容无效")
		}
		return quickcommands.Imported{ProjectID: projectID, Item: it}, nil
	}
	return configSection{id: "quickCommands", label: "常用命令",
		files: func() []string { return []string{s.quick.Path()} },
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			global, projects, err := s.quick.All()
			if err != nil {
				return nil, nil, err
			}
			plist, err := loadProjects()
			if err != nil {
				return nil, nil, err
			}
			var out []configxfer.Entry
			var omitted []configxfer.Omitted
			add := func(projectPath, projectName string, items []quickcommands.Item) error {
				seen := map[string]int{}
				for _, it := range items {
					label := it.Name
					if projectName != "" {
						label = projectName + " · " + it.Name
					}
					if configxfer.SecretText(it.Command) || configxfer.SecretText(it.Prompt) || configxfer.SecretText(it.Text) {
						omitted = append(omitted, configxfer.Omitted{Section: "quickCommands", Label: label, Reason: "内容里有凭据"})
						continue
					}
					seen[it.Name]++
					if seen[it.Name] > 1 {
						continue // the import matches by name; only the first of a name exists for it
					}
					key := "global/" + it.Name
					var need []string
					if projectPath != "" {
						key = "project:" + projectPath + "/" + it.Name
						need = append(need, projectPath)
					}
					if it.CWD.Kind == quickcommands.CWDPath && it.CWD.Path != "" {
						need = append(need, it.CWD.Path)
					}
					it.ID = ""
					e, err := entryOf(key, label, quickValue{Project: projectPath, Item: it}, need...)
					if err != nil {
						return err
					}
					out = append(out, e)
				}
				return nil
			}
			if err := add("", "", global); err != nil {
				return nil, nil, err
			}
			for _, p := range plist {
				if err := add(p.Path, p.Name, projects[p.ID]); err != nil {
					return nil, nil, err
				}
			}
			return out, omitted, nil
		},
		current: func() ([]configxfer.Entry, error) {
			global, projects, err := s.quick.All()
			if err != nil {
				return nil, err
			}
			plist, err := loadProjects()
			if err != nil {
				return nil, err
			}
			var out []configxfer.Entry
			add := func(projectPath, projectName string, items []quickcommands.Item) error {
				seen := map[string]int{}
				for _, it := range items {
					// Match quickcommands.Store.Import's first-match-by-name replacement
					// before checking for credentials so a secret first entry protects
					// its key even if a later duplicate name is clean.
					seen[it.Name]++
					if seen[it.Name] > 1 {
						continue
					}
					label := it.Name
					if projectName != "" {
						label = projectName + " · " + it.Name
					}
					key := "global/" + it.Name
					var need []string
					if projectPath != "" {
						key = "project:" + projectPath + "/" + it.Name
						need = append(need, projectPath)
					}
					if it.CWD.Kind == quickcommands.CWDPath && it.CWD.Path != "" {
						need = append(need, it.CWD.Path)
					}
					it.ID = ""
					val := quickValue{Project: projectPath, Item: it}
					var (
						e   configxfer.Entry
						err error
					)
					if configxfer.SecretText(it.Command) || configxfer.SecretText(it.Prompt) || configxfer.SecretText(it.Text) {
						e, err = secretEntryOf(key, label, val, need...)
					} else {
						e, err = entryOf(key, label, val, need...)
					}
					if err != nil {
						return err
					}
					out = append(out, e)
				}
				return nil
			}
			if err := add("", "", global); err != nil {
				return nil, err
			}
			for _, p := range plist {
				if err := add(p.Path, p.Name, projects[p.ID]); err != nil {
					return nil, err
				}
			}
			return out, nil
		},
		localize: func(e configxfer.Entry) configxfer.Entry {
			var v quickValue
			if json.Unmarshal(e.Value, &v) != nil || v.Project == "" || !containsPath(e.Paths, v.Project) || e.Key != "project:"+v.Project+"/"+v.Item.Name {
				return e
			}
			proj, ok := lookupProject(v.Project)
			own := proj.Path
			if !ok || own == v.Project {
				return e
			}
			for i, p := range e.Paths {
				if p == v.Project {
					e.Paths = append(append([]string{}, e.Paths[:i]...), append([]string{own}, e.Paths[i+1:]...)...)
					break
				}
			}
			v.Project = own
			if b, err := json.Marshal(v); err == nil {
				e.Key, e.Value = "project:"+own+"/"+v.Item.Name, b
			}
			return e
		},
		skip: func(e configxfer.Entry) string {
			if _, err := quickImport(e); err != nil {
				return "已跳过：" + err.Error()
			}
			return ""
		},
		runs: func(e configxfer.Entry) []configxfer.Run {
			var v quickValue
			if json.Unmarshal(e.Value, &v) != nil {
				return nil
			}
			return append(append(runIf("命令", v.Item.Command), runIf("开场 prompt（发给 "+v.Item.CLI+"）", v.Item.Prompt)...),
				runIf("发给 Agent 的消息", v.Item.Text)...)
		},
		apply: func(entries []configxfer.Entry) error {
			list := make([]quickcommands.Imported, 0, len(entries))
			for _, e := range entries {
				in, err := quickImport(e)
				if err != nil {
					return fmt.Errorf("%s：%w", e.Label, err)
				}
				list = append(list, in)
			}
			return s.quick.Import(list)
		}}
}

// ---- worktree initialisation (worktree-setup.json) ----

const portBaseKey = "portBase"

func (s *Server) worktreeSetupSection() configSection {
	resolved := map[string]struct {
		c   worktreesetup.Checkout
		err error
	}{}
	resolve := func(path string) (worktreesetup.Checkout, error) {
		if r, ok := resolved[path]; ok {
			return r.c, r.err
		}
		c, err := worktreesetup.Resolve(path)
		resolved[path] = struct {
			c   worktreesetup.Checkout
			err error
		}{c: c, err: err}
		return c, err
	}
	return configSection{id: "worktreeSetup", label: "工作树初始化",
		files: func() []string {
			p, _ := worktreesetup.StatePath()
			return []string{p}
		},
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			base, repos, err := worktreesetup.Configs()
			if err != nil {
				return nil, nil, err
			}
			var out []configxfer.Entry
			var omitted []configxfer.Omitted
			if base != 0 {
				e, err := entryOf(portBaseKey, "端口起点", base)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, e)
			}
			for _, repo := range slices.Sorted(maps.Keys(repos)) {
				cfg := repos[repo]
				if configxfer.SecretText(cfg.Init) || configxfer.SecretText(cfg.Archive) || configxfer.SecretText(cfg.Check) {
					omitted = append(omitted, configxfer.Omitted{Section: "worktreeSetup", Label: repo, Reason: "脚本里有凭据"})
					continue
				}
				e, err := entryOf("repo:"+repo, repo, cfg, repo)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, e)
			}
			return out, omitted, nil
		},
		current: func() ([]configxfer.Entry, error) {
			base, repos, err := worktreesetup.Configs()
			if err != nil {
				return nil, err
			}
			var out []configxfer.Entry
			if base != 0 {
				e, err := entryOf(portBaseKey, "端口起点", base)
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			}
			for _, repo := range slices.Sorted(maps.Keys(repos)) {
				cfg := repos[repo]
				var (
					e   configxfer.Entry
					err error
				)
				if configxfer.SecretText(cfg.Init) || configxfer.SecretText(cfg.Archive) || configxfer.SecretText(cfg.Check) {
					e, err = secretEntryOf("repo:"+repo, repo, cfg, repo)
				} else {
					e, err = entryOf("repo:"+repo, repo, cfg, repo)
				}
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			}
			return out, nil
		},
		localize: func(e configxfer.Entry) configxfer.Entry {
			if len(e.Paths) == 1 && e.Key == "repo:"+e.Paths[0] {
				if c, err := resolve(e.Paths[0]); err == nil {
					e.Key = "repo:" + c.Repo
				}
			}
			return e
		},
		skip: func(e configxfer.Entry) string {
			if e.Key == portBaseKey {
				var n int
				if err := json.Unmarshal(e.Value, &n); err != nil || n < 1 || n+worktreesetup.SegmentSize-1 > 65535 {
					return "已跳过：端口起点无效"
				}
				return ""
			}
			var cfg worktreesetup.Config
			if !strings.HasPrefix(e.Key, "repo:") || len(e.Paths) != 1 || json.Unmarshal(e.Value, &cfg) != nil {
				return "已跳过：内容无效"
			}
			c, err := resolve(e.Paths[0])
			if err != nil {
				return "已跳过：" + err.Error()
			}
			if e.Key != "repo:"+c.Repo {
				return "已跳过：内容无效"
			}
			return ""
		},
		runs: func(e configxfer.Entry) []configxfer.Run {
			var cfg worktreesetup.Config
			if e.Key == portBaseKey || json.Unmarshal(e.Value, &cfg) != nil {
				return nil
			}
			return append(append(runIf("初始化脚本（新建工作树时自动执行）", cfg.Init),
				runIf("归档脚本（删除工作树前自动执行）", cfg.Archive)...),
				runIf("复核命令（后台任务完成后自动执行）", cfg.Check)...)
		},
		apply: func(entries []configxfer.Entry) error {
			for _, e := range entries {
				if e.Key == portBaseKey {
					var n int
					if err := json.Unmarshal(e.Value, &n); err != nil {
						return err
					}
					if err := worktreesetup.SetPortBase(n); err != nil {
						return err
					}
					continue
				}
				var cfg worktreesetup.Config
				if err := json.Unmarshal(e.Value, &cfg); err != nil {
					return err
				}
				if _, err := worktreesetup.SaveConfig(e.Paths[0], cfg); err != nil {
					return fmt.Errorf("%s：%w", e.Label, err)
				}
			}
			return nil
		}}
}

// ---- on/off settings owned by feature modules ----

func (s *Server) agentSwitchesSection() configSection {
	find := func(id string) (ConfigSwitch, bool) {
		for _, sw := range s.ConfigSwitches {
			if sw.ID == id {
				return sw, true
			}
		}
		return ConfigSwitch{}, false
	}
	return configSection{id: "agentSwitches", label: "Agent 开关",
		files: func() []string {
			var out []string
			for _, sw := range s.ConfigSwitches {
				out = append(out, sw.File)
			}
			return out
		},
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			var out []configxfer.Entry
			for _, sw := range s.ConfigSwitches {
				v, err := sw.Get()
				if err != nil {
					return nil, nil, fmt.Errorf("%s：%w", sw.Label, err)
				}
				e, err := entryOf(sw.ID, sw.Label, v)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, e)
			}
			return out, nil, nil
		},
		skip: func(e configxfer.Entry) string {
			var b bool
			if _, ok := find(e.Key); !ok {
				return "已跳过：这版 Argo 不认识这一项"
			}
			if json.Unmarshal(e.Value, &b) != nil {
				return "已跳过：内容无效"
			}
			return ""
		},
		apply: func(entries []configxfer.Entry) error {
			for _, e := range entries {
				sw, _ := find(e.Key)
				var b bool
				if err := json.Unmarshal(e.Value, &b); err != nil {
					return err
				}
				if err := sw.Set(b); err != nil {
					return fmt.Errorf("%s：%w", sw.Label, err)
				}
			}
			return nil
		}}
}

func (s *Server) continueSection() configSection {
	const key = "plan"
	// One entry for the file: plan continuation and 「出错后自动续跑」
	// (errors, FT154-01).
	const label = "自动续跑（计划没做完时、出错后）"
	return configSection{id: "autoContinue", label: "自动续跑",
		files: func() []string { return []string{statePath("auto-continue.json")} },
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			st, err := s.continues.settingsSnapshot()
			if err != nil {
				return nil, nil, err
			}
			e, err := entryOf(key, label, st)
			return []configxfer.Entry{e}, nil, err
		},
		skip: func(e configxfer.Entry) string {
			// Every field is required (U082: no reading of older exports).
			var st struct {
				Plan      *bool `json:"plan"`
				PlanLimit *int  `json:"planLimit"`
				Errors    *bool `json:"errors"`
			}
			if e.Key != key || json.Unmarshal(e.Value, &st) != nil || st.Plan == nil || st.Errors == nil || st.PlanLimit == nil || *st.PlanLimit < 1 || *st.PlanLimit > continuePlanMaxLimit {
				return "已跳过：内容无效"
			}
			return ""
		},
		apply: func(entries []configxfer.Entry) error {
			for _, e := range entries {
				var st continueSettings
				if err := json.Unmarshal(e.Value, &st); err != nil {
					return err
				}
				if _, err := s.continues.updateSettings(&st.Plan, &st.PlanLimit, &st.Errors); err != nil {
					return err
				}
				s.goBG(s.continues.evaluateAll)
			}
			return nil
		}}
}

// ---- notification targets (notify.json): events and switches only ----

func notifyKey(o notify.TargetOptions) string { return o.Kind + "/" + o.Name }

func (s *Server) notifySection() configSection {
	var existing map[string]bool
	return configSection{id: "notify", label: "通知事件",
		files: func() []string { return []string{s.ConfigNotify.ConfigFile()} },
		export: func() ([]configxfer.Entry, []configxfer.Omitted, error) {
			var out []configxfer.Entry
			seen := map[string]bool{}
			for _, o := range s.ConfigNotify.ExportTargetOptions() {
				if seen[notifyKey(o)] {
					continue
				}
				seen[notifyKey(o)] = true
				e, err := entryOf(notifyKey(o), o.Name, o)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, e)
			}
			existing = seen
			return out, nil, nil
		},
		skip: func(e configxfer.Entry) string {
			var o notify.TargetOptions
			if json.Unmarshal(e.Value, &o) != nil || notifyKey(o) != e.Key {
				return "已跳过：内容无效"
			}
			if err := notify.ValidateEvents(o.Events); err != nil {
				return "已跳过：" + err.Error()
			}
			if existing == nil {
				existing = map[string]bool{}
				for _, cur := range s.ConfigNotify.ExportTargetOptions() {
					existing[notifyKey(cur)] = true
				}
			}
			if existing[e.Key] {
				return ""
			}
			return "已跳过：这台主机没有这个通知目标；先在「通知」里添加并填写地址（凭据需重新填写）"
		},
		apply: func(entries []configxfer.Entry) error {
			list := make([]notify.TargetOptions, 0, len(entries))
			for _, e := range entries {
				var o notify.TargetOptions
				if err := json.Unmarshal(e.Value, &o); err != nil {
					return err
				}
				list = append(list, o)
			}
			return s.ConfigNotify.ImportTargetOptions(list)
		}}
}

// ---- handlers ----

func (s *Server) configExport(w http.ResponseWriter, r *http.Request) {
	host, _ := os.Hostname()
	m := configxfer.Machine{Host: host, Sections: map[string][]configxfer.Entry{}}
	for _, sec := range s.configSections() {
		entries, omitted, err := sec.export()
		if err != nil {
			fail(w, fmt.Errorf("读取%s失败：%w", sec.label, err))
			return
		}
		if len(entries) > 0 {
			m.Sections[sec.id] = entries
		}
		m.Omitted = append(m.Omitted, omitted...)
	}
	writeJSON(w, http.StatusOK, m)
}

type configPlan struct {
	ID    string            `json:"id"`
	Label string            `json:"label"`
	Token string            `json:"token"`
	Items []configxfer.Item `json:"items"`
	// entries are the file's entries under this host's keys.
	entries []configxfer.Entry
}

// planConfig previews the requested sections the file has (all sections when
// selected is nil). A section the file lacks is left out; an unknown one in
// m.Sections is an error (a newer Argo wrote the file).
func (s *Server) planConfig(m configxfer.Machine, selected map[string]struct{}, detail bool) ([]configPlan, map[string]configSection, error) {
	if err := m.Validate(); err != nil {
		return nil, nil, invalid("%s", err.Error())
	}
	secs := s.configSections()
	known := make(map[string]configSection, len(secs))
	for _, sec := range secs {
		known[sec.id] = sec
	}
	for id := range m.Sections {
		if _, ok := known[id]; !ok {
			return nil, nil, invalid("这台主机的 Argo 不认识配置类别 %q；升级后再导入", id)
		}
	}
	var out []configPlan
	for _, sec := range secs {
		raw, ok := m.Sections[sec.id]
		if !ok {
			continue
		}
		if selected != nil {
			if _, ok := selected[sec.id]; !ok {
				continue
			}
		}
		incoming := raw
		if sec.localize != nil {
			// Reserve the original keys first. A localized entry must not
			// take another entry's key, in either order.
			incoming = make([]configxfer.Entry, len(raw))
			seen := map[string]bool{}
			for _, e := range raw {
				seen[e.Key] = true
			}
			for i, e := range raw {
				if l := sec.localize(e); l.Key == e.Key || !seen[l.Key] {
					e = l
				}
				seen[e.Key] = true
				incoming[i] = e
			}
		}
		var current []configxfer.Entry
		var err error
		if sec.current != nil {
			current, err = sec.current()
		} else {
			current, _, err = sec.export()
		}
		if err != nil {
			return nil, nil, fmt.Errorf("读取%s失败：%w", sec.label, err)
		}
		var runs func(configxfer.Entry) []configxfer.Run
		if detail {
			runs = sec.runs
		}
		items, token := configxfer.PlanWithToken(incoming, current, pathExists, sec.skip, runs, detail)
		out = append(out, configPlan{ID: sec.id, Label: sec.label, Token: token, Items: items, entries: incoming})
	}
	return out, known, nil
}

func (s *Server) configImportPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Machine configxfer.Machine `json:"machine"`
	}
	if err := decode(r, 8<<20, &body); err != nil {
		fail(w, err)
		return
	}
	plans, _, err := s.planConfig(body.Machine, nil, true)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sections": plans})
}

type configResult struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Status  string   `json:"status"` // done, failed, notRun
	Applied []string `json:"applied"`
	Error   string   `json:"error,omitempty"`
}

func (s *Server) configImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Machine configxfer.Machine `json:"machine"`
		Apply   map[string]struct {
			Overwrite bool `json:"overwrite"`
		} `json:"apply"`
		Tokens map[string]string `json:"tokens"`
		// Page is the page's previous values of what it is about to write;
		// it goes into the same backup.
		Page json.RawMessage `json:"page"`
	}
	if err := decode(r, 8<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if len(body.Page) > 0 && !json.Valid(body.Page) {
		fail(w, invalid("page 不是有效的 JSON"))
		return
	}
	selected := make(map[string]struct{}, len(body.Apply))
	for id := range body.Apply {
		selected[id] = struct{}{}
	}
	plans, known, err := s.planConfig(body.Machine, selected, false)
	if err != nil {
		fail(w, err)
		return
	}
	byID := map[string]configPlan{}
	for _, p := range plans {
		byID[p.ID] = p
	}
	var changed []string
	for id := range body.Apply {
		p, ok := byID[id]
		if !ok {
			fail(w, invalid("文件里没有配置类别 %q", id))
			return
		}
		if body.Tokens[id] != p.Token {
			changed = append(changed, p.Label)
		}
	}
	if len(changed) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "config_changed",
			"error": "预览之后这台主机的配置有变化（" + strings.Join(changed, "、") + "），请重新预览"})
		return
	}
	// Back up every file a selected section writes before the first write.
	var files []string
	seen := map[string]bool{}
	for _, p := range plans {
		if _, ok := body.Apply[p.ID]; !ok {
			continue
		}
		for _, f := range known[p.ID].files() {
			if f != "" && !seen[f] {
				seen[f] = true
				files = append(files, f)
			}
		}
	}
	extra := map[string][]byte{}
	if len(body.Page) > 0 {
		extra["page.json"] = body.Page
	}
	root, err := paths.State("config-backups")
	if err != nil {
		fail(w, err)
		return
	}
	backup, err := configxfer.Backup(root, files, extra, time.Now())
	if err != nil {
		fail(w, fmt.Errorf("备份失败，没有导入任何内容：%w", err))
		return
	}
	results := []configResult{}
	stopped := false
	for _, p := range plans {
		opt, ok := body.Apply[p.ID]
		if !ok {
			continue
		}
		res := configResult{ID: p.ID, Label: p.Label, Applied: []string{}}
		if stopped {
			res.Status = "notRun"
			results = append(results, res)
			continue
		}
		chosen := configxfer.Chosen(p.Items, opt.Overwrite)
		var entries []configxfer.Entry
		for _, e := range p.entries {
			if chosen[e.Key] {
				entries = append(entries, e)
				res.Applied = append(res.Applied, e.Key)
			}
		}
		if len(entries) > 0 {
			if err := known[p.ID].apply(entries); err != nil {
				res.Status, res.Error, res.Applied = "failed", err.Error(), []string{}
				stopped = true
				results = append(results, res)
				continue
			}
		}
		res.Status = "done"
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{"backup": backup, "results": results})
}
