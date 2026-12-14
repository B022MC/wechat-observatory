package bridge

import "net/http"

func (s *HTTPServer) admissionCoverage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	result, err := s.service.AdmissionCoverage(r.Context())
	// Never propagate storage/configuration errors across the trusted boundary.
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "admission_unavailable", ErrAdmissionUnavailable.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}
