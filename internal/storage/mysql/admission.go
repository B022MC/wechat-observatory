package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"wechat-observatory/internal/bridge"
)

var _ bridge.AdmissionStore = (*Store)(nil)

// The policy, bounded candidate set, immutable approval audit, switch history
// and idempotency ledger form one per-device aggregate. A single document row
// prevents partial policy/revision updates and shares the account named lock.
var admissionMigrations = []string{
	`CREATE TABLE IF NOT EXISTS bridge_device_admission (
 device VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL PRIMARY KEY,
 state LONGTEXT NOT NULL,
 updated_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
}

func (s *Store) ensureAdmissionColumns(ctx context.Context) error {
	statements := []string{
		`ALTER TABLE bridge_module_account_current ADD COLUMN authority_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT ''`,
		`ALTER TABLE bridge_module_account_current ADD COLUMN approval_revision BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE bridge_module_account_history ADD COLUMN authority_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT ''`,
		`ALTER TABLE bridge_module_account_history ADD COLUMN approval_revision BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE bridge_message_events ADD COLUMN source_receipt VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL`,
		`ALTER TABLE bridge_message_events ADD COLUMN source_provenance LONGTEXT NULL`,
		`ALTER TABLE bridge_message_events ADD UNIQUE KEY uniq_bridge_source_receipt (source_receipt)`,
	}
	for _, statement := range statements {
		if _, err := s.executor(ctx).ExecContext(ctx, statement); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") && !strings.Contains(strings.ToLower(err.Error()), "duplicate key name") {
			return err
		}
	}
	return nil
}
func requireAccountLock(ctx context.Context, s *Store, device string) error {
	held, ok := ctx.Value(accountConnKey{}).(accountConnection)
	if !ok || held.store != s || held.device != device {
		return bridge.ErrAdmissionConflict
	}
	return nil
}

type admissionQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadAdmission(ctx context.Context, q admissionQuerier, device string, forUpdate bool) (bridge.AdmissionState, error) {
	p := bridge.AdmissionState{}
	var raw []byte
	query := `SELECT state FROM bridge_device_admission WHERE device=?`
	if forUpdate {
		query += " FOR UPDATE"
	}
	err := q.QueryRowContext(ctx, query, device).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		p.Init()
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, bridge.ErrAdmissionUnavailable
	}
	p.Init()
	return p, nil
}
func (s *Store) LoadAdmission(ctx context.Context, device string) (bridge.AdmissionState, error) {
	return loadAdmission(ctx, s.executor(ctx), device, false)
}
func saveAdmissionTx(ctx context.Context, tx *sql.Tx, device string, p bridge.AdmissionState) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO bridge_device_admission (device,state) VALUES (?,?) ON DUPLICATE KEY UPDATE state=VALUES(state)`, device, raw)
	return err
}
func (s *Store) SaveAdmission(ctx context.Context, device string, p bridge.AdmissionState, fence bool, bootstrap *bridge.AccountBinding) error {
	if err := requireAccountLock(ctx, s, device); err != nil {
		return err
	}
	tx, err := s.executor(ctx).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := loadAdmission(ctx, tx, device, true); err != nil {
		return err
	}
	if fence {
		if _, err := tx.ExecContext(ctx, `UPDATE bridge_module_account_current SET epoch=epoch+1 WHERE device=?`, device); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bridge_module_outbox SET status='cancelled', last_error='admission authority revoked or reset',lease_until=NULL WHERE device=? AND status IN ('pending','leased')`, device); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM bridge_device_session_lease WHERE device=?`, device); err != nil {
			return err
		}
	}
	if bootstrap != nil {
		// Bootstrap is not a general binding setter. Only annotate the exact existing
		// protected current session; it cannot insert or reactivate historical rows.
		b := *bootstrap
		current, found, err := scanAccountBinding(tx.QueryRowContext(ctx, "SELECT "+accountBindingColumns+" FROM bridge_module_account_current WHERE device=? FOR UPDATE", device))
		if err != nil {
			return err
		}
		old, err := loadAdmission(ctx, tx, device, false)
		if err != nil {
			return err
		}
		if !found || old.AuthorityID != "" || old.BootstrapUsed || current.AuthorityID != "" || !current.SameSession(b) || current.Epoch != b.Epoch || p.CheckBinding(b) != nil {
			return bridge.ErrAdmissionConflict
		}
		var eligible int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM bridge_module_installations i JOIN bridge_api_keys k ON k.credential_id=? AND k.auth_version=? AND k.enabled=1 AND k.device=i.device WHERE i.device=? AND i.instance_id=? AND BINARY i.owner_wxid=BINARY ? AND i.last_seen_at>=DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL 90 SECOND)`, b.CredentialID, b.AuthVersion, device, b.InstanceID, b.OwnerWxID).Scan(&eligible); err != nil {
			return err
		}
		if eligible != 1 {
			return bridge.ErrAdmissionConflict
		}
		for _, table := range []string{"bridge_module_account_current", "bridge_module_account_history"} {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET authority_id=?,approval_revision=? WHERE device=? AND session_id=?", b.AuthorityID, b.ApprovalRevision, device, b.SessionID); err != nil {
				return err
			}
		}
	}
	if err := saveAdmissionTx(ctx, tx, device, p); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) RecoverySource(ctx context.Context, device, receipt string) (bridge.RecoverySource, bool, error) {
	var raw []byte
	err := s.executor(ctx).QueryRowContext(ctx, `SELECT source_provenance FROM bridge_message_events WHERE device=? AND source_receipt=?`, device, receipt).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return bridge.RecoverySource{}, false, nil
	}
	if err != nil {
		return bridge.RecoverySource{}, false, err
	}
	var source bridge.RecoverySource
	if err := json.Unmarshal(raw, &source); err != nil {
		return source, false, bridge.ErrAdmissionUnavailable
	}
	return source, source.Device == device, nil
}

// validateBindingTx is deliberately inside the same transaction as owner/epoch
// and outbox mutation. Calling RegisterAccountBinding directly does not bypass it.
func (s *Store) validateBindingTx(ctx context.Context, tx *sql.Tx, b bridge.AccountBinding, apiKey string, previous bridge.AccountBinding, exists bool) (bridge.AdmissionState, error) {
	p, err := loadAdmission(ctx, tx, b.Device, true)
	if err != nil {
		return p, err
	}
	if err := p.CheckBinding(b); err != nil {
		return p, err
	}
	if b.SessionID == "" || b.InstanceID == "" || b.Generation <= 0 {
		return p, bridge.ErrApprovalIdentityRequired
	}
	var credential string
	var version int64
	err = tx.QueryRowContext(ctx, `SELECT credential_id,auth_version FROM bridge_api_keys WHERE code=? AND enabled=1 AND device=?`, apiKey, b.Device).Scan(&credential, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return p, bridge.ErrAccountSession
	}
	if err != nil {
		return p, err
	}
	if credential != b.CredentialID || version != b.AuthVersion {
		return p, bridge.ErrAccountSession
	}
	old, found, err := scanAccountBinding(tx.QueryRowContext(ctx, "SELECT "+accountBindingColumns+" FROM bridge_module_account_history WHERE device=? AND session_id=?", b.Device, b.SessionID))
	if err != nil {
		return p, err
	}
	if found && (!old.SameSession(b) || old.AuthorityID != b.AuthorityID || old.ApprovalRevision != b.ApprovalRevision) {
		return p, bridge.ErrAdmissionConflict
	}
	var max sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(generation) FROM bridge_module_account_history WHERE device=? AND instance_id=?`, b.Device, b.InstanceID).Scan(&max); err != nil {
		return p, err
	}
	if max.Valid && (b.Generation < max.Int64 || (b.Generation == max.Int64 && !found)) {
		return p, bridge.ErrAccountSession
	}
	if exists && previous.InstanceID != b.InstanceID {
		if b.ExpectedEpoch != previous.Epoch {
			return p, bridge.ErrAdmissionConflict
		}
		switch b.Takeover {
		case bridge.TakeoverForeground: // Approval was already checked above.
		case "admin":
			if !p.MatchSwitch(b, previous, time.Now()) {
				return p, bridge.ErrAdmissionConflict
			}
			if sw := p.Switches[p.LatestSwitch]; sw != nil && sw.Source != nil {
				var active int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM bridge_api_keys WHERE credential_id=? AND auth_version=? AND device=? AND enabled=1`, previous.CredentialID, previous.AuthVersion, previous.Device).Scan(&active); err != nil {
					return p, err
				}
				if active != 1 {
					return p, bridge.ErrSourceReceiptRejected
				}
			}
		case "stale":
			var lastSeen time.Time
			if err := tx.QueryRowContext(ctx, `SELECT last_seen_at FROM bridge_module_installations WHERE device=? AND instance_id=?`, b.Device, previous.InstanceID).Scan(&lastSeen); err != nil {
				return p, err
			}
			after := b.TakeoverAfter
			if after <= 0 {
				after = bridge.DefaultModuleTakeoverAfter
			}
			if time.Since(lastSeen) <= after {
				return p, bridge.ErrAdmissionConflict
			}
		default:
			return p, bridge.ErrAdmissionConflict
		}
	}
	return p, nil
}
func (s *Store) checkStoredLease(ctx context.Context, lease bridge.ModuleSessionLease) error {
	if err := requireAccountLock(ctx, s, lease.Device); err != nil {
		return err
	}
	b, found, err := s.CurrentAccountBinding(ctx, lease.Device)
	if err != nil {
		return err
	}
	p, err := s.LoadAdmission(ctx, lease.Device)
	if err != nil {
		return err
	}
	if err := p.CheckBinding(b); err != nil {
		return err
	}
	if !found || !b.SameSession(lease.Binding) || b.Epoch != lease.Binding.Epoch || b.OwnerWxID != lease.OwnerWxID {
		return bridge.ErrAccountSession
	}
	key, found, err := s.LookupAPIKeyByCredentialRef(ctx, b.CredentialID)
	if err != nil {
		return err
	}
	if !found || key.Disabled || key.AuthVersion != b.AuthVersion || key.Device != b.Device {
		return bridge.ErrAccountSession
	}
	return nil
}

// checkCurrentAdmission guards store entry points as well as the service. Every
// dependent write must hold the same named lock as revoke/reset/registration.
func (s *Store) checkCurrentAdmission(ctx context.Context, device, owner, key, session string, requireSession bool) error {
	if err := requireAccountLock(ctx, s, device); err != nil {
		return err
	}
	b, found, err := s.CurrentAccountBinding(ctx, device)
	if err != nil {
		return err
	}
	if !found {
		return bridge.ErrApprovalPending
	}
	p, err := s.LoadAdmission(ctx, device)
	if err != nil {
		return err
	}
	if err := p.CheckBinding(b); err != nil {
		return err
	}
	if owner != "" && owner != b.OwnerWxID || requireSession && owner == "" {
		return bridge.ErrAccountSession
	}
	if requireSession {
		if session == "" {
			return bridge.ErrApprovalIdentityRequired
		}
		if session != b.SessionID {
			return bridge.ErrAccountSession
		}
	}
	credential, found, err := s.LookupAPIKeyByCredentialRef(ctx, b.CredentialID)
	if err != nil {
		return err
	}
	if !found || credential.Disabled || credential.AuthVersion != b.AuthVersion || credential.Device != device || key != "" && credential.Code != key {
		return bridge.ErrAccountSession
	}
	return nil
}

// account_current.updated_at changes only with the binding (not heartbeats).
// It is the durable activation floor for buffered recovery command timestamps.
func (s *Store) AccountActivatedAt(ctx context.Context, device string) (time.Time, error) {
	var activated time.Time
	err := s.executor(ctx).QueryRowContext(ctx, `SELECT updated_at FROM bridge_module_account_current WHERE device=?`, device).Scan(&activated)
	return activated, err
}

func (s *Store) KnownAdmissionDevice(ctx context.Context, device string) (bool, error) {
	var known bool
	err := s.executor(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bridge_devices WHERE BINARY name=BINARY ?) OR EXISTS(SELECT 1 FROM bridge_api_keys WHERE BINARY device=BINARY ?)`, device, device).Scan(&known)
	return known, err
}
