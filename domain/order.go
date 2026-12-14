package domain

import (
	"errors"
	"fmt"
	"time"
)

type Status string

const (
	StatusPending   Status = "PENDING"
	StatusConfirmed Status = "CONFIRMED"
	StatusCompleted Status = "COMPLETED"
	StatusCancelled Status = "CANCELLED"
)

type Money int64

var (
	ErrOrderNotFound          = errors.New("order not found")
	ErrInvalidTransition      = errors.New("invalid status transition")
	ErrInvalidCustomer        = errors.New("invalid customer")
	ErrConcurrentModification = errors.New("order was modified concurrently")
)

// TransitionError reports an operation that is not allowed in the order's
// current status. The order ID is kept as a field; callers add it to the
// message when they wrap the error.
type TransitionError struct {
	OrderID string
	Action  string
	Status  Status
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("cannot %s in status %s", e.Action, e.Status)
}

func (e *TransitionError) Unwrap() error { return ErrInvalidTransition }

// Order fields are exported so the repository can map them. Status and
// CustomerID must change only through Complete and Transfer, which hold the
// invariants.
type Order struct {
	ID         string
	CustomerID string
	Status     Status
	Total      Money
	Version    int64
	CreatedAt  time.Time
}

// Complete moves a confirmed order to COMPLETED. It only changes in-memory
// state; the caller persists it through a Plan. On error the order is unchanged.
func (o *Order) Complete() error {
	if o.Status != StatusConfirmed {
		return &TransitionError{OrderID: o.ID, Action: "complete", Status: o.Status}
	}
	o.Status = StatusCompleted
	return nil
}

// Transfer moves the order to another customer. The status is checked first,
// so a finished order always reports a TransitionError, whatever the customer.
func (o *Order) Transfer(newCustomerID string) error {
	if o.Status == StatusCompleted || o.Status == StatusCancelled {
		return &TransitionError{OrderID: o.ID, Action: "transfer", Status: o.Status}
	}
	if newCustomerID == "" {
		return fmt.Errorf("empty customer id: %w", ErrInvalidCustomer)
	}
	if newCustomerID == o.CustomerID {
		return fmt.Errorf("already belongs to customer %s: %w", newCustomerID, ErrInvalidCustomer)
	}
	o.CustomerID = newCustomerID
	return nil
}

type AuditAction string

const AuditTransferred AuditAction = "TRANSFERRED"

type AuditEntry struct {
	OrderID string
	Action  AuditAction
	Details string
}
