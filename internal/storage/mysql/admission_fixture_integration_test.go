package mysql

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"wechat-observatory/internal/bridge"
	"wechat-observatory/internal/config"
)

// All integration fixtures use the same trusted observation/approval APIs as a
// real assignment. No production bypass or automatic grandfathering is enabled.
func approveMySQLFixture(t *testing.T, ctx context.Context, store *Store, s *bridge.Service, device string, req bridge.ModuleRegistrationRequest) {
	t.Helper()
	if _, found, err := store.LookupDevice(ctx, device); err != nil {
		t.Fatal(err)
	} else if !found {
		if err := store.UpsertDevice(ctx, config.Device{Name: device, Nickname: device}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RegisterModule(ctx, req); err != bridge.ErrApprovalPending {
		t.Fatalf("observe identity: %v", err)
	}
	view, err := s.AdmissionDevice(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	if view.AuthorityID == "" {
		view, err = s.SetAdmissionPolicy(ctx, device, bridge.AdmissionPolicyRequest{AuthorityID: "integration-authority-00001", ActorRef: "integration-admin", RequestKey: "fixture-policy"})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range view.Identities {
		if a.InstanceID == req.InstanceID && a.OwnerWxID == req.WxID {
			_, err = s.SetAdmissionApproval(ctx, device, bridge.AdmissionApprovalRequest{AuthorityID: view.AuthorityID, InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, ExpectedRevision: a.ApprovalRevision, Status: "approved", ActorRef: "integration-admin", RequestKey: fmt.Sprintf("approve-%x", sha256.Sum256([]byte(a.InstanceID+"\x00"+a.OwnerWxID)))})
			if err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("missing candidate")
}
func registerStorageFixture(t *testing.T, ctx context.Context, store *Store, device, owner string) bridge.ModuleRegistrationRequest {
	t.Helper()
	var code string
	if err := store.db.QueryRowContext(ctx, `SELECT code FROM bridge_api_keys WHERE device=? AND enabled=1 LIMIT 1`, device).Scan(&code); err != nil {
		code = "fixture-" + device
		if err := store.UpsertAPIKey(ctx, config.APIKey{Code: code, Device: device}); err != nil {
			t.Fatal(err)
		}
	}
	s := bridge.NewService(bridge.Config{DefaultDevice: device}, bridge.WithPersistence(store), bridge.WithOutbox(store))
	req := bridge.ModuleRegistrationRequest{APIKey: code, WxID: owner, InstanceID: "storage-fixture-installation", AccountSession: "storage-fixture-session-00001", AccountGeneration: 1}
	approveMySQLFixture(t, ctx, store, s, device, req)
	if _, err := s.RegisterModule(ctx, req); err != nil {
		t.Fatal(err)
	}
	return req
}
