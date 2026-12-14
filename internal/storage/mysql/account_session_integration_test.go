package mysql

import (
	"context"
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

func TestAccountSessionsMySQLIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv(offlineOutboxIntegrationDSNEnv))
	if dsn == "" {
		t.Skip("set " + offlineOutboxIntegrationDSNEnv + " to a disposable test database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	first, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	// A lock-owning operation must reuse its connection for all nested reads/writes.
	for _, store := range []*Store{first, second} {
		store.db.SetMaxOpenConns(1)
		store.db.SetMaxIdleConns(1)
	}
	var database string
	if err := first.db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(database), "test") {
		t.Fatal("integration requires a test database")
	}
	if err := first.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	device := fmt.Sprintf("account_it_%d", time.Now().UnixNano())
	key := device + "_key"
	if _, err := first.db.ExecContext(ctx, "INSERT INTO bridge_api_keys (code,credential_id,device,nickname) VALUES (?,?,?,?)", key, key, device, device); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		for _, table := range []string{"bridge_module_account_history", "bridge_module_account_current", "bridge_module_outbox", "bridge_module_contacts", "bridge_message_events", "bridge_module_runtime", "bridge_device_session_lease", "bridge_module_installations", "bridge_module_switch_requests", "bridge_api_keys"} {
			if _, err := first.db.ExecContext(cleanup, "DELETE FROM "+table+" WHERE device=?", device); err != nil {
				t.Error(err)
			}
		}
		_, _ = first.db.ExecContext(cleanup, "DELETE FROM bridge_devices WHERE name=?", device)
	}()
	makeService := func(store *Store) *bridge.Service {
		return bridge.NewService(bridge.Config{DefaultDevice: device}, bridge.WithPersistence(store), bridge.WithOutbox(store))
	}
	s1, s2 := makeService(first), makeService(second)
	reg := func(owner string, generation int64) bridge.ModuleRegistrationRequest {
		return bridge.ModuleRegistrationRequest{APIKey: key, WxID: owner, InstanceID: "installation-00001", AccountSession: fmt.Sprintf("session-%016d", generation), AccountGeneration: generation, Nickname: owner}
	}
	register := func(s *bridge.Service, r bridge.ModuleRegistrationRequest) {
		t.Helper()
		if _, err := s.RegisterModule(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(s *bridge.Service, r bridge.ModuleRegistrationRequest, contacts []bridge.ModuleContact) error {
		_, err := s.RecordModuleContacts(ctx, bridge.ModuleContactSnapshotRequest{APIKey: key, WxID: r.WxID, AccountSession: r.AccountSession, Complete: true, Contacts: contacts})
		return err
	}
	a, b, a3 := reg("wxid_A", 1), reg("wxid_B", 2), reg("wxid_A", 3)
	approveMySQLFixture(t, ctx, first, s1, device, a)
	approveMySQLFixture(t, ctx, first, s1, device, b)
	for g := int64(4); g <= 23; g++ {
		approveMySQLFixture(t, ctx, first, s1, device, reg(fmt.Sprintf("wxid_%d", g), g))
	}
	register(s1, a)
	if err := snapshot(s1, a, []bridge.ModuleContact{{WxID: "shared", Remark: "A remark"}, {WxID: "only_A"}}); err != nil {
		t.Fatal(err)
	}
	generation := a.AccountGeneration
	send := bridge.SendTextRequest{Device: device, OwnerWxID: a.WxID, AccountGeneration: &generation, WxIDs: []string{"shared"}, Text: "queued"}
	leasedID, err := s1.SendText(ctx, send)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s1.AcquireOutboxSession(ctx, key, device, a.WxID, a.AccountSession)
	if err != nil {
		t.Fatal(err)
	}
	s1.ReleaseOutboxSession(ctx, lease)
	items, err := s1.PollOutbox(ctx, bridge.ModulePollRequest{APIKey: key, WxID: a.WxID, AccountSession: a.AccountSession})
	if err != nil || len(items) != 1 {
		t.Fatalf("poll: %+v %v", items, err)
	}
	if _, err := s1.SendText(ctx, send); err != nil {
		t.Fatal(err)
	}
	register(s2, b)
	if err := snapshot(s2, b, []bridge.ModuleContact{{WxID: "shared", Remark: "B remark"}, {WxID: "only_B"}}); err != nil {
		t.Fatal(err)
	}
	if err := snapshot(s1, a, []bridge.ModuleContact{{WxID: "shared", Remark: "late overwrite"}}); !errors.Is(err, bridge.ErrAccountSession) {
		t.Fatalf("late contacts: %v", err)
	}
	// A new process still knows historical session owners; retries keep the same key.
	s1 = makeService(first)
	event := bridge.MessageEvent{APIKey: key, AccountSession: a.AccountSession, OwnerWxID: a.WxID, From: "shared", To: a.WxID, ID: "17", Text: "late A", CreateTime: 1789780000}
	for range 2 {
		result, err := s1.Ingest(ctx, event)
		if err != nil || result.PersistenceError != "" {
			t.Fatalf("historical ingest: %+v %v", result, err)
		}
	}
	event.AccountSession = b.AccountSession
	event.OwnerWxID = b.WxID
	event.To = b.WxID
	event.Text = "B"
	if _, err := s2.Ingest(ctx, event); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := first.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM bridge_message_events WHERE device=?", device).Scan(&count); err != nil || count != 2 {
		t.Fatalf("dedup/owner count %d %v", count, err)
	}
	register(s1, a3)
	if err := snapshot(s1, a3, []bridge.ModuleContact{{WxID: "only_A"}}); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		owner, remark string
		deleted       bool
	}{{a.WxID, "A remark", true}, {b.WxID, "B remark", false}} {
		contacts, err := first.ListModuleContacts(ctx, bridge.ModuleContactFilter{Device: device, OwnerWxID: check.owner, WxID: "shared", IncludeDeleted: true})
		if err != nil || len(contacts) != 1 || contacts[0].Remark != check.remark || contacts[0].Deleted != check.deleted {
			t.Fatalf("shared friend crossed owners: %+v %v", contacts, err)
		}
	}
	if _, err := s2.SendText(ctx, send); !errors.Is(err, bridge.ErrAccountSession) {
		t.Fatalf("stale send accepted: %v", err)
	}
	items, err = s1.PollOutbox(ctx, bridge.ModulePollRequest{APIKey: key, WxID: a3.WxID, AccountSession: a3.AccountSession})
	if err != nil || len(items) != 0 {
		t.Fatalf("cancelled work delivered: %+v %v", items, err)
	}
	acked, err := s1.AckOutbox(ctx, bridge.ModuleAckRequest{APIKey: key, WxID: a3.WxID, AccountSession: a3.AccountSession, Items: []bridge.ModuleAckItem{{ID: leasedID, Status: "sent"}}})
	if err != nil || len(acked) != 0 {
		t.Fatalf("cancelled work acknowledged: %+v %v", acked, err)
	}
	if err := first.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM bridge_module_outbox WHERE device=? AND status='cancelled'", device).Scan(&count); err != nil || count != 2 {
		t.Fatalf("cancellation count %d %v", count, err)
	}
	// Fail late in a registration transaction after history/outbox writes; everything rolls back.
	generation = 3
	if _, err := s1.SendText(ctx, send); err != nil {
		t.Fatal(err)
	}
	rollbackSession := "rollback-session-00001"
	err = first.WithDeviceAccountLock(ctx, device, func(locked context.Context) error {
		_, err := first.RegisterAccountBinding(locked, bridge.AccountBinding{Device: device, InstanceID: a.InstanceID, SessionID: rollbackSession, Generation: 4, OwnerWxID: "wxid_B", CredentialID: key, AuthVersion: 1, AuthorityID: "integration-authority-00001", ApprovalRevision: 2}, config.Device{Name: device, WxID: "wxid_B", Nickname: device, WeChatNickname: strings.Repeat("x", 256)}, key)
		return err
	})
	if err == nil {
		t.Fatal("expected SQL length failure")
	}
	current, found, err := first.CurrentAccountBinding(ctx, device)
	if err != nil || !found || current.Generation != 3 {
		t.Fatalf("partial registration survived: %+v %v", current, err)
	}
	if _, found, err := first.FindAccountBinding(ctx, device, rollbackSession); err != nil || found {
		t.Fatalf("partial history survived: %v %v", found, err)
	}
	if err := first.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM bridge_module_outbox WHERE device=? AND status='pending'", device).Scan(&count); err != nil || count != 1 {
		t.Fatalf("rollback lost pending send: %d %v", count, err)
	}
	// Concurrent replicas cannot move the accepted sequence backwards.
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for generation := int64(4); generation <= 23; generation++ {
		wg.Add(1)
		go func(g int64) {
			defer wg.Done()
			service := s1
			if g%2 == 0 {
				service = s2
			}
			_, err := service.RegisterModule(ctx, reg(fmt.Sprintf("wxid_%d", g), g))
			if err != nil && !errors.Is(err, bridge.ErrAccountSession) {
				errs <- err
			}
		}(generation)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	current, _, err = second.CurrentAccountBinding(ctx, device)
	if err != nil || current.Generation != 23 {
		t.Fatalf("concurrent generation: %+v %v", current, err)
	}
	statuses, err := second.ListModuleStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, status := range statuses {
		if status.Device == device {
			found = true
			if status.AccountGeneration != current.Epoch || status.DeviceWxID != current.OwnerWxID {
				t.Fatalf("status scope: %+v", status)
			}
		}
	}
	if !found {
		t.Fatal("missing module status")
	}
	// Credential revocation also invalidates durable historical sessions after restart.
	if _, err := first.db.ExecContext(ctx, "UPDATE bridge_api_keys SET auth_version=auth_version+1 WHERE code=?", key); err != nil {
		t.Fatal(err)
	}
	if _, err := makeService(second).Ingest(ctx, event); !errors.Is(err, bridge.ErrAccountSession) {
		t.Fatalf("revoked history accepted: %v", err)
	}
}

func TestSentReceiptMySQLIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv(offlineOutboxIntegrationDSNEnv))
	if dsn == "" {
		t.Skip("disposable MySQL DSN required")
	}
	ctx := t.Context()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var db string
	if err := s.db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&db); err != nil || !strings.Contains(db, "test") {
		t.Fatal("requires a disposable test database")
	}
	if err := s.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	dev := fmt.Sprintf("ack_it_%d", time.Now().UnixNano())
	result, err := s.db.ExecContext(ctx, `INSERT INTO bridge_module_outbox(device,owner_wxid,wxid,text,status,attempt_count) VALUES (?, 'Owner','peer','test','leased',1)`, dev)
	if err != nil {
		t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.ExecContext(context.Background(), `DELETE FROM bridge_module_outbox WHERE id=? AND device=?`, id, dev)
	defer s.db.ExecContext(context.Background(), `DELETE FROM bridge_message_events WHERE device=?`, dev)
	ack := bridge.ModuleAckItem{ID: id, Status: "sent", ChatRecordID: 752025}
	req := bridge.ModuleAckRequest{Device: dev, WxID: "Owner", Items: []bridge.ModuleAckItem{ack}}
	first, err := s.ackCurrentReplyActions(ctx, req)
	if err != nil || len(first.Items) != 1 || len(first.Events) != 1 || first.Events[0].Sequence <= 0 || first.Events[0].ChatRecordID != ack.ChatRecordID {
		t.Fatalf("first commit: %+v %v", first, err)
	}
	again, err := s.ackCurrentReplyActions(ctx, req)
	if err != nil || len(again.Items) != 0 || len(again.Events) != 0 || again.Receipt == nil || *again.Receipt != first.Items[0] {
		t.Fatalf("second mutation: %+v %v", again, err)
	}
	got, found, err := s.FindSentReceipt(ctx, dev, "Owner", ack)
	if err != nil || !found || got != first.Items[0] {
		t.Fatalf("saved receipt: %+v %v %v", got, found, err)
	}
	for _, pair := range [][2]string{{dev, "owner"}, {strings.ToUpper(dev), "Owner"}} {
		if _, ok, err := s.FindSentReceipt(ctx, pair[0], pair[1], ack); err != nil || ok {
			t.Fatalf("cross-scope lookup: %v %v", ok, err)
		}
	}
	wrong := ack
	wrong.ChatRecordID++
	if _, ok, err := s.FindSentReceipt(ctx, dev, "Owner", wrong); err != nil || ok {
		t.Fatalf("wrong message: %v %v", ok, err)
	}
	// Simulate a pre-upgrade sent row whose historical insert was lost.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM bridge_message_events WHERE id=? AND device=?`, first.Events[0].Sequence, dev); err != nil {
		t.Fatal(err)
	}
	for _, replay := range []bridge.ModuleAckRequest{
		{Device: dev, WxID: "owner", Items: req.Items},
		{Device: dev, WxID: req.WxID, Items: []bridge.ModuleAckItem{wrong}},
	} {
		if got, err := s.ackCurrentReplyActions(ctx, replay); err != nil || len(got.Events) != 0 || got.Receipt != nil {
			t.Fatalf("invalid repair: %+v %v", got, err)
		}
	}
	repaired, err := s.ackCurrentReplyActions(ctx, req)
	if err != nil || len(repaired.Items) != 0 || len(repaired.Events) != 1 || repaired.Events[0].EventKey != first.Events[0].EventKey {
		t.Fatalf("repair: %+v %v", repaired, err)
	}
	if _, err := s.ackCurrentReplyActions(ctx, req); err != nil {
		t.Fatal(err)
	}
	live, err := s.ListLiveEventsAfter(ctx, first.Events[0].Sequence, dev, 10)
	if err != nil || len(live) != 1 || live[0].Sequence != repaired.Events[0].Sequence {
		t.Fatalf("SSE history: %+v %v", live, err)
	}
	// Normal chat views hide ACKs. A gateway recovering this device must see
	// the durable queue source, including when an owner filter is applied.
	filter := bridge.MessageFilter{Device: dev, OwnerWxID: req.WxID, Limit: 10}
	if messages, err := s.ListMessages(ctx, filter); err != nil || len(messages) != 0 {
		t.Fatalf("ACK exposed in chat view: %d %v", len(messages), err)
	}
	filter.IncludeQueueACK = true
	if messages, err := s.ListMessages(ctx, filter); err != nil || len(messages) != 1 || messages[0].SourceID != fmt.Sprintf("outbox:%d", id) {
		t.Fatalf("missing recovery ACK: %d %v", len(messages), err)
	}
	// History and live publication must both use first-observation provenance,
	// not a supplied wire generation or a later session's current generation.
	inbound := bridge.MessageEvent{Device: dev, ID: "17", OwnerWxID: req.WxID, From: "peer", To: req.WxID, Direction: "recv", Text: "fixture", MessageType: 1, CreateTime: time.Now().Unix(), AccountGeneration: 99, SourceProvenance: &bridge.RecoverySource{Epoch: 7}}
	stored, err := s.RecordInboundEvent(ctx, inbound)
	if err != nil || stored.AccountGeneration != 7 {
		t.Fatalf("generation projection: %d %v", stored.AccountGeneration, err)
	}
	filter.IncludeQueueACK = false
	if messages, err := s.ListMessages(ctx, filter); err != nil || len(messages) != 1 || messages[0].AccountGeneration != 7 {
		t.Fatalf("history generation: %d %v", len(messages), err)
	}
	// A mixed batch can both commit a new send and repair an older sent row.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM bridge_message_events WHERE id=? AND device=?`, repaired.Events[0].Sequence, dev); err != nil {
		t.Fatal(err)
	}
	other, err := s.db.ExecContext(ctx, `INSERT INTO bridge_module_outbox(device,owner_wxid,wxid,text,status,attempt_count) VALUES (?, 'Owner','peer','test','leased',1)`, dev)
	if err != nil {
		t.Fatal(err)
	}
	second, err := other.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.ExecContext(context.Background(), `DELETE FROM bridge_module_outbox WHERE id=? AND device=?`, second, dev)
	batch := req
	batch.Items = []bridge.ModuleAckItem{ack, {ID: second, Status: "sent", ChatRecordID: ack.ChatRecordID + 1}}
	mixed, err := s.ackCurrentReplyActions(ctx, batch)
	if err != nil || len(mixed.Items) != 1 || mixed.Items[0].ID != second || len(mixed.Events) != 2 || mixed.Receipt != nil {
		t.Fatalf("mixed repair: %+v %v", mixed, err)
	}
	if duplicate, err := s.ackCurrentReplyActions(ctx, batch); err != nil || len(duplicate.Items)+len(duplicate.Events) != 0 {
		t.Fatalf("duplicate batch: %+v %v", duplicate, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE bridge_module_outbox SET status='cancelled' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.FindSentReceipt(ctx, dev, "Owner", ack); err != nil || ok {
		t.Fatalf("cancelled receipt: %v %v", ok, err)
	}
}
