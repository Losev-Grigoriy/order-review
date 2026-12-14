package bulk_complete

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Losev-Grigoriy/order-review/contracts"
)

const defaultConcurrency = 8

type Interactor struct {
	repo        contracts.OrderRepository
	executor    contracts.PlanExecutor
	concurrency int
}

// New panics on a nil dependency, so a wiring mistake fails at startup and
// not on the first request. concurrency <= 0 means the default.
func New(repo contracts.OrderRepository, executor contracts.PlanExecutor, concurrency int) *Interactor {
	if repo == nil || executor == nil {
		panic("bulk_complete.New: nil dependency")
	}
	return &Interactor{repo: repo, executor: executor, concurrency: concurrency}
}

// OrderError ties an error to the order it belongs to. The result of Execute
// joins one OrderError per failed order; use errors.Is for a kind of failure
// and FailedOrders for the list of IDs.
type OrderError struct {
	OrderID string
	Err     error
}

func (e *OrderError) Error() string { return fmt.Sprintf("order %s: %v", e.OrderID, e.Err) }

func (e *OrderError) Unwrap() error { return e.Err }

// InterruptedError reports the orders that were never started because the
// context was cancelled.
type InterruptedError struct {
	Skipped []string
	Err     error
}

func (e *InterruptedError) Error() string {
	return fmt.Sprintf("bulk complete interrupted, %d orders not started: %v", len(e.Skipped), e.Err)
}

func (e *InterruptedError) Unwrap() error { return e.Err }

// FailedOrders returns the IDs of every order that failed, taken from an
// error returned by Execute.
func FailedOrders(err error) []string {
	var ids []string
	var walk func(error)
	walk = func(err error) {
		var oe *OrderError
		switch e := err.(type) {
		case nil:
		case interface{ Unwrap() []error }:
			for _, inner := range e.Unwrap() {
				walk(inner)
			}
		default:
			if errors.As(e, &oe) {
				ids = append(ids, oe.OrderID)
			}
		}
	}
	walk(err)
	return ids
}

func (uc *Interactor) Execute(ctx context.Context, orderIDs []string) error {
	ids := unique(orderIDs)
	limit := uc.concurrency
	if limit <= 0 {
		limit = defaultConcurrency
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex // guards errs; goroutines write it concurrently
		errs []error
		sem  = make(chan struct{}, limit)
	)

	addErr := func(id string, err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, &OrderError{OrderID: id, Err: err})
	}

	started := 0
loop:
	for _, id := range ids {
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		// select picks randomly when both cases are ready, so a slot can be
		// acquired after ctx is already done. Re-check before starting work.
		if ctx.Err() != nil {
			<-sem
			break
		}

		started++
		wg.Add(1)
		go func(orderID string) {
			defer wg.Done()
			defer func() { <-sem }()
			// A panic in one order must not crash the whole process.
			defer func() {
				if p := recover(); p != nil {
					addErr(orderID, fmt.Errorf("panic: %v", p))
				}
			}()

			if err := uc.completeOne(ctx, orderID); err != nil {
				addErr(orderID, err)
			}
		}(id)
	}

	wg.Wait()

	// Every goroutine has finished, so errs is no longer shared. Report the
	// interruption only when some orders were really skipped.
	if started < len(ids) {
		errs = append(errs, &InterruptedError{Skipped: ids[started:], Err: ctx.Err()})
	}
	return errors.Join(errs...)
}

func (uc *Interactor) completeOne(ctx context.Context, orderID string) error {
	order, err := uc.repo.Retrieve(ctx, orderID)
	if err != nil {
		return err
	}
	if err := order.Complete(); err != nil {
		return err
	}
	if err := uc.executor.Apply(ctx, contracts.NewPlan().Add(uc.repo.UpdateMutation(order))); err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	return nil
}

// unique drops repeated IDs, keeping the first occurrence. Two goroutines on
// the same order would race each other and one would fail at random.
func unique(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
