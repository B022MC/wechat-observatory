package bridge

import (
	"context"
	"fmt"
	"testing"
	"time"

	"wechat-observatory/internal/config"
)

const fixtureInstance = "fixture-installation-00001"
const fixtureSession = "fixture-session-00000001"
const fixtureNextSession = "fixture-session-00000002"
const fixtureAuthority = "fixture-authority-000001"

// Pre-existing behavior tests now start with explicitly authorized exact identities
// and send their accepted session. Security tests use an empty service instead.
func seedAuthorizedFixture(s *Service) {
	switch p := s.persistence.(type) {
	case *fakeSessionPersistence:
		if p.fakePersistence == nil {
			p.fakePersistence = &fakePersistence{}
		}
	}
	if p, ok := s.persistence.(interface{ fixtureAccounts(*Service) }); ok {
		p.fixtureAccounts(s)
	}
	target := s
	if p, ok := s.persistence.(interface{ accountFixture() *Service }); ok {
		target = p.accountFixture()
	}
	// Normalize dynamic credentials before selecting the runtime-preferred Key.
	for _, code := range []string{testAPIKey, "wechat-b-key", "wechat-phone-b-key"} {
		key := s.cfg.APIKeys[code]
		if target != s {
			if old, ok := target.cfg.APIKeys[code]; ok && target.accountCurrent[apiKeyDeviceName(old)].CredentialID == old.CredentialID {
				key = old
				s.cfg.APIKeys[code] = key
			}
		}
		if reader, ok := s.persistence.(ModuleConfigReader); ok {
			if dynamic, found, _ := reader.LookupAPIKey(context.Background(), code); found {
				ensureAPIKeyCredential(&dynamic)
				key = dynamic
				if f, ok := s.persistence.(*fakeDynamicConfigPersistence); ok {
					f.keys[code] = key
				}
			}
		}
		s.cfg.APIKeys[code] = key
		device := apiKeyDeviceName(key)
		if key.Device == "" {
			key.Device = device
			s.cfg.APIKeys[code] = key
		}
		owner := "wxid_self"
		if d, found, _ := s.lookupDevice(context.Background(), device); found && d.WxID != "" {
			owner = d.WxID
		}
		if target.admissionMemory[device].AuthorityID != "" {
			continue
		}
		p := AdmissionState{AuthorityID: fixtureAuthority, BootstrapUsed: true, UsedAuthorities: []string{fixtureAuthority}}
		p.Init()
		for _, wxid := range []string{owner, "wxid_wechat_a1", "wxid_wechat_a2", "wxid_wechat_b", "wxid_self_new", "wxid_new_self", "wxid_module", "wxid_web", "wxid_self_wrong_device"} {
			if p.Identity(fixtureInstance, wxid) != nil {
				continue
			}
			p.Observe(ModuleRegistrationRequest{InstanceID: fixtureInstance, WxID: wxid}, time.Now())
			a := p.Identity(fixtureInstance, wxid)
			a.ApprovalState = "approved"
			a.ApprovalRevision = 2
		}
		target.admissionMemory[device] = p
		b := AccountBinding{Device: device, InstanceID: fixtureInstance, SessionID: fixtureSession, OwnerWxID: owner, CredentialID: key.CredentialID, AuthVersion: key.AuthVersion, Generation: 1, Epoch: 1, AuthorityID: fixtureAuthority, ApprovalRevision: 2}
		target.accountCurrent[device] = b
		target.accountHistory[device+"\x00"+b.SessionID] = b
	}
}
func newEmptyAdmissionService() *Service {
	s := newTestService("")
	s.accountCurrent = map[string]AccountBinding{}
	s.accountHistory = map[string]AccountBinding{}
	s.accountInstallations = map[string]*InstallationRecord{}
	s.admissionMemory = map[string]AdmissionState{}
	return s
}
func authorizeFixture(t *testing.T, s *Service, req ModuleRegistrationRequest) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.RegisterModule(ctx, req); err != ErrApprovalPending {
		t.Fatalf("observe fixture: %v", err)
	}
	view, err := s.AdmissionDevice(ctx, "phone-a")
	if err != nil {
		t.Fatal(err)
	}
	if view.AuthorityID == "" {
		view, err = s.SetAdmissionPolicy(ctx, "phone-a", AdmissionPolicyRequest{AuthorityID: fixtureAuthority, ActorRef: "fixture-admin", RequestKey: "fixture-policy"})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range view.Identities {
		if a.InstanceID == req.InstanceID && a.OwnerWxID == req.WxID {
			_, err = s.SetAdmissionApproval(ctx, "phone-a", AdmissionApprovalRequest{AuthorityID: view.AuthorityID, InstanceID: a.InstanceID, OwnerWxID: a.OwnerWxID, ExpectedRevision: a.ApprovalRevision, Status: "approved", ActorRef: "fixture-admin", RequestKey: fmt.Sprintf("fixture-%s-%s", a.InstanceID, a.OwnerWxID)})
			if err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("fixture candidate missing")
}

// The fake durability adapter implements the same account/admission boundaries as
// the real store. It has no production configuration escape hatch.
func (p *fakePersistence) fixtureAccounts(s *Service) {
	if p.accounts != nil {
		return
	}
	p.accounts = NewService(s.cfg)
	p.accounts.outbox = s.outbox
}
func (p *fakePersistence) accountFixture() *Service { return p.accounts }
func (p *fakePersistence) WithDeviceAccountLock(ctx context.Context, device string, fn func(context.Context) error) error {
	p.accounts.accountMu.Lock()
	defer p.accounts.accountMu.Unlock()
	return fn(ctx)
}
func (p *fakePersistence) CurrentAccountBinding(ctx context.Context, d string) (AccountBinding, bool, error) {
	return p.accounts.currentBinding(ctx, d)
}
func (p *fakePersistence) FindAccountBinding(ctx context.Context, d, se string) (AccountBinding, bool, error) {
	return p.accounts.findBinding(ctx, d, se)
}
func (p *fakePersistence) MaxInstallationGeneration(ctx context.Context, d, i string) (int64, bool, error) {
	return p.accounts.maxInstallationGeneration(ctx, d, i)
}
func (p *fakePersistence) TouchInstallation(ctx context.Context, x InstallationSeen) error {
	return p.accounts.touchInstallation(ctx, x)
}
func (p *fakePersistence) FindInstallation(ctx context.Context, d, i string) (InstallationRecord, bool, error) {
	return p.accounts.findInstallation(ctx, d, i)
}
func (p *fakePersistence) InstallationByID(ctx context.Context, d string, id int64) (InstallationRecord, bool, error) {
	return p.accounts.installationByID(ctx, d, id)
}
func (p *fakePersistence) ListInstallations(ctx context.Context, since time.Time) ([]InstallationRecord, error) {
	out := []InstallationRecord{}
	for _, v := range p.accounts.accountInstallations {
		out = append(out, *v)
	}
	return out, nil
}
func (p *fakePersistence) CurrentSwitchRequest(ctx context.Context, d string) (AccountSwitchRequest, bool, error) {
	return p.accounts.currentSwitchRequest(ctx, d)
}
func (p *fakePersistence) ListSwitchRequests(context.Context) ([]AccountSwitchRequest, error) {
	return nil, nil
}
func (p *fakePersistence) SetSwitchRequest(context.Context, AccountSwitchRequest) error {
	return ErrAdmissionConflict
}
func (p *fakePersistence) ClearSwitchRequest(context.Context, string, string) error {
	return ErrAdmissionConflict
}
func (p *fakePersistence) RegisterAccountBinding(ctx context.Context, b AccountBinding, d config.Device, key string) (AccountBinding, error) {
	current, protected, _ := p.accounts.currentBinding(ctx, b.Device)
	_, exists, _ := p.accounts.findBinding(ctx, b.Device, b.SessionID)
	b, err := p.accounts.registerMemoryBinding(ctx, b, current, protected, exists)
	if err != nil {
		return b, err
	}
	_ = p.UpdateDeviceIdentity(ctx, d.Name, d.WxID, d.Nickname)
	_ = p.UpdateDeviceWeChatIdentity(ctx, d.Name, d.WxID, d.WeChatNickname)
	_ = p.RecordModuleActivity(ctx, ModuleActivity{Device: b.Device, WxID: b.OwnerWxID, APIKey: key, Kind: "register"})
	return b, nil
}
func (p *fakePersistence) LoadAdmission(ctx context.Context, d string) (AdmissionState, error) {
	return p.accounts.admission(ctx, d)
}
func (p *fakePersistence) SaveAdmission(ctx context.Context, d string, a AdmissionState, f bool, b *AccountBinding) error {
	return p.accounts.saveAdmission(ctx, d, a, f, b)
}
func (p *fakePersistence) RecoverySource(ctx context.Context, d, r string) (RecoverySource, bool, error) {
	return p.accounts.recoverySource(ctx, d, r)
}
func (o *fakeOutbox) CancelAccountOutbox(_ context.Context, d, keep string) error {
	for i := range o.items {
		a := &o.items[i]
		if a.Device == d && (a.Status == "leased" || a.Status == "pending" && a.OwnerWxID != keep) {
			a.Status = "cancelled"
		}
	}
	return nil
}
