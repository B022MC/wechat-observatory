package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"wechat-observatory/internal/config"
)

func newCoverageService() (*Service, *time.Time) {
	now := time.Date(2026, 11, 15, 1, 0, 0, 0, time.UTC)
	s := NewService(Config{DefaultDevice: "phone-a", APIKeys: map[string]config.APIKey{
		testAPIKey: {Code: testAPIKey, Device: "phone-a", CredentialID: "opaque-credential-a", AuthVersion: 1},
	}, Devices: map[string]config.Device{"phone-a": {Name: "phone-a"}}})
	s.clock = func() time.Time { return now }
	return s, &now
}

func coverageDevice(t *testing.T, s *Service, device string) AdmissionCoverageDevice {
	t.Helper()
	snapshot, err := s.AdmissionCoverage(t.Context())
	if err != nil || !snapshot.Complete {
		t.Fatalf("coverage incomplete: %v", err)
	}
	for _, row := range snapshot.Devices {
		if row.Device == device {
			return row
		}
	}
	t.Fatal("missing coverage device")
	return AdmissionCoverageDevice{}
}

func admittedCoveragePhone(t *testing.T) (*Service, *time.Time, ModuleRegistrationRequest) {
	t.Helper()
	s, now := newCoverageService()
	req := phoneRegistration("primary", "wxid_private_primary", 1)
	authorizeFixture(t, s, req)
	if _, err := s.RegisterModule(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return s, now, req
}

func rejectPending(t *testing.T, s *Service, req ModuleRegistrationRequest) {
	t.Helper()
	if _, err := s.RegisterModule(t.Context(), req); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("expected genuine pending rejection: %v", err)
	}
}

func TestAdmissionCoverageHTTPBoundaryAndPrivacy(t *testing.T) {
	s, now, primary := admittedCoveragePhone(t)
	spare := phoneRegistration("spare", "wxid_private_spare", 1)
	for _, seconds := range []int{0, 30, 60} {
		*now = time.Date(2026, 11, 15, 1, 0, seconds, 0, time.UTC)
		rejectPending(t, s, spare)
	}
	handler := NewHTTPServer(s, "trusted-private-password").Handler()
	for _, tc := range []struct {
		method, query, header string
		status                int
	}{
		{http.MethodGet, "?password=trusted-private-password", "", 401},
		{http.MethodGet, "?admin_password=trusted-private-password", "wrong", 401},
		{http.MethodGet, "", "trusted-private-password", 200},
		{http.MethodPost, "", "trusted-private-password", 405},
		{http.MethodHead, "", "trusted-private-password", 405},
		{http.MethodDelete, "", "trusted-private-password", 405},
	} {
		t.Run(tc.method+tc.query, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "/internal/wechat/admission/coverage"+tc.query, nil)
			r.Header.Set("X-Bridge-Password", tc.header)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("boundary status=%d cache=%q", w.Code, w.Header().Get("Cache-Control"))
			}
			for _, secret := range []string{testAPIKey, "trusted-private-password", primary.InstanceID, primary.AccountSession, primary.WxID, spare.InstanceID, spare.AccountSession, spare.WxID, "opaque-credential-a"} {
				if strings.Contains(w.Body.String(), secret) {
					t.Fatal("snapshot/error leaked private credential or identity")
				}
			}
			if tc.status == 200 {
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || len(payload) != 6 || string(payload["version"]) != "1" || string(payload["complete"]) != "true" || string(payload["credential_limit"]) != "1000" {
					t.Fatalf("unexpected versioned bare snapshot: %s", w.Body.String())
				}
			}
		})
	}
	view := coverageDevice(t, s, "phone-a")
	if !view.CurrentAdmitted || !view.CurrentOnline || view.ApprovedIdentityCount != 1 || view.PendingIdentityCount != 1 || !pendingEvidenceQualifies(view.PendingEvidence) || !regexp.MustCompile(`^[0-9a-f]{24}$`).MatchString(view.PendingEvidence.EvidenceRef) {
		t.Fatalf("healthy primary/pending spare: %+v", view)
	}
	public, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(public)
	for _, field := range []string{"pending_rejections", "rejection_count", "CredentialRef", "FirstRejectedAt", "evidence_ref"} {
		if strings.Contains(string(raw), field) {
			t.Fatal("private evidence leaked via embedded identity")
		}
	}
}

func TestAdmissionCoverageApprovedOfflineAndSuccessfulRuntimeOnly(t *testing.T) {
	s, now, primary := admittedCoveragePhone(t)
	registeredAt := *now
	*now = now.Add(6 * time.Minute)
	// Observing the same installation with another owner must not refresh it.
	pending := phoneRegistration("pending", "wxid_private_other", 2)
	pending.InstanceID = primary.InstanceID
	rejectPending(t, s, pending)
	view := coverageDevice(t, s, "phone-a")
	if !view.CurrentAdmitted || view.CurrentOnline || view.LastCurrentActivityAt == nil || !view.LastCurrentActivityAt.Equal(registeredAt) {
		t.Fatalf("ordinary offline lost admission or pending refreshed runtime: %+v", view)
	}
	// Repeated reads cannot create activity or pending observations.
	for i := 0; i < 4; i++ {
		_ = coverageDevice(t, s, "phone-a")
	}
	if got := coverageDevice(t, s, "phone-a").PendingEvidence.RejectionCount; got != 1 {
		t.Fatalf("scan counted %d", got)
	}
	if _, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: primary.WxID, AccountSession: primary.AccountSession}); err != nil {
		t.Fatal(err)
	}
	view = coverageDevice(t, s, "phone-a")
	if !view.CurrentOnline || !view.LastCurrentActivityAt.Equal(*now) {
		t.Fatal("successful current poll did not refresh runtime")
	}
	*now = now.Add(6 * time.Minute)
	if _, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: primary.WxID, AccountSession: "unknown-session-00001"}); err == nil {
		t.Fatal("invalid session accepted")
	}
	if coverageDevice(t, s, "phone-a").CurrentOnline {
		t.Fatal("failed poll refreshed runtime")
	}
}

func TestAdmissionCoverageExactCredentialAndBinding(t *testing.T) {
	for _, kind := range []string{"version", "reference", "device", "disabled", "authority", "revision", "missing", "approved_without_current", "second_enabled_key"} {
		t.Run(kind, func(t *testing.T) {
			s, _, _ := admittedCoveragePhone(t)
			key := s.cfg.APIKeys[testAPIKey]
			binding := s.accountCurrent["phone-a"]
			switch kind {
			case "version":
				key.AuthVersion++
			case "reference":
				key.CredentialID = "replacement-reference"
			case "device":
				key.Device = "another-device"
			case "disabled":
				key.Disabled = true
			case "authority":
				binding.AuthorityID = "different-authority-00001"
			case "revision":
				binding.ApprovalRevision++
			case "missing":
				delete(s.cfg.APIKeys, testAPIKey)
			case "approved_without_current":
				delete(s.accountCurrent, "phone-a")
			case "second_enabled_key":
				s.cfg.APIKeys["another-secret-key"] = config.APIKey{Code: "another-secret-key", Device: "phone-a", CredentialID: "other-ref", AuthVersion: 1}
			}
			if kind != "missing" {
				s.cfg.APIKeys[testAPIKey] = key
			}
			if kind != "approved_without_current" {
				s.accountCurrent["phone-a"] = binding
			}
			// Keep device in inventory after deletion/rebinding with disabled history.
			s.cfg.APIKeys["history-secret"] = config.APIKey{Device: "phone-a", CredentialID: "history-ref", AuthVersion: 2, Disabled: true}
			view := coverageDevice(t, s, "phone-a")
			if view.CurrentAdmitted != (kind == "second_enabled_key") || view.CurrentOnline && !view.CurrentAdmitted {
				t.Fatalf("exact %s: %+v", kind, view)
			}
			if kind == "second_enabled_key" && view.EnabledKeyCount != 2 {
				t.Fatal("multiple enabled credentials not grouped")
			}
		})
	}
}

func TestAdmissionCoverageInventoryBoundsAndInvalidMetadata(t *testing.T) {
	for _, size := range []int{0, 1000, 1001, 1200} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s := NewService(Config{})
			for i := 0; i < size; i++ {
				if s.cfg.APIKeys == nil {
					s.cfg.APIKeys = map[string]config.APIKey{}
				}
				s.cfg.APIKeys[fmt.Sprintf("secret-%d", i)] = config.APIKey{Device: "inventory-only-orphan", CredentialID: fmt.Sprintf("ref-%d", i), AuthVersion: 1, Disabled: i%2 == 0}
			}
			snapshot, err := s.AdmissionCoverage(t.Context())
			if err != nil || snapshot.Complete != (size <= 1000) || snapshot.CredentialsScanned != min(size, 1000) {
				t.Fatalf("inventory bound %+v %v", snapshot, err)
			}
			if size == 1000 && (len(snapshot.Devices) != 1 || snapshot.Devices[0].EnabledKeyCount != 500) {
				t.Fatal("orphan/disabled metadata omitted")
			}
			if size > 1000 && len(snapshot.Devices) != 0 {
				t.Fatal("partial passing-looking inventory")
			}
		})
	}
	for _, kind := range []string{"device", "reference", "version", "duplicate_reference"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := newCoverageService()
			key := s.cfg.APIKeys[testAPIKey]
			switch kind {
			case "device":
				key.Device = ""
			case "reference":
				key.CredentialID = ""
			case "version":
				key.AuthVersion = 0
			case "duplicate_reference":
				s.cfg.APIKeys["other-secret"] = key
			}
			s.cfg.APIKeys[testAPIKey] = key
			before := s.cfg.APIKeys[testAPIKey]
			snapshot, err := s.AdmissionCoverage(t.Context())
			if err != nil || snapshot.Complete || len(snapshot.Devices) != 0 || before != s.cfg.APIKeys[testAPIKey] {
				t.Fatal("invalid metadata hidden, normalized or leaked")
			}
			raw, _ := json.Marshal(snapshot)
			if strings.Contains(string(raw), testAPIKey) {
				t.Fatal("raw Code used as device fallback")
			}
		})
	}
}

func TestAdmissionCoverageNonmutating(t *testing.T) {
	s, now, _ := admittedCoveragePhone(t)
	p := s.admissionMemory["phone-a"]
	p.Switches["expired-but-saved"] = &AdmissionSwitch{Status: "requested", ExpiresAt: now.Add(-time.Hour)}
	p.LatestSwitch = "expired-but-saved"
	s.admissionMemory["phone-a"] = p
	before, _ := json.Marshal(struct {
		P                AdmissionState
		Current, History map[string]AccountBinding
		Runtime          map[string]admissionMemoryActivity
		Keys             map[string]config.APIKey
		Outbox           map[int64]string
	}{p, s.accountCurrent, s.accountHistory, s.accountActivity, s.cfg.APIKeys, outboxStatuses(s)})
	for i := 0; i < 3; i++ {
		_ = coverageDevice(t, s, "phone-a")
	}
	after, _ := json.Marshal(struct {
		P                AdmissionState
		Current, History map[string]AccountBinding
		Runtime          map[string]admissionMemoryActivity
		Keys             map[string]config.APIKey
		Outbox           map[int64]string
	}{s.admissionMemory["phone-a"], s.accountCurrent, s.accountHistory, s.accountActivity, s.cfg.APIKeys, outboxStatuses(s)})
	if string(before) != string(after) || p.Switches["expired-but-saved"].Status != "requested" {
		t.Fatal("coverage mutated switches/current/history/runtime/config/outbox")
	}
}

// Nil embedded writer methods panic if a read accidentally invokes a product write.
type coverageReadStore struct {
	Persistence
	AccountSessionStore
	AdmissionStore
	rows    []AdmissionCredentialMetadata
	state   AdmissionState
	current AccountBinding
	failure string
	mu      sync.Mutex
}

func (p *coverageReadStore) ListAdmissionCredentials(context.Context, int) ([]AdmissionCredentialMetadata, bool, error) {
	if p.failure == "inventory" {
		return nil, false, errors.New("raw-private-dsn-and-key")
	}
	return p.rows, false, nil
}
func (p *coverageReadStore) WithDeviceAccountLock(ctx context.Context, device string, fn func(context.Context) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fn(ctx)
}
func (p *coverageReadStore) LoadAdmission(context.Context, string) (AdmissionState, error) {
	if p.failure == "admission" {
		return AdmissionState{}, errors.New("raw-private-dsn-and-key")
	}
	return p.state, nil
}
func (p *coverageReadStore) CurrentAccountBinding(context.Context, string) (AccountBinding, bool, error) {
	if p.failure == "current" {
		return AccountBinding{}, false, errors.New("raw-private-dsn-and-key")
	}
	return p.current, p.current.Device != "", nil
}
func (p *coverageReadStore) CurrentAdmissionActivity(context.Context, AccountBinding, time.Duration) (AdmissionRuntimeActivity, error) {
	if p.failure == "activity" {
		return AdmissionRuntimeActivity{}, errors.New("raw-private-dsn-and-key")
	}
	return AdmissionRuntimeActivity{}, nil
}

func TestAdmissionCoveragePersistentAuthorityAndSafeErrors(t *testing.T) {
	for _, failure := range []string{"unsupported", "inventory", "admission", "current", "activity", ""} {
		t.Run(failure, func(t *testing.T) {
			s, _ := newCoverageService()
			store := &coverageReadStore{failure: failure, rows: []AdmissionCredentialMetadata{{Device: "database-only", CredentialRef: "db-ref", AuthVersion: 4, Enabled: true}}, current: AccountBinding{Device: "database-only"}}
			s.persistence = store
			if failure == "unsupported" {
				s.persistence = struct{ Persistence }{}
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/internal/wechat/admission/coverage", nil)
			r.Header.Set("X-Bridge-Password", "trusted")
			NewHTTPServer(s, "trusted").Handler().ServeHTTP(w, r)
			want := 503
			if failure == "" {
				want = 200
			}
			if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "raw-private") || strings.Contains(w.Body.String(), "phone-a") {
				t.Fatalf("durable fail closed %d %s", w.Code, w.Body.String())
			}
		})
	}
	// Returning an aliasing state is permitted by the store seam. The producer
	// still must not expire a pointer/map switch or initialize saved nil maps.
	p := &coverageReadStore{rows: []AdmissionCredentialMetadata{{Device: "db-only", CredentialRef: "db-ref", AuthVersion: 1}}, state: AdmissionState{Switches: map[string]*AdmissionSwitch{"old": {Status: "requested", ExpiresAt: time.Now().Add(-time.Hour)}}}}
	s := NewService(Config{}, WithPersistence(p))
	before, _ := json.Marshal(p.state)
	if _, err := s.AdmissionCoverage(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(p.state)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("durable read mutated aliased state")
	}
}
