package schedule

import "net/http"

// httpPrecheckDraft checks the editor body without creating an item. A failed
// environment is a 200 result with ok:false; malformed task fields stay a 400.
func (s *Service) httpPrecheckDraft(w http.ResponseWriter, r *http.Request) {
	var item Item
	if err := decodeJSON(w, r, &item, 64<<10); err != nil {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "参数无效：" + err.Error()})
		return
	}
	result, err := s.PrecheckDraft(r.Context(), item)
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, result)
}

// httpPrecheckItem checks the saved definition without writing a run. The
// process-local result feeds the list's last-failure and stale hints.
func (s *Service) httpPrecheckItem(w http.ResponseWriter, r *http.Request) {
	result, err := s.PrecheckItem(r.Context(), r.PathValue("id"))
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, result)
}
