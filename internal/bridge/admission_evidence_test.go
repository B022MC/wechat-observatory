package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"wechat-observatory/internal/config"
)

func TestAdmissionPendingEvidenceGenuineRejectionsAndThreshold(t *testing.T) {
	s, now := newCoverageService()
	req := phoneRegistration("pending", "wxid_pending", 1)
	start := *now
	for i, seconds := range []int{0, 29, 59, 60} {
		*now = start.Add(time.Duration(seconds) * time.Second)
		rejectPending(t, s, req)
		view := coverageDevice(t, s, "phone-a")
		e := view.PendingEvidence
		if e == nil || e.RejectionCount != uint64(i+1) || !e.FirstRejectedAt.Equal(start) || !e.LastRejectedAt.Equal(*now) || pendingEvidenceQualifies(e) != (seconds >= 60) {
			t.Fatalf("streak %+v", e)
		}
		before, _ := json.Marshal(s.admissionMemory["phone-a"])
		for read := 0; read < 3; read++ {
			_ = coverageDevice(t, s, "phone-a")
		}
		after, _ := json.Marshal(s.admissionMemory["phone-a"])
		if string(before) != string(after) {
			t.Fatal("read incremented evidence")
		}
	}
	if len(s.accountCurrent) != 0 || len(s.accountHistory) != 0 || len(s.accountInstallations) != 0 || len(s.accountActivity) != 0 || len(outboxStatuses(s)) != 0 {
		t.Fatal("pending rejection changed serving runtime")
	}
	key := pendingIdentityKey(req.InstanceID, req.WxID)
	before := s.admissionMemory["phone-a"].PendingRejections[key]
	for _, mutate := range []func(*ModuleRegistrationRequest){
		func(r *ModuleRegistrationRequest) { r.APIKey = "wrong-secret" },
		func(r *ModuleRegistrationRequest) { r.InstanceID = "bad" },
		func(r *ModuleRegistrationRequest) { r.AccountSession = "bad" },
		func(r *ModuleRegistrationRequest) { r.AccountGeneration = 0 },
		func(r *ModuleRegistrationRequest) { r.WxID = "acct_legacy" },
	} {
		invalid := req
		mutate(&invalid)
		if _, err := s.RegisterModule(t.Context(), invalid); err == nil || errors.Is(err, ErrApprovalPending) {
			t.Fatalf("invalid request counted as pending: %v", err)
		}
	}
	if s.admissionMemory["phone-a"].PendingRejections[key] != before {
		t.Fatal("invalid attempts changed evidence")
	}
	k := s.cfg.APIKeys[testAPIKey]
	k.Disabled = true
	s.cfg.APIKeys[testAPIKey] = k
	if _, err := s.RegisterModule(t.Context(), req); err == nil {
		t.Fatal("disabled key accepted")
	}
	if s.admissionMemory["phone-a"].PendingRejections[key] != before {
		t.Fatal("disabled credential counted")
	}
}

func TestAdmissionPendingEvidenceResetWarmupAndSaturation(t *testing.T) {
	for _, kind := range []string{"gap", "clock_reversal", "authority", "revision", "key_ref", "key_version", "old_document", "evicted"} {
		t.Run(kind, func(t *testing.T) {
			s, now := newCoverageService()
			req := phoneRegistration("pending", "wxid_pending", 1)
			start := *now
			for _, d := range []time.Duration{0, 30 * time.Second, time.Minute} {
				*now = start.Add(d)
				rejectPending(t, s, req)
			}
			id := pendingIdentityKey(req.InstanceID, req.WxID)
			p := s.admissionMemory["phone-a"]
			switch kind {
			case "gap":
				*now = now.Add(standbyFreshness + time.Nanosecond)
			case "clock_reversal":
				*now = now.Add(-time.Second)
			case "authority":
				p.AuthorityID = "new-authority-00001"
			case "revision":
				p.Identity(req.InstanceID, req.WxID).ApprovalRevision++
			case "key_ref":
				k := s.cfg.APIKeys[testAPIKey]
				k.CredentialID = "new-ref"
				s.cfg.APIKeys[testAPIKey] = k
			case "key_version":
				k := s.cfg.APIKeys[testAPIKey]
				k.AuthVersion++
				s.cfg.APIKeys[testAPIKey] = k
			case "old_document":
				// Old JSON has candidates but no durable counters. LastSeenAt is
				// not proof of past rejected attempts and cannot backfill a streak.
				raw, _ := json.Marshal(map[string]any{"AuthorityID": p.AuthorityID, "Identities": p.Identities, "Observed": p.Observed})
				p = AdmissionState{}
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Fatal(err)
				}
			case "evicted":
				delete(p.PendingRejections, id)
				p.Identities = nil
			}
			s.admissionMemory["phone-a"] = p
			if got := coverageDevice(t, s, "phone-a").PendingEvidence; got != nil {
				t.Fatalf("old scope/gap evidence qualified before rejection: %+v", got)
			}
			rejectPending(t, s, req)
			e := coverageDevice(t, s, "phone-a").PendingEvidence
			if e == nil || e.RejectionCount != 1 || !e.FirstRejectedAt.Equal(*now) || !e.LastRejectedAt.Equal(*now) {
				t.Fatalf("reset %+v", e)
			}
			p = s.admissionMemory["phone-a"]
			saturated := p.PendingRejections[id]
			saturated.RejectionCount = ^uint64(0)
			p.PendingRejections[id] = saturated
			s.admissionMemory["phone-a"] = p
			rejectPending(t, s, req)
			if coverageDevice(t, s, "phone-a").PendingEvidence.RejectionCount != ^uint64(0) {
				t.Fatal("counter overflowed")
			}
		})
	}
	// Exactly 90 seconds is still fresh and continuous; greater is not.
	s, now := newCoverageService()
	req := phoneRegistration("edge", "wxid_edge", 1)
	rejectPending(t, s, req)
	*now = now.Add(standbyFreshness)
	if coverageDevice(t, s, "phone-a").PendingEvidence == nil {
		t.Fatal("90s boundary stale")
	}
	rejectPending(t, s, req)
	if coverageDevice(t, s, "phone-a").PendingEvidence.RejectionCount != 2 {
		t.Fatal("90s gap reset")
	}
}

func TestAdmissionPendingEvidenceApprovalRevocationHistoryAndAuthority(t *testing.T) {
	s, now, primary := admittedCoveragePhone(t)
	pending := phoneRegistration("candidate", "wxid_candidate", 1)
	rejectPending(t, s, pending)
	changeApproval(t, s, pending, "approved", "approve-candidate")
	if coverageDevice(t, s, "phone-a").PendingEvidence != nil {
		t.Fatal("approved evidence survived")
	}
	if _, err := s.RegisterModule(t.Context(), pending); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	if coverageDevice(t, s, "phone-a").PendingEvidence != nil {
		t.Fatal("standby counted as pending")
	}
	changeApproval(t, s, pending, "revoked", "revoke-candidate")
	if _, err := s.RegisterModule(t.Context(), pending); !errors.Is(err, ErrApprovalRevoked) {
		t.Fatal(err)
	}
	if coverageDevice(t, s, "phone-a").PendingEvidence != nil {
		t.Fatal("revoked registration counted")
	}
	current := s.accountCurrent["phone-a"]
	_, err := s.SetAdmissionPolicy(t.Context(), "phone-a", AdmissionPolicyRequest{AuthorityID: "another-authority-00001", ExpectedAuthorityID: current.AuthorityID, ActorRef: "trusted-admin", RequestKey: "reset-policy"})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Second)
	// Preserve existing pending error for an old invalidated session, but no
	// evidence until the caller supplies a fresh valid session/generation.
	rejectPending(t, s, primary)
	if coverageDevice(t, s, "phone-a").PendingEvidence != nil {
		t.Fatal("old historical authority session counted")
	}
	primary.AccountSession = "session-fresh-after-reset"
	primary.AccountGeneration++
	rejectPending(t, s, primary)
	if got := coverageDevice(t, s, "phone-a").PendingEvidence; got == nil || got.RejectionCount != 1 {
		t.Fatal("new valid pending registration not counted")
	}
	old := primary
	old.AccountGeneration = 1
	if _, err := s.RegisterModule(t.Context(), old); !errors.Is(err, ErrAccountSession) {
		t.Fatalf("old generation: %v", err)
	}
}

func TestAdmissionPendingEvidenceBoundsSelectionAndConcurrentCounts(t *testing.T) {
	s, now := newCoverageService()
	start := *now
	qualified := phoneRegistration("qualified", "wxid_qualified", 1)
	for _, seconds := range []int{0, 30, 60} {
		*now = start.Add(time.Duration(seconds) * time.Second)
		rejectPending(t, s, qualified)
	}
	qualifiedRef := coverageDevice(t, s, "phone-a").PendingEvidence.EvidenceRef
	*now = now.Add(time.Second)
	recent := phoneRegistration("recent", "wxid_recent", 1)
	rejectPending(t, s, recent)
	if got := coverageDevice(t, s, "phone-a").PendingEvidence; got.EvidenceRef != qualifiedRef {
		t.Fatal("new subthreshold candidate hid qualifying streak")
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.RegisterModule(t.Context(), recent)
			if !errors.Is(err, ErrApprovalPending) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	id := pendingIdentityKey(recent.InstanceID, recent.WxID)
	if s.admissionMemory["phone-a"].PendingRejections[id].RejectionCount != 33 {
		t.Fatal("concurrent rejection count lost")
	}
	// Evict an old qualified candidate; returning with the same exact pair must
	// warm up, never resurrect its old counters.
	for i := 0; i < maxPendingIdentities+2; i++ {
		*now = now.Add(time.Millisecond)
		rejectPending(t, s, phoneRegistration(fmt.Sprintf("new%03d", i), "wxid_new", 1))
	}
	p := s.admissionMemory["phone-a"]
	if len(p.PendingRejections) > maxPendingIdentities || p.Identity(qualified.InstanceID, qualified.WxID) != nil {
		t.Fatal("unbounded/unevicted evidence")
	}
	rejectPending(t, s, qualified)
	if e := s.admissionMemory["phone-a"].PendingRejections[pendingIdentityKey(qualified.InstanceID, qualified.WxID)]; e.RejectionCount != 1 {
		t.Fatal("evicted streak resurrected")
	}
	// JSON round trip retains private counters without putting them on identities.
	raw, _ := json.Marshal(s.admissionMemory["phone-a"])
	var restored AdmissionState
	if err := json.Unmarshal(raw, &restored); err != nil || len(restored.PendingRejections) > 50 {
		t.Fatal("private JSON persistence failed")
	}
}

type evidenceSaveFailure struct {
	*coverageReadStore
	saves int
}

func (p *evidenceSaveFailure) LookupAPIKey(context.Context, string) (config.APIKey, bool, error) {
	return config.APIKey{Device: "phone-a", CredentialID: "ref", AuthVersion: 1}, true, nil
}
func (p *evidenceSaveFailure) LookupDevice(context.Context, string) (config.Device, bool, error) {
	return config.Device{Name: "phone-a"}, true, nil
}
func (p *evidenceSaveFailure) FindAccountBinding(context.Context, string, string) (AccountBinding, bool, error) {
	return AccountBinding{}, false, nil
}
func (p *evidenceSaveFailure) MaxInstallationGeneration(context.Context, string, string) (int64, bool, error) {
	return 0, false, nil
}
func (p *evidenceSaveFailure) SaveAdmission(context.Context, string, AdmissionState, bool, *AccountBinding) error {
	p.saves++
	return errors.New("private-storage-error")
}

func TestAdmissionPendingEvidencePersistenceErrorPrecedesRejection(t *testing.T) {
	store := &evidenceSaveFailure{coverageReadStore: &coverageReadStore{}}
	s := NewService(Config{}, WithPersistence(store))
	if _, err := s.RegisterModule(t.Context(), phoneRegistration("pending", "wxid_pending", 1)); !errors.Is(err, ErrAdmissionUnavailable) || store.saves != 1 {
		t.Fatalf("single save/error precedence %v saves=%d", err, store.saves)
	}
}
