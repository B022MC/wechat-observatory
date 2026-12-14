package bridge

import (
	"context"
	"sort"
	"strings"
	"time"
)

const AdmissionCoverageVersion = 1
const AdmissionCredentialLimit = 1000

// AdmissionCoverageSnapshot is the trusted, credential-free transport inventory.
// Complete means collection succeeded, not that business authorization passed.
type AdmissionCoverageSnapshot struct {
	Version            int                       `json:"version"`
	CheckedAt          time.Time                 `json:"checked_at"`
	Complete           bool                      `json:"complete"`
	CredentialsScanned int                       `json:"credentials_scanned"`
	CredentialLimit    int                       `json:"credential_limit"`
	Devices            []AdmissionCoverageDevice `json:"devices"`
}

type AdmissionCoverageDevice struct {
	Device                 string                    `json:"device"`
	AuthorityID            string                    `json:"authority_id"`
	Enforced               bool                      `json:"enforced"`
	EnabledKeyCount        int                       `json:"enabled_key_count"`
	CurrentBindingPresent  bool                      `json:"current_binding_present"`
	CurrentCredentialValid bool                      `json:"current_credential_valid"`
	CurrentAdmitted        bool                      `json:"current_admitted"`
	CurrentOnline          bool                      `json:"current_online"`
	LastCurrentActivityAt  *time.Time                `json:"last_current_activity_at,omitempty"`
	ApprovedIdentityCount  int                       `json:"approved_identity_count"`
	PendingIdentityCount   int                       `json:"pending_identity_count"`
	PendingEvidence        *AdmissionPendingEvidence `json:"pending_evidence,omitempty"`
}

type AdmissionPendingEvidence struct {
	EvidenceRef     string    `json:"evidence_ref"`
	FirstRejectedAt time.Time `json:"first_rejected_at"`
	LastRejectedAt  time.Time `json:"last_rejected_at"`
	RejectionCount  uint64    `json:"rejection_count"`
}

// AdmissionCredentialMetadata deliberately cannot carry a plaintext code.
// Disabled credentials must be included. Readers fetch limit+1 to detect overflow.
type AdmissionCredentialMetadata struct {
	Device        string
	CredentialRef string
	AuthVersion   int64
	Enabled       bool
}

type AdmissionCredentialInventory interface {
	ListAdmissionCredentials(context.Context, int) ([]AdmissionCredentialMetadata, bool, error)
}

type AdmissionRuntimeActivity struct {
	LastActivityAt time.Time
	Online         bool
}

// AdmissionActivityReader uses successful current runtime activity, never an
// admission observation, client clock or a module Enabled projection.
type AdmissionActivityReader interface {
	CurrentAdmissionActivity(context.Context, AccountBinding, time.Duration) (AdmissionRuntimeActivity, error)
}

type admissionMemoryActivity struct {
	Binding AccountBinding
	At      time.Time
}

func (s *Service) admissionCredentials(ctx context.Context) ([]AdmissionCredentialMetadata, bool, error) {
	if s.persistence != nil {
		reader, ok := s.persistence.(AdmissionCredentialInventory)
		if !ok {
			return nil, false, ErrAdmissionUnavailable
		}
		return reader.ListAdmissionCredentials(ctx, AdmissionCredentialLimit)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Never normalize or derive Device from Code here. Corrupt metadata makes
	// collection incomplete, even for disabled credentials.
	rows := make([]AdmissionCredentialMetadata, 0, min(len(s.cfg.APIKeys), AdmissionCredentialLimit))
	for _, key := range s.cfg.APIKeys {
		if len(rows) == AdmissionCredentialLimit {
			return rows, true, nil
		}
		rows = append(rows, AdmissionCredentialMetadata{Device: key.Device, CredentialRef: key.CredentialID, AuthVersion: key.AuthVersion, Enabled: !key.Disabled})
	}
	return rows, false, nil
}

// AdmissionCoverage is shared by HTTP and the check-only executable. It does not
// call admissionView (which expires switches), save, normalize config or reconcile.
func (s *Service) AdmissionCoverage(ctx context.Context) (AdmissionCoverageSnapshot, error) {
	result := AdmissionCoverageSnapshot{Version: AdmissionCoverageVersion, CredentialLimit: AdmissionCredentialLimit, Devices: []AdmissionCoverageDevice{}}
	rows, overflow, err := s.admissionCredentials(ctx)
	if err != nil {
		return result, ErrAdmissionUnavailable
	}
	result.CredentialsScanned = min(len(rows), AdmissionCredentialLimit)
	result.CheckedAt = s.now().UTC()
	if overflow || len(rows) > AdmissionCredentialLimit {
		return result, nil
	}
	byDevice := make(map[string][]AdmissionCredentialMetadata)
	refs := make(map[string]bool, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.Device) == "" || strings.TrimSpace(row.CredentialRef) == "" || row.AuthVersion <= 0 || refs[row.CredentialRef] {
			return result, nil
		}
		refs[row.CredentialRef] = true
		byDevice[row.Device] = append(byDevice[row.Device], row)
	}
	if s.persistence != nil {
		// No mixed durable/in-memory authority, including an empty inventory.
		if _, ok := s.persistence.(AccountSessionStore); !ok {
			return result, ErrAdmissionUnavailable
		}
		if _, ok := s.persistence.(AdmissionStore); !ok {
			return result, ErrAdmissionUnavailable
		}
		if _, ok := s.persistence.(AdmissionActivityReader); !ok {
			return result, ErrAdmissionUnavailable
		}
	}
	devices := make([]string, 0, len(byDevice))
	for device := range byDevice {
		devices = append(devices, device)
	}
	sort.Strings(devices)
	for _, device := range devices {
		var view AdmissionCoverageDevice
		err := s.withAccountLock(ctx, device, func(ctx context.Context) error {
			var err error
			view, err = s.admissionCoverageDevice(ctx, device, byDevice[device])
			return err
		})
		if err != nil {
			// A partial device list must never be mistaken for successful absence.
			result.Devices = []AdmissionCoverageDevice{}
			return result, ErrAdmissionUnavailable
		}
		result.Devices = append(result.Devices, view)
	}
	result.CheckedAt = s.now().UTC()
	result.Complete = true
	return result, nil
}

func (s *Service) admissionCoverageDevice(ctx context.Context, device string, credentials []AdmissionCredentialMetadata) (AdmissionCoverageDevice, error) {
	view := AdmissionCoverageDevice{Device: device, Enforced: true}
	p, err := s.admission(ctx, device)
	if err != nil {
		return view, err
	}
	view.AuthorityID = p.AuthorityID
	current, found, err := s.currentBinding(ctx, device)
	if err != nil {
		return view, err
	}
	view.CurrentBindingPresent = found
	for _, credential := range credentials {
		if credential.Enabled {
			view.EnabledKeyCount++
		}
		if found && current.Device == device && credentialMatches(credential, current.CredentialID, current.AuthVersion) {
			view.CurrentCredentialValid = true
		}
	}
	view.CurrentAdmitted = found && view.CurrentCredentialValid && p.CheckBinding(current) == nil
	for _, identity := range p.Identities {
		switch identity.ApprovalState {
		case "approved":
			if p.AuthorityID != "" {
				view.ApprovedIdentityCount++
			}
		case "pending":
			view.PendingIdentityCount++
		}
	}
	view.PendingEvidence = p.pendingEvidence(device, credentials, s.now())
	if found {
		var activity AdmissionRuntimeActivity
		if reader, ok := s.persistence.(AdmissionActivityReader); ok {
			activity, err = reader.CurrentAdmissionActivity(ctx, current, s.offlineAfter)
			if err != nil {
				return view, err
			}
		} else if s.persistence == nil {
			last := s.accountActivity[device]
			if last.Binding.SameSession(current) && last.Binding.Epoch == current.Epoch {
				activity.LastActivityAt = last.At
				activity.Online = !last.At.IsZero() && !last.At.After(s.now()) && s.now().Sub(last.At) <= s.offlineAfter
			}
		}
		if !activity.LastActivityAt.IsZero() {
			at := activity.LastActivityAt.UTC()
			view.LastCurrentActivityAt = &at
		}
		view.CurrentOnline = view.CurrentAdmitted && activity.Online
	}
	return view, nil
}

func credentialMatches(credential AdmissionCredentialMetadata, ref string, version int64) bool {
	return credential.Enabled && ref != "" && version > 0 && credential.CredentialRef == ref && credential.AuthVersion == version
}

// Called only after a successful current registration/poll/ACK under accountMu.
func (s *Service) recordMemoryAdmissionActivity(binding AccountBinding) {
	if s.persistence == nil {
		s.accountActivity[binding.Device] = admissionMemoryActivity{Binding: binding, At: s.now().UTC()}
	}
}
