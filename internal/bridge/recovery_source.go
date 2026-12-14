package bridge

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// RecoverySource is server-owned immutable evidence of the FIRST observation.
// It is stored beside the message, never serialized into public events. Neither
// the raw session nor credential is needed by a recovery client.
type RecoverySource struct {
	Device           string
	InstanceID       string
	OwnerWxID        string
	AuthorityID      string
	Epoch            int64
	ApprovalRevision int64
	CapturedAt       time.Time
	Eligible         bool
	Kind             string
}

var recoverySwitchCommand = regexp.MustCompile(`^(切换微信([/／ ]*[1-9][0-9]*)?|[1-9][0-9]*)$`)

type accountActivationReader interface {
	AccountActivatedAt(context.Context, string) (time.Time, error)
}

func (s *Service) captureRecoverySource(ctx context.Context, event *MessageEvent) error {
	auth, err := s.authorizeModuleAPIKey(ctx, event.APIKey)
	if err != nil {
		return err
	}
	b, _, err := s.currentBinding(ctx, auth.Device)
	if err != nil {
		return err
	}
	p, err := s.admission(ctx, auth.Device)
	if err != nil {
		return err
	}
	observed, found, err := s.findBinding(ctx, auth.Device, event.AccountSession)
	if err != nil {
		return err
	}
	if !found {
		return ErrAccountSession
	}
	if observed.SameSession(b) {
		observed.Epoch = b.Epoch
	}
	source := &RecoverySource{Device: auth.Device, InstanceID: observed.InstanceID, OwnerWxID: event.OwnerWxID, AuthorityID: observed.AuthorityID, Epoch: observed.Epoch, ApprovalRevision: observed.ApprovalRevision, CapturedAt: s.now().UTC()}
	source.Eligible = event.AccountSession == b.SessionID && p.CheckBinding(b) == nil && event.Direction == DirectionSent && event.From == b.OwnerWxID && event.To == "filehelper" && event.ChatID() == "filehelper" && event.RoomID == "" && event.Kind() == ChatKindDirect && (event.MessageType == 0 || event.MessageType == 1) && event.RawProvider != RawProviderModuleAck
	text := strings.TrimSpace(event.Text)
	if recoverySwitchCommand.MatchString(text) {
		source.Kind = "switch"
	} else if text == "微信设备" {
		source.Kind = "list"
	}
	source.Eligible = source.Eligible && source.Kind != ""
	// Buffered commands predating this activation cannot become online recovery
	// instructions merely because an old installation session is current again.
	if source.Eligible {
		activated := b.ActivatedAt
		if reader, ok := s.persistence.(accountActivationReader); ok {
			var err error
			activated, err = reader.AccountActivatedAt(ctx, auth.Device)
			if err != nil {
				return ErrAdmissionUnavailable
			}
		}
		source.Eligible = event.CreateTime > 0 && event.CreateTime >= activated.Unix() && event.CreateTime <= s.now().Unix()+5 && s.now().Unix()-event.CreateTime <= int64(standbyFreshness/time.Second)
	}
	event.SourceProvenance = source
	if source.Eligible {
		event.SourceReceipt = "src_" + generateSessionToken()
	}
	return nil
}
func (s *Service) recoverySource(ctx context.Context, device, receipt string) (RecoverySource, bool, error) {
	if store, ok := s.persistence.(AdmissionStore); ok {
		return store.RecoverySource(ctx, device, receipt)
	}
	if s.persistence != nil {
		return RecoverySource{}, false, ErrAdmissionUnavailable
	}
	for _, event := range s.recoveryEvents {
		if event.Device == device && event.SourceReceipt == receipt && event.SourceProvenance != nil {
			return *event.SourceProvenance, true, nil
		}
	}
	return RecoverySource{}, false, nil
}
