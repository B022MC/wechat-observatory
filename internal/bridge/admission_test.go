package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func admissionIdentity(t *testing.T, s *Service, req ModuleRegistrationRequest) AdmissionIdentityView {
	t.Helper()
	v, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range v.Identities {
		if a.InstanceID == req.InstanceID && a.OwnerWxID == req.WxID {
			return a
		}
	}
	t.Fatal("missing identity")
	return AdmissionIdentityView{}
}
func changeApproval(t *testing.T, s *Service, req ModuleRegistrationRequest, status, key string) {
	t.Helper()
	a := admissionIdentity(t, s, req)
	v, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SetAdmissionApproval(t.Context(), "phone-a", AdmissionApprovalRequest{AuthorityID: v.AuthorityID, InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, ExpectedRevision: a.ApprovalRevision, Status: status, ActorRef: "test-admin", RequestKey: key})
	if err != nil {
		t.Fatal(err)
	}
}
func admittedPhone(t *testing.T) (*Service, ModuleRegistrationRequest) {
	t.Helper()
	s := newEmptyAdmissionService()
	a := phoneRegistration("a", "wxid_self", 1)
	authorizeFixture(t, s, a)
	if _, err := s.RegisterModule(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	return s, a
}
func frozenSwitch(t *testing.T, s *Service, target ModuleRegistrationRequest, key string) AdmissionSwitchRequest {
	t.Helper()
	v, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	a := admissionIdentity(t, s, target)
	return AdmissionSwitchRequest{AuthorityID: v.AuthorityID, InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, ApprovalRevision: a.ApprovalRevision, ExpectedEpoch: v.Epoch, ActorRef: "test-admin", RequestKey: key}
}
func TestAdmissionPendingDoesNotMutateServingState(t *testing.T) {
	for _, sameInstance := range []bool{false, true} {
		for _, sameOwner := range []bool{false, true} {
			t.Run(fmt.Sprintf("instance_%t_owner_%t", sameInstance, sameOwner), func(t *testing.T) {
				s, a := admittedPhone(t)
				id, err := s.SendText(t.Context(), SendTextRequest{Device: "phone-a", WxIDs: []string{"friend"}, Text: "pending"})
				if err != nil {
					t.Fatal(err)
				}
				before := s.accountCurrent["phone-a"]
				device, _ := s.Device("phone-a")
				rec := *s.accountInstallations[installationKey("phone-a", a.InstanceID)]
				b := phoneRegistration("b", "wxid_other", 2)
				if sameInstance {
					b.InstanceID = a.InstanceID
				}
				if sameOwner {
					b.WxID = a.WxID
				}
				if sameInstance && sameOwner {
					return
				} // existing exact identity is not new
				b.Takeover = TakeoverForeground
				if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrApprovalPending) {
					t.Fatalf("pending: %v", err)
				}
				after, _ := s.Device("phone-a")
				if before != s.accountCurrent["phone-a"] || device != after || rec != *s.accountInstallations[installationKey("phone-a", a.InstanceID)] || outboxStatuses(s)[id] != "pending" {
					t.Fatal("pending identity mutated serving state")
				}
				if len(s.accountInstallations) != 1 {
					t.Fatal("pending identity became an installation")
				}
				if a := admissionIdentity(t, s, b); a.ApprovalState != "pending" || a.CanSwitch {
					t.Fatalf("candidate %+v", a)
				}
				if _, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
func TestAdmissionBoundedCandidatesAndFailClosedDefault(t *testing.T) {
	s := newEmptyAdmissionService()
	if _, err := s.RegisterModule(t.Context(), ModuleRegistrationRequest{APIKey: testAPIKey, WxID: "wxid_self"}); !errors.Is(err, ErrApprovalIdentityRequired) {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		a := phoneRegistration(fmt.Sprintf("candidate%03d", i), "wxid_self", 1)
		if _, err := s.RegisterModule(t.Context(), a); !errors.Is(err, ErrApprovalPending) {
			t.Fatal(err)
		}
	}
	v, err := s.AdmissionDevice(t.Context(), "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	if !v.Enforced || v.AuthorityID != "" || len(v.Identities) != 50 || len(s.accountInstallations) != 0 || len(s.accountHistory) != 0 {
		t.Fatalf("default policy: %+v", v)
	}
	if len(s.admissionMemory["phone-a"].Observed) > 50 {
		t.Fatal("unbounded candidate observations")
	}
	if _, err := s.SendText(t.Context(), SendTextRequest{Device: "phone-a", WxIDs: []string{"friend"}, Text: "denied"}); !errors.Is(err, ErrApprovalPending) {
		t.Fatal(err)
	}
}
func TestAdmissionRevokeFencesAllOperationsAndNewSessionRequired(t *testing.T) {
	s, a := admittedPhone(t)
	id, err := s.SendText(t.Context(), SendTextRequest{Device: "phone-a", WxIDs: []string{"friend"}, Text: "leased"})
	if err != nil {
		t.Fatal(err)
	}
	poll := ModulePollRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession}
	if _, err := s.PollOutbox(t.Context(), poll); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendText(t.Context(), SendTextRequest{Device: "phone-a", WxIDs: []string{"friend"}, Text: "pending"}); err != nil {
		t.Fatal(err)
	}
	lease, err := s.AcquireOutboxSession(t.Context(), testAPIKey, "phone-a", a.WxID, a.AccountSession)
	if err != nil {
		t.Fatal(err)
	}
	epoch := s.accountCurrent["phone-a"].Epoch
	changeApproval(t, s, a, "revoked", "revoke-a")
	if s.accountCurrent["phone-a"].Epoch <= epoch {
		t.Fatal("epoch not fenced")
	}
	for _, status := range outboxStatuses(s) {
		if status != "cancelled" {
			t.Fatal("work survived revoke")
		}
	}
	checks := []func() error{
		func() error { _, e := s.RegisterModule(t.Context(), a); return e },
		func() error { _, e := s.PollOutbox(t.Context(), poll); return e },
		func() error {
			_, e := s.AckOutbox(t.Context(), ModuleAckRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession, Items: []ModuleAckItem{{ID: id, Status: "sent"}}})
			return e
		},
		func() error {
			_, e := s.RecordModuleContacts(t.Context(), ModuleContactSnapshotRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession})
			return e
		},
		func() error {
			_, e := s.AcquireOutboxSession(t.Context(), testAPIKey, "phone-a", a.WxID, a.AccountSession)
			return e
		},
		func() error { _, e := s.RenewOutboxSession(t.Context(), lease); return e },
		func() error {
			_, e := s.SendText(t.Context(), SendTextRequest{Device: "phone-a", WxIDs: []string{"friend"}, Text: "denied"})
			return e
		},
		func() error {
			_, e := s.Ingest(t.Context(), MessageEvent{APIKey: testAPIKey, AccountSession: a.AccountSession, From: a.WxID, To: "filehelper", Direction: DirectionSent, Text: "切换微信"})
			return e
		},
	}
	for i, check := range checks {
		if e := check(); !errors.Is(e, ErrApprovalRevoked) {
			t.Fatalf("revoked op %d: %v", i, e)
		}
	}
	server := NewHTTPServer(s, "admin").Handler()
	for _, path := range []string{"/module/outbox/ws?api_key=" + testAPIKey + "&wxid=" + a.WxID + "&account_session=" + a.AccountSession} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "approval_revoked") {
			t.Fatalf("WS %d %s", rec.Code, rec.Body.String())
		}
	}
	changeApproval(t, s, a, "approved", "reapprove-a")
	if _, err := s.RegisterModule(t.Context(), a); !errors.Is(err, ErrAdmissionConflict) {
		t.Fatalf("resurrected session: %v", err)
	}
	for _, check := range checks[1:] {
		if e := check(); e == nil {
			t.Fatal("reapproval resurrected old operation")
		}
	}
	next := phoneRegistration("a", a.WxID, 2)
	if _, err := s.RegisterModule(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: next.AccountSession}); err != nil {
		t.Fatal(err)
	}
}
func TestAdmissionSwitchFrozenTargetTTLAndIdempotency(t *testing.T) {
	s, a := admittedPhone(t)
	clock := &testClock{now: time.Now()}
	s.clock = clock.Now
	b := phoneRegistration("b", a.WxID, 1)
	authorizeFixture(t, s, b)
	if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	req := frozenSwitch(t, s, b, "switch-b")
	r, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req)
	if err != nil || r.Status != "requested" {
		t.Fatalf("request %+v %v", r, err)
	}
	clock.Advance(time.Second)
	r2, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req)
	if err != nil || r != r2 {
		t.Fatalf("idempotency %+v %v", r2, err)
	}
	changed := req
	changed.ActorRef = "different"
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", changed); !errors.Is(err, ErrAdmissionConflict) {
		t.Fatal(err)
	}
	// Even an unapproved owner change cannot consume a request for the prior owner.
	wrong := phoneRegistration("b", "wxid_changed", 2)
	if _, err := s.RegisterModule(t.Context(), wrong); !errors.Is(err, ErrApprovalPending) {
		t.Fatal(err)
	}
	v, _ := s.AdmissionDevice(t.Context(), "phone-a")
	if v.SwitchRequest.Status != "cancelled" {
		t.Fatalf("owner change: %+v", v.SwitchRequest)
	}
	if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	req = frozenSwitch(t, s, b, "ttl-b")
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); err != nil {
		t.Fatal(err)
	}
	clock.Advance(switchRequestTTL + time.Second)
	// Refresh source phone so stale takeover cannot hide an expired admin request.
	if _, err := s.RegisterModule(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	v, _ = s.AdmissionDevice(t.Context(), "phone-a")
	if v.SwitchRequest.Status != "expired" {
		t.Fatalf("TTL %+v", v.SwitchRequest)
	}
	req = frozenSwitch(t, s, b, "complete-b")
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterModule(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	v, _ = s.AdmissionDevice(t.Context(), "phone-a")
	if v.SwitchRequest.Status != "completed" {
		t.Fatal(v.SwitchRequest)
	}
	// A -> B -> A preserves the owner but not the expected epoch.
	a.Takeover = TakeoverForeground
	if _, err := s.RegisterModule(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	stale := req
	stale.RequestKey = "stale-epoch"
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", stale); !errors.Is(err, ErrAdmissionConflict) {
		t.Fatal(err)
	}
	old, err := s.AdmissionSwitchStatus(t.Context(), "phone-a", "switch-b")
	if err != nil || old.SwitchRequest.Status != "cancelled" {
		t.Fatalf("old status %+v %v", old, err)
	}
}
func TestRecoveryReceiptFirstIngestDedupHistoricalAndReplay(t *testing.T) {
	s, a := admittedPhone(t)
	b := phoneRegistration("b", a.WxID, 1)
	authorizeFixture(t, s, b)
	if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	event := MessageEvent{APIKey: testAPIKey, AccountSession: a.AccountSession, SourceReceipt: "module-forgery", ID: "command-1", From: a.WxID, To: "filehelper", Text: "切换微信", Direction: DirectionSent, CreateTime: time.Now().Unix()}
	if _, err := s.Ingest(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	first := s.Hub().Recent(1)[0]
	if first.SourceReceipt == "" || first.SourceReceipt == event.SourceReceipt || first.AccountSession != "" {
		t.Fatalf("source %+v", first)
	}
	if _, err := s.Ingest(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	if got := s.Hub().Recent(1)[0]; got.SourceReceipt != first.SourceReceipt {
		t.Fatal("dedup replaced receipt")
	}
	req := frozenSwitch(t, s, b, "online-switch")
	req.SourceReceipt = first.SourceReceipt
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); err != nil {
		t.Fatal(err)
	}
	replay := req
	replay.RequestKey = "replay-source"
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", replay); !errors.Is(err, ErrSourceReceiptRejected) {
		t.Fatal(err)
	}
	if _, err := s.RegisterModule(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	// A historical first observation has permanently ineligible provenance.
	event.ID = "historical-first"
	if _, err := s.Ingest(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	historical := s.Hub().Recent(1)[0]
	if historical.SourceReceipt != "" {
		t.Fatal("historical command got receipt")
	}
	a.Takeover = TakeoverForeground
	if _, err := s.RegisterModule(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ingest(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	if s.Hub().Recent(1)[0].SourceReceipt != "" {
		t.Fatal("historical replay upgraded provenance")
	}
	req = frozenSwitch(t, s, b, "after-roundtrip")
	req.SourceReceipt = first.SourceReceipt
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); !errors.Is(err, ErrSourceReceiptRejected) {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(first)
	if strings.Contains(string(raw), a.AccountSession) || strings.Contains(string(raw), "CapturedAt") {
		t.Fatal("private source evidence leaked")
	}
}
func TestAdmissionBootstrapOnlyFreshProtectedCurrentOnce(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(fmt.Sprint(fresh), func(t *testing.T) {
			s := newEmptyAdmissionService()
			a := phoneRegistration("a", "wxid_self", 1)
			key, _, _ := s.lookupAPIKey(t.Context(), testAPIKey)
			b := AccountBinding{Device: "phone-a", InstanceID: a.InstanceID, SessionID: a.AccountSession, OwnerWxID: a.WxID, Generation: 1, Epoch: 7, CredentialID: key.CredentialID, AuthVersion: key.AuthVersion}
			s.accountCurrent[b.Device] = b
			s.accountHistory[b.Device+"\x00"+b.SessionID] = b
			seen := time.Now()
			if !fresh {
				seen = seen.Add(-2 * time.Minute)
			}
			if err := s.touchInstallation(t.Context(), InstallationSeen{Device: b.Device, InstanceID: b.InstanceID, OwnerWxID: b.OwnerWxID, Seen: seen, State: InstallationStateActive}); err != nil {
				t.Fatal(err)
			}
			req := AdmissionPolicyRequest{AuthorityID: fixtureAuthority, BootstrapCurrent: true, ActorRef: "migration", RequestKey: "bootstrap"}
			v, err := s.SetAdmissionPolicy(t.Context(), "phone-a", req)
			if err != nil {
				t.Fatal(err)
			}
			if fresh {
				if v.Identities[0].ApprovalState != "approved" {
					t.Fatal(v)
				}
				if _, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession}); err != nil {
					t.Fatal(err)
				}
				changeApproval(t, s, a, "revoked", "revoke-boot")
				if _, err := s.SetAdmissionPolicy(t.Context(), "phone-a", req); err != nil {
					t.Fatal(err)
				}
				if _, err := s.RegisterModule(t.Context(), a); !errors.Is(err, ErrApprovalRevoked) {
					t.Fatalf("bootstrap resurrected revoked: %v", err)
				}
			} else {
				if len(v.Identities) != 0 {
					t.Fatal("stale history bootstrapped")
				}
				if _, err := s.RegisterModule(t.Context(), a); !errors.Is(err, ErrApprovalPending) {
					t.Fatal(err)
				}
			}
		})
	}
}
func TestAdmissionAuthorityResetNeverReusesOldApprovals(t *testing.T) {
	s, a := admittedPhone(t)
	old := s.accountCurrent["phone-a"]
	req := AdmissionPolicyRequest{AuthorityID: "authority-incarnation-00002", ExpectedAuthorityID: fixtureAuthority, BootstrapCurrent: true, ActorRef: "new-assignment", RequestKey: "reset"}
	if _, err := s.SetAdmissionPolicy(t.Context(), "phone-a", req); err != nil {
		t.Fatal(err)
	}
	if s.accountCurrent["phone-a"].Epoch <= old.Epoch {
		t.Fatal("reset did not fence epoch")
	}
	if _, err := s.RegisterModule(t.Context(), a); !errors.Is(err, ErrApprovalPending) {
		t.Fatal(err)
	}
	changeApproval(t, s, a, "approved", "new-authority-approve")
	if _, err := s.RegisterModule(t.Context(), a); !errors.Is(err, ErrAdmissionConflict) {
		t.Fatal("old authority session resurrected", err)
	}
	req.AuthorityID, req.ExpectedAuthorityID, req.RequestKey = fixtureAuthority, req.AuthorityID, "reuse"
	if _, err := s.SetAdmissionPolicy(t.Context(), "phone-a", req); !errors.Is(err, ErrAdmissionConflict) {
		t.Fatal(err)
	}
}
func TestAdmissionHTTPContractAndErrors(t *testing.T) {
	s := newEmptyAdmissionService()
	handler := NewHTTPServer(s, "admin").Handler()
	request := func(method, path, body, pass string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if pass != "" {
			r.Header.Set("X-Bridge-Password", pass)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/internal/wechat/devices/phone-a", "/internal/wechat/devices/phone-a?password=admin"} {
		w := request("GET", path, "", "")
		if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w)
		}
	}
	if w := request("GET", "/internal/wechat/devices/unknown", "", "admin"); w.Code != 404 {
		t.Fatal(w.Body.String())
	}
	if w := request("POST", "/internal/wechat/devices/phone-a/policy", `{"authority_id":"`+fixtureAuthority+`","actor_ref":"admin","request_key":"one","unknown":true}`, "admin"); w.Code != 400 {
		t.Fatal(w.Body.String())
	}
	if w := request("POST", "/internal/wechat/devices/phone-a/policy", strings.Repeat(" ", 17000), "admin"); w.Code != 400 {
		t.Fatal(w.Code)
	}
	a := phoneRegistration("a", "wxid_self", 1)
	raw, _ := json.Marshal(a)
	w := request("POST", "/module/register", string(raw), "")
	var envelope map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &envelope)
	if w.Code != 403 || envelope["code"] != "approval_pending" || envelope["ok"] != false || envelope["error"] != nil {
		t.Fatalf("pending error %d %s", w.Code, w.Body.String())
	}
	if len(s.accountInstallations) != 0 {
		t.Fatal("HTTP pending wrote installation")
	}
}
func TestAdmissionConcurrentRevokeAndPoll(t *testing.T) {
	s, a := admittedPhone(t)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 12; j++ {
				_, _ = s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession})
			}
		}()
	}
	changeApproval(t, s, a, "revoked", "concurrent-revoke")
	wg.Wait()
	if _, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: a.WxID, AccountSession: a.AccountSession}); !errors.Is(err, ErrApprovalRevoked) {
		t.Fatal(err)
	}
	// Exact decisions/revisions survive copy/save without aliasing on failed CAS.
	before := s.admissionMemory["phone-a"]
	change := AdmissionApprovalRequest{AuthorityID: fixtureAuthority, InstanceID: a.InstanceID, OwnerWxID: a.WxID, ExpectedRevision: 999, Status: "approved", ActorRef: "admin", RequestKey: "bad-cas"}
	if _, err := s.SetAdmissionApproval(t.Context(), "phone-a", change); !errors.Is(err, ErrAdmissionConflict) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, s.admissionMemory["phone-a"]) {
		t.Fatal("failed CAS mutated state")
	}
}

func TestRecoveryReceiptCommandKindAndFreshness(t *testing.T) {
	s, a := admittedPhone(t)
	clock := &testClock{now: time.Now()}
	s.clock = clock.Now
	b := phoneRegistration("b", a.WxID, 1)
	authorizeFixture(t, s, b)
	if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	for index, tc := range []struct {
		text      string
		direction Direction
		to        string
		age       time.Duration
		want      bool
	}{
		{"切换微信", DirectionSent, "filehelper", 0, true},
		{"切换微信/2", DirectionSent, "filehelper", 0, true},
		{"2", DirectionSent, "filehelper", 0, true},
		{"0", DirectionSent, "filehelper", 0, false},
		{"-2", DirectionSent, "filehelper", 0, false},
		{"普通消息", DirectionSent, "filehelper", 0, false},
		{"微信设备", DirectionSent, "filehelper", 0, true},
		{"切换微信", DirectionSent, "friend", 0, false},
		{"切换微信", DirectionSent, "filehelper", -2 * time.Minute, false},
	} {
		event := MessageEvent{APIKey: testAPIKey, AccountSession: a.AccountSession, ID: fmt.Sprintf("command-%d", index), From: a.WxID, To: tc.to, Direction: tc.direction, Text: tc.text, CreateTime: clock.now.Add(tc.age).Unix(), SourceReceipt: "untrusted"}
		if _, err := s.Ingest(t.Context(), event); err != nil {
			t.Fatal(err)
		}
		got := s.Hub().Recent(1)[0].SourceReceipt
		if (got != "") != tc.want {
			t.Fatalf("command %q receipt %q", tc.text, got)
		}
		if tc.text == "微信设备" {
			req := frozenSwitch(t, s, b, "list-is-not-switch")
			req.SourceReceipt = got
			if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); !errors.Is(err, ErrSourceReceiptRejected) {
				t.Fatal(err)
			}
		}
	}
	event := MessageEvent{APIKey: testAPIKey, AccountSession: a.AccountSession, ID: "stale-online", From: a.WxID, To: "filehelper", Direction: DirectionSent, Text: "切换微信", CreateTime: clock.now.Unix()}
	if _, err := s.Ingest(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	req := frozenSwitch(t, s, b, "source-expires")
	req.SourceReceipt = s.Hub().Recent(1)[0].SourceReceipt
	if _, err := s.RequestAdmissionSwitch(t.Context(), "phone-a", req); err != nil {
		t.Fatal(err)
	}
	clock.Advance(standbyFreshness + time.Second)
	if _, err := s.RegisterModule(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterModule(t.Context(), b); !errors.Is(err, ErrDeviceStandby) {
		t.Fatal(err)
	}
	v, _ := s.AdmissionDevice(t.Context(), "phone-a")
	if v.SwitchRequest.Status != "cancelled" {
		t.Fatalf("stale source consumed %+v", v.SwitchRequest)
	}
}

type unavailableAdmissionPersistence struct{ *fakePersistence }

func (p *unavailableAdmissionPersistence) LoadAdmission(context.Context, string) (AdmissionState, error) {
	return AdmissionState{}, errors.New("database unavailable")
}
func TestAdmissionDependencyFailureHTTPIsRetryable(t *testing.T) {
	s := newTestService("", WithPersistence(&unavailableAdmissionPersistence{&fakePersistence{}}))
	handler := NewHTTPServer(s, "admin").Handler()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/internal/wechat/devices/phone-a", ""},
		{"POST", "/module/outbox/poll", `{"api_key":"wechat-a-key","wxid":"wxid_self","account_session":"fixture-session-00000001"}`},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("X-Bridge-Password", "admin")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 503 || !strings.Contains(w.Body.String(), `"code":"admission_unavailable"`) {
			t.Fatalf("dependency response %d %s", w.Code, w.Body.String())
		}
	}
}

func TestAdmissionNewLogicalDeviceFromTrustedKeyAssignment(t *testing.T) {
	s := newEmptyAdmissionService()
	if _, err := s.UpsertAPIKey(t.Context(), APIKeyUpsertRequest{APIKey: "new-assigned-key", Device: "new-device"}); err != nil {
		t.Fatal(err)
	}
	req := phoneRegistration("new", "wxid_new", 1)
	req.APIKey = "new-assigned-key"
	if _, err := s.RegisterModule(t.Context(), req); !errors.Is(err, ErrApprovalPending) {
		t.Fatal(err)
	}
	if _, found := s.Device("new-device"); found {
		t.Fatal("pending module created device identity")
	}
	v, err := s.SetAdmissionPolicy(t.Context(), "new-device", AdmissionPolicyRequest{AuthorityID: "new-device-authority-00001", ActorRef: "platform", RequestKey: "new-policy"})
	if err != nil {
		t.Fatal(err)
	}
	a := v.Identities[0]
	if _, err := s.SetAdmissionApproval(t.Context(), "new-device", AdmissionApprovalRequest{AuthorityID: v.AuthorityID, InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, ExpectedRevision: a.ApprovalRevision, Status: "approved", ActorRef: "platform", RequestKey: "approve-new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterModule(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if d, found := s.Device("new-device"); !found || d.WxID != req.WxID {
		t.Fatal("approved first registration missing")
	}
}

func TestAdmissionCandidateObservationFieldBounds(t *testing.T) {
	s := newEmptyAdmissionService()
	req := phoneRegistration("a", strings.Repeat("x", 192), 1)
	if _, err := s.RegisterModule(t.Context(), req); err == nil {
		t.Fatal("oversized owner accepted")
	}
	if len(s.admissionMemory["phone-a"].Identities) != 0 {
		t.Fatal("oversized owner observed")
	}
	req.WxID = "wxid_self"
	req.Nickname = strings.Repeat("长", 1000)
	if _, err := s.RegisterModule(t.Context(), req); !errors.Is(err, ErrApprovalPending) {
		t.Fatal(err)
	}
	if got := admissionIdentity(t, s, req); len([]rune(got.WeChatNickname)) != 255 {
		t.Fatal("unbounded nickname")
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/module/register", strings.NewReader(`{"api_key":"wechat-a-key","nickname":"`+strings.Repeat("x", 17000)+`","wxid":"wxid_self"}`))
	NewHTTPServer(s, "admin").Handler().ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatalf("oversized registration %d", w.Code)
	}
}
