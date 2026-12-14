package bridge

import (
	"context"
	"strconv"
	"time"
)

// AckCommit distinguishes transitions from a previously committed receipt.
// Events contains only newly persisted rows, safe to publish after commit.
type AckCommit struct {
	Items   []ModuleOutboxItem
	Receipt *ModuleOutboxItem
	Events  []MessageEvent
}

type AtomicAckOutbox interface {
	AckReplyActionsWithEvents(context.Context, ModuleAckRequest) (AckCommit, error)
}

// Do not expose database errors or message content to HTTP/WS clients.
type AckPersistenceError struct{ Err error }

func (e *AckPersistenceError) Error() string {
	return "receipt storage unavailable; retry original ACK"
}
func (e *AckPersistenceError) Unwrap() error { return e.Err }

// AckEvent uses the queue row as its source, not the phone-local message
// number (which can be missing or reused). Never synthesize a native id.
func (item ModuleOutboxItem) AckEvent() MessageEvent {
	when, err := time.Parse(time.RFC3339, item.UpdatedAt)
	if err != nil {
		when = time.Now()
	}
	event := MessageEvent{
		ID:           "outbox:" + strconv.FormatInt(item.ID, 10),
		EventID:      item.ChatRecordID,
		ChatRecordID: item.ChatRecordID,
		Device:       item.Device,
		OwnerWxID:    item.OwnerWxID,
		From:         item.OwnerWxID,
		To:           item.WxID,
		Text:         item.Text,
		MessageType:  1,
		Direction:    DirectionSent,
		CreateTime:   when.Unix(),
		RawProvider:  RawProviderModuleAck,
	}.Normalize()
	event.EventKey = event.CanonicalEventKey()
	return event
}

type ackRow struct {
	device, owner string
	id            int64
}

// Non-transactional adapters cannot undo a phone send. Keep only failed
// writes for repair under the same authenticated account lock. The MySQL
// implementation never depends on this process-local fallback.
func (s *Service) ackWithSeparateHistory(ctx context.Context, req ModuleAckRequest) (AckCommit, error) {
	items, err := s.outbox.AckReplyActions(ctx, req)
	if err != nil {
		return AckCommit{}, err
	}
	commit := AckCommit{Items: items}
	if len(items) == 0 && req.hasNativeSentReceipt() {
		if reader, ok := s.outbox.(SentReceiptReader); ok {
			item, found, err := reader.FindSentReceipt(ctx, req.Device, req.WxID, req.Items[0])
			if err != nil {
				return AckCommit{}, &AckPersistenceError{Err: err}
			}
			if !found || item.Status != "sent" || item.LastError != "" || item.Device != req.Device ||
				item.OwnerWxID != req.WxID || item.ID != req.Items[0].ID || item.ChatRecordID != req.Items[0].ChatRecordID {
				return commit, nil
			}
			commit.Receipt = &item
		}
	}
	for _, item := range items {
		if item.Status == "sent" && item.Device == req.Device && item.OwnerWxID == req.WxID {
			s.pendingAckEvents.Store(ackRow{item.Device, item.OwnerWxID, item.ID}, item)
		}
	}
	for _, ack := range req.Items {
		key := ackRow{req.Device, req.WxID, ack.ID}
		pending, ok := s.pendingAckEvents.Load(key)
		if !ok || ack.Status != "sent" {
			continue
		}
		item := pending.(ModuleOutboxItem)
		if item.ChatRecordID != ack.ChatRecordID || item.LastError != ack.Error {
			continue
		}
		if len(items) == 0 && req.hasNativeSentReceipt() {
			commit.Receipt = &item
		}
		event := item.AckEvent()
		if s.persistence != nil {
			event, err = s.persistence.RecordOutboundEvent(ctx, event)
			if err != nil {
				return AckCommit{}, &AckPersistenceError{Err: err}
			}
		}
		s.pendingAckEvents.Delete(key)
		commit.Events = append(commit.Events, event)
	}
	return commit, nil
}
