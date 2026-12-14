package bridge

import (
	"errors"
	"testing"
	"time"
)

// A registration that proves possession of an enabled, correctly bound Key is
// trusted without any per-identity admin approval.
func TestEnabledKeyRegistrationIsTrustedWithoutManualApproval(t *testing.T) {
	s := newEmptyAdmissionService()
	s.cfg.TrustActiveKeys = true
	s.admissionMemory["phone-a"] = AdmissionState{AuthorityID: fixtureAuthority}
	req := phoneRegistration("a", "wxid_self", 1)
	if _, err := s.RegisterModule(t.Context(), req); err != nil {
		t.Fatalf("trusted registration failed: %v", err)
	}
	view, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	var found *AdmissionIdentityView
	for i := range view.Identities {
		if view.Identities[i].InstanceID == req.InstanceID && view.Identities[i].OwnerWxID == req.WxID {
			found = &view.Identities[i]
		}
	}
	if found == nil || found.ApprovalState != "approved" || !found.Current {
		t.Fatalf("trusted identity not approved/current: %+v", found)
	}
	coverage, err := s.AdmissionCoverage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !coverage.Complete {
		t.Fatalf("trusted key coverage incomplete: %+v", coverage)
	}
	var admitted bool
	for _, device := range coverage.Devices {
		if device.Device == "phone-a" {
			admitted = device.CurrentAdmitted
		}
	}
	if !admitted {
		t.Fatalf("trusted key was not admitted in coverage: %+v", coverage)
	}
}

// Explicit revocation is an administrative deny, not part of the trusted-Key
// auto-approval. A new session cannot resurrect it.
func TestTrustedKeyDoesNotOverrideExplicitRevocation(t *testing.T) {
	s := newEmptyAdmissionService()
	s.cfg.TrustActiveKeys = true
	s.admissionMemory["phone-a"] = AdmissionState{AuthorityID: fixtureAuthority}
	first := phoneRegistration("a", "wxid_self", 1)
	if _, err := s.RegisterModule(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	changeApproval(t, s, first, "revoked", "revoke-key-trust")
	retry := phoneRegistration("a", "wxid_self", 2)
	if _, err := s.RegisterModule(t.Context(), retry); !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("revoked identity was resurrected: %v", err)
	}
	if _, err := s.RegisterModule(t.Context(), first); !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("revoked session accepted: %v", err)
	}
}

// Trust requires a real registration observation. It must never fabricate an
// identity for a phone that has only an old installation row.
func TestTrustedKeyDoesNotFabricateUnobservedIdentity(t *testing.T) {
	s := newEmptyAdmissionService()
	s.cfg.TrustActiveKeys = true
	p := AdmissionState{AuthorityID: fixtureAuthority}
	p.Init()
	p.TrustObservedKey(ModuleRegistrationRequest{InstanceID: "installation-never-0000", WxID: "wxid_never"}, time.Now())
	if len(p.Identities) != 0 || len(p.Audit) != 0 {
		t.Fatalf("trust fabricated an unobserved identity: %+v", p.Identities)
	}
}
