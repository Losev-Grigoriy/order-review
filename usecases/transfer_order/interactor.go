package transfer_order

import (
	"context"
	"fmt"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
)

type Interactor struct {
	repo     contracts.OrderRepository
	executor contracts.PlanExecutor
}

// New panics on a nil dependency, so a wiring mistake fails at startup and
// not on the first request.
func New(repo contracts.OrderRepository, executor contracts.PlanExecutor) *Interactor {
	if repo == nil || executor == nil {
		panic("transfer_order.New: nil dependency")
	}
	return &Interactor{repo: repo, executor: executor}
}

func (uc *Interactor) Execute(ctx context.Context, orderID, newCustomerID string) error {
	order, err := uc.repo.Retrieve(ctx, orderID)
	if err != nil {
		return fmt.Errorf("transfer order %s: %w", orderID, err)
	}

	previousCustomerID := order.CustomerID
	if err := order.Transfer(newCustomerID); err != nil {
		return fmt.Errorf("transfer order %s: %w", orderID, err)
	}

	plan := contracts.NewPlan().Add(
		uc.repo.UpdateMutation(order),
		uc.repo.AuditMutation(domain.AuditEntry{
			OrderID: orderID,
			Action:  domain.AuditTransferred,
			Details: fmt.Sprintf("from=%s to=%s", previousCustomerID, newCustomerID),
		}),
	)

	if err := uc.executor.Apply(ctx, plan); err != nil {
		return fmt.Errorf("transfer order %s: apply: %w", orderID, err)
	}
	return nil
}
