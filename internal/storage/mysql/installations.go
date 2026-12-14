package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"wechat-observatory/internal/bridge"
)

const installationColumns = `i.id, i.device, i.instance_id, COALESCE(i.owner_wxid, ''), COALESCE(i.wechat_nickname, ''),
	COALESCE(i.device_model, ''), COALESCE(i.android_version, ''), COALESCE(i.wechat_version, ''), COALESCE(i.module_version, ''),
	i.last_state, i.last_seen_at, i.last_active_at, ac.device IS NOT NULL`

const installationFrom = ` FROM bridge_module_installations i
	LEFT JOIN bridge_module_account_current ac ON ac.device = i.device AND ac.instance_id = i.instance_id`

func scanInstallation(row rowScanner) (bridge.InstallationRecord, error) {
	var rec bridge.InstallationRecord
	var lastActive sql.NullTime
	err := row.Scan(&rec.ID, &rec.Device, &rec.InstanceID, &rec.OwnerWxID, &rec.WeChatNickname,
		&rec.Info.DeviceModel, &rec.Info.AndroidVersion, &rec.Info.WeChatVersion, &rec.Info.ModuleVersion,
		&rec.LastState, &rec.LastSeenAt, &lastActive, &rec.Current)
	if lastActive.Valid {
		rec.LastActiveAt = lastActive.Time
	}
	return rec, err
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// TouchInstallation records a registration heartbeat. Empty descriptive fields
// never erase what an earlier (newer) module reported.
func (s *Store) TouchInstallation(ctx context.Context, seen bridge.InstallationSeen) error {
	if seen.OnlyIfAbsent {
		_, err := s.executor(ctx).ExecContext(ctx, `INSERT IGNORE INTO bridge_module_installations
			(device, instance_id, owner_wxid, last_state, last_seen_at, last_active_at) VALUES (?,?,?,?,?,?)`,
			seen.Device, seen.InstanceID, nullableText(seen.OwnerWxID), seen.State, seen.Seen, seen.Seen)
		return err
	}
	var lastActive any
	if seen.State == bridge.InstallationStateActive {
		lastActive = seen.Seen
	}
	_, err := s.executor(ctx).ExecContext(ctx, `INSERT INTO bridge_module_installations
		(device, instance_id, owner_wxid, wechat_nickname, device_model, android_version, wechat_version, module_version,
		 last_state, last_seen_at, last_active_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
			owner_wxid = COALESCE(VALUES(owner_wxid), owner_wxid),
			wechat_nickname = COALESCE(VALUES(wechat_nickname), wechat_nickname),
			device_model = COALESCE(VALUES(device_model), device_model),
			android_version = COALESCE(VALUES(android_version), android_version),
			wechat_version = COALESCE(VALUES(wechat_version), wechat_version),
			module_version = COALESCE(VALUES(module_version), module_version),
			last_state = VALUES(last_state),
			last_seen_at = VALUES(last_seen_at),
			last_active_at = COALESCE(VALUES(last_active_at), last_active_at)`,
		seen.Device, seen.InstanceID, nullableText(seen.OwnerWxID), nullableText(seen.WeChatNickname),
		nullableText(seen.Info.DeviceModel), nullableText(seen.Info.AndroidVersion), nullableText(seen.Info.WeChatVersion),
		nullableText(seen.Info.ModuleVersion), seen.State, seen.Seen, lastActive)
	return err
}

func (s *Store) FindInstallation(ctx context.Context, device, instanceID string) (bridge.InstallationRecord, bool, error) {
	rec, err := scanInstallation(s.executor(ctx).QueryRowContext(ctx, "SELECT "+installationColumns+installationFrom+
		" WHERE i.device=? AND i.instance_id=?", device, instanceID))
	if errors.Is(err, sql.ErrNoRows) {
		return bridge.InstallationRecord{}, false, nil
	}
	return rec, err == nil, err
}

func (s *Store) InstallationByID(ctx context.Context, device string, id int64) (bridge.InstallationRecord, bool, error) {
	rec, err := scanInstallation(s.executor(ctx).QueryRowContext(ctx, "SELECT "+installationColumns+installationFrom+
		" WHERE i.device=? AND i.id=?", device, id))
	if errors.Is(err, sql.ErrNoRows) {
		return bridge.InstallationRecord{}, false, nil
	}
	return rec, err == nil, err
}

// ListInstallations returns phones seen since the cut-off plus every current one.
func (s *Store) ListInstallations(ctx context.Context, since time.Time) ([]bridge.InstallationRecord, error) {
	rows, err := s.executor(ctx).QueryContext(ctx, "SELECT "+installationColumns+installationFrom+
		" WHERE i.last_seen_at >= ? OR ac.device IS NOT NULL ORDER BY i.device, i.last_seen_at DESC", since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bridge.InstallationRecord{}
	for rows.Next() {
		rec, err := scanInstallation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Old installation-only requests lack a frozen identity/revision and are never
// authoritative after admission migration. These methods are legacy projections.
func (s *Store) CurrentSwitchRequest(ctx context.Context, device string) (bridge.AccountSwitchRequest, bool, error) {
	p, err := s.LoadAdmission(ctx, device)
	if err != nil {
		return bridge.AccountSwitchRequest{}, false, err
	}
	p.ExpireSwitches(time.Now())
	sw := p.Switches[p.LatestSwitch]
	if sw == nil || sw.Status != "requested" {
		return bridge.AccountSwitchRequest{}, false, nil
	}
	return bridge.AccountSwitchRequest{Device: device, InstanceID: sw.InstanceID, ExpiresAt: sw.ExpiresAt}, true, nil
}
func (s *Store) ListSwitchRequests(ctx context.Context) ([]bridge.AccountSwitchRequest, error) {
	rows, err := s.executor(ctx).QueryContext(ctx, `SELECT device,state FROM bridge_device_admission`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bridge.AccountSwitchRequest{}
	for rows.Next() {
		var device string
		var raw []byte
		if err := rows.Scan(&device, &raw); err != nil {
			return nil, err
		}
		var p bridge.AdmissionState
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, bridge.ErrAdmissionUnavailable
		}
		p.ExpireSwitches(time.Now())
		if sw := p.Switches[p.LatestSwitch]; sw != nil && sw.Status == "requested" {
			out = append(out, bridge.AccountSwitchRequest{Device: device, InstanceID: sw.InstanceID, ExpiresAt: sw.ExpiresAt})
		}
	}
	return out, rows.Err()
}
func (s *Store) SetSwitchRequest(context.Context, bridge.AccountSwitchRequest) error {
	return bridge.ErrAdmissionConflict
}
func (s *Store) ClearSwitchRequest(context.Context, string, string) error {
	return bridge.ErrAdmissionConflict
}
