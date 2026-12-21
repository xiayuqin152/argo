package server

import (
	"net/http"
	"os"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/fetch"
)

// registerNetwork mounts the dev-machine proxy settings (U132/D40). The
// bearer/Host/Origin guard already wraps the whole mux.
func (s *Server) registerNetwork(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/network/proxy", s.getNetworkProxy)
	mux.HandleFunc("PUT /api/network/proxy", s.putNetworkProxy)
	mux.HandleFunc("POST /api/network/proxy/test", s.testNetworkProxy)
}

type networkRequest struct {
	Mode        *string   `json:"mode"`
	Proxy       *string   `json:"proxy"`
	NoProxyMode *string   `json:"noProxyMode"`
	NoProxy     *[]string `json:"noProxy"`
	Terminals   *bool     `json:"terminals"`
	Target      string    `json:"target"`
}

type networkView struct {
	Mode             string   `json:"mode"`
	Proxy            string   `json:"proxy,omitempty"`
	HasPassword      bool     `json:"hasPassword"`
	NoProxyMode      string   `json:"noProxyMode"`
	NoProxy          []string `json:"noProxy"`
	EnvNoProxy       []string `json:"envNoProxy"`
	EffectiveNoProxy []string `json:"effectiveNoProxy"`
	EffectiveProxy   string   `json:"effectiveProxy,omitempty"`
	EffectiveSource  string   `json:"effectiveSource"`
	EffectiveVia     string   `json:"effectiveVia"`
	// EnvSource is where 「跟随开发机环境」 reads the variables: "shell"
	// (the user's login shell) or "process" (loomd's own environment).
	EnvSource string `json:"envSource"`
	Terminals bool   `json:"terminals"`
	// TerminalDirect are the hosts new terminals and Agents reach without
	// the proxy when Terminals is on (loopback, NO_PROXY, model gateways).
	TerminalDirect []string `json:"terminalDirect"`
	ConfigPath     string   `json:"configPath"`
}

func (s *Server) networkView(st fetch.NetworkSettings) networkView {
	u, source, via, _ := st.Configured()
	path, _ := fetch.ConfigPath()
	return networkView{
		Mode:             st.Mode,
		Proxy:            st.RedactedProxy(),
		HasPassword:      st.HasPassword(),
		NoProxyMode:      st.NoProxyMode,
		NoProxy:          append([]string{}, st.NoProxy...),
		EnvNoProxy:       fetch.EnvNoProxy(),
		EffectiveNoProxy: st.NoProxyList(),
		EffectiveProxy:   fetch.RedactProxyURL(u),
		EffectiveSource:  source,
		EffectiveVia:     via,
		EnvSource:        fetch.EnvSource(),
		Terminals:        st.Terminals,
		TerminalDirect:   st.TerminalNoProxy(s.GatewayHosts()),
		ConfigPath:       path,
	}
}

func (s *Server) getNetworkProxy(w http.ResponseWriter, r *http.Request) {
	st, err := fetch.LoadNetworkSettings()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.networkView(st))
}

// applyNetworkRequest merges only supplied fields. A masked password keeps
// the saved secret only for the same proxy and user.
func applyNetworkRequest(cur fetch.NetworkSettings, req networkRequest) (fetch.NetworkSettings, error) {
	next := cur
	if req.Mode != nil {
		next.Mode = *req.Mode
	}
	if req.Proxy != nil {
		next.Proxy = cur.WithStoredSecret(*req.Proxy)
	}
	if req.NoProxyMode != nil {
		next.NoProxyMode = *req.NoProxyMode
	}
	if req.NoProxy != nil {
		next.NoProxy = append([]string{}, (*req.NoProxy)...)
	}
	if req.Terminals != nil {
		next.Terminals = *req.Terminals
	}
	next, err := fetch.NormalizeNetworkSettings(next)
	if err != nil {
		return fetch.NetworkSettings{}, &fieldError{err.Error()}
	}
	return next, nil
}

func (s *Server) putNetworkProxy(w http.ResponseWriter, r *http.Request) {
	var req networkRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Mode == nil {
		writeError(w, http.StatusBadRequest, &fieldError{"缺少 mode（env、custom 或 off）"})
		return
	}
	saved, err := fetch.UpdateNetworkSettings(r.Context(), func(cur fetch.NetworkSettings) (fetch.NetworkSettings, error) {
		return applyNetworkRequest(cur, req)
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.networkView(saved))
}

func (s *Server) testNetworkProxy(w http.ResponseWriter, r *http.Request) {
	var req networkRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	cur, err := fetch.LoadNetworkSettings()
	if err != nil {
		fail(w, err)
		return
	}
	next, err := applyNetworkRequest(cur, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, fetch.TestTarget(r.Context(), next, strings.TrimSpace(req.Target)))
}

// fieldError is a plain 400 message; invalid() would prefix “请求无效”.
type fieldError struct{ msg string }

func (e *fieldError) Error() string { return e.msg }
func (e *fieldError) Unwrap() error { return errInvalid }

// GatewayHosts are the Agent CLIs' model gateways (providers.GatewayHosts)
// from the profiles, loomd's environment and the latest login-shell
// snapshot. A config.json the catalog cannot read leaves the profiles out;
// the Agent menu reports that error itself.
func (s *Server) GatewayHosts() []string {
	profiles, _ := providers.Profiles()
	envs := [][]string{os.Environ()}
	if s.LoginEnvLast != nil {
		if login, ok := s.LoginEnvLast(); ok {
			envs = append(envs, login)
		}
	}
	return providers.GatewayHosts(profiles, envs...)
}
