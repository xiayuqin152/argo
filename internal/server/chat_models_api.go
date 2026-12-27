package server

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/restore"
)

type chatModelCurrent struct {
	Observed  string `json:"observed,omitempty"`
	Selection string `json:"selection,omitempty"`
	Default   string `json:"default,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

type chatModelCandidate struct {
	ID        string   `json:"id"`
	Label     string   `json:"label,omitempty"`
	Sources   []string `json:"sources"`
	Rank      int      `json:"rank,omitempty"`
	Speed     string   `json:"speed,omitempty"`
	Quota     string   `json:"quota,omitempty"`
	Strengths string   `json:"strengths,omitempty"`
	Suitable  string   `json:"suitable,omitempty"`
}

type chatModelProfile struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Models  []string `json:"models"`
	Current bool     `json:"current"`
}

type chatModelsResponse struct {
	Engine           string               `json:"engine"`
	Managed          bool                 `json:"managed"`
	Profile          string               `json:"profile,omitempty"`
	Current          chatModelCurrent     `json:"current"`
	CanSwitchInPlace bool                 `json:"canSwitchInPlace"`
	CanRestartFresh  bool                 `json:"canRestartFresh"`
	Candidates       []chatModelCandidate `json:"candidates"`
	Profiles         []chatModelProfile   `json:"profiles"`
}

// terminalChatModels handles GET /api/terminals/{id}/chat/models: strictly
// read-only local model candidate and compatible-profile discovery. Zero
// network calls, zero CLI subprocess execution, zero secret keys, and zero
// local filesystem paths are ever returned.
func (s *Server) terminalChatModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	info, err := s.PTY.GetContext(ctx, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	empty := func(managed bool) chatModelsResponse {
		return chatModelsResponse{
			Engine:     "",
			Managed:    managed,
			Candidates: []chatModelCandidate{},
			Profiles:   []chatModelProfile{},
		}
	}

	var (
		engine           string
		managed          bool
		profileName      string
		nativeHome       string
		cwd              string
		launchCWD        string
		execPath         string
		profileArgs      []string
		profileModels    []string
		fallbackModels   []string
		observed         string
		selection        string
		effort           string
		canSwitchInPlace bool
		canRestartFresh  bool
		isResumable      bool
		managedManifest  model.Manifest
		hasManagedTarget bool
		fgProcs          []providers.ForegroundProcess
	)

	if a := agentOf(info); a != nil {
		managed = true
		m, err := s.agents.manifestContext(ctx, a.Run)
		if err != nil {
			agentFail(w, err)
			return
		}
		managedManifest = m
		hasManagedTarget = true
		engine = m.Profile.Engine
		if engine != "claude" && engine != "codex" {
			writeJSON(w, http.StatusOK, empty(true))
			return
		}
		profileName = m.Profile.Name
		nativeHome = providers.RunSessionHome(m)
		cwd = m.CWD
		launchCWD = m.CWD
		profileArgs = m.Profile.Args
		profileModels = m.Profile.Models
		fallbackModels = m.Profile.FallbackModels
		selection = providers.ProfileModel(m.Profile)
		execPath = m.Profile.Path
		if execPath == "" && !m.Profile.Alias && m.Profile.Command != "" {
			if resolved, rerr := providers.Executable(m.Profile); rerr == nil {
				execPath = resolved
			}
		}
		if engine == "claude" && info.Alive && info.PID > 0 {
			if err := ctx.Err(); err != nil {
				fail(w, err)
				return
			}
			fgProcs = s.terminalObservations.foreground(info, providers.ForegroundProcesses)
			if err := ctx.Err(); err != nil {
				fail(w, err)
				return
			}
		}
		if s.agents.ensureLoadedByContext(ctx, a.Run, time.Now().Add(200*time.Millisecond)) {
			if v, _, verr := s.agents.teamWithInfoContext(ctx, a.Run, info.ID, &info, 0, false); verr == nil {
				observed = v.Usage.Model
				effort = v.Effort
				if v.CWD != "" {
					cwd = v.CWD
				}
			}
		}
		if err := ctx.Err(); err != nil {
			fail(w, err)
			return
		}
		resumable := restore.Resumable
		if s.AgentResumable != nil {
			resumable = s.AgentResumable
		}
		isResumable = resumable(m)
		canSwitchInPlace = engine == "claude" && info.Alive
		if engine == "codex" {
			if err := ctx.Err(); err != nil {
				fail(w, err)
				return
			}
			canRestartFresh = m.ForkSourceID == "" && !isResumable && providers.BindExplicit(m).SessionID == "" && providers.LiveCodexThread(m) == ""
		}
	} else {
		if !info.Alive || info.PID <= 0 {
			writeJSON(w, http.StatusOK, empty(false))
			return
		}
		if err := ctx.Err(); err != nil {
			fail(w, err)
			return
		}
		procs := s.terminalObservations.foreground(info, providers.ForegroundProcesses)
		if err := ctx.Err(); err != nil {
			fail(w, err)
			return
		}
		fgProcs = procs
		u, proven := s.unmanagedReadWithCache(ctx, info, procs, unmanagedReadOpts{wantUsage: true, useBindingCache: true}, nil)
		if err := ctx.Err(); err != nil {
			fail(w, err)
			return
		}
		if u == nil || (u.Engine != "claude" && u.Engine != "codex") {
			writeJSON(w, http.StatusOK, empty(false))
			return
		}
		engine = u.Engine
		profileName = u.Name
		cwd = u.CWD
		if cwd == "" {
			cwd = info.CwdNow
		}
		if cwd == "" {
			cwd = info.CWD
		}
		if u.Usage != nil {
			observed = u.Usage.Model
		}
		if observed == "" && proven != nil && proven.Snap != nil && len(proven.Snap.Agents) > 0 {
			observed = proven.Snap.Agents[0].Usage.Model
		}
		effort = u.Effort
		if effort == "" && proven != nil && proven.Snap != nil && len(proven.Snap.Agents) > 0 {
			effort = proven.Snap.Agents[0].Effort
		}
		var b providers.Binding
		if proven != nil {
			b = providers.Binding{SessionID: proven.Session.ID, Transcript: proven.Session.Transcript}
		}
		canSwitchInPlace = engine == "claude" && proven != nil && u.identity.Valid()
		nativeHome = providers.RunSessionHomeFor(model.Manifest{Profile: model.Profile{Engine: engine}}, b)
		execPath = unmanagedExecutablePath(engine, u.Process, procs)
		// The CLI's own foreground argv is the unmanaged launch selection; it
		// also feeds model discovery and default-model resolution.
		if proc, _, ok := unmanagedEngineProcess(engine, procs); ok {
			profileArgs = append([]string(nil), proc.Argv...)
			selection = providers.ProfileModel(model.Profile{Engine: engine, Args: profileArgs})
		}
	}

	userHome, _ := os.UserHomeDir()
	var overrideSettingsPaths []string
	if engine == "claude" {
		addOverrideSettings := func(args []string, procCWD string) {
			baseCWD := procCWD
			if baseCWD == "" {
				baseCWD = cwd
			}
			extracted := providers.ExtractSettingsPathsFromArgs(args, baseCWD, userHome)
			// Preserve CLI last-flag-wins precedence: later --settings flags are highest priority.
			for j := len(extracted) - 1; j >= 0; j-- {
				p := extracted[j]
				if !slices.Contains(overrideSettingsPaths, p) {
					overrideSettingsPaths = append(overrideSettingsPaths, p)
				}
			}
		}
		// Inspect deeper child processes (e.g. claude --settings ...) before parent wrappers.
		for i := len(fgProcs) - 1; i >= 0; i-- {
			procCWD := fgProcs[i].CWD
			if procCWD == "" && fgProcs[i].PID > 0 && hasRelativeSettingsArg(fgProcs[i].Argv) {
				procCWD = providers.ProcessCWDForStart(fgProcs[i].PID, fgProcs[i].Start)
			}
			addOverrideSettings(fgProcs[i].Argv, procCWD)
		}
		addOverrideSettings(profileArgs, launchCWD)
	}

	catalog, catErr := providers.CachedCatalog()
	var catalogProfiles []model.Profile
	var allTiers []providers.ModelTier
	if catErr == nil {
		catalogProfiles = providers.ProfilesFromCatalog(catalog)
		if loaded, _, terr := providers.LoadModelTiersWithCatalog(catalog); terr == nil {
			allTiers = loaded
		}
	}

	// Select tiers matching this profile/engine (and home when known) and build
	// tier metadata lookup preferring exact profile match.
	var matchingTiers []providers.ModelTier
	tierMeta := map[string]providers.ModelTier{}
	exactTier := map[string]bool{}
	for _, t := range allTiers {
		if t.Model == "" {
			continue
		}
		p, matched := providers.MatchProfile(t.CLI, catalogProfiles)
		if matched {
			if p.Engine != engine {
				continue
			}
			isExact := hasManagedTarget && p.Name == managedManifest.Profile.Name
			if hasManagedTarget {
				if !isExact && providers.CheckSwitchProfile(managedManifest, p) != nil {
					if eff, src := providers.EffectiveHome(p); src == providers.HomeSourceUnknown || (nativeHome != "" && !paths.SameDir(nativeHome, eff)) {
						continue
					}
				}
			} else if nativeHome != "" {
				if eff, src := providers.EffectiveHome(p); src != providers.HomeSourceUnknown && !paths.SameDir(nativeHome, eff) {
					continue
				}
			}
			matchingTiers = append(matchingTiers, t)
			if _, exists := tierMeta[t.Model]; !exists || (isExact && !exactTier[t.Model]) {
				tierMeta[t.Model] = t
				if isExact {
					exactTier[t.Model] = true
				}
			}
		} else if hasManagedTarget && t.CLI == managedManifest.Profile.Name {
			matchingTiers = append(matchingTiers, t)
			tierMeta[t.Model] = t
			exactTier[t.Model] = true
		}
	}

	discovered := providers.DiscoverLocalModelsDetailed(providers.ModelDiscoveryOptions{
		Engine:                engine,
		NativeHome:            nativeHome,
		HomeDir:               userHome,
		CWD:                   cwd,
		ExecutablePath:        execPath,
		OverrideSettingsPaths: overrideSettingsPaths,
		ProfileArgs:           profileArgs,
		ProfileModels:         profileModels,
		FallbackModels:        fallbackModels,
		Observed:              observed,
		Selection:             selection,
		Tiers:                 matchingTiers,
	})

	candidates := make([]chatModelCandidate, 0, len(discovered.Models))
	candIndex := make(map[string]int, len(discovered.Models))
	addCandidate := func(id, label string, sources []string) {
		if idx, exists := candIndex[id]; exists {
			if candidates[idx].Label == "" && label != "" {
				candidates[idx].Label = label
			}
			for _, src := range sources {
				if !slices.Contains(candidates[idx].Sources, src) {
					candidates[idx].Sources = append(candidates[idx].Sources, src)
				}
			}
			return
		}
		c := chatModelCandidate{
			ID:      id,
			Label:   label,
			Sources: append([]string{}, sources...),
		}
		if t, ok := tierMeta[id]; ok && (!discovered.Restricted || exactTier[id]) {
			c.Rank = t.Rank
			c.Speed = t.Speed
			c.Quota = t.Quota
			c.Strengths = t.Strengths
			c.Suitable = t.Suitable
		}
		candIndex[id] = len(candidates)
		candidates = append(candidates, c)
	}
	for _, d := range discovered.Models {
		addCandidate(d.ID, d.Label, d.Sources)
	}
	if !discovered.Restricted {
		for _, id := range s.recentLocalModels(engine, nativeHome) {
			addCandidate(id, "", []string{"recent_local"})
		}
	}

	profilesOut := []chatModelProfile{}
	if hasManagedTarget && isResumable && catErr == nil {
		for _, p := range catalog {
			if p.Hidden || !p.Available || p.Engine != engine {
				continue
			}
			if providers.CheckSwitchProfile(managedManifest, p.Profile) != nil {
				continue
			}
			models := []string{}
			for _, raw := range p.Models {
				if id, ok := cleanChatModelID(raw); ok && !slices.Contains(models, id) {
					models = append(models, id)
				}
			}
			cmd := strings.TrimSpace(p.Command)
			if cmd != "" {
				cmd = filepath.Base(cmd)
			}
			profilesOut = append(profilesOut, chatModelProfile{
				Name:    p.Name,
				Command: cmd,
				Models:  models,
				Current: p.Name == managedManifest.Profile.Name,
			})
		}
	}

	obsClean, _ := cleanChatModelID(observed)
	selClean := cleanChatModelValue(selection)
	defaultModel := ""
	if engine == "claude" || engine == "codex" {
		p := model.Profile{Engine: engine, Args: profileArgs, Path: execPath}
		if hasManagedTarget {
			p = managedManifest.Profile
			if p.Path == "" {
				p.Path = execPath
			}
		}
		if p.NativeHome == "" && nativeHome != "" {
			p.NativeHome = nativeHome
		}
		defaultModel = cleanChatModelValue(providers.ResolveDefaultModelAt(p, cwd, p.Path).Model)
	}
	writeConditionalJSON(w, r, chatModelsResponse{
		Engine:  engine,
		Managed: managed,
		Profile: profileName,
		Current: chatModelCurrent{
			Observed:  obsClean,
			Selection: selClean,
			Default:   defaultModel,
			Effort:    effort,
		},
		CanSwitchInPlace: canSwitchInPlace,
		CanRestartFresh:  canRestartFresh,
		Candidates:       candidates,
		Profiles:         profilesOut,
	})
}

// cleanChatModelValue validates a model ID for wire output, returning "" when
// it is empty or unsafe.
func cleanChatModelValue(raw string) string {
	if id, ok := providers.ValidDefaultModel(raw); ok {
		return id
	}
	return ""
}

type chatModelInfo struct {
	DefaultModel   string
	ModelSelection string
}

// unmanagedEngineProcess returns the deepest foreground process classified as
// engine (child CLI before any parent wrapper) together with its display name.
func unmanagedEngineProcess(engine string, procs []providers.ForegroundProcess) (providers.ForegroundProcess, string, bool) {
	for i := len(procs) - 1; i >= 0; i-- {
		if e, name := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{procs[i]}); e == engine {
			return procs[i], name, true
		}
	}
	return providers.ForegroundProcess{}, "", false
}

func hasRelativeSettingsArg(args []string) bool {
	check := func(raw string) bool {
		p := strings.TrimSpace(raw)
		if len(p) >= 2 && ((p[0] == '"' && p[len(p)-1] == '"') || (p[0] == '\'' && p[len(p)-1] == '\'')) {
			p = p[1 : len(p)-1]
		}
		if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || strings.HasPrefix(p, "{") || strings.HasPrefix(p, "[") || strings.Contains(p, "://") {
			return false
		}
		return true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--settings" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				if check(args[i]) {
					return true
				}
			}
			continue
		}
		if val, ok := strings.CutPrefix(a, "--settings="); ok && check(val) {
			return true
		}
	}
	return false
}

func unmanagedExecutablePath(engine, process string, procs []providers.ForegroundProcess) string {
	if process == "" {
		return ""
	}
	for _, p := range procs {
		if len(p.Argv) == 0 {
			continue
		}
		cand := p.Argv[0]
		if filepath.Base(cand) != process && len(p.Argv) > 1 {
			switch filepath.Base(cand) {
			case "sh", "bash", "dash", "zsh", "ksh":
				for j := 1; j < len(p.Argv); j++ {
					arg := p.Argv[j]
					if arg == "--" {
						if j+1 < len(p.Argv) && filepath.Base(p.Argv[j+1]) == process {
							cand = p.Argv[j+1]
						}
						break
					}
					if strings.HasPrefix(arg, "-") {
						if arg == "-c" || (len(arg) > 1 && arg[1] != '-' && strings.ContainsRune(arg[1:], 'c')) {
							break
						}
						if arg == "-o" || arg == "+o" {
							j++
						}
						continue
					}
					if filepath.Base(arg) == process {
						cand = arg
					}
					break
				}
			}
		}
		if filepath.IsAbs(cand) && filepath.Base(cand) == process {
			if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() {
				return filepath.Clean(cand)
			}
		}
	}
	if resolved, err := providers.Executable(model.Profile{Engine: engine, Command: process}); err == nil {
		return resolved
	}
	return ""
}

func cleanChatModelID(raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if id == "" || id == "<synthetic>" || !utf8.ValidString(id) || strings.ContainsRune(id, utf8.RuneError) || providers.ValidTaskModel(id) != nil {
		return "", false
	}
	if strings.ContainsAny(id, "$`\"';\\") || strings.Contains(id, "://") {
		return "", false
	}
	if strings.HasPrefix(id, "/") || strings.HasPrefix(id, "./") || strings.HasPrefix(id, "../") || strings.HasPrefix(id, "~/") {
		return "", false
	}
	return id, true
}

func (s *Server) recentLocalModels(engine, nativeHome string) []string {
	if s.agents == nil || engine == "" || nativeHome == "" {
		return nil
	}
	s.agents.mu.Lock()
	entries := make([]*agentRun, 0, len(s.agents.runs))
	for _, e := range s.agents.runs {
		entries = append(entries, e)
	}
	s.agents.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, e := range entries {
		e.mu.Lock()
		m := e.manifest
		observed := ""
		if len(e.snap.Agents) > 0 {
			observed = e.snap.Agents[0].Usage.Model
		}
		e.mu.Unlock()
		if m.Profile.Engine != engine {
			continue
		}
		if !paths.SameDir(providers.RunSessionHome(m), nativeHome) {
			continue
		}
		if id, ok := cleanChatModelID(observed); ok && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
