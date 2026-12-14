package repo_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
	"github.com/Losev-Grigoriy/order-review/repo"
)

// recDriver is a minimal database/sql driver that records the calls made by
// OrderRepo.Apply, so the real transaction code is tested without a database.
type recDriver struct {
	mu        sync.Mutex
	log       []string
	args      [][]any
	failOn    string // exec fails when the query contains this text
	affected  int64
	commitErr error
	row       []driver.Value // row returned by a query; nil means no rows
}

func (d *recDriver) record(s string) {
	d.mu.Lock()
	d.log = append(d.log, s)
	d.mu.Unlock()
}

func (d *recDriver) Open(string) (driver.Conn, error) { return &recConn{d}, nil }

type recConn struct{ d *recDriver }

func (c *recConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *recConn) Close() error                        { return nil }
func (c *recConn) Begin() (driver.Tx, error)           { c.d.record("BEGIN"); return &recTx{c.d}, nil }

func (c *recConn) ExecContext(_ context.Context, q string, nv []driver.NamedValue) (driver.Result, error) {
	args := make([]any, len(nv))
	for i, v := range nv {
		args[i] = v.Value
	}
	c.d.mu.Lock()
	c.d.args = append(c.d.args, args)
	c.d.mu.Unlock()
	switch {
	case strings.Contains(q, "UPDATE orders"):
		c.d.record("UPDATE")
	case strings.Contains(q, "INSERT INTO order_audit_log"):
		c.d.record("INSERT")
	}
	if strings.Contains(q, "PANIC") {
		panic("driver panic")
	}
	if c.d.failOn != "" && strings.Contains(q, c.d.failOn) {
		return nil, errors.New("exec failed")
	}
	return driver.RowsAffected(c.d.affected), nil
}

func (c *recConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.record("SELECT")
	return &recRows{row: c.d.row}, nil
}

type recRows struct {
	row  []driver.Value
	done bool
}

func (r *recRows) Columns() []string {
	return []string{"id", "customer_id", "status", "total_cents", "version", "created_at"}
}
func (r *recRows) Close() error { return nil }
func (r *recRows) Next(dest []driver.Value) error {
	if r.row == nil || r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.row)
	return nil
}

type recTx struct{ d *recDriver }

func (t *recTx) Commit() error   { t.d.record("COMMIT"); return t.d.commitErr }
func (t *recTx) Rollback() error { t.d.record("ROLLBACK"); return nil }

var driverSeq struct {
	sync.Mutex
	n int
}

func openDB(t *testing.T, d *recDriver) *sql.DB {
	t.Helper()
	driverSeq.Lock()
	driverSeq.n++
	name := fmt.Sprintf("rec%d", driverSeq.n)
	driverSeq.Unlock()
	sql.Register(name, d)
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func transferPlan(r *repo.OrderRepo) *contracts.Plan {
	o := &domain.Order{ID: "o1", CustomerID: "c2", Status: domain.StatusConfirmed, Version: 3}
	return contracts.NewPlan().Add(
		r.UpdateMutation(o),
		r.AuditMutation(domain.AuditEntry{OrderID: "o1", Action: domain.AuditTransferred}),
	)
}

func TestApplyCommitsAllMutationsInOneTx(t *testing.T) {
	d := &recDriver{affected: 1}
	r := repo.NewOrderRepo(openDB(t, d))

	if err := r.Apply(context.Background(), transferPlan(r)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.log, " "); got != "BEGIN UPDATE INSERT COMMIT" {
		t.Fatalf("unexpected calls: %s", got)
	}
}

func TestApplyRollsBackWhenAuditFails(t *testing.T) {
	d := &recDriver{affected: 1, failOn: "order_audit_log"}
	r := repo.NewOrderRepo(openDB(t, d))

	if err := r.Apply(context.Background(), transferPlan(r)); err == nil {
		t.Fatal("expected error")
	}
	if got := strings.Join(d.log, " "); got != "BEGIN UPDATE INSERT ROLLBACK" {
		t.Fatalf("unexpected calls: %s", got)
	}
}

func TestApplyRollsBackOnVersionConflict(t *testing.T) {
	d := &recDriver{affected: 0} // UPDATE ... WHERE version = $5 matched no row
	r := repo.NewOrderRepo(openDB(t, d))

	err := r.Apply(context.Background(), transferPlan(r))
	if !errors.Is(err, domain.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification, got %v", err)
	}
	if got := strings.Join(d.log, " "); got != "BEGIN UPDATE ROLLBACK" {
		t.Fatalf("unexpected calls: %s", got)
	}
}

func TestUpdateMutationChecksVersion(t *testing.T) {
	d := &recDriver{affected: 1}
	r := repo.NewOrderRepo(openDB(t, d))

	if err := r.Apply(context.Background(), transferPlan(r)); err != nil {
		t.Fatal(err)
	}
	// status, customer_id, total_cents, id, version: the version read with the
	// order must reach the WHERE clause.
	want := []any{"CONFIRMED", "c2", int64(0), "o1", int64(3)}
	if !slices.Equal(d.args[0], want) {
		t.Fatalf("update args: got %v, want %v", d.args[0], want)
	}
}

func TestApplyReportsCommitFailure(t *testing.T) {
	commitErr := errors.New("commit failed")
	d := &recDriver{affected: 1, commitErr: commitErr}
	r := repo.NewOrderRepo(openDB(t, d))

	if err := r.Apply(context.Background(), transferPlan(r)); !errors.Is(err, commitErr) {
		t.Fatalf("expected commit error, got %v", err)
	}
}

func TestApplyRollsBackOnPanic(t *testing.T) {
	d := &recDriver{affected: 1}
	r := repo.NewOrderRepo(openDB(t, d))
	plan := contracts.NewPlan().Add(contracts.Mutation{Query: "UPDATE orders PANIC"})

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic must propagate")
			}
		}()
		_ = r.Apply(context.Background(), plan)
	}()
	if got := strings.Join(d.log, " "); got != "BEGIN UPDATE ROLLBACK" {
		t.Fatalf("expected rollback, got %s", got)
	}
}

func TestRetrieveMapsRow(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	d := &recDriver{row: []driver.Value{"o1", "c1", "CONFIRMED", int64(1999), int64(7), created}}
	r := repo.NewOrderRepo(openDB(t, d))

	o, err := r.Retrieve(context.Background(), "o1")
	if err != nil {
		t.Fatal(err)
	}
	want := domain.Order{ID: "o1", CustomerID: "c1", Status: domain.StatusConfirmed, Total: 1999, Version: 7, CreatedAt: created}
	if *o != want {
		t.Fatalf("got %+v, want %+v", *o, want)
	}
}

func TestRetrieveNotFound(t *testing.T) {
	r := repo.NewOrderRepo(openDB(t, &recDriver{}))

	if _, err := r.Retrieve(context.Background(), "nope"); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("expected ErrOrderNotFound, got %v", err)
	}
}
