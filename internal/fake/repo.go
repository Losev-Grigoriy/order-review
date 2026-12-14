// Package fake is an in-memory OrderRepository and PlanExecutor for use case
// tests. Apply works on a copy and swaps it in only when every mutation
// succeeds, like a transaction.
package fake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
)

type Repo struct {
	mu      sync.Mutex
	orders  map[string]domain.Order
	audit   []domain.AuditEntry
	applied int
	failOn  func(m contracts.Mutation) error
}

func NewRepo(orders ...domain.Order) *Repo {
	r := &Repo{orders: map[string]domain.Order{}}
	for _, o := range orders {
		r.orders[o.ID] = o
	}
	return r
}

// FailOn makes Apply fail when f returns an error for a mutation.
func (r *Repo) FailOn(f func(m contracts.Mutation) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failOn = f
}

func (r *Repo) Order(id string) (domain.Order, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.orders[id]
	return o, ok
}

func (r *Repo) Audit() []domain.AuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.AuditEntry(nil), r.audit...)
}

// Applied is the number of committed plans.
func (r *Repo) Applied() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applied
}

// Bump changes a stored order as if another writer had committed in between.
func (r *Repo) Bump(id string, change func(*domain.Order)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := r.orders[id]
	change(&o)
	o.Version++
	r.orders[id] = o
}

func (r *Repo) Retrieve(ctx context.Context, id string) (*domain.Order, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("retrieve: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.orders[id]
	if !ok {
		return nil, fmt.Errorf("retrieve: %w", domain.ErrOrderNotFound)
	}
	return &o, nil
}

type updateArg struct{ order domain.Order }
type auditArg struct{ entry domain.AuditEntry }

// The mutations carry the same ExpectedRows and OnMismatch as repo.OrderRepo.
func (r *Repo) UpdateMutation(o *domain.Order) contracts.Mutation {
	return contracts.Mutation{
		Query:        "update",
		Args:         []any{updateArg{*o}},
		ExpectedRows: 1,
		OnMismatch:   fmt.Errorf("update: %w", domain.ErrConcurrentModification),
	}
}

func (r *Repo) AuditMutation(e domain.AuditEntry) contracts.Mutation {
	return contracts.Mutation{Query: "audit", Args: []any{auditArg{e}}, ExpectedRows: 1}
}

func (r *Repo) Apply(ctx context.Context, plan *contracts.Plan) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	orders := make(map[string]domain.Order, len(r.orders))
	for k, v := range r.orders {
		orders[k] = v
	}
	audit := append([]domain.AuditEntry(nil), r.audit...)

	for i, m := range plan.Mutations() {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("mutation %d: %w", i, err)
		}
		if r.failOn != nil {
			if err := r.failOn(m); err != nil {
				return err
			}
		}
		if len(m.Args) != 1 {
			return fmt.Errorf("mutation %d: expected 1 arg, got %d", i, len(m.Args))
		}

		var affected int64
		switch a := m.Args[0].(type) {
		case updateArg:
			if cur, ok := orders[a.order.ID]; ok && cur.Version == a.order.Version {
				a.order.Version++
				orders[a.order.ID] = a.order
				affected = 1
			}
		case auditArg:
			audit = append(audit, a.entry)
			affected = 1
		default:
			return errors.New("unknown mutation")
		}

		if m.ExpectedRows > 0 && affected != m.ExpectedRows {
			if m.OnMismatch != nil {
				return m.OnMismatch
			}
			return fmt.Errorf("mutation %d: expected %d rows, got %d", i, m.ExpectedRows, affected)
		}
	}

	r.orders, r.audit = orders, audit
	r.applied++
	return nil
}
