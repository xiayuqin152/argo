package server

import (
	"net/http"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

type modelTierView struct {
	providers.ModelTier
	Profile   string `json:"profile,omitempty"` // resolved catalog identity; CLI may be a command or alias
	Engine    string `json:"engine"`
	Available bool   `json:"available"`
	Problem   string `json:"problem,omitempty"`
}

type modelTiersView struct {
	Tiers  []modelTierView `json:"tiers"`
	Custom bool            `json:"custom"`
	Backup string          `json:"backup,omitempty"`
}

func modelTiersResponse(tiers []providers.ModelTier, custom bool, profiles []model.Profile) modelTiersView {
	v := modelTiersView{Tiers: []modelTierView{}, Custom: custom}
	for _, t := range tiers {
		row := modelTierView{ModelTier: t}
		if p, ok := providers.MatchProfile(t.CLI, profiles); ok {
			row.Profile = p.Name
			row.Engine, row.Available = p.Engine, providers.Available(p)
			row.Problem = providers.ModelTierProblem(p)
		} else {
			row.Problem = "CLI 配置不存在或已移除"
		}
		v.Tiers = append(v.Tiers, row)
	}
	return v
}

func (s *Server) getModelTiers(w http.ResponseWriter, r *http.Request) {
	catalog, err := providers.Catalog()
	if err != nil {
		fail(w, err)
		return
	}
	var tiers []providers.ModelTier
	var custom bool
	if r.URL.Query().Get("default") == "1" {
		tiers = providers.DefaultModelTiers(catalog)
	} else {
		tiers, custom, err = providers.LoadModelTiersWithCatalog(catalog)
		if err != nil {
			fail(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, modelTiersResponse(tiers, custom, providers.ProfilesFromCatalog(catalog)))
}

func (s *Server) putModelTiers(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tiers []providers.ModelTier `json:"tiers"`
	}
	if err := decode(r, 256<<10, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Tiers == nil {
		fail(w, invalid("缺少 tiers"))
		return
	}
	if err := providers.ValidateModelTiers(body.Tiers); err != nil {
		fail(w, invalid("%s", err))
		return
	}
	// Resolve the CLI catalog before writing: a broken config.json must fail
	// the save, not be reported as every saved profile having been removed.
	catalog, err := providers.Catalog()
	if err != nil {
		fail(w, err)
		return
	}
	// An unavailable saved profile stays editable, like a saved role. Actual
	// dispatch resolves and checks the profile, model arguments and autonomy.
	if err := providers.SaveModelTiers(body.Tiers); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modelTiersResponse(body.Tiers, true, providers.ProfilesFromCatalog(catalog)))
}

func (s *Server) resetModelTiers(w http.ResponseWriter, r *http.Request) {
	// Read the catalog before the rename: a broken config.json must not leave
	// the user with a reset table and an error response.
	catalog, err := providers.Catalog()
	if err != nil {
		fail(w, err)
		return
	}
	backup, err := providers.ResetModelTiers()
	if err != nil {
		fail(w, err)
		return
	}
	tiers, custom, err := providers.LoadModelTiersWithCatalog(catalog)
	if err != nil {
		fail(w, err)
		return
	}
	v := modelTiersResponse(tiers, custom, providers.ProfilesFromCatalog(catalog))
	v.Backup = backup
	writeJSON(w, http.StatusOK, v)
}
