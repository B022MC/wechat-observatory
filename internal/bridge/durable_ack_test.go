package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func leasedReceipt(t *testing.T, enabled bool, opts ...Option) (*Service, ModuleAckRequest) {
	t.Helper()
	s := newTestService("", opts...)
	if enabled {
		s.cfg.DurableAckDevices = map[string]struct{}{"phone-a": {}}
	}
	b, found, err := s.currentBinding(t.Context(), "phone-a")
	if err != nil || !found {
		t.Fatalf("fixture binding: %v", err)
	}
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

type interruptedAckWriter struct {
	*fakePersistence
	attempts []MessageEvent
}

func (w *interruptedAckWriter) RecordOutboundEvent(ctx context.Context, e MessageEvent) (MessageEvent, error) {
	w.attempts = append(w.attempts, e)
	if len(w.attempts) == 1 {
		return MessageEvent{}, errors.New("simulated storage outage")
	}
	if err := ctx.Err(); err != nil {
		return MessageEvent{}, err
	}
	e.Sequence = 41
	return w.fakePersistence.RecordOutboundEvent(ctx, e)
}

func TestDurableAckRepairsHistoryOnce(t *testing.T) {
	p := &interruptedAckWriter{fakePersistence: &fakePersistence{deviceWxID: "wxid_self"}}
	s, req := leasedReceipt(t, true, WithPersistence(p))
	server := NewHTTPServer(s, "admin").Handler()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/module/outbox/ack", bytes.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "simulated") || len(s.Hub().Recent(0)) != 0 || len(p.outboundEvents) != 0 {
		t.Fatalf("unpersisted ACK: status=%d published=%d stored=%d", rec.Code, len(s.Hub().Recent(0)), len(p.outboundEvents))
	}
	ctx := t.Context()
	wrong := req
	wrong.Items = []ModuleAckItem{req.Items[0]}
	wrong.Items[0].ChatRecordID++
	if items, err := s.AckOutbox(ctx, wrong); err != nil || len(items) != 0 {
		t.Fatalf("different native id repaired the receipt: %+v %v", items, err)
	}
	other, _, _ := s.currentBinding(ctx, "phone-b")
	foreign := req
	foreign.APIKey, foreign.WxID, foreign.AccountSession = "wechat-phone-b-key", other.OwnerWxID, other.SessionID
	if items, err := s.AckOutbox(ctx, foreign); err != nil || len(items) != 0 || len(p.attempts) != 1 {
		t.Fatalf("foreign receipt: %+v %v", items, err)
	}
	// A dropped connection cannot interrupt the authenticated, bounded repair.
	disconnected, cancel := context.WithCancel(ctx)
	defer cancel()
	outbox := s.outbox.(*MemoryOutbox)
	s.outbox = &disconnectBeforeStore{MemoryOutbox: outbox, disconnect: cancel}
	for _, c := range []context.Context{disconnected, ctx} {
		items, err := s.AckOutbox(c, req)
		if err != nil || len(items) != 1 || items[0].ID != req.Items[0].ID || items[0].AttemptCount != 1 {
			t.Fatalf("repair/replay: %+v %v", items, err)
		}
	}
	if len(p.attempts) != 2 || len(p.outboundEvents) != 1 || p.attempts[0].EventKey == "" || p.attempts[0].EventKey != p.attempts[1].EventKey {
		t.Fatalf("ACK attempts=%d history=%d", len(p.attempts), len(p.outboundEvents))
	}
	if events := s.Hub().Recent(0); len(events) != 1 || events[0] != p.outboundEvents[0] {
		t.Fatalf("not exactly one stored event published: %+v", events)
	}
	outbox.now = func() time.Time { return time.Now().Add(2 * defaultOutboxLease) }
	if items, err := s.PollOutbox(ctx, ModulePollRequest{APIKey: req.APIKey, WxID: req.WxID, AccountSession: req.AccountSession}); err != nil || len(items) > 0 {
		t.Fatalf("sent item leased again: %+v %v", items, err)
	}
	// Reconnect on another replica: replay the database sequence, not the local hub.
	tailer := &fakeEventTailReader{fakeAdminReader: &fakeAdminReader{}, events: p.outboundEvents}
	replica := NewHTTPServer(newTestService("", WithAdminReader(tailer)), "admin").Handler()
	streamCtx, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	live := httptest.NewRequestWithContext(streamCtx, http.MethodGet, "/api/live/events?device=phone-a&cursor=40", nil)
	live.Header.Set("X-Bridge-Password", "admin")
	rec = httptest.NewRecorder()
	replica.ServeHTTP(&ackReplayRecorder{rec, stop}, live)
	stream := rec.Body.String()
	if strings.Count(stream, "event: message\nid: 41\n") != 1 || !strings.Contains(stream, `"raw_provider":"module_ack"`) || strings.Contains(stream, "account_session") || strings.Contains(stream, "api_key") {
		t.Fatal("durable SSE did not return exactly one sanitized ACK")
	}
}

type ackReplayRecorder struct {
	*httptest.ResponseRecorder
	stop context.CancelFunc
}

func (r *ackReplayRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if strings.Contains(r.Body.String(), "event: message") {
		r.stop()
	}
}

func TestDurableAckOwnerRoundTrip(t *testing.T) {
	p := &interruptedAckWriter{fakePersistence: &fakePersistence{deviceWxID: "wxid_self"}}
	s, req := leasedReceipt(t, true, WithPersistence(p))
	ctx := t.Context()
	if _, err := s.AckOutbox(ctx, req); err == nil {
		t.Fatal("expected interrupted history write")
	}
	b, a := accountRegistration("wxid_wechat_b", 2), accountRegistration(req.WxID, 3)
	b.InstanceID, a.InstanceID = fixtureInstance, fixtureInstance
	if _, err := s.RegisterModule(ctx, b); err != nil {
		t.Fatal(err)
	}
	foreign := req
	foreign.WxID, foreign.AccountSession = b.WxID, b.AccountSession
	if items, err := s.AckOutbox(ctx, foreign); err != nil || len(items) != 0 {
		t.Fatalf("B claimed A's receipt: %+v %v", items, err)
	}
	if _, err := s.RegisterModule(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AckOutbox(ctx, req); !errors.Is(err, ErrAccountSession) || len(p.attempts) != 1 || len(s.Hub().Recent(0)) != 0 {
		t.Fatalf("stale session after A-B-A: %v", err)
	}
}

func TestAckEventUsesQueueIdentity(t *testing.T) {
	item := ModuleOutboxItem{ID: 7, Device: "device", OwnerWxID: "owner", WxID: "peer", Text: "same", ChatRecordID: 21}
	first := item.AckEvent()
	item.ID++
	second := item.AckEvent()
	if first.EventKey == second.EventKey || first.ID == second.ID || first.ChatRecordID != second.ChatRecordID {
		t.Fatal("different queues collapsed on reused native id and text")
	}
	item.ChatRecordID = 0
	if event := item.AckEvent(); event.ChatRecordID != 0 || event.EventKey != item.AckEvent().EventKey {
		t.Fatal("missing phone id must not acquire a synthetic or unstable identity")
	}
}
