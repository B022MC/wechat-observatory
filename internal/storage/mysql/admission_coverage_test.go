package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"wechat-observatory/internal/bridge"
)

type coverageSQLConnector struct {
	query func(string, []driver.NamedValue) (driver.Rows, error)
}

func (c *coverageSQLConnector) Connect(context.Context) (driver.Conn, error) {
	return &coverageSQLConn{c}, nil
}
func (c *coverageSQLConnector) Driver() driver.Driver { return coverageSQLDriver{c} }

type coverageSQLDriver struct{ c *coverageSQLConnector }

func (d coverageSQLDriver) Open(string) (driver.Conn, error) {
	return d.c.Connect(context.Background())
}

type coverageSQLConn struct{ c *coverageSQLConnector }

func (c *coverageSQLConn) Prepare(string) (driver.Stmt, error) { panic("coverage prepared a writer") }
func (c *coverageSQLConn) Begin() (driver.Tx, error)           { panic("coverage started a write transaction") }
func (c *coverageSQLConn) Close() error                        { return nil }
func (c *coverageSQLConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	panic("coverage executed a write")
}
func (c *coverageSQLConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.c.query(query, args)
}

type coverageSQLRows struct {
	columns []string
	values  [][]driver.Value
	index   int
	err     error
}

func (r *coverageSQLRows) Columns() []string { return r.columns }
func (r *coverageSQLRows) Close() error      { return nil }
func (r *coverageSQLRows) Next(dest []driver.Value) error {
	if r.index == len(r.values) {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}

func TestAdmissionCoverageMySQLMetadataQueryBoundAndNoSecrets(t *testing.T) {
	for _, size := range []int{0, 1, 1000, 1001} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			connector := &coverageSQLConnector{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if query != admissionCredentialsStatement || len(args) != 1 || args[0].Value != int64(1001) {
					t.Fatal("inventory failed to probe limit+1")
				}
				selected := strings.Split(query, " FROM ")[0]
				for _, forbidden := range []string{"code", "api_key", "nickname", "*"} {
					if strings.Contains(selected, forbidden) {
						t.Fatal("inventory selected secret-bearing columns")
					}
				}
				rows := &coverageSQLRows{columns: []string{"device", "credential_id", "auth_version", "enabled"}}
				for i := 0; i < size; i++ {
					rows.values = append(rows.values, []driver.Value{"device-only", fmt.Sprintf("ref-%d", i), int64(2), i%2 == 0})
				}
				return rows, nil
			}}
			db := sql.OpenDB(connector)
			defer db.Close()
			store := New(db)
			rows, overflow, err := store.ListAdmissionCredentials(t.Context(), 1000)
			if err != nil || overflow != (size > 1000) || len(rows) != min(size, 1000) {
				t.Fatalf("inventory rows=%d overflow=%v err=%v", len(rows), overflow, err)
			}
			if size == 1 && (!rows[0].Enabled || rows[0].Device != "device-only") {
				t.Fatal("metadata not retained")
			}
		})
	}
	connector := &coverageSQLConnector{query: func(string, []driver.NamedValue) (driver.Rows, error) {
		return &coverageSQLRows{columns: []string{"device", "credential_id", "auth_version", "enabled"}, values: [][]driver.Value{{nil, nil, nil, false}}, err: errors.New("scan unavailable")}, nil
	}}
	db := sql.OpenDB(connector)
	defer db.Close()
	if _, _, err := New(db).ListAdmissionCredentials(t.Context(), 1000); err == nil {
		t.Fatal("row iteration error became empty success")
	}
}

func TestAdmissionCoverageMySQLRuntimeUsesExactCurrentAndDatabaseClock(t *testing.T) {
	at := time.Date(2026, 11, 15, 10, 0, 0, 0, beijingLocation)
	binding := bridge.AccountBinding{Device: "phone-a", SessionID: "session-private-00001", InstanceID: "installation-private", OwnerWxID: "wxid_private", CredentialID: "private-ref", AuthVersion: 8, Epoch: 5}
	connector := &coverageSQLConnector{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
		for _, required := range []string{"CURRENT_TIMESTAMP(6)", "rt.updated_at", "c.session_id", "c.instance_id", "c.epoch", "c.credential_id=k.credential_id", "c.auth_version=k.auth_version", "k.enabled=1", "BINARY rt.wxid=BINARY c.owner_wxid"} {
			if !strings.Contains(query, required) {
				t.Fatalf("missing exact runtime condition %s", required)
			}
		}
		if len(args) != 8 || args[0].Value != int64((5*time.Minute)/time.Microsecond) || args[1].Value != binding.Device || args[2].Value != binding.SessionID || args[3].Value != binding.Epoch || args[7].Value != binding.AuthVersion {
			t.Fatal("wrong current runtime binding arguments")
		}
		return &coverageSQLRows{columns: []string{"updated_at", "online"}, values: [][]driver.Value{{at, true}}}, nil
	}}
	db := sql.OpenDB(connector)
	defer db.Close()
	activity, err := New(db).CurrentAdmissionActivity(t.Context(), binding, 5*time.Minute)
	if err != nil || !activity.Online || !activity.LastActivityAt.Equal(at) || activity.LastActivityAt.Location() != time.UTC {
		t.Fatalf("runtime activity %+v %v", activity, err)
	}
}
