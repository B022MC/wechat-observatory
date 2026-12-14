package bridge

import (
	"time"

	"wechat-observatory/internal/config"
)

// Private admission-document data, deliberately NOT embedded in AdmissionIdentity.
// The map key is a digest of the exact pending installation/owner pair.
type admissionPendingRejection struct {
	AuthorityID      string
	CredentialRef    string
	AuthVersion      int64
	ApprovalRevision int64
	FirstRejectedAt  time.Time
	LastRejectedAt   time.Time
	RejectionCount   uint64
}

func pendingIdentityKey(instance, owner string) string {
	return admissionDigest("pending-identity", [2]string{instance, owner})
}

// prunePendingRejections runs only on existing admission write paths. An evicted
// candidate or approval decision can never revive its former evidence.
func (p *AdmissionState) prunePendingRejections() {
	pending := make(map[string]bool)
	for _, a := range p.Identities {
		if a.ApprovalState == "pending" {
			pending[pendingIdentityKey(a.InstanceID, a.OwnerWxID)] = true
		}
	}
	for key, evidence := range p.PendingRejections {
		if !pending[key] || evidence.AuthorityID != p.AuthorityID {
			delete(p.PendingRejections, key)
		}
	}
}

// Called only for the actual ErrApprovalPending result of a validated registration,
// while holding the same device lock as SaveAdmission/current binding transitions.
func (p *AdmissionState) recordPendingRejection(req ModuleRegistrationRequest, key config.APIKey, now time.Time) {
	a := p.Identity(req.InstanceID, req.WxID)
	if a == nil || a.ApprovalState != "pending" || key.Disabled || key.Device == "" || key.CredentialID == "" || key.AuthVersion <= 0 || now.IsZero() {
		return
	}
	if p.PendingRejections == nil {
		p.PendingRejections = make(map[string]admissionPendingRejection)
	}
	id := pendingIdentityKey(req.InstanceID, req.WxID)
	e := p.PendingRejections[id]
	now = now.UTC()
	if e.AuthorityID != p.AuthorityID || e.CredentialRef != key.CredentialID || e.AuthVersion != key.AuthVersion || e.ApprovalRevision != a.ApprovalRevision ||
		e.RejectionCount == 0 || e.FirstRejectedAt.IsZero() || e.LastRejectedAt.Before(e.FirstRejectedAt) || now.Before(e.LastRejectedAt) || now.Sub(e.LastRejectedAt) > standbyFreshness {
		e = admissionPendingRejection{AuthorityID: p.AuthorityID, CredentialRef: key.CredentialID, AuthVersion: key.AuthVersion, ApprovalRevision: a.ApprovalRevision, FirstRejectedAt: now}
	}
	e.LastRejectedAt = now
	if e.RejectionCount < ^uint64(0) {
		e.RejectionCount++
	}
	p.PendingRejections[id] = e
}

func pendingEvidenceQualifies(e *AdmissionPendingEvidence) bool {
	return e != nil && e.RejectionCount >= 3 && e.LastRejectedAt.Sub(e.FirstRejectedAt) >= time.Minute
}

// Read-only: old/missing fields, stale counters and mismatched credential scope
// are unknown evidence, never synthesized observations or a new streak.
func (p *AdmissionState) pendingEvidence(device string, credentials []AdmissionCredentialMetadata, now time.Time) *AdmissionPendingEvidence {
	var newest *AdmissionPendingEvidence
	for _, a := range p.Identities {
		if a.ApprovalState != "pending" {
			continue
		}
		id := pendingIdentityKey(a.InstanceID, a.OwnerWxID)
		e, ok := p.PendingRejections[id]
		if !ok || e.AuthorityID != p.AuthorityID || e.ApprovalRevision != a.ApprovalRevision || e.RejectionCount == 0 || e.FirstRejectedAt.IsZero() || e.LastRejectedAt.Before(e.FirstRejectedAt) || now.Before(e.LastRejectedAt) || now.Sub(e.LastRejectedAt) > standbyFreshness {
			continue
		}
		valid := false
		for _, credential := range credentials {
			if credential.Device == device && credentialMatches(credential, e.CredentialRef, e.AuthVersion) {
				valid = true
				break
			}
		}
		if !valid {
			continue
		}
		ref := admissionDigest("pending-evidence", struct {
			Device, Identity string
			Evidence         admissionPendingRejection
		}{device, id, admissionPendingRejection{AuthorityID: e.AuthorityID, CredentialRef: e.CredentialRef, AuthVersion: e.AuthVersion, ApprovalRevision: e.ApprovalRevision, FirstRejectedAt: e.FirstRejectedAt}})[:24]
		candidate := &AdmissionPendingEvidence{EvidenceRef: ref, FirstRejectedAt: e.FirstRejectedAt.UTC(), LastRejectedAt: e.LastRejectedAt.UTC(), RejectionCount: e.RejectionCount}
		qualifies, priorQualifies := pendingEvidenceQualifies(candidate), pendingEvidenceQualifies(newest)
		if newest == nil || qualifies && !priorQualifies || qualifies == priorQualifies && (candidate.LastRejectedAt.After(newest.LastRejectedAt) || candidate.LastRejectedAt.Equal(newest.LastRejectedAt) && candidate.EvidenceRef < newest.EvidenceRef) {
			newest = candidate
		}
	}
	return newest
}
