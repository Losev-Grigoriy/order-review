package transfer_order_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Losev-Grigoriy/order-review/contracts"
	"github.com/Losev-Grigoriy/order-review/domain"
	"github.com/Losev-Grigoriy/order-review/internal/fake"
	"github.com/Losev-Grigoriy/order-review/usecases/transfer_order"
)

func newRepo(st domain.Status) *fake.Repo {
	return fake.NewRepo(domain.Order{ID: "o1", CustomerID: "c1", Status: st})
}

// assertUntouched checks that nothing was committed.
func assertUntouched(t *testing.T, repo *fake.Repo) {
	t.Helper()
	got, _ := repo.Order("o1")
	if got.CustomerID != "c1" || got.Version != 0 || repo.Applied() != 0 || len(repo.Audit()) != 0 {
		t.Fatalf("nothing must be written, got order %+v, audit %v, applied %d", got, repo.Audit(), repo.Applied())
	}
}

func TestTransferIsAtomicWhenAuditFails(t *testing.T) {
	repo := newRepo(domain.StatusConfirmed)
	auditErr := errors.New("audit insert failed")
	repo.FailOn(func(m contracts.Mutation) error {
		if m.Query == "audit" {
			return auditErr
		}
		return nil
	})

	err := transfer_order.New(repo, repo).Execute(context.Background(), "o1", "c2")
	if !errors.Is(err, auditErr) {
		t.Fatalf("expected audit error, got %v", err)
	}
	assertUntouched(t, repo)
}

func TestTransferWritesOrderAndAudit(t *testing.T) {
	repo := newRepo(domain.StatusConfirmed)

	if err := transfer_order.New(repo, repo).Execute(context.Background(), "o1", "c2"); err != nil {
		t.Fatal(err)
	}
	got, _ := repo.Order("o1")
	audit := repo.Audit()
	if got.CustomerID != "c2" || got.Version != 1 || len(audit) != 1 {
		t.Fatalf("unexpected state: %+v %+v", got, audit)
	}
	if want := "from=c1 to=c2"; audit[0].Details != want || audit[0].Action != domain.AuditTransferred {
		t.Fatalf("unexpected audit entry: %+v", audit[0])
	}
}

func TestTransferRejectsInvalidCustomer(t *testing.T) {
	for _, c := range []string{"", "c1"} {
		repo := newRepo(domain.StatusConfirmed)

		err := transfer_order.New(repo, repo).Execute(context.Background(), "o1", c)
		if !errors.Is(err, domain.ErrInvalidCustomer) {
			t.Fatalf("customer %q: expected ErrInvalidCustomer, got %v", c, err)
		}
		assertUntouched(t, repo)
	}
}

func TestTransferRejectsFinalStatus(t *testing.T) {
	for _, st := range []domain.Status{domain.StatusCompleted, domain.StatusCancelled} {
		repo := newRepo(st)

		err := transfer_order.New(repo, repo).Execute(context.Background(), "o1", "c2")
		if !errors.Is(err, domain.ErrInvalidTransition) {
			t.Fatalf("%s: expected ErrInvalidTransition, got %v", st, err)
		}
		assertUntouched(t, repo)
	}
}

func TestTransferMissingOrder(t *testing.T) {
	repo := fake.NewRepo()

	err := transfer_order.New(repo, repo).Execute(context.Background(), "o1", "c2")
	if !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("expected ErrOrderNotFound, got %v", err)
	}
}

func TestTransferDetectsConcurrentModification(t *testing.T) {
	repo := newRepo(domain.StatusConfirmed)
	// Another transfer to c3 commits between Retrieve and Apply.
	racy := &bumpingRepo{Repo: repo, change: func(o *domain.Order) { o.CustomerID = "c3" }}

	err := transfer_order.New(racy, repo).Execute(context.Background(), "o1", "c2")
	if !errors.Is(err, domain.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification, got %v", err)
	}
	if got, _ := repo.Order("o1"); got.CustomerID != "c3" || len(repo.Audit()) != 0 {
		t.Fatalf("the other transfer must survive and no audit row may be added, got %+v", got)
	}
}

func TestNewPanicsOnNilDependency(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	transfer_order.New(nil, nil)
}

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
