package mysql

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"wechat-observatory/internal/bridge"
)

var _ bridge.AtomicAckOutbox = (*Store)(nil)

const acceptSentReceipt = `
	UPDATE bridge_module_outbox SET status = 'sent', updated_at = updated_at
	WHERE id = ? AND BINARY device = BINARY ? AND BINARY owner_wxid = BINARY ?
		AND status = 'ack_pending' AND chat_record_id <=> ? AND BINARY last_error <=> BINARY ?`

func (s *Store) ackCurrentReplyActions(ctx context.Context, req bridge.ModuleAckRequest) (bridge.AckCommit, error) {
	exec := s.executor(ctx)
	// Fence an already executed send before attempting the history transaction.
	// A rollback must never restore an expiring lease. ack_pending is neither
	// deliverable nor accepted; only the exact original ACK can finish it.
	for _, ack := range req.Items {
		if ack.Status == "sent" && ack.ID > 0 {
			if _, err := exec.ExecContext(ctx, ackOutboxItemStatement, "ack_pending", nullString(ack.Error),
				nullInt64(ack.ChatRecordID), ack.ID, req.Device, req.WxID); err != nil {
				return bridge.AckCommit{}, err
			}
		}
	}
	tx, err := exec.BeginTx(ctx, nil)
	if err != nil {
		return bridge.AckCommit{}, err
	}
	defer tx.Rollback()
	commit, err := commitAckEvents(ctx, tx, req)
	if err != nil {
		return bridge.AckCommit{}, err
	}
	if err := tx.Commit(); err != nil {
		return bridge.AckCommit{}, err
	}
	return commit, nil
}

func commitAckEvents(ctx context.Context, tx *sql.Tx, req bridge.ModuleAckRequest) (bridge.AckCommit, error) {
	var commit bridge.AckCommit
	var ids []int64
	for _, ack := range req.Items {
		if ack.ID <= 0 {
			continue
		}
		var result sql.Result
		var err error
		switch ack.Status {
		case "sent":
			result, err = tx.ExecContext(ctx, acceptSentReceipt, ack.ID, req.Device, req.WxID, nullInt64(ack.ChatRecordID), nullString(ack.Error))
		case "failed":
			result, err = tx.ExecContext(ctx, ackOutboxItemStatement, "failed", nullString(ack.Error), nullInt64(ack.ChatRecordID), ack.ID, req.Device, req.WxID)
		default:
			return commit, errors.New("invalid acknowledgement status")
		}
		if err != nil {
			return commit, err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return commit, err
		}
		if updated == 1 {
			ids = append(ids, ack.ID)
		}
	}
	items, err := listOutboxItemsForDevice(ctx, tx, ids, req.Device)
	if err != nil {
		return commit, err
	}
	if len(items) != len(ids) {
		return commit, errors.New("acknowledged queue row missing")
	}
	commit.Items = items
	// An exact retry may share a batch with a new transition. Only newly
	// transitioned rows belong in Items, but either can need a history write.
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		seen[id] = true
	}
	for _, ack := range req.Items {
		if seen[ack.ID] || ack.Status != "sent" {
			continue
		}
		item, found, err := findSentReceipt(ctx, tx, req.Device, req.WxID, ack)
		if err != nil {
			return commit, err
		}
		if !found {
			continue
		}
		seen[ack.ID] = true
		if len(req.Items) == 1 && len(req.IDs) == 0 {
			commit.Receipt = &item
		}
		// Before queue-scoped source IDs, successful ACKs used the native
		// number as source ID. Never duplicate an existing legacy event.
		event := item.AckEvent()
		legacy := event
		legacy.ID = strconv.FormatInt(item.ChatRecordID, 10)
		var exists bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bridge_message_events WHERE event_key IN (?, ?))`,
			event.EventKey, legacy.CanonicalEventKey()).Scan(&exists)
		if err != nil {
			return commit, err
		}
		if !exists {
			items = append(items, item)
		}
	}
	for _, item := range items {
		if item.Status != "sent" {
			continue
		}
		event, err := recordMessageEvent(ctx, tx, item.AckEvent())
		if err != nil {
			return commit, err
		}
		commit.Events = append(commit.Events, event)
	}
	return commit, nil
}
