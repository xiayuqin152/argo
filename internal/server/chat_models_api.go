package server

import (
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/restore"
)

type chatModelCurrent struct {
	Observed  string `json:"observed,omitempty"`
	Selection string `json:"selection,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

type chatModelCandidate struct {
	ID        string   `json:"id"`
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
	info, err := s.PTY.Get(r.PathValue("id"))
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
	)

	if a := agentOf(info); a != nil {
		managed = true
		m, err := s.agents.manifest(a.Run)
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
		if s.agents.ensureLoadedBy(a.Run, time.Now().Add(200*time.Millisecond)) {
			if v, _, verr := s.agents.teamWithInfo(a.Run, info.ID, &info, 0, false); verr == nil {
				observed = v.Usage.Model
				effort = v.Effort
				if v.CWD != "" {
					cwd = v.CWD
				}
			}
		}
		resumable := restore.Resumable
		if s.AgentResumable != nil {
			resumable = s.AgentResumable
		}
		isResumable = resumable(m)
		canSwitchInPlace = engine == "claude" && info.Alive
		if engine == "codex" {
			canRestartFresh = !isResumable && providers.BindExplicit(m).SessionID == "" && providers.LiveCodexThread(m) == ""
		}
	} else {
		if !info.Alive || info.PID <= 0 {
			writeJSON(w, http.StatusOK, empty(false))
			return
		}
		procs := providers.ForegroundProcesses(info.PID)
		u, proven := s.unmanagedRead(info, procs)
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
		if u.Process != "" {
			if resolved, rerr := providers.Executable(model.Profile{Engine: engine, Command: u.Process}); rerr == nil {
				execPath = resolved
			}
		}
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

	discovered := providers.DiscoverLocalModels(providers.ModelDiscoveryOptions{
		Engine:         engine,
		NativeHome:     nativeHome,
		CWD:            cwd,
		ExecutablePath: execPath,
		ProfileArgs:    profileArgs,
		ProfileModels:  profileModels,
		FallbackModels: fallbackModels,
		Observed:       observed,
		Selection:      selection,
		Tiers:          matchingTiers,
	})

	candidates := make([]chatModelCandidate, 0, len(discovered))
	candIndex := make(map[string]int, len(discovered))
	addCandidate := func(id string, sources []string) {
		if idx, exists := candIndex[id]; exists {
			for _, src := range sources {
				if !slices.Contains(candidates[idx].Sources, src) {
					candidates[idx].Sources = append(candidates[idx].Sources, src)
				}
			}
			return
		}
		c := chatModelCandidate{
			ID:      id,
			Sources: append([]string{}, sources...),
		}
		if t, ok := tierMeta[id]; ok {
			c.Rank = t.Rank
			c.Speed = t.Speed
			c.Quota = t.Quota
			c.Strengths = t.Strengths
			c.Suitable = t.Suitable
		}
		candIndex[id] = len(candidates)
		candidates = append(candidates, c)
	}
	for _, d := range discovered {
		addCandidate(d.ID, d.Sources)
	}
	for _, id := range s.recentLocalModels(engine, nativeHome) {
		addCandidate(id, []string{"recent_local"})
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
	selClean, _ := cleanChatModelID(selection)
	writeJSON(w, http.StatusOK, chatModelsResponse{
		Engine:  engine,
		Managed: managed,
		Profile: profileName,
		Current: chatModelCurrent{
			Observed:  obsClean,
			Selection: selClean,
			Effort:    effort,
		},
		CanSwitchInPlace: canSwitchInPlace,
		CanRestartFresh:  canRestartFresh,
		Candidates:       candidates,
		Profiles:         profilesOut,
	})
}

func cleanChatModelID(raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if id == "" || id == "<synthetic>" || providers.ValidTaskModel(id) != nil {
		return "", false
	}
	if strings.ContainsAny(id, "$`\"';\\") {
		return "", false
	}
	if strings.HasPrefix(id, "/") || strings.HasPrefix(id, "./") || strings.HasPrefix(id, "../") || strings.HasPrefix(id, "~/") {
		return "", false
	}
	lower := strings.ToLower(id)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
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
