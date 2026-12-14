package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"wechat-observatory/internal/bridge"
	"wechat-observatory/internal/config"
)

func admissionStores(t *testing.T) (context.Context, *Store, *Store) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(offlineOutboxIntegrationDSNEnv))
	if dsn == "" {
		t.Skip("set " + offlineOutboxIntegrationDSNEnv + " to a disposable LOCAL test schema")
	}
	ctx := t.Context()
	first, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	var database string
	if err := first.db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(database), "test") {
		t.Fatal("disposable test schema required")
	}
	for _, s := range []*Store{first, second} {
		s.db.SetMaxOpenConns(1)
		s.db.SetMaxIdleConns(1)
		if err := s.ApplyMigrations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, first, second
}
func newAdmissionReplica(store *Store, device string) *bridge.Service {
	return bridge.NewService(bridge.Config{DefaultDevice: device}, bridge.WithPersistence(store), bridge.WithOutbox(store))
}
func mysqlIdentity(t *testing.T, ctx context.Context, s *bridge.Service, device string, req bridge.ModuleRegistrationRequest) bridge.AdmissionIdentityView {
	t.Helper()
	v, err := s.AdmissionDevice(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range v.Identities {
		if a.InstanceID == req.InstanceID && a.OwnerWxID == req.WxID {
			return a
		}
	}
	t.Fatal("missing identity")
	return bridge.AdmissionIdentityView{}
}
func mysqlChangeApproval(t *testing.T, ctx context.Context, s *bridge.Service, device string, req bridge.ModuleRegistrationRequest, status, key string) {
	t.Helper()
	a := mysqlIdentity(t, ctx, s, device, req)
	v, err := s.AdmissionDevice(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SetAdmissionApproval(ctx, device, bridge.AdmissionApprovalRequest{AuthorityID: v.AuthorityID, InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, ExpectedRevision: a.ApprovalRevision, Status: status, ActorRef: "integration-admin", RequestKey: key})
	if err != nil {
		t.Fatal(err)
	}
}
func TestAdmissionMySQLTwoReplicaFencingAndProvenance(t *testing.T) {
	ctx, first, second := admissionStores(t)
	device := fmt.Sprintf("admission_it_%d", time.Now().UnixNano())
	code := device + "_key"
	if err := first.UpsertAPIKey(ctx, config.APIKey{Code: code, Device: device}); err != nil {
		t.Fatal(err)
	}
	if err := first.UpsertDevice(ctx, config.Device{Name: device, Nickname: device}); err != nil {
		t.Fatal(err)
	}
	key, _, err := first.LookupAPIKey(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	s1, s2 := newAdmissionReplica(first, device), newAdmissionReplica(second, device)
	phone := func(i, owner string, g int64) bridge.ModuleRegistrationRequest {
		return bridge.ModuleRegistrationRequest{APIKey: code, InstanceID: "installation-" + i + "-00001", AccountSession: fmt.Sprintf("session-%s-%012d", i, g), AccountGeneration: g, WxID: owner, Takeover: bridge.TakeoverForeground, DeviceModel: "model-" + i}
	}
	a, b := phone("a", "wxid_A", 1), phone("b", "wxid_A", 1)
	b.Takeover = ""
	if _, err := s1.RegisterModule(ctx, a); !errors.Is(err, bridge.ErrApprovalPending) {
		t.Fatal(err)
	}
	if _, found, err := first.CurrentAccountBinding(ctx, device); err != nil || found {
		t.Fatalf("pending current %t %v", found, err)
	}
	// A direct store call cannot turn module Key possession into an approval.
	err = first.WithDeviceAccountLock(ctx, device, func(ctx context.Context) error {
		_, err := first.RegisterAccountBinding(ctx, bridge.AccountBinding{Device: device, InstanceID: a.InstanceID, SessionID: a.AccountSession, Generation: 1, OwnerWxID: a.WxID, CredentialID: key.CredentialID, AuthVersion: key.AuthVersion}, config.Device{Name: device, WxID: a.WxID}, code)
		return err
	})
	if !errors.Is(err, bridge.ErrApprovalPending) {
		t.Fatalf("direct pending binding: %v", err)
	}
	approveMySQLFixture(t, ctx, first, s1, device, a)
	if _, err := s1.RegisterModule(ctx, a); err != nil {
		t.Fatal(err)
	}
	before, _, _ := second.CurrentAccountBinding(ctx, device)
	installation, _, _ := first.FindInstallation(ctx, device, a.InstanceID)
	send := bridge.SendTextRequest{Device: device, WxIDs: []string{"friend"}, Text: "same-owner work"}
	leasedID, err := s1.SendText(ctx, send)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.PollOutbox(ctx, bridge.ModulePollRequest{APIKey: code, WxID: a.WxID, AccountSession: a.AccountSession}); err != nil {
		t.Fatal(err)
	}
	pendingID, err := s1.SendText(ctx, send)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []bridge.ModuleRegistrationRequest{b, phone("a", "wxid_B", 2)} {
		if _, err := s2.RegisterModule(ctx, candidate); !errors.Is(err, bridge.ErrApprovalPending) {
			t.Fatal(err)
		}
	}
	after, _, _ := first.CurrentAccountBinding(ctx, device)
	rec, _, _ := first.FindInstallation(ctx, device, a.InstanceID)
	if before != after || rec != installation {
		t.Fatal("pending observation changed current/installation")
	}
	var status string
	if err := first.db.QueryRowContext(ctx, `SELECT status FROM bridge_module_outbox WHERE id=?`, pendingID).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("pending queue %s %v", status, err)
	}
	approveMySQLFixture(t, ctx, second, s2, device, b)
	if _, err := s2.RegisterModule(ctx, b); !errors.Is(err, bridge.ErrDeviceStandby) {
		t.Fatal(err)
	}
	event := bridge.MessageEvent{APIKey: code, AccountSession: a.AccountSession, SourceReceipt: "forged-module-receipt", ID: "first-command", From: a.WxID, To: "filehelper", Direction: bridge.DirectionSent, Text: "切换微信", CreateTime: time.Now().Unix()}
	if _, err := s1.Ingest(ctx, event); err != nil {
		t.Fatal(err)
	}
	receipt := s1.Hub().Recent(1)[0].SourceReceipt
	if receipt == "" || receipt == event.SourceReceipt {
		t.Fatal("missing server receipt")
	}
	if _, err := s2.Ingest(ctx, event); err != nil {
		t.Fatal(err)
	}
	if got := s2.Hub().Recent(1)[0].SourceReceipt; got != receipt {
		t.Fatal("replica dedup replaced receipt")
	}
	messages, err := second.ListMessages(ctx, bridge.MessageFilter{Device: device})
	if err != nil || len(messages) != 1 || messages[0].SourceReceipt != receipt {
		t.Fatalf("saved receipt %+v %v", messages, err)
	}
	live, err := second.ListLiveEventsAfter(ctx, 0, device, 10)
	if err != nil || len(live) != 1 || live[0].SourceReceipt != receipt {
		t.Fatalf("replay receipt %+v %v", live, err)
	}
	identity := mysqlIdentity(t, ctx, s1, device, b)
	sw := bridge.AdmissionSwitchRequest{AuthorityID: before.AuthorityID, InstanceID: b.InstanceID, OwnerWxID: b.WxID, ApprovalRevision: identity.ApprovalRevision, ExpectedEpoch: before.Epoch, RequestKey: "first-switch", ActorRef: "integration-admin", SourceReceipt: receipt}
	if _, err := s1.RequestAdmissionSwitch(ctx, device, sw); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.RequestAdmissionSwitch(ctx, device, sw); err != nil {
		t.Fatal(err)
	}
	replay := sw
	replay.RequestKey = "receipt-replay"
	if _, err := s2.RequestAdmissionSwitch(ctx, device, replay); !errors.Is(err, bridge.ErrSourceReceiptRejected) {
		t.Fatal(err)
	}
	if _, err := s2.RegisterModule(ctx, b); err != nil {
		t.Fatal(err)
	}
	view, err := s1.AdmissionDevice(ctx, device)
	if err != nil || view.SwitchRequest.Status != "completed" {
		t.Fatalf("switch %+v %v", view, err)
	}
	for id, want := range map[int64]string{leasedID: "cancelled", pendingID: "pending"} {
		if err := first.db.QueryRowContext(ctx, `SELECT status FROM bridge_module_outbox WHERE id=?`, id).Scan(&status); err != nil || status != want {
			t.Fatalf("handover %d %s %v", id, status, err)
		}
	}
	// Historical first-ingest evidence cannot gain recovery privilege on reactivation.
	event.ID = "historical-command"
	if _, err := s1.Ingest(ctx, event); err != nil {
		t.Fatal(err)
	}
	if s1.Hub().Recent(1)[0].SourceReceipt != "" {
		t.Fatal("historical receipt")
	}
	if _, err := s1.RegisterModule(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Ingest(ctx, event); err != nil {
		t.Fatal(err)
	}
	if s1.Hub().Recent(1)[0].SourceReceipt != "" {
		t.Fatal("historical dedup upgraded receipt")
	}
	// Race current polls, heartbeat registration and trusted revocation on two
	// independent single-connection pools (the named lock must be reused).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, _ = s1.PollOutbox(ctx, bridge.ModulePollRequest{APIKey: code, WxID: a.WxID, AccountSession: a.AccountSession})
				_, _ = s1.RegisterModule(ctx, a)
			}
		}()
	}
	mysqlChangeApproval(t, ctx, s2, device, a, "revoked", "race-revoke-a")
	wg.Wait()
	if _, err := s1.RegisterModule(ctx, a); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatal(err)
	}
	if _, err := s1.PollOutbox(ctx, bridge.ModulePollRequest{APIKey: code, WxID: a.WxID, AccountSession: a.AccountSession}); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatal(err)
	}
	if _, err := first.PollReplyActions(ctx, bridge.ModulePollRequest{Device: device, APIKey: code, WxID: a.WxID, AccountSession: a.AccountSession}); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatalf("direct poll bypass %v", err)
	}
	if _, err := first.AckReplyActions(ctx, bridge.ModuleAckRequest{Device: device, APIKey: code, WxID: a.WxID, AccountSession: a.AccountSession}); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatalf("direct ACK bypass %v", err)
	}
	if err := first.RecordModuleContacts(ctx, bridge.ModuleContactSnapshotRequest{Device: device, APIKey: code, WxID: a.WxID, AccountSession: a.AccountSession}); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatalf("direct contact bypass %v", err)
	}
	if _, err := first.EnqueueReply(ctx, bridge.ReplyAction{Device: device, OwnerWxID: a.WxID, WxID: "friend", Text: "denied"}); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatalf("direct send bypass %v", err)
	}
	mysqlChangeApproval(t, ctx, s2, device, a, "approved", "new-revision-a")
	if _, err := s1.RegisterModule(ctx, a); !errors.Is(err, bridge.ErrAdmissionConflict) {
		t.Fatalf("session resurrection %v", err)
	}
	next := phone("a", a.WxID, 2)
	if _, err := s1.RegisterModule(ctx, next); err != nil {
		t.Fatal(err)
	}
	lease, err := s1.AcquireOutboxSession(ctx, code, device, next.WxID, next.AccountSession)
	if err != nil {
		t.Fatal(err)
	}
	current, _, _ := first.CurrentAccountBinding(ctx, device)
	reset := bridge.AdmissionPolicyRequest{AuthorityID: "next-incarnation-00000002", ExpectedAuthorityID: current.AuthorityID, BootstrapCurrent: true, ActorRef: "transfer", RequestKey: "authority-transfer"}
	if _, err := s2.SetAdmissionPolicy(ctx, device, reset); err != nil {
		t.Fatal(err)
	}
	if active, err := s1.RenewOutboxSession(ctx, lease); err == nil || active {
		t.Fatal("lease survived authority reset", err)
	}
	if _, err := s1.RegisterModule(ctx, next); !errors.Is(err, bridge.ErrApprovalPending) {
		t.Fatal(err)
	}
	p, err := first.LoadAdmission(ctx, device)
	if err != nil || len(p.Archived) != 1 {
		t.Fatalf("audit archive %+v %v", p, err)
	}
	raw, _ := json.Marshal(live[0])
	if strings.Contains(string(raw), a.AccountSession) || strings.Contains(string(raw), code) {
		t.Fatal("raw credentials leaked")
	}
}

func TestAdmissionMySQLExplicitBootstrapCannotResurrectRevoked(t *testing.T) {
	ctx, first, second := admissionStores(t)
	device := fmt.Sprintf("bootstrap_it_%d", time.Now().UnixNano())
	code := device + "_key"
	if err := first.UpsertAPIKey(ctx, config.APIKey{Code: code, Device: device}); err != nil {
		t.Fatal(err)
	}
	key, _, _ := first.LookupAPIKey(ctx, code)
	if err := first.UpsertDevice(ctx, config.Device{Name: device, WxID: "wxid_old"}); err != nil {
		t.Fatal(err)
	}
	b := bridge.AccountBinding{Device: device, InstanceID: "legacy-installation-00001", SessionID: "legacy-session-00000001", Generation: 4, Epoch: 8, OwnerWxID: "wxid_old", CredentialID: key.CredentialID, AuthVersion: key.AuthVersion}
	// Seed exactly the pre-admission migration shape, not an authorization bypass
	// used by new registrations. Other histories are deliberately not approved.
	for _, table := range []string{"bridge_module_account_current", "bridge_module_account_history"} {
		if _, err := first.db.ExecContext(ctx, "INSERT INTO "+table+" ("+accountBindingColumns+") VALUES (?,?,?,?,?,?,?,?,?,?)", b.Device, b.InstanceID, b.SessionID, b.Generation, b.OwnerWxID, b.CredentialID, b.AuthVersion, b.Epoch, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := first.db.ExecContext(ctx, `INSERT INTO bridge_module_installations (device,instance_id,owner_wxid,last_state,last_seen_at) VALUES (?,?,?,'active',CURRENT_TIMESTAMP(6))`, device, b.InstanceID, b.OwnerWxID); err != nil {
		t.Fatal(err)
	}
	s1, s2 := newAdmissionReplica(first, device), newAdmissionReplica(second, device)
	policy := bridge.AdmissionPolicyRequest{AuthorityID: "bootstrap-incarnation-00001", BootstrapCurrent: true, ActorRef: "migration", RequestKey: "bootstrap"}
	if _, err := s1.SetAdmissionPolicy(ctx, device, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.PollOutbox(ctx, bridge.ModulePollRequest{APIKey: code, WxID: b.OwnerWxID, AccountSession: b.SessionID}); err != nil {
		t.Fatal(err)
	}
	req := bridge.ModuleRegistrationRequest{APIKey: code, InstanceID: b.InstanceID, WxID: b.OwnerWxID, AccountSession: b.SessionID, AccountGeneration: b.Generation}
	mysqlChangeApproval(t, ctx, s2, device, req, "revoked", "revoke-bootstrap")
	if _, err := s1.SetAdmissionPolicy(ctx, device, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.RegisterModule(ctx, req); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatalf("repeat bootstrap resurrected session %v", err)
	}
	if _, err := s2.SetAdmissionPolicy(ctx, device, bridge.AdmissionPolicyRequest{AuthorityID: policy.AuthorityID, ExpectedAuthorityID: policy.AuthorityID, BootstrapCurrent: true, ActorRef: "migration", RequestKey: "second-bootstrap"}); !errors.Is(err, bridge.ErrAdmissionConflict) {
		t.Fatal(err)
	}
}

func TestAdmissionMySQLNewKeyDeviceNeedsNoPreexistingRuntime(t *testing.T) {
	ctx, store, _ := admissionStores(t)
	device := fmt.Sprintf("new_key_it_%d", time.Now().UnixNano())
	code := device + "_key"
	if err := store.UpsertAPIKey(ctx, config.APIKey{Code: code, Device: device}); err != nil {
		t.Fatal(err)
	}
	s := newAdmissionReplica(store, device)
	req := bridge.ModuleRegistrationRequest{APIKey: code, InstanceID: "new-installation-00001", AccountSession: "new-session-00000001", AccountGeneration: 1, WxID: "wxid_new"}
	if _, err := s.RegisterModule(ctx, req); !errors.Is(err, bridge.ErrApprovalPending) {
		t.Fatal(err)
	}
	if _, found, err := store.LookupDevice(ctx, device); err != nil || found {
		t.Fatal("pending module created device identity", err)
	}
	if _, err := s.SetAdmissionPolicy(ctx, device, bridge.AdmissionPolicyRequest{AuthorityID: "new-key-authority-00001", ActorRef: "platform", RequestKey: "initial-policy"}); err != nil {
		t.Fatal(err)
	}
	mysqlChangeApproval(t, ctx, s, device, req, "approved", "first-approval")
	if _, err := s.RegisterModule(ctx, req); err != nil {
		t.Fatal(err)
	}
	if d, found, err := store.LookupDevice(ctx, device); err != nil || !found || d.WxID != req.WxID {
		t.Fatalf("approved first device %+v %t %v", d, found, err)
	}
}

func TestAdmissionMySQLCaseDistinctOwnersNeverSharePendingWork(t *testing.T) {
	ctx, store, _ := admissionStores(t)
	device := fmt.Sprintf("case_owner_it_%d", time.Now().UnixNano())
	a := registerStorageFixture(t, ctx, store, device, "wxid_A")
	s := newAdmissionReplica(store, device)
	id, err := s.SendText(ctx, bridge.SendTextRequest{Device: device, WxIDs: []string{"friend"}, Text: "old exact owner"})
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.WxID = "wxid_a"
	b.AccountGeneration++
	b.AccountSession = "storage-fixture-session-00002"
	approveMySQLFixture(t, ctx, store, s, device, b)
	if _, err := s.RegisterModule(ctx, b); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM bridge_module_outbox WHERE id=?`, id).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("case-distinct old owner work %s %v", status, err)
	}
	if _, err := store.AckReplyActions(ctx, bridge.ModuleAckRequest{Device: device, APIKey: b.APIKey, AccountSession: b.AccountSession, Items: []bridge.ModuleAckItem{{ID: id, Status: "sent"}}}); !errors.Is(err, bridge.ErrAccountSession) {
		t.Fatalf("ownerless direct ACK accepted %v", err)
	}
}
