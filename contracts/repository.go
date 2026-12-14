package contracts

import (
	"context"

	"github.com/Losev-Grigoriy/order-review/domain"
)

// Mutation is one write built by a repository and run later by a PlanExecutor.
// Query and Args are opaque to use cases: only the executor of the same
// storage reads them.
type Mutation struct {
	Query string
	Args  []any
	// ExpectedRows is the number of rows the write must affect. Zero means
	// "do not check".
	ExpectedRows int64
	// OnMismatch is returned when ExpectedRows does not match.
	OnMismatch error
}

type Plan struct {
	mutations []Mutation
}

func NewPlan() *Plan { return &Plan{} }

func (p *Plan) Add(m ...Mutation) *Plan {
	p.mutations = append(p.mutations, m...)
	return p
}

func (p *Plan) Mutations() []Mutation {
	out := make([]Mutation, len(p.mutations))
	copy(out, p.mutations)
	return out
}

func (p *Plan) Empty() bool { return len(p.mutations) == 0 }

type OrderRepository interface {
	Retrieve(ctx context.Context, id string) (*domain.Order, error)
	UpdateMutation(order *domain.Order) Mutation
	AuditMutation(entry domain.AuditEntry) Mutation
}

// PlanExecutor runs every mutation of a plan in one transaction: all of them
// are committed, or none.
type PlanExecutor interface {
	Apply(ctx context.Context, plan *Plan) error
}
