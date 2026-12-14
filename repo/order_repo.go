package repo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
)

type OrderRepo struct {
	db *sql.DB
}

var (
	_ contracts.OrderRepository = (*OrderRepo)(nil)
	_ contracts.PlanExecutor    = (*OrderRepo)(nil)
)

func NewOrderRepo(db *sql.DB) *OrderRepo {
	return &OrderRepo{db: db}
}

func (r *OrderRepo) Retrieve(ctx context.Context, id string) (*domain.Order, error) {
	const q = `SELECT id, customer_id, status, total_cents, version, created_at FROM orders WHERE id = $1`

	var o domain.Order
	err := r.db.QueryRowContext(ctx, q, id).Scan(
		&o.ID, &o.CustomerID, &o.Status, &o.Total, &o.Version, &o.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("retrieve: %w", domain.ErrOrderNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("retrieve: %w", err)
	}
	return &o, nil
}

func (r *OrderRepo) UpdateMutation(o *domain.Order) contracts.Mutation {
	return contracts.Mutation{
		Query: `UPDATE orders
			SET status = $1, customer_id = $2, total_cents = $3, version = version + 1
			WHERE id = $4 AND version = $5`,
		Args:         []any{string(o.Status), o.CustomerID, int64(o.Total), o.ID, o.Version},
		ExpectedRows: 1,
		OnMismatch:   fmt.Errorf("update: %w", domain.ErrConcurrentModification),
	}
}

func (r *OrderRepo) AuditMutation(e domain.AuditEntry) contracts.Mutation {
	return contracts.Mutation{
		Query:        `INSERT INTO order_audit_log (order_id, action, details, created_at) VALUES ($1, $2, $3, NOW())`,
		Args:         []any{e.OrderID, string(e.Action), e.Details},
		ExpectedRows: 1,
	}
}

func (r *OrderRepo) Apply(ctx context.Context, plan *contracts.Plan) (err error) {
	if plan == nil || plan.Empty() {
		return nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				err = errors.Join(err, fmt.Errorf("rollback: %w", rbErr))
			}
		}
	}()

	for i, m := range plan.Mutations() {
		res, execErr := tx.ExecContext(ctx, m.Query, m.Args...)
		if execErr != nil {
			return fmt.Errorf("mutation %d: %w", i, execErr)
		}
		if m.ExpectedRows > 0 {
			n, raErr := res.RowsAffected()
			if raErr != nil {
				return fmt.Errorf("mutation %d rows affected: %w", i, raErr)
			}
			if n != m.ExpectedRows {
				if m.OnMismatch != nil {
					return m.OnMismatch
				}
				return fmt.Errorf("mutation %d: expected %d rows, got %d", i, m.ExpectedRows, n)
			}
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
