package bridge

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

func admissionError(err error) (int, string, bool) {
	switch {
	case errors.Is(err, ErrApprovalPending):
		return http.StatusForbidden, "approval_pending", true
	case errors.Is(err, ErrApprovalRevoked):
		return http.StatusForbidden, "approval_revoked", true
	case errors.Is(err, ErrApprovalIdentityRequired):
		return http.StatusUpgradeRequired, "approval_identity_required", true
	case errors.Is(err, ErrTargetNotRegistered):
		return http.StatusConflict, "target_not_registered", true
	case errors.Is(err, ErrAdmissionConflict):
		return http.StatusConflict, "admission_conflict", true
	case errors.Is(err, ErrAdmissionNotFound):
		return http.StatusNotFound, "admission_not_found", true
	case errors.Is(err, ErrSourceReceiptRejected):
		return http.StatusForbidden, "source_receipt_rejected", true
	case errors.Is(err, ErrAdmissionUnavailable):
		return http.StatusServiceUnavailable, "admission_unavailable", true
	}
	return 0, "", false
}
func writeModuleError(w http.ResponseWriter, err error, fallback string) {
	if status, code, ok := admissionError(err); ok {
		writeError(w, status, code, err.Error())
		return
	}
	writeError(w, moduleErrorStatus(err), fallback, err.Error())
}
func (s *HTTPServer) trustedAdmission(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// Unlike legacy admin browser routes, trusted internal endpoints accept only
		// the header; a secret in a URL must never authorize this surface.
		if s.adminPass == "" || strings.TrimSpace(r.Header.Get("X-Bridge-Password")) != s.adminPass {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid admin password")
			return
		}
		next(w, r)
	}
}
func decodeAdmissionBody(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid admission request")
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid admission request")
		return false
	}
	return true
}
func writeAdmissionResponse(w http.ResponseWriter, status int, result any, err error) {
	if err != nil {
		if codeStatus, code, ok := admissionError(err); ok {
			writeError(w, codeStatus, code, err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, "admission_unavailable", "admission authority unavailable")
		}
		return
	}
	writeJSON(w, status, result)
}
func (s *HTTPServer) admissionDevice(w http.ResponseWriter, r *http.Request) {
	result, err := s.service.AdmissionSwitchStatus(r.Context(), r.PathValue("device"), r.URL.Query().Get("request_key"))
	writeAdmissionResponse(w, http.StatusOK, result, err)
}
func (s *HTTPServer) admissionPolicy(w http.ResponseWriter, r *http.Request) {
	var req AdmissionPolicyRequest
	if !decodeAdmissionBody(w, r, &req) {
		return
	}
	result, err := s.service.SetAdmissionPolicy(r.Context(), r.PathValue("device"), req)
	writeAdmissionResponse(w, http.StatusOK, result, err)
}
func (s *HTTPServer) admissionApproval(w http.ResponseWriter, r *http.Request) {
	var req AdmissionApprovalRequest
	if !decodeAdmissionBody(w, r, &req) {
		return
	}
	result, err := s.service.SetAdmissionApproval(r.Context(), r.PathValue("device"), req)
	writeAdmissionResponse(w, http.StatusOK, result, err)
}
func (s *HTTPServer) admissionSwitch(w http.ResponseWriter, r *http.Request) {
	var req AdmissionSwitchRequest
	if !decodeAdmissionBody(w, r, &req) {
		return
	}
	result, err := s.service.RequestAdmissionSwitch(r.Context(), r.PathValue("device"), req)
	writeAdmissionResponse(w, http.StatusAccepted, result, err)
}
