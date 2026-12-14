package domain_test

import (
	"errors"
	"testing"

	"github.com/Losev-Grigoriy/order-review/domain"
)

func TestCompleteRequiresConfirmed(t *testing.T) {
	for _, st := range []domain.Status{domain.StatusPending, domain.StatusCompleted, domain.StatusCancelled} {
		o := domain.Order{ID: "o1", Status: st}

		err := o.Complete()

		var te *domain.TransitionError
		if !errors.As(err, &te) || !errors.Is(err, domain.ErrInvalidTransition) {
			t.Fatalf("%s: expected TransitionError, got %v", st, err)
		}
		if te.OrderID != "o1" || te.Action != "complete" || te.Status != st {
			t.Fatalf("%s: unexpected fields %+v", st, te)
		}
		if o.Status != st {
			t.Fatalf("%s: status must not change on error, got %s", st, o.Status)
		}
	}
}

func TestCompleteFromConfirmed(t *testing.T) {
	o := domain.Order{ID: "o1", Status: domain.StatusConfirmed}
	if err := o.Complete(); err != nil {
		t.Fatal(err)
	}
	if o.Status != domain.StatusCompleted {
		t.Fatalf("got %s", o.Status)
	}
}

func TestTransitionErrorMessage(t *testing.T) {
	err := &domain.TransitionError{OrderID: "o1", Action: "complete", Status: domain.StatusPending}
	if got, want := err.Error(), "cannot complete in status PENDING"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTransfer(t *testing.T) {
	for _, st := range []domain.Status{domain.StatusPending, domain.StatusConfirmed} {
		o := domain.Order{ID: "o1", CustomerID: "c1", Status: st}
		if err := o.Transfer("c2"); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
		if o.CustomerID != "c2" || o.Status != st {
			t.Fatalf("%s: unexpected state %+v", st, o)
		}
	}
}

func TestTransferRejectsFinalStatuses(t *testing.T) {
	for _, st := range []domain.Status{domain.StatusCompleted, domain.StatusCancelled} {
		// The same customer too: a finished order reports the status, not the customer.
		for _, c := range []string{"c2", "c1"} {
			o := domain.Order{ID: "o1", CustomerID: "c1", Status: st}

			err := o.Transfer(c)

			var te *domain.TransitionError
			if !errors.As(err, &te) || !errors.Is(err, domain.ErrInvalidTransition) {
				t.Fatalf("%s to %s: expected TransitionError, got %v", st, c, err)
			}
			if o.CustomerID != "c1" {
				t.Fatalf("%s: customer must not change on error, got %s", st, o.CustomerID)
			}
		}
	}
}

func TestTransferRejectsSameOrEmptyCustomer(t *testing.T) {
	for _, c := range []string{"", "c1"} {
		o := domain.Order{ID: "o1", CustomerID: "c1", Status: domain.StatusConfirmed}
		if err := o.Transfer(c); !errors.Is(err, domain.ErrInvalidCustomer) {
			t.Fatalf("customer %q: expected ErrInvalidCustomer, got %v", c, err)
		}
		if o.CustomerID != "c1" {
			t.Fatalf("customer %q: must not change on error, got %s", c, o.CustomerID)
		}
	}
}
