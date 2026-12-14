package complete_order

import (
	"context"
	"fmt"

	"github.com/Losev-Grigoriy/order-review/contracts"
)

type Interactor struct {
	repo     contracts.OrderRepository
	executor contracts.PlanExecutor
}

// New panics on a nil dependency, so a wiring mistake fails at startup and
// not on the first request.
func New(repo contracts.OrderRepository, executor contracts.PlanExecutor) *Interactor {
	if repo == nil || executor == nil {
		panic("complete_order.New: nil dependency")
	}
	return &Interactor{repo: repo, executor: executor}
}

func (uc *Interactor) Execute(ctx context.Context, orderID string) error {
	order, err := uc.repo.Retrieve(ctx, orderID)
	if err != nil {
		return fmt.Errorf("complete order %s: %w", orderID, err)
	}

	if err := order.Complete(); err != nil {
		return fmt.Errorf("complete order %s: %w", orderID, err)
	}

	plan := contracts.NewPlan().Add(uc.repo.UpdateMutation(order))
	if err := uc.executor.Apply(ctx, plan); err != nil {
		return fmt.Errorf("complete order %s: apply: %w", orderID, err)
	}
	return nil
}
