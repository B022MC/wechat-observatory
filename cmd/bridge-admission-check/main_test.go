package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"wechat-observatory/internal/bridge"
	"wechat-observatory/internal/config"
)

// Every writer method remains a nil embedded interface (and panics if called).
// Migrations/seeding additionally panic even if future startup code adds a cast.
type readOnlyCheckStore struct {
	bridge.Persistence
	bridge.AccountSessionStore
	bridge.AdmissionStore
	rows                   []bridge.AdmissionCredentialMetadata
	fail, overflow, closed bool
	reads                  int
}

func (p *readOnlyCheckStore) ApplyMigrations(context.Context) error {
	panic("checker attempted migration")
}
func (p *readOnlyCheckStore) SeedFromConfig(context.Context, config.Config) error {
	panic("checker attempted seed")
}
func (p *readOnlyCheckStore) Close() error { p.closed = true; return nil }
func (p *readOnlyCheckStore) ListAdmissionCredentials(context.Context, int) ([]bridge.AdmissionCredentialMetadata, bool, error) {
	p.reads++
	if p.fail {
		return nil, false, errors.New("raw-private-dsn")
	}
	return p.rows, p.overflow, nil
}
func (p *readOnlyCheckStore) WithDeviceAccountLock(ctx context.Context, device string, fn func(context.Context) error) error {
	return fn(ctx)
}
func (p *readOnlyCheckStore) LoadAdmission(context.Context, string) (bridge.AdmissionState, error) {
	p.reads++
	return bridge.AdmissionState{}, nil
}
func (p *readOnlyCheckStore) CurrentAccountBinding(context.Context, string) (bridge.AccountBinding, bool, error) {
	p.reads++
	return bridge.AccountBinding{}, false, nil
}
func (p *readOnlyCheckStore) CurrentAdmissionActivity(context.Context, bridge.AccountBinding, time.Duration) (bridge.AdmissionRuntimeActivity, error) {
	p.reads++
	return bridge.AdmissionRuntimeActivity{}, nil
}

func TestAdmissionCheckReadOnlyAndExitSemantics(t *testing.T) {
	for _, kind := range []string{"unapproved", "empty", "incomplete", "invalid_metadata", "unavailable", "open_error", "config_error"} {
		t.Run(kind, func(t *testing.T) {
			store := &readOnlyCheckStore{rows: []bridge.AdmissionCredentialMetadata{{Device: "orphan-device", CredentialRef: "private-ref", AuthVersion: 3, Enabled: true}}}
			cfg := config.Config{APIKeys: map[string]config.APIKey{"raw-private-key": {Code: "raw-private-key"}}, MySQL: config.MySQLConfig{DSN: "raw-private-dsn", AutoMigrate: true}}
			original := cfg.APIKeys["raw-private-key"]
			load := func() (config.Config, error) {
				if kind == "config_error" {
					return config.Config{}, errors.New("raw-private-password")
				}
				return cfg, nil
			}
			open := func(context.Context, string) (checkStore, error) {
				if kind == "open_error" {
					return nil, errors.New("raw-private-dsn")
				}
				return store, nil
			}
			switch kind {
			case "empty":
				store.rows = nil
			case "incomplete":
				store.overflow = true
			case "invalid_metadata":
				store.rows[0].Device = ""
			case "unavailable":
				store.fail = true
			}
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), &stdout, &stderr, load, open)
			want := 1
			if kind == "unapproved" || kind == "empty" {
				want = 0
			}
			if code != want {
				t.Fatalf("exit=%d want=%d", code, want)
			}
			if !reflect.DeepEqual(original, cfg.APIKeys["raw-private-key"]) {
				t.Fatal("checker normalized credential configuration")
			}
			for _, secret := range []string{"raw-private", "private-ref"} {
				if strings.Contains(stdout.String()+stderr.String(), secret) {
					t.Fatal("checker printed secret/raw error")
				}
			}
			if kind != "open_error" && kind != "config_error" && !store.closed {
				t.Fatal("store not closed")
			}
			if kind == "unapproved" || kind == "empty" || kind == "incomplete" || kind == "invalid_metadata" {
				var snapshot bridge.AdmissionCoverageSnapshot
				if err := json.Unmarshal(stdout.Bytes(), &snapshot); err != nil || snapshot.Version != 1 || snapshot.CredentialLimit != 1000 || snapshot.Complete != (want == 0) || stderr.Len() != 0 {
					t.Fatalf("snapshot %s error=%v", stdout.String(), err)
				}
				if kind == "unapproved" && (len(snapshot.Devices) != 1 || snapshot.Devices[0].CurrentAdmitted) {
					t.Fatal("business pass incorrectly manufactured")
				}
			} else if stdout.Len() != 0 || !strings.Contains(stderr.String(), "admission_unavailable") {
				t.Fatal("unsafe error output")
			}
		})
	}
}

func TestAdmissionCheckSubprocessSafeConfigFailure(t *testing.T) {
	if os.Getenv("ADMISSION_CHECK_TEST_CHILD") == "1" {
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAdmissionCheckSubprocessSafeConfigFailure$")
	// Never inherit a production BRIDGE_* setting in a spawned process.
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "BRIDGE_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "ADMISSION_CHECK_TEST_CHILD=1", "BRIDGE_MYSQL_DSN=raw-private-invalid-dsn", "BRIDGE_MYSQL_AUTO_MIGRATE=true", "BRIDGE_API_KEYS=", "BRIDGE_DEVICES=")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Contains(string(output), "raw-private") || !strings.Contains(string(output), "admission_unavailable") {
		t.Fatalf("hermetic child result=%s error=%v", output, err)
	}
}
