package mysql

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"wechat-observatory/internal/bridge"
	"wechat-observatory/internal/config"
)

const admissionCoverageMySQLTestDSN = "BRIDGE_ADMISSION_COVERAGE_MYSQL_TEST_DSN"

// The opt-in DSN supplies a disposable LOCAL server with create/drop-schema
// rights. Never use ambient BRIDGE_MYSQL_DSN or reuse an operator's schema.
func isolatedCoverageStores(t *testing.T, migrate bool) (*mysqldriver.Config, *Store, *Store) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(admissionCoverageMySQLTestDSN))
	if dsn == "" {
		t.Skip("set " + admissionCoverageMySQLTestDSN + " for unique loopback-only MySQL schemas; not executed")
	}
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid disposable test DSN")
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil || cfg.Net != "tcp" || (host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback())) {
		t.Fatal("admission coverage integration requires explicit loopback TCP MySQL")
	}
	cfg.MultiStatements = false
	cfg.DBName = ""
	admin, err := Open(t.Context(), cfg.FormatDSN())
	if err != nil {
		t.Fatal("cannot open disposable loopback MySQL")
	}
	t.Cleanup(func() { _ = admin.Close() })
	var suffix [10]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	schema := "admission_coverage_test_" + hex.EncodeToString(suffix[:])
	if _, err := admin.db.ExecContext(t.Context(), "CREATE DATABASE "+quoteIdentifier(schema)+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		t.Fatal("cannot create isolated coverage schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := admin.db.ExecContext(ctx, "DROP DATABASE "+quoteIdentifier(schema)); err != nil {
			t.Error("cannot drop owned isolated coverage schema")
		}
	})
	cfg.DBName = schema
	first, err := Open(t.Context(), cfg.FormatDSN())
	if err != nil {
		t.Fatal("cannot open isolated schema")
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := Open(t.Context(), cfg.FormatDSN())
	if err != nil {
		t.Fatal("cannot open second isolated replica")
	}
	t.Cleanup(func() { _ = second.Close() })
	for _, store := range []*Store{first, second} {
		store.db.SetMaxOpenConns(1)
		store.db.SetMaxIdleConns(1)
	}
	if migrate {
		if err := first.ApplyMigrations(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, first, second
}

func mysqlCoverageDevice(t *testing.T, s *bridge.Service, device string) bridge.AdmissionCoverageDevice {
	t.Helper()
	snapshot, err := s.AdmissionCoverage(t.Context())
	if err != nil || !snapshot.Complete {
		t.Fatalf("coverage collection failed: %v", err)
	}
	for _, view := range snapshot.Devices {
		if view.Device == device {
			return view
		}
	}
	t.Fatal("device missing from authoritative inventory")
	return bridge.AdmissionCoverageDevice{}
}

func TestAdmissionCoverageMySQLIsolatedTwoReplicaCounts(t *testing.T) {
	_, first, second := isolatedCoverageStores(t, true)
	device, code := "pending-device", "private-integration-key"
	if err := first.UpsertAPIKey(t.Context(), config.APIKey{Code: code, Device: device}); err != nil {
		t.Fatal(err)
	}
	s1, s2 := newAdmissionReplica(first, device), newAdmissionReplica(second, device)
	if _, err := s1.SetAdmissionPolicy(t.Context(), device, bridge.AdmissionPolicyRequest{AuthorityID: "coverage-authority-00001", ActorRef: "test-admin", RequestKey: "policy"}); err != nil {
		t.Fatal(err)
	}
	req := bridge.ModuleRegistrationRequest{APIKey: code, WxID: "wxid_private_pending", InstanceID: "coverage-installation-00001", AccountSession: "coverage-session-00000001", AccountGeneration: 1}
	var firstAt time.Time
	for i, s := range []*bridge.Service{s1, s2, s1} {
		if i > 0 {
			// Genuine server-clock rejections spanning >=60s, never a synthetic
			// first-seen backfill. This opt-in test intentionally takes ~62s.
			timer := time.NewTimer(31 * time.Second)
			select {
			case <-timer.C:
			case <-t.Context().Done():
				timer.Stop()
				t.Fatal("test context cancelled")
			}
		}
		if _, err := s.RegisterModule(t.Context(), req); !errors.Is(err, bridge.ErrApprovalPending) {
			t.Fatal(err)
		}
		view := mysqlCoverageDevice(t, s2, device)
		if view.PendingEvidence == nil || view.PendingEvidence.RejectionCount != uint64(i+1) || view.CurrentBindingPresent || view.CurrentOnline {
			t.Fatalf("replica rejection evidence %+v", view)
		}
		if i == 0 {
			firstAt = view.PendingEvidence.FirstRejectedAt
		}
		if !view.PendingEvidence.FirstRejectedAt.Equal(firstAt) {
			t.Fatal("replicas lost first rejection time")
		}
		if i == 2 && view.PendingEvidence.LastRejectedAt.Sub(firstAt) < time.Minute {
			t.Fatal("genuine rejection streak did not span 60 seconds")
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			service := s1
			if i%2 == 1 {
				service = s2
			}
			if _, err := service.RegisterModule(t.Context(), req); !errors.Is(err, bridge.ErrApprovalPending) {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	view := mysqlCoverageDevice(t, s1, device)
	if view.PendingEvidence.RejectionCount != 15 {
		t.Fatal("two replicas lost or duplicated genuine rejection increments")
	}
	before, err := first.LoadAdmission(t.Context(), device)
	if err != nil {
		t.Fatal(err)
	}
	rawBefore, _ := json.Marshal(before)
	for i := 0; i < 4; i++ {
		_ = mysqlCoverageDevice(t, s2, device)
	}
	after, err := first.LoadAdmission(t.Context(), device)
	if err != nil {
		t.Fatal(err)
	}
	rawAfter, _ := json.Marshal(after)
	if !bytes.Equal(rawBefore, rawAfter) {
		t.Fatal("reader changed durable admission/evidence")
	}
	for _, table := range []string{"bridge_devices", "bridge_module_runtime", "bridge_module_account_current", "bridge_module_account_history", "bridge_module_installations", "bridge_module_outbox"} {
		var n int
		if err := first.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("pending mutated %s count=%d err=%v", table, n, err)
		}
	}
	mysqlChangeApproval(t, t.Context(), s2, device, req, "revoked", "revoke")
	if _, err := s1.RegisterModule(t.Context(), req); !errors.Is(err, bridge.ErrApprovalRevoked) {
		t.Fatal(err)
	}
	if mysqlCoverageDevice(t, s1, device).PendingEvidence != nil {
		t.Fatal("revoked evidence survived")
	}
}

func TestAdmissionCoverageMySQLIsolatedRuntimeInventoryAndHTTP(t *testing.T) {
	_, first, second := isolatedCoverageStores(t, true)
	device, code := "current-device", "private-current-key"
	if err := first.UpsertAPIKey(t.Context(), config.APIKey{Code: code, Device: device}); err != nil {
		t.Fatal(err)
	}
	s1, s2 := newAdmissionReplica(first, device), newAdmissionReplica(second, device)
	req := bridge.ModuleRegistrationRequest{APIKey: code, WxID: "wxid_private_current", InstanceID: "coverage-current-installation", AccountSession: "coverage-current-session", AccountGeneration: 1}
	approveMySQLFixture(t, t.Context(), first, s1, device, req)
	if _, err := s1.RegisterModule(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	view := mysqlCoverageDevice(t, s2, device)
	if !view.CurrentAdmitted || !view.CurrentOnline || view.LastCurrentActivityAt == nil {
		t.Fatalf("registered runtime %+v", view)
	}
	if err := first.UpsertAPIKey(t.Context(), config.APIKey{Code: "second-private-key", Device: device}); err != nil {
		t.Fatal(err)
	}
	if err := first.UpsertAPIKey(t.Context(), config.APIKey{Code: "disabled-private-key", Device: "disabled-device", Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if !mysqlCoverageDevice(t, s2, device).CurrentAdmitted || mysqlCoverageDevice(t, s2, device).EnabledKeyCount != 2 {
		t.Fatal("multiple enabled credentials invalidated current")
	}
	// Ordinary offline does not expire exact approval. New pending observations
	// and fresh admission LastSeenAt must not make the runtime online again.
	if _, err := first.db.ExecContext(t.Context(), `UPDATE bridge_module_runtime SET updated_at=DATE_SUB(CURRENT_TIMESTAMP,INTERVAL 6 MINUTE) WHERE device=?`, device); err != nil {
		t.Fatal(err)
	}
	spare := req
	spare.InstanceID = "coverage-pending-installation"
	spare.AccountSession = "coverage-pending-session"
	spare.WxID = "wxid_private_spare"
	if _, err := s1.RegisterModule(t.Context(), spare); !errors.Is(err, bridge.ErrApprovalPending) {
		t.Fatal(err)
	}
	view = mysqlCoverageDevice(t, s2, device)
	if !view.CurrentAdmitted || view.CurrentOnline {
		t.Fatal("pending observation changed approved offline runtime")
	}
	if _, err := s1.PollOutbox(t.Context(), bridge.ModulePollRequest{APIKey: code, WxID: req.WxID, AccountSession: req.AccountSession}); err != nil {
		t.Fatal(err)
	}
	if !mysqlCoverageDevice(t, s2, device).CurrentOnline {
		t.Fatal("successful poll not visible on replica")
	}
	key, _, err := first.LookupAPIKey(t.Context(), code)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.SetAPIKeyEnabled(t.Context(), code, false); err != nil {
		t.Fatal(err)
	}
	view = mysqlCoverageDevice(t, s2, device)
	if view.CurrentAdmitted || view.CurrentCredentialValid || view.CurrentOnline || view.EnabledKeyCount != 1 {
		t.Fatal("other enabled key substituted for current credential")
	}
	server := httptest.NewServer(bridge.NewHTTPServer(s2, "trusted-password").Handler())
	defer server.Close()
	r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/internal/wechat/admission/coverage", nil)
	r.Header.Set("X-Bridge-Password", "trusted-password")
	response, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var snapshot bridge.AdmissionCoverageSnapshot
	if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil || response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-store" || !snapshot.Complete || snapshot.CredentialsScanned != 3 || len(snapshot.Devices) != 2 {
		t.Fatal("persistent HTTP snapshot mismatch")
	}
	raw, _ := json.Marshal(snapshot)
	for _, secret := range []string{code, req.WxID, req.InstanceID, req.AccountSession, key.CredentialID} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("persistent snapshot leaked private identity/credential")
		}
	}
	// Exact version changes invalidate admission, even after enable is restored.
	if err := first.SetAPIKeyEnabled(t.Context(), code, true); err != nil {
		t.Fatal(err)
	}
	if mysqlCoverageDevice(t, s2, device).CurrentAdmitted {
		t.Fatal("stale credential version admitted")
	}
	for i := 3; i < 1001; i++ {
		if err := first.UpsertAPIKey(t.Context(), config.APIKey{Code: fmt.Sprintf("overflow-private-%d", i), Device: "overflow-only-device"}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err = s2.AdmissionCoverage(t.Context())
	if err != nil || snapshot.Complete || snapshot.CredentialsScanned != 1000 {
		t.Fatal("persistent inventory overflow was hidden")
	}
}

func coverageChildEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "BRIDGE_") {
			env = append(env, entry)
		}
	}
	return env
}
func buildCoverageChecker(t *testing.T) string {
	t.Helper()
	scratch := os.Getenv("PI_SCRATCH_DIR")
	if scratch == "" {
		t.Fatal("PI_SCRATCH_DIR required for checker build output")
	}
	dir, err := os.MkdirTemp(scratch, "coverage-checker-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	binary := filepath.Join(dir, "bridge-admission-check")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	_, file, _, _ := runtime.Caller(0)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/bridge-admission-check")
	cmd.Dir = filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
	cmd.Env = coverageChildEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build checker: %s %v", output, err)
	}
	return binary
}
func runCoverageChecker(t *testing.T, binary string, cfg *mysqldriver.Config) (int, []byte) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Env = append(coverageChildEnv(), "BRIDGE_MYSQL_DSN="+cfg.FormatDSN(), "BRIDGE_MYSQL_AUTO_MIGRATE=true", "BRIDGE_ADMIN_PASSWORD=private-checker-password", "BRIDGE_DEVICE_ADMIN_PASSWORD=", "BRIDGE_DEVICES=shadow-device||Shadow|5s", "BRIDGE_API_KEYS=shadow-private-key|shadow-device")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	code := 0
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal("could not run checker")
	}
	for _, secret := range []string{"shadow-private-key", "private-checker-password", cfg.Passwd} {
		if secret != "" && strings.Contains(string(output), secret) {
			t.Fatal("checker printed configuration/credential")
		}
	}
	return code, output
}

func TestAdmissionCoverageMySQLIsolatedReadOnlyChecker(t *testing.T) {
	cfg, first, _ := isolatedCoverageStores(t, true)
	binary := buildCoverageChecker(t)
	if err := first.UpsertAPIKey(t.Context(), config.APIKey{Code: "private-cli-fixture", Device: "unapproved-only-device"}); err != nil {
		t.Fatal(err)
	}
	// MySQL 8 read-only transactions disallow product DML even while the checker
	// holds named locks. AUTO_MIGRATE=true still must not execute DDL or seeds.
	readOnly := cfg.Clone()
	if readOnly.Params == nil {
		readOnly.Params = map[string]string{}
	}
	readOnly.Params["transaction_read_only"] = "1"
	code, output := runCoverageChecker(t, binary, readOnly)
	var snapshot bridge.AdmissionCoverageSnapshot
	if code != 0 || json.Unmarshal(output, &snapshot) != nil || !snapshot.Complete || snapshot.CredentialsScanned != 1 || snapshot.Devices[0].CurrentAdmitted {
		t.Fatalf("read-only transport collection code=%d output=%s", code, output)
	}
	for _, table := range []string{"bridge_devices", "bridge_module_runtime", "bridge_module_account_current", "bridge_module_account_history", "bridge_device_admission", "bridge_module_outbox"} {
		var count int
		if err := first.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("checker wrote %s count=%d", table, count)
		}
	}
	// An unmigrated schema remains unavailable; the executable must not make it
	// readable by creating tables or importing config. Check schema after exit.
	emptyCfg, empty, _ := isolatedCoverageStores(t, false)
	code, output = runCoverageChecker(t, binary, emptyCfg)
	if code == 0 || !strings.Contains(string(output), "admission_unavailable") {
		t.Fatal("checker migrated an empty schema")
	}
	var count int
	if err := empty.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=?`, emptyCfg.DBName).Scan(&count); err != nil || count != 0 {
		t.Fatal("checker created schema objects")
	}
}
