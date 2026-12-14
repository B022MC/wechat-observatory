package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"wechat-observatory/internal/bridge"
)

// One connection; reject history writes outside the acceptance transaction.
type ackSQL struct {
	status              string
	inTx, staged        bool
	attempts, rollbacks int
	event               []driver.Value
}

func (c *ackSQL) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *ackSQL) Driver() driver.Driver                        { return c }
func (c *ackSQL) Open(string) (driver.Conn, error)             { return c, nil }
func (c *ackSQL) Close() error                                 { return nil }
func (c *ackSQL) Prepare(string) (driver.Stmt, error)          { panic("unexpected prepare") }
func (c *ackSQL) Begin() (driver.Tx, error) {
	c.inTx = true
	return c, nil
}
func (c *ackSQL) Rollback() error {
	c.rollbacks++
	c.inTx, c.staged = false, false
	return nil
}
func (c *ackSQL) Commit() error {
	if c.staged {
		if c.event == nil {
			return errors.New("commit without event")
		}
		c.status = "sent"
	}
	c.inTx, c.staged = false, false
	return nil
}

type ackInsertResult struct{}

func (ackInsertResult) LastInsertId() (int64, error) { return 41, nil }
func (ackInsertResult) RowsAffected() (int64, error) { return 1, nil }

func (c *ackSQL) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case query == ackOutboxItemStatement && !c.inTx && args[0].Value == "ack_pending":
		if c.status == "leased" {
			c.status = "ack_pending"
			return driver.RowsAffected(1), nil
		}
	case query == acceptSentReceipt && c.inTx:
		if c.status == "ack_pending" && args[3].Value == int64(77) {
			c.staged = true
			return driver.RowsAffected(1), nil
		}
	case query == recordMessageEventStatement && c.inTx && (c.staged || c.status == "sent"):
		c.attempts++
		if c.attempts == 1 {
			return nil, errors.New("history unavailable")
		}
		c.event = []driver.Value{int64(41)}
		for _, arg := range args[:len(args)-1] { // read projection excludes source_provenance
			c.event = append(c.event, arg.Value)
		}
		c.event = append(c.event, int64(0)) // ACK has no command source generation
		return ackInsertResult{}, nil
	default:
		return nil, errors.New("unexpected ACK write or transaction boundary")
	}
	return driver.RowsAffected(0), nil
}

func (c *ackSQL) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !c.inTx {
		return nil, errors.New("ACK read outside transaction")
	}
	var row []driver.Value
	switch {
	case strings.Contains(query, "FROM bridge_module_outbox"):
		if !c.staged && (c.status != "sent" || args[3].Value != int64(77)) {
			return &coverageSQLRows{columns: make([]string, 11)}, nil
		}
		now := time.Unix(1700000000, 0)
		row = []driver.Value{int64(8), "dev", "owner", "peer", "test", int64(77), "sent", int64(1), nil, now, now}
	case strings.Contains(query, "event_key IN"):
		row = []driver.Value{c.event != nil && args[0].Value == c.event[1]}
	case strings.Contains(query, "FROM bridge_message_events"):
		row = c.event
	default:
		return nil, errors.New("unexpected ACK read")
	}
	return &coverageSQLRows{columns: make([]string, len(row)), values: [][]driver.Value{row}}, nil
}

func TestAckTransactionRollsBackAndRetriesOnlyHistory(t *testing.T) {
	conn := &ackSQL{status: "leased"}
	s := &Store{db: sql.OpenDB(conn)}
	defer s.Close()
	s.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := bridge.ModuleAckRequest{Device: "dev", WxID: "owner", Items: []bridge.ModuleAckItem{{ID: 8, Status: "sent", ChatRecordID: 77}}}
	first, err := s.ackCurrentReplyActions(ctx, req)
	if err == nil || len(first.Items)+len(first.Events) != 0 || conn.rollbacks != 1 || conn.status != "ack_pending" || conn.event != nil {
		t.Fatalf("insert failure did not leave an isolated receipt: %+v %v", first, err)
	}
	req.Items[0].ChatRecordID++
	if other, err := s.ackCurrentReplyActions(ctx, req); err != nil || len(other.Items)+len(other.Events) != 0 || conn.attempts != 1 {
		t.Fatalf("conflicting ACK: %+v %v", other, err)
	}
	req.Items[0].ChatRecordID--
	got, err := s.ackCurrentReplyActions(ctx, req)
	if err != nil || conn.status != "sent" || len(got.Items) != 1 || got.Items[0].AttemptCount != 1 || len(got.Events) != 1 || got.Events[0].Sequence != 41 || got.Events[0].ID != "outbox:8" {
		t.Fatalf("commit: %+v %v", got, err)
	}
	again, err := s.ackCurrentReplyActions(ctx, req)
	if err != nil || again.Receipt == nil || len(again.Events) != 0 || conn.attempts != 2 {
		t.Fatalf("duplicate: %+v %v", again, err)
	}
	conn.event = nil // simulate a sent row from before transactional ACKs
	repair, err := s.ackCurrentReplyActions(ctx, req)
	if err != nil || repair.Receipt == nil || len(repair.Items) != 0 || len(repair.Events) != 1 || repair.Events[0] != got.Events[0] {
		t.Fatalf("missing history: %+v %v", repair, err)
	}
}
