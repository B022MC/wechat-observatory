package mysql

import (
	"context"
	"wechat-observatory/internal/bridge"
)

func (s *Store) RecordModuleContacts(ctx context.Context, req bridge.ModuleContactSnapshotRequest) error {
	return s.WithDeviceAccountLock(ctx, req.Device, func(ctx context.Context) error {
		if err := s.checkCurrentAdmission(ctx, req.Device, req.WxID, req.APIKey, req.AccountSession, true); err != nil {
			return err
		}
		return s.recordCurrentModuleContacts(ctx, req)
	})
}
func (s *Store) EnqueueReply(ctx context.Context, action bridge.ReplyAction) (item bridge.ModuleOutboxItem, err error) {
	err = s.WithDeviceAccountLock(ctx, action.Device, func(ctx context.Context) error {
		if err := s.checkCurrentAdmission(ctx, action.Device, action.OwnerWxID, "", "", false); err != nil {
			return err
		}
		var e error
		item, e = s.enqueueCurrentReply(ctx, action)
		return e
	})
	return
}
func (s *Store) PollReplyActions(ctx context.Context, req bridge.ModulePollRequest) (items []bridge.ModuleOutboxItem, err error) {
	err = s.WithDeviceAccountLock(ctx, req.Device, func(ctx context.Context) error {
		if err := s.checkCurrentAdmission(ctx, req.Device, req.WxID, req.APIKey, req.AccountSession, true); err != nil {
			return err
		}
		var e error
		items, e = s.pollCurrentReplyActions(ctx, req)
		return e
	})
	return
}

func (s *Store) AckReplyActions(ctx context.Context, req bridge.ModuleAckRequest) ([]bridge.ModuleOutboxItem, error) {
	commit, err := s.AckReplyActionsWithEvents(ctx, req)
	return commit.Items, err
}

func (s *Store) AckReplyActionsWithEvents(ctx context.Context, req bridge.ModuleAckRequest) (commit bridge.AckCommit, err error) {
	err = s.WithDeviceAccountLock(ctx, req.Device, func(ctx context.Context) error {
		if err := s.checkCurrentAdmission(ctx, req.Device, req.WxID, req.APIKey, req.AccountSession, true); err != nil {
			return err
		}
		var e error
		commit, e = s.ackCurrentReplyActions(ctx, req)
		if e != nil {
			return &bridge.AckPersistenceError{Err: e}
		}
		return nil
	})
	return
}
