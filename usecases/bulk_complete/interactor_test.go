package bulk_complete_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
	"github.com/Losev-Grigoriy/order-review/internal/fake"
	"github.com/Losev-Grigoriy/order-review/usecases/bulk_complete"
)

func confirmed(n int) (*fake.Repo, []string) {
	var orders []domain.Order
	var ids []string
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("o%d", i)
		orders = append(orders, domain.Order{ID: id, Status: domain.StatusConfirmed})
		ids = append(ids, id)
	}
	return fake.NewRepo(orders...), ids
}

func TestBulkCompleteCollectsAllErrors(t *testing.T) {
	var orders []domain.Order
	var ids, wantFailed []string
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("o%d", i)
		status := domain.StatusConfirmed
		if i%10 == 0 {
			status = domain.StatusPending
			wantFailed = append(wantFailed, id)
		}
		orders = append(orders, domain.Order{ID: id, Status: status})
		ids = append(ids, id)
	}
	ids = append(ids, "missing")
	wantFailed = append(wantFailed, "missing")
	repo := fake.NewRepo(orders...)

	err := bulk_complete.New(repo, repo, 16).Execute(context.Background(), ids)

	if !errors.Is(err, domain.ErrInvalidTransition) || !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("expected both error kinds, got %v", err)
	}
	failed := bulk_complete.FailedOrders(err)
	slices.Sort(failed)
	slices.Sort(wantFailed)
	if !slices.Equal(failed, wantFailed) {
		t.Fatalf("failed orders: got %v, want %v", failed, wantFailed)
	}
	if repo.Applied() != 180 {
		t.Fatalf("expected 180 completed orders, got %d", repo.Applied())
	}
}

func TestBulkCompleteRespectsConcurrencyLimit(t *testing.T) {
	repo, ids := confirmed(100)
	counting := &countingRepo{Repo: repo}

	if err := bulk_complete.New(counting, repo, 4).Execute(context.Background(), ids); err != nil {
		t.Fatal(err)
	}
	if peak := counting.peak.Load(); peak > 4 || peak < 2 {
		t.Fatalf("expected between 2 and 4 orders in flight, got %d", peak)
	}
	if repo.Applied() != 100 {
		t.Fatalf("expected 100 completed orders, got %d", repo.Applied())
	}
}

func TestBulkCompleteStopsOnCancelledContext(t *testing.T) {
	repo := fake.NewRepo(domain.Order{ID: "o1", Status: domain.StatusConfirmed})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < 100; i++ { // select is random: repeat to catch a slot taken after cancel
		err := bulk_complete.New(repo, repo, 1).Execute(ctx, []string{"o1"})
		var ie *bulk_complete.InterruptedError
		if !errors.Is(err, context.Canceled) || !errors.As(err, &ie) || len(ie.Skipped) != 1 {
			t.Fatalf("expected InterruptedError with 1 skipped order, got %v", err)
		}
	}
	if repo.Applied() != 0 {
		t.Fatalf("no order may be completed after cancellation, got %d", repo.Applied())
	}
}

func TestBulkCompleteCancelledMidway(t *testing.T) {
	repo, ids := confirmed(50)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelling := &countingRepo{Repo: repo, onRetrieve: func(n int64) {
		if n == 5 {
			cancel()
		}
	}}

	err := bulk_complete.New(cancelling, repo, 1).Execute(ctx, ids)

	var ie *bulk_complete.InterruptedError
	if !errors.As(err, &ie) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected InterruptedError, got %v", err)
	}
	started := int(cancelling.calls.Load())
	if started+len(ie.Skipped) != len(ids) {
		t.Fatalf("started %d + skipped %d must cover all %d orders", started, len(ie.Skipped), len(ids))
	}
	if started > 6 {
		t.Fatalf("work kept starting after cancel: %d orders started", started)
	}
}

func TestBulkCompleteNoFalseInterruption(t *testing.T) {
	repo, ids := confirmed(3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The context is cancelled right after the last order is committed.
	exec := &cancellingExecutor{Repo: repo, after: 3, cancel: cancel}

	if err := bulk_complete.New(repo, exec, 2).Execute(ctx, ids); err != nil {
		t.Fatalf("every order completed, expected no error, got %v", err)
	}
	if repo.Applied() != 3 {
		t.Fatalf("expected 3 completed orders, got %d", repo.Applied())
	}
}

func TestBulkCompleteEmptyInput(t *testing.T) {
	repo := fake.NewRepo()
	if err := bulk_complete.New(repo, repo, 0).Execute(context.Background(), nil); err != nil {
		t.Fatalf("empty input must succeed, got %v", err)
	}
}

type cancellingExecutor struct {
	*fake.Repo
	after  int
	cancel context.CancelFunc
}

func (c *cancellingExecutor) Apply(ctx context.Context, plan *contracts.Plan) error {
	err := c.Repo.Apply(ctx, plan)
	if c.Repo.Applied() == c.after {
		c.cancel()
	}
	return err
}

func TestBulkCompleteDeduplicatesIDs(t *testing.T) {
	repo := fake.NewRepo(domain.Order{ID: "o1", Status: domain.StatusConfirmed})

	if err := bulk_complete.New(repo, repo, 4).Execute(context.Background(), []string{"o1", "o1", "o1"}); err != nil {
		t.Fatalf("duplicates must not fail, got %v", err)
	}
	if repo.Applied() != 1 {
		t.Fatalf("expected 1 apply, got %d", repo.Applied())
	}
}

func TestBulkCompleteRecoversPanic(t *testing.T) {
	repo, ids := confirmed(3)
	panicking := &countingRepo{Repo: repo, panicOn: "o1"}

	err := bulk_complete.New(panicking, repo, 2).Execute(context.Background(), ids)

	if got := bulk_complete.FailedOrders(err); !slices.Equal(got, []string{"o1"}) {
		t.Fatalf("expected only o1 to fail, got %v (%v)", got, err)
	}
	if repo.Applied() != 2 {
		t.Fatalf("expected 2 completed orders, got %d", repo.Applied())
	}
}

// countingRepo measures how many Retrieve calls run at the same time.
type countingRepo struct {
	*fake.Repo
	inFlight   atomic.Int64
	peak       atomic.Int64
	calls      atomic.Int64
	onRetrieve func(n int64)
	panicOn    string
}

func (c *countingRepo) Retrieve(ctx context.Context, id string) (*domain.Order, error) {
	n := c.calls.Add(1)
	if c.onRetrieve != nil {
		c.onRetrieve(n)
	}
	if id == c.panicOn {
		panic("boom")
	}
	cur := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		p := c.peak.Load()
		if cur <= p || c.peak.CompareAndSwap(p, cur) {
			break
		}
	}
	time.Sleep(time.Millisecond)
	return c.Repo.Retrieve(ctx, id)
}
