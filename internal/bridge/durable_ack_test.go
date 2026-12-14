package bridge

import (
	"context"
	"errors"
	"testing"
	"time"
)

func leasedReceipt(t *testing.T, enabled bool) (*Service, ModuleAckRequest) {
	t.Helper()
	s := newTestService("")
	if enabled {
		s.cfg.DurableAckDevices = map[string]struct{}{"phone-a": {}}
	}
	b := s.accountCurrent["phone-a"]
	id, err := s.SendText(t.Context(), SendTextRequest{Device: b.Device, OwnerWxID: b.OwnerWxID,
		AccountGeneration: &b.Generation, WxIDs: []string{"peer"}, Text: "fixture reply"})
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.PollOutbox(t.Context(), ModulePollRequest{APIKey: testAPIKey, WxID: b.OwnerWxID, AccountSession: b.SessionID})
	if err != nil || len(items) != 1 || items[0].ID != id {
		t.Fatalf("lease: %+v, %v", items, err)
	}
	return s, ModuleAckRequest{APIKey: testAPIKey, Device: b.Device, WxID: b.OwnerWxID, AccountSession: b.SessionID,
		Items: []ModuleAckItem{{ID: id, Status: "sent", ChatRecordID: 792025}}}
}

func TestDurableAckLostResponse(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		s, req := leasedReceipt(t, enabled)
		before := len(s.Hub().Recent(0))
		first, err := s.AckOutbox(t.Context(), req)
		if err != nil || len(first) != 1 {
			t.Fatalf("first ACK: %+v, %v", first, err)
		}
		again, err := s.AckOutbox(t.Context(), req)
		if err != nil || (len(again) == 1) != enabled || (enabled && again[0] != first[0]) {
			t.Fatalf("enabled=%v replay: %+v, %v", enabled, again, err)
		}
		req.Items[0].ChatRecordID++
		if rows, err := s.AckOutbox(t.Context(), req); err != nil || len(rows) != 0 {
			t.Fatalf("conflicting receipt: %+v, %v", rows, err)
		}
		if n := len(s.Hub().Recent(0)) - before; n != 1 {
			t.Fatalf("published %d ACK events", n)
		}
	}
}

type disconnectBeforeStore struct {
	*MemoryOutbox
	disconnect context.CancelFunc
	deadline   time.Time
}

func (o *disconnectBeforeStore) AckReplyActions(ctx context.Context, req ModuleAckRequest) ([]ModuleOutboxItem, error) {
	o.disconnect()
	o.deadline, _ = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return o.MemoryOutbox.AckReplyActions(ctx, req)
}

func TestDurableAckDisconnectAfterValidation(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		s, req := leasedReceipt(t, enabled)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		store := &disconnectBeforeStore{MemoryOutbox: s.outbox.(*MemoryOutbox), disconnect: cancel}
		s.outbox = store
		req.Device = "client-supplied-other-phone"
		items, err := s.AckOutbox(ctx, req)
		if enabled {
			if err != nil || len(items) != 1 || store.deadline.IsZero() || time.Until(store.deadline) > 15*time.Second {
				t.Fatalf("ACK should finish once with a bounded deadline: %+v %v %v", items, err, store.deadline)
			}
		} else if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected cancellation handling outside rollout: %v", err)
		}
	}
}

func TestDurableAckFences(t *testing.T) {
	s, req := leasedReceipt(t, true)
	if _, err := s.AckOutbox(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*ModuleAckRequest){
		func(r *ModuleAckRequest) { r.AccountSession = "expired-session" },
		func(r *ModuleAckRequest) { r.APIKey = "bad-key" },
		func(r *ModuleAckRequest) { r.WxID = "another-owner" },
	} {
		invalid := req
		mutate(&invalid)
		if items, err := s.AckOutbox(t.Context(), invalid); err == nil || len(items) != 0 {
			t.Fatalf("accepted an unauthorized receipt: %+v %v", items, err)
		}
	}
	for _, ack := range []ModuleAckItem{
		{ID: req.Items[0].ID, Status: "sent"},
		{ID: req.Items[0].ID, Status: "failed", ChatRecordID: req.Items[0].ChatRecordID},
		{ID: req.Items[0].ID + 1, Status: "sent", ChatRecordID: req.Items[0].ChatRecordID},
	} {
		other := req
		other.Items = []ModuleAckItem{ack}
		if items, err := s.AckOutbox(t.Context(), other); err != nil || len(items) != 0 {
			t.Fatalf("accepted mismatched acknowledgement: %+v %v", items, err)
		}
	}
}
