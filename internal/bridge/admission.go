package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

var (
	ErrApprovalPending          = errors.New("identity awaits trusted approval")
	ErrApprovalRevoked          = errors.New("identity approval was revoked")
	ErrApprovalIdentityRequired = errors.New("installation and account session identity required; upgrade the module")
	ErrAdmissionConflict        = errors.New("admission authority, revision, epoch or request conflicts")
	ErrAdmissionNotFound        = errors.New("device or observed identity not found")
	ErrAdmissionUnavailable     = errors.New("admission authority unavailable")
	ErrSourceReceiptRejected    = errors.New("recovery command source receipt rejected")
	ErrTargetNotRegistered      = errors.New("目标手机尚未在当前连接策略下登记或已离线超过90秒；请先在备用手机打开微信并等待模块连接，再点切换")
)

const maxPendingIdentities = 50

// AdmissionStore implementations must use the same device lock as account binding.
// SaveAdmission atomically persists the policy/audit and fences delivery when asked.
// Bootstrap is only used by the explicit, one-time protected-current migration.
type AdmissionStore interface {
	LoadAdmission(context.Context, string) (AdmissionState, error)
	SaveAdmission(context.Context, string, AdmissionState, bool, *AccountBinding) error
	RecoverySource(context.Context, string, string) (RecoverySource, bool, error)
}

type AdmissionPolicyRequest struct {
	AuthorityID         string `json:"authority_id"`
	ExpectedAuthorityID string `json:"expected_authority_id"`
	BootstrapCurrent    bool   `json:"bootstrap_current"`
	ActorRef            string `json:"actor_ref"`
	RequestKey          string `json:"request_key"`
}
type AdmissionApprovalRequest struct {
	AuthorityID      string `json:"authority_id"`
	InstanceID       string `json:"instance_id"`
	OwnerWxID        string `json:"owner_wxid"`
	ExpectedRevision int64  `json:"expected_revision"`
	Status           string `json:"status"`
	ActorRef         string `json:"actor_ref"`
	RequestKey       string `json:"request_key"`
}
type AdmissionSwitchRequest struct {
	AuthorityID      string `json:"authority_id"`
	InstanceID       string `json:"instance_id"`
	OwnerWxID        string `json:"owner_wxid"`
	ApprovalRevision int64  `json:"approval_revision"`
	ExpectedEpoch    int64  `json:"expected_epoch"`
	RequestKey       string `json:"request_key"`
	ActorRef         string `json:"actor_ref"`
	SourceReceipt    string `json:"source_receipt,omitempty"`
}
type AdmissionSwitchResult struct {
	Status        string    `json:"status"`
	RequestKey    string    `json:"request_key"`
	ExpectedEpoch int64     `json:"expected_epoch"`
	ExpiresAt     time.Time `json:"expires_at"`
}
type AdmissionSwitch struct {
	AdmissionSwitchRequest
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
	Source    *RecoverySource
}
type AdmissionIdentity struct {
	InstanceID       string    `json:"instance_id"`
	OwnerWxID        string    `json:"owner_wxid"`
	ApprovalState    string    `json:"approval_state"`
	ApprovalRevision int64     `json:"approval_revision"`
	WeChatNickname   string    `json:"wechat_nickname"`
	DeviceModel      string    `json:"device_model"`
	LastSeenAt       time.Time `json:"last_seen_at"`
}
type AdmissionIdentityView struct {
	AdmissionIdentity
	RuntimeState string `json:"runtime_state"`
	Current      bool   `json:"current"`
	CanSwitch    bool   `json:"can_switch"`
}
type AdmissionDeviceView struct {
	Device            string                  `json:"device"`
	AuthorityID       string                  `json:"authority_id"`
	Enforced          bool                    `json:"enforced"`
	Epoch             int64                   `json:"epoch"`
	CurrentInstanceID string                  `json:"current_instance_id"`
	CurrentOwnerWxID  string                  `json:"current_owner_wxid"`
	Identities        []AdmissionIdentityView `json:"identities"`
	SwitchRequest     *AdmissionSwitchView    `json:"switch_request,omitempty"`
}
type AdmissionSwitchView struct {
	RequestKey       string    `json:"request_key"`
	Status           string    `json:"status"`
	InstanceID       string    `json:"instance_id"`
	OwnerWxID        string    `json:"owner_wxid"`
	ApprovalRevision int64     `json:"approval_revision"`
	ExpectedEpoch    int64     `json:"expected_epoch"`
	ExpiresAt        time.Time `json:"expires_at"`
}
type AdmissionAudit struct {
	Kind        string
	ActorRef    string
	RequestKey  string
	AuthorityID string
	InstanceID  string
	OwnerWxID   string
	Revision    int64
	Status      string
	At          time.Time
}
type AdmissionOperation struct{ Kind, Digest string }

type AdmissionArchive struct {
	AuthorityID string
	Identities  []AdmissionIdentity
}

// This document is stored separately from installations/runtime. Pending observations
// cannot change the serving owner, heartbeat, epoch or outbox. Revisions, used
// authorities, idempotency records and audit are durable, never retention-pruned.
type AdmissionState struct {
	AuthorityID       string
	BootstrapUsed     bool
	UsedAuthorities   []string
	Identities        []AdmissionIdentity
	Observed          map[string]AdmissionIdentity
	PendingRejections map[string]admissionPendingRejection `json:"pending_rejections,omitempty"`
	Operations        map[string]AdmissionOperation
	Switches          map[string]*AdmissionSwitch
	LatestSwitch      string
	UsedReceipts      map[string]string
	Audit             []AdmissionAudit
	Archived          []AdmissionArchive
}

func (p *AdmissionState) Init() {
	if p.Observed == nil {
		p.Observed = map[string]AdmissionIdentity{}
	}
	if p.Operations == nil {
		p.Operations = map[string]AdmissionOperation{}
	}
	if p.Switches == nil {
		p.Switches = map[string]*AdmissionSwitch{}
	}
	if p.UsedReceipts == nil {
		p.UsedReceipts = map[string]string{}
	}
}
func (p *AdmissionState) Identity(instance, owner string) *AdmissionIdentity {
	for i := range p.Identities {
		a := &p.Identities[i]
		if a.InstanceID == instance && a.OwnerWxID == owner {
			return a
		}
	}
	return nil
}
func (p *AdmissionState) CheckIdentity(instance, owner string) (*AdmissionIdentity, error) {
	a := p.Identity(instance, owner)
	if a == nil {
		return nil, ErrApprovalPending
	}
	if a.ApprovalState == "revoked" {
		return a, ErrApprovalRevoked
	}
	if p.AuthorityID == "" || a.ApprovalState != "approved" {
		return a, ErrApprovalPending
	}
	return a, nil
}
func (p *AdmissionState) CheckBinding(b AccountBinding) error {
	a, err := p.CheckIdentity(b.InstanceID, b.OwnerWxID)
	if err != nil {
		return err
	}
	if b.AuthorityID != p.AuthorityID || b.ApprovalRevision != a.ApprovalRevision {
		return ErrAdmissionConflict
	}
	return nil
}
func (p *AdmissionState) Observe(req ModuleRegistrationRequest, now time.Time) {
	p.Init()
	p.ExpireSwitches(now)
	a := p.Identity(req.InstanceID, req.WxID)
	if a == nil {
		// Evict only unapproved observations. Approved/revoked decisions are permanent.
		pending, oldest := 0, -1
		for i := range p.Identities {
			if p.Identities[i].ApprovalState == "pending" {
				pending++
				if oldest < 0 || p.Identities[i].LastSeenAt.Before(p.Identities[oldest].LastSeenAt) {
					oldest = i
				}
			}
		}
		if pending >= maxPendingIdentities {
			delete(p.PendingRejections, pendingIdentityKey(p.Identities[oldest].InstanceID, p.Identities[oldest].OwnerWxID))
			p.Identities = append(p.Identities[:oldest], p.Identities[oldest+1:]...)
		}
		p.Identities = append(p.Identities, AdmissionIdentity{InstanceID: req.InstanceID, OwnerWxID: req.WxID, ApprovalState: "pending", ApprovalRevision: 1})
		a = &p.Identities[len(p.Identities)-1]
	}
	a.LastSeenAt = now
	a.WeChatNickname = req.Nickname
	a.DeviceModel = req.DeviceModel
	p.Observed[req.InstanceID] = *a
	// Bound the separate observations too; never remove an approval decision.
	if len(p.Observed) > maxPendingIdentities {
		oldest := ""
		for k, v := range p.Observed {
			if k != req.InstanceID && (oldest == "" || v.LastSeenAt.Before(p.Observed[oldest].LastSeenAt)) {
				oldest = k
			}
		}
		delete(p.Observed, oldest)
	}
	for _, sw := range p.Switches {
		if sw.Status == "requested" && sw.InstanceID == req.InstanceID && sw.OwnerWxID != req.WxID {
			sw.Status = "cancelled"
		}
	}
	p.prunePendingRejections()
}

// TrustObservedKey approves the exact installation+WeChat identity that just
// proved possession of an enabled, correctly bound device Key. This is the
// product's global trust policy, not a bootstrap: it never fabricates an
// identity that has not registered, and an explicit revocation stays terminal.
func (p *AdmissionState) TrustObservedKey(req ModuleRegistrationRequest, now time.Time) {
	p.Init()
	a := p.Identity(req.InstanceID, req.WxID)
	if a == nil || a.ApprovalState == "revoked" || a.ApprovalState == "approved" {
		return
	}
	a.ApprovalState = "approved"
	if a.ApprovalRevision < 1 {
		a.ApprovalRevision = 1
	}
	a.ApprovalRevision++
	delete(p.PendingRejections, pendingIdentityKey(a.InstanceID, a.OwnerWxID))
	p.prunePendingRejections()
	p.Audit = append(p.Audit, AdmissionAudit{Kind: "key_trust", ActorRef: "enabled_device_key", InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, AuthorityID: p.AuthorityID, Revision: a.ApprovalRevision, Status: "approved", At: now})
}
func admissionDigest(kind string, req any) string {
	b, _ := json.Marshal(req)
	d := sha256.Sum256(append([]byte(kind+"\x00"), b...))
	return hex.EncodeToString(d[:])
}
func (p *AdmissionState) replay(kind, key string, req any) (bool, error) {
	p.Init()
	if key == "" || len(key) > 128 {
		return false, ErrAdmissionConflict
	}
	op, ok := p.Operations[key]
	if !ok {
		return false, nil
	}
	if op.Kind != kind || op.Digest != admissionDigest(kind, req) {
		return false, ErrAdmissionConflict
	}
	return true, nil
}
func (p *AdmissionState) operation(kind, key, actor string, req any, now time.Time) {
	p.Operations[key] = AdmissionOperation{kind, admissionDigest(kind, req)}
	p.Audit = append(p.Audit, AdmissionAudit{Kind: kind, RequestKey: key, ActorRef: actor, AuthorityID: p.AuthorityID, At: now})
}
func (p *AdmissionState) ExpireSwitches(now time.Time) {
	for _, sw := range p.Switches {
		if sw.Status == "requested" && !now.Before(sw.ExpiresAt) {
			sw.Status = "expired"
		}
	}
}
func (p *AdmissionState) CancelSwitches() {
	for _, sw := range p.Switches {
		if sw.Status == "requested" {
			sw.Status = "cancelled"
		}
	}
}

// MatchSwitch is called again inside the binding transaction, not just at HTTP admission.
func (p *AdmissionState) MatchSwitch(b AccountBinding, current AccountBinding, now time.Time) bool {
	p.ExpireSwitches(now)
	sw := p.Switches[p.LatestSwitch]
	if sw == nil || sw.Status != "requested" {
		return false
	}
	observed, found := p.Observed[sw.InstanceID]
	a, err := p.CheckIdentity(sw.InstanceID, sw.OwnerWxID)
	valid := err == nil && sw.AuthorityID == p.AuthorityID && sw.ApprovalRevision == a.ApprovalRevision && sw.ExpectedEpoch == current.Epoch && found && observed.OwnerWxID == sw.OwnerWxID && now.Sub(observed.LastSeenAt) <= standbyFreshness
	if source := sw.Source; source != nil {
		valid = valid && p.CheckBinding(current) == nil && source.AuthorityID == p.AuthorityID && source.Epoch == current.Epoch && source.ApprovalRevision == current.ApprovalRevision && source.InstanceID == current.InstanceID && source.OwnerWxID == current.OwnerWxID && now.Sub(source.CapturedAt) <= standbyFreshness
	}
	if !valid {
		sw.Status = "cancelled"
		return false
	}
	return sw.InstanceID == b.InstanceID && sw.OwnerWxID == b.OwnerWxID && sw.ApprovalRevision == b.ApprovalRevision && sw.AuthorityID == b.AuthorityID
}
func (p *AdmissionState) CompleteBinding(b AccountBinding, previous AccountBinding, now time.Time) {
	matched := p.MatchSwitch(b, previous, now)
	for _, sw := range p.Switches {
		if sw.Status == "requested" {
			if matched && sw.RequestKey == p.LatestSwitch {
				sw.Status = "completed"
			} else if b.Epoch != previous.Epoch {
				sw.Status = "cancelled"
			}
		}
	}
}

func (s *Service) admission(ctx context.Context, device string) (AdmissionState, error) {
	if store, ok := s.persistence.(AdmissionStore); ok {
		p, err := store.LoadAdmission(ctx, device)
		p.Init()
		if err != nil {
			return p, ErrAdmissionUnavailable
		}
		return p, err
	}
	if s.persistence != nil {
		return AdmissionState{}, ErrAdmissionUnavailable
	}
	p := s.admissionMemory[device]
	// Copy documents: a failed operation must not mutate the saved state via a map/slice alias.
	raw, _ := json.Marshal(p)
	var copy AdmissionState
	_ = json.Unmarshal(raw, &copy)
	copy.Init()
	return copy, nil
}
func (s *Service) saveAdmission(ctx context.Context, device string, p AdmissionState, fence bool, bootstrap *AccountBinding) error {
	if store, ok := s.persistence.(AdmissionStore); ok {
		if err := store.SaveAdmission(ctx, device, p, fence, bootstrap); err != nil {
			if _, _, known := admissionError(err); known {
				return err
			}
			return ErrAdmissionUnavailable
		}
		return nil
	}
	if s.persistence != nil {
		return ErrAdmissionUnavailable
	}
	if fence {
		cancel, ok := s.outbox.(AccountOutboxCanceller)
		if !ok {
			return ErrAdmissionUnavailable
		}
		if err := cancel.CancelAccountOutbox(ctx, device, ""); err != nil {
			return err
		}
		if current, ok := s.accountCurrent[device]; ok {
			current.Epoch++
			s.accountCurrent[device] = current
		}
	}
	if bootstrap != nil {
		s.accountCurrent[device] = *bootstrap
		s.accountHistory[device+"\x00"+bootstrap.SessionID] = *bootstrap
	}
	s.admissionMemory[device] = p
	return nil
}
func validAudit(actor, key string) bool {
	return strings.TrimSpace(actor) != "" && len(actor) <= 191 && key != "" && len(key) <= 128
}

func (s *Service) AdmissionDevice(ctx context.Context, device string) (view AdmissionDeviceView, err error) {
	err = s.withAccountLock(ctx, device, func(ctx context.Context) error {
		p, e := s.admission(ctx, device)
		if e != nil {
			return e
		}
		view, e = s.admissionView(ctx, device, &p)
		return e
	})
	return
}
func (s *Service) admissionView(ctx context.Context, device string, p *AdmissionState) (AdmissionDeviceView, error) {
	if found, err := s.knownAdmissionDevice(ctx, device); err != nil {
		return AdmissionDeviceView{}, err
	} else if !found {
		return AdmissionDeviceView{}, ErrAdmissionNotFound
	}
	b, _, err := s.currentBinding(ctx, device)
	if err != nil {
		return AdmissionDeviceView{}, err
	}
	p.ExpireSwitches(s.now())
	view := AdmissionDeviceView{Device: device, AuthorityID: p.AuthorityID, Enforced: true, Epoch: b.Epoch, CurrentInstanceID: b.InstanceID, CurrentOwnerWxID: b.OwnerWxID, Identities: []AdmissionIdentityView{}}
	list := append([]AdmissionIdentity(nil), p.Identities...)
	sort.SliceStable(list, func(i, j int) bool { return list[i].LastSeenAt.After(list[j].LastSeenAt) })
	if len(list) > 50 {
		list = list[:50]
	}
	for _, a := range list {
		current := b.InstanceID == a.InstanceID && b.OwnerWxID == a.OwnerWxID && p.CheckBinding(b) == nil
		obs, found := p.Observed[a.InstanceID]
		fresh := found && obs.OwnerWxID == a.OwnerWxID && s.now().Sub(obs.LastSeenAt) <= standbyFreshness
		if current {
			fresh = s.now().Sub(a.LastSeenAt) <= standbyFreshness
		}
		state := "offline"
		if a.ApprovalState == "pending" {
			state = "pending"
		} else if fresh {
			if current {
				state = "active"
			} else {
				state = "standby"
			}
		}
		view.Identities = append(view.Identities, AdmissionIdentityView{AdmissionIdentity: a, Current: current, RuntimeState: state, CanSwitch: !current && fresh && p.AuthorityID != "" && a.ApprovalState == "approved"})
	}
	if sw := p.Switches[p.LatestSwitch]; sw != nil {
		view.SwitchRequest = &AdmissionSwitchView{RequestKey: sw.RequestKey, Status: sw.Status, InstanceID: sw.InstanceID, OwnerWxID: sw.OwnerWxID, ApprovalRevision: sw.ApprovalRevision, ExpectedEpoch: sw.ExpectedEpoch, ExpiresAt: sw.ExpiresAt}
	}
	return view, nil
}
func (s *Service) SetAdmissionPolicy(ctx context.Context, device string, req AdmissionPolicyRequest) (view AdmissionDeviceView, err error) {
	err = s.withAccountLock(ctx, device, func(ctx context.Context) error {
		if found, e := s.knownAdmissionDevice(ctx, device); e != nil {
			return e
		} else if !found {
			return ErrAdmissionNotFound
		}
		p, e := s.admission(ctx, device)
		if e != nil {
			return e
		}
		if !validAudit(req.ActorRef, req.RequestKey) || !validAccountToken(req.AuthorityID) {
			return ErrAdmissionConflict
		}
		replay, e := p.replay("policy", req.RequestKey, req)
		if e != nil {
			return e
		}
		if replay {
			view, e = s.admissionView(ctx, device, &p)
			return e
		}
		if p.AuthorityID != req.ExpectedAuthorityID || p.AuthorityID == req.AuthorityID {
			return ErrAdmissionConflict
		}
		for _, used := range p.UsedAuthorities {
			if used == req.AuthorityID {
				return ErrAdmissionConflict
			}
		}
		initial := p.AuthorityID == ""
		var boot *AccountBinding
		// Credential and freshness are checked while holding the same cross-replica lock.
		if initial && req.BootstrapCurrent && !p.BootstrapUsed {
			b, found, e := s.currentBinding(ctx, device)
			if e != nil {
				return e
			}
			rec, seen, e := s.findInstallation(ctx, device, b.InstanceID)
			if e != nil {
				return e
			}
			if found && seen && validAccountToken(b.InstanceID) && validAccountToken(b.SessionID) && b.Generation > 0 && s.now().Sub(rec.LastSeenAt) <= standbyFreshness && rec.OwnerWxID == b.OwnerWxID && b.AuthorityID == "" {
				key, active, e := s.lookupAPIKeyByCredentialRef(ctx, b.CredentialID)
				if e != nil {
					return e
				}
				if active && !key.Disabled && apiKeyDeviceName(key) == device && key.AuthVersion == b.AuthVersion {
					b.AuthorityID, b.ApprovalRevision = req.AuthorityID, 2
					boot = &b
				}
			}
		}
		p.BootstrapUsed = true // a failed/empty attempt is still one-time
		p.CancelSwitches()
		if p.AuthorityID != "" {
			p.Archived = append(p.Archived, AdmissionArchive{AuthorityID: p.AuthorityID, Identities: append([]AdmissionIdentity(nil), p.Identities...)})
		}
		p.AuthorityID = req.AuthorityID
		p.PendingRejections = nil
		p.UsedAuthorities = append(p.UsedAuthorities, req.AuthorityID)
		for i := range p.Identities {
			p.Identities[i].ApprovalState = "pending"
			p.Identities[i].ApprovalRevision = 1
		}
		sort.SliceStable(p.Identities, func(i, j int) bool { return p.Identities[i].LastSeenAt.After(p.Identities[j].LastSeenAt) })
		if len(p.Identities) > maxPendingIdentities {
			p.Identities = p.Identities[:maxPendingIdentities]
		}
		if boot != nil {
			a := p.Identity(boot.InstanceID, boot.OwnerWxID)
			if a == nil {
				p.Observe(ModuleRegistrationRequest{InstanceID: boot.InstanceID, WxID: boot.OwnerWxID}, s.now())
				a = p.Identity(boot.InstanceID, boot.OwnerWxID)
			}
			a.ApprovalState, a.ApprovalRevision = "approved", 2
		}
		p.operation("policy", req.RequestKey, req.ActorRef, req, s.now())
		if boot != nil {
			a := &p.Audit[len(p.Audit)-1]
			a.InstanceID, a.OwnerWxID, a.Revision, a.Status = boot.InstanceID, boot.OwnerWxID, boot.ApprovalRevision, "bootstrap_current"
		}
		if e := s.saveAdmission(ctx, device, p, boot == nil, boot); e != nil {
			return e
		}
		view, e = s.admissionView(ctx, device, &p)
		return e
	})
	return
}
func (s *Service) SetAdmissionApproval(ctx context.Context, device string, req AdmissionApprovalRequest) (view AdmissionDeviceView, err error) {
	err = s.withAccountLock(ctx, device, func(ctx context.Context) error {
		if found, e := s.knownAdmissionDevice(ctx, device); e != nil {
			return e
		} else if !found {
			return ErrAdmissionNotFound
		}
		p, e := s.admission(ctx, device)
		if e != nil {
			return e
		}
		if !validAudit(req.ActorRef, req.RequestKey) || (req.Status != "approved" && req.Status != "revoked") {
			return ErrAdmissionConflict
		}
		replay, e := p.replay("approval", req.RequestKey, req)
		if e != nil {
			return e
		}
		if replay {
			view, e = s.admissionView(ctx, device, &p)
			return e
		}
		if p.AuthorityID == "" || p.AuthorityID != req.AuthorityID {
			return ErrAdmissionConflict
		}
		a := p.Identity(req.InstanceID, req.OwnerWxID)
		if a == nil {
			return ErrAdmissionNotFound
		}
		if a.ApprovalRevision != req.ExpectedRevision {
			return ErrAdmissionConflict
		}
		changed := a.ApprovalState != req.Status
		if changed {
			a.ApprovalRevision++
			a.ApprovalState = req.Status
		}
		delete(p.PendingRejections, pendingIdentityKey(a.InstanceID, a.OwnerWxID))
		p.prunePendingRejections()
		p.operation("approval", req.RequestKey, req.ActorRef, req, s.now())
		audit := &p.Audit[len(p.Audit)-1]
		audit.InstanceID, audit.OwnerWxID, audit.Revision, audit.Status = a.InstanceID, a.OwnerWxID, a.ApprovalRevision, a.ApprovalState
		fence := false
		if changed && req.Status == "revoked" {
			for _, sw := range p.Switches {
				if sw.Status == "requested" && sw.InstanceID == a.InstanceID && sw.OwnerWxID == a.OwnerWxID {
					sw.Status = "cancelled"
				}
			}
			b, _, e := s.currentBinding(ctx, device)
			if e != nil {
				return e
			}
			fence = b.InstanceID == a.InstanceID && b.OwnerWxID == a.OwnerWxID
			if fence {
				p.CancelSwitches()
			}
		}
		if e := s.saveAdmission(ctx, device, p, fence, nil); e != nil {
			return e
		}
		view, e = s.admissionView(ctx, device, &p)
		return e
	})
	return
}
func (s *Service) RequestAdmissionSwitch(ctx context.Context, device string, req AdmissionSwitchRequest) (result AdmissionSwitchResult, err error) {
	err = s.withAccountLock(ctx, device, func(ctx context.Context) error {
		var e error
		result, e = s.requestAdmissionSwitch(ctx, device, req)
		return e
	})
	return
}
func (s *Service) requestAdmissionSwitch(ctx context.Context, device string, req AdmissionSwitchRequest) (AdmissionSwitchResult, error) {
	p, err := s.admission(ctx, device)
	if err != nil {
		return AdmissionSwitchResult{}, err
	}
	if found, e := s.knownAdmissionDevice(ctx, device); e != nil {
		return AdmissionSwitchResult{}, e
	} else if !found {
		return AdmissionSwitchResult{}, ErrAdmissionNotFound
	}
	if !validAudit(req.ActorRef, req.RequestKey) {
		return AdmissionSwitchResult{}, ErrAdmissionConflict
	}
	replay, err := p.replay("switch", req.RequestKey, req)
	if err != nil {
		return AdmissionSwitchResult{}, err
	}
	if replay {
		sw := p.Switches[req.RequestKey]
		return AdmissionSwitchResult{Status: "requested", RequestKey: req.RequestKey, ExpectedEpoch: sw.ExpectedEpoch, ExpiresAt: sw.ExpiresAt}, nil
	}
	a := p.Identity(req.InstanceID, req.OwnerWxID)
	if a == nil {
		return AdmissionSwitchResult{}, ErrAdmissionNotFound
	}
	if _, err := p.CheckIdentity(req.InstanceID, req.OwnerWxID); err != nil {
		return AdmissionSwitchResult{}, err
	}
	b, _, err := s.currentBinding(ctx, device)
	if err != nil {
		return AdmissionSwitchResult{}, err
	}
	obs, found := p.Observed[req.InstanceID]
	if p.AuthorityID != req.AuthorityID || a.ApprovalRevision != req.ApprovalRevision || b.Epoch != req.ExpectedEpoch || !found || obs.OwnerWxID != req.OwnerWxID || s.now().Sub(obs.LastSeenAt) > standbyFreshness || (b.InstanceID == req.InstanceID && b.OwnerWxID == req.OwnerWxID && p.CheckBinding(b) == nil) {
		return AdmissionSwitchResult{}, ErrAdmissionConflict
	}
	var trustedSource *RecoverySource
	if req.SourceReceipt != "" {
		source, found, e := s.recoverySource(ctx, device, req.SourceReceipt)
		if e != nil {
			return AdmissionSwitchResult{}, e
		}
		if !found || !source.Eligible || source.Kind != "switch" || source.AuthorityID != p.AuthorityID || source.Epoch != b.Epoch || source.ApprovalRevision != b.ApprovalRevision || source.InstanceID != b.InstanceID || source.OwnerWxID != b.OwnerWxID || p.CheckBinding(b) != nil || s.now().Sub(source.CapturedAt) > standbyFreshness {
			return AdmissionSwitchResult{}, ErrSourceReceiptRejected
		}
		digest := admissionDigest("switch", req)
		if used, ok := p.UsedReceipts[req.SourceReceipt]; ok && used != digest {
			return AdmissionSwitchResult{}, ErrSourceReceiptRejected
		}
		p.UsedReceipts[req.SourceReceipt] = digest
		trustedSource = &source
	}
	p.ExpireSwitches(s.now())
	p.CancelSwitches()
	sw := &AdmissionSwitch{AdmissionSwitchRequest: req, Status: "requested", ExpiresAt: s.now().Add(switchRequestTTL).UTC()}
	sw.Source = trustedSource
	p.Switches[req.RequestKey], p.LatestSwitch = sw, req.RequestKey
	p.operation("switch", req.RequestKey, req.ActorRef, req, s.now())
	if err := s.saveAdmission(ctx, device, p, false, nil); err != nil {
		return AdmissionSwitchResult{}, err
	}
	return AdmissionSwitchResult{Status: "requested", RequestKey: req.RequestKey, ExpectedEpoch: req.ExpectedEpoch, ExpiresAt: sw.ExpiresAt}, nil
}

// AdmissionSwitchStatus keeps older request outcomes queryable after a newer
// request supersedes them. It exposes no raw session or provenance metadata.
func (s *Service) AdmissionSwitchStatus(ctx context.Context, device, key string) (view AdmissionDeviceView, err error) {
	err = s.withAccountLock(ctx, device, func(ctx context.Context) error {
		p, e := s.admission(ctx, device)
		if e != nil {
			return e
		}
		if key != "" {
			if _, found := p.Switches[key]; !found {
				return ErrAdmissionNotFound
			}
			p.LatestSwitch = key
		}
		view, e = s.admissionView(ctx, device, &p)
		return e
	})
	return
}

// A newly assigned Key can name a logical device before its FIRST approved
// registration has created bridge_devices. It is known to trusted admission,
// but observing a pending module still creates no device/current/runtime rows.
func (s *Service) knownAdmissionDevice(ctx context.Context, device string) (bool, error) {
	if locator, ok := s.persistence.(interface {
		KnownAdmissionDevice(context.Context, string) (bool, error)
	}); ok {
		found, err := locator.KnownAdmissionDevice(ctx, device)
		if err != nil {
			return false, ErrAdmissionUnavailable
		}
		return found, nil
	}
	if d, found, err := s.lookupDevice(ctx, device); err != nil {
		return false, err
	} else if found && d.Name == device {
		return true, nil
	}
	for _, key := range s.APIKeys() {
		if strings.TrimSpace(key.Device) == device && device != "" {
			return true, nil
		}
	}
	return false, nil
}
