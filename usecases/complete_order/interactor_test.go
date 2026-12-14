package complete_order_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
	"github.com/Losev-Grigoriy/order-review/internal/fake"
	"github.com/Losev-Grigoriy/order-review/usecases/complete_order"
)

func TestCompleteConfirmedOrder(t *testing.T) {
	repo := fake.NewRepo(domain.Order{ID: "o1", Status: domain.StatusConfirmed})

	if err := complete_order.New(repo, repo).Execute(context.Background(), "o1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Order("o1"); got.Status != domain.StatusCompleted || got.Version != 1 {
		t.Fatalf("unexpected state: %+v", got)
	}
}

func TestCompleteRejectsInvalidTransition(t *testing.T) {
	for _, st := range []domain.Status{domain.StatusPending, domain.StatusCompleted, domain.StatusCancelled} {
		repo := fake.NewRepo(domain.Order{ID: "o1", Status: st})

		err := complete_order.New(repo, repo).Execute(context.Background(), "o1")
		if !errors.Is(err, domain.ErrInvalidTransition) {
			t.Fatalf("%s: expected ErrInvalidTransition, got %v", st, err)
		}
		if got, _ := repo.Order("o1"); repo.Applied() != 0 || got.Status != st {
			t.Fatalf("%s: nothing must be written, got %+v", st, got)
		}
	}
}

func TestCompleteMissingOrder(t *testing.T) {
	repo := fake.NewRepo()

	err := complete_order.New(repo, repo).Execute(context.Background(), "nope")
	if !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("expected ErrOrderNotFound, got %v", err)
	}
}

func TestCompleteDetectsConcurrentModification(t *testing.T) {
	repo := fake.NewRepo(domain.Order{ID: "o1", Status: domain.StatusConfirmed})
	// Another writer cancels the order between Retrieve and Apply.
	racy := &bumpingRepo{Repo: repo, change: func(o *domain.Order) { o.Status = domain.StatusCancelled }}

	err := complete_order.New(racy, repo).Execute(context.Background(), "o1")
	if !errors.Is(err, domain.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification, got %v", err)
	}
	if got, _ := repo.Order("o1"); got.Status != domain.StatusCancelled {
		t.Fatalf("the other writer's change must survive, got %s", got.Status)
	}
}

func TestCompleteReturnsApplyError(t *testing.T) {
	repo := fake.NewRepo(domain.Order{ID: "o1", Status: domain.StatusConfirmed})
	dbErr := errors.New("connection reset")
	repo.FailOn(func(contracts.Mutation) error { return dbErr })

	err := complete_order.New(repo, repo).Execute(context.Background(), "o1")
	if !errors.Is(err, dbErr) {
		t.Fatalf("expected the apply error, got %v", err)
	}
	if got, _ := repo.Order("o1"); got.Status != domain.StatusConfirmed || got.Version != 0 {
		t.Fatalf("nothing must be written, got %+v", got)
	}
}

func TestNewPanicsOnNilDependency(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	complete_order.New(nil, nil)
}

// bumpingRepo lets another writer commit right after the order is read.
type bumpingRepo struct {
	*fake.Repo
	change func(*domain.Order)
}

func (b *bumpingRepo) Retrieve(ctx context.Context, id string) (*domain.Order, error) {
	o, err := b.Repo.Retrieve(ctx, id)
	if err == nil {
		b.Repo.Bump(id, b.change)
	}
	return o, err
}
