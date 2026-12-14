package mysql

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"wechat-observatory/internal/bridge"
)

var _ bridge.AdmissionCredentialInventory = (*Store)(nil)
var _ bridge.AdmissionActivityReader = (*Store)(nil)

const admissionCredentialsStatement = `SELECT device,credential_id,auth_version,enabled FROM bridge_api_keys ORDER BY credential_id LIMIT ?`

// Metadata only: no Code, cfg snapshot, device/module projection or public Key DTO.
func (s *Store) ListAdmissionCredentials(ctx context.Context, limit int) ([]bridge.AdmissionCredentialMetadata, bool, error) {
	if limit <= 0 || limit > bridge.AdmissionCredentialLimit {
		limit = bridge.AdmissionCredentialLimit
	}
	rows, err := s.executor(ctx).QueryContext(ctx, admissionCredentialsStatement, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	result := make([]bridge.AdmissionCredentialMetadata, 0, limit)
	overflow := false
	for rows.Next() {
		var device, ref sql.NullString
		var version sql.NullInt64
		var enabled bool
		if err := rows.Scan(&device, &ref, &version, &enabled); err != nil {
			return nil, false, err
		}
		if len(result) == limit {
			overflow = true
			break
		}
		result = append(result, bridge.AdmissionCredentialMetadata{Device: device.String, CredentialRef: ref.String, AuthVersion: version.Int64, Enabled: enabled})
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return result, overflow, nil
}

// The existing runtime updated_at clock is refreshed only by successful current
// registration/poll/ACK. Pending/standby observations live in different tables.
// Repeat the exact current and credential join so another session or enabled Key
// cannot make this binding operational. Use the DB clock, as ModuleOnline does.
const admissionActivityStatement = `SELECT rt.updated_at,
 rt.updated_at >= DATE_SUB(CURRENT_TIMESTAMP(6), INTERVAL ? MICROSECOND)
 FROM bridge_module_runtime rt
 JOIN bridge_devices d ON d.name=rt.device AND BINARY d.wxid=BINARY rt.wxid
 JOIN bridge_api_keys k ON k.code=rt.api_key AND BINARY k.device=BINARY rt.device AND k.enabled=1
 JOIN bridge_module_account_current c ON BINARY c.device=BINARY rt.device
 WHERE BINARY c.device=BINARY ? AND BINARY c.session_id=BINARY ? AND c.epoch=?
 AND BINARY c.instance_id=BINARY ? AND BINARY c.owner_wxid=BINARY ?
 AND BINARY rt.wxid=BINARY c.owner_wxid
 AND k.credential_id=? AND k.auth_version=? AND c.credential_id=k.credential_id AND c.auth_version=k.auth_version`

func (s *Store) CurrentAdmissionActivity(ctx context.Context, b bridge.AccountBinding, offlineAfter time.Duration) (bridge.AdmissionRuntimeActivity, error) {
	var result bridge.AdmissionRuntimeActivity
	err := s.executor(ctx).QueryRowContext(ctx, admissionActivityStatement, leaseMicroseconds(offlineAfter), b.Device, b.SessionID, b.Epoch, b.InstanceID, b.OwnerWxID, b.CredentialID, b.AuthVersion).Scan(&result.LastActivityAt, &result.Online)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if offlineAfter <= 0 {
		result.Online = false
	}
	result.LastActivityAt = result.LastActivityAt.UTC()
	return result, err
}
