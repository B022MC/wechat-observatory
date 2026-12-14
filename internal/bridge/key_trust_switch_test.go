package bridge

import (
	"errors"
	"testing"
	"time"
)

func TestTrustedSwitchTargetWithoutObservationIsNotPendingApproval(t *testing.T) {
	s, current := admittedPhone(t)
	s.cfg.TrustActiveKeys = true
	old := phoneRegistration("b", "wxid_spare", 1)
	now := s.now()
	if err := s.touchInstallation(t.Context(), InstallationSeen{Device: "phone-a", InstanceID: old.InstanceID, OwnerWxID: old.WxID, State: InstallationStateStandby, Seen: now.Add(-72 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	rec, found, err := s.findInstallation(t.Context(), "phone-a", old.InstanceID)
	if err != nil || !found {
		t.Fatalf("installation fixture: %v %v", found, err)
	}
	if _, err := s.RequestInstallationSwitch(t.Context(), "phone-a", rec.ID); !errors.Is(err, ErrTargetNotRegistered) {
		t.Fatalf("stale target must be target_not_registered, got %v", err)
	}
	// The current phone is untouched and the request was not created.
	view, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	if view.SwitchRequest != nil || view.CurrentInstanceID != current.InstanceID {
		t.Fatalf("stale switch mutated state: %+v", view)
	}
}
