# Answers

## Q1. What specific bug can occur when multiple goroutines write to `lastErr`?

It is a **data race on an interface value**, and its effect goes well beyond losing errors.

In Go, `error` is an interface made of **two machine words**: a pointer to the type information (itab) and a pointer to the data. Assigning to it is not atomic. When two goroutines write at the same time, the writes can interleave. One possible order (the real order is not defined, which is the point):

```
G1: write itab  = *pq.Error
G2: write itab  = *url.Error
G2: write data  = 0xB...   (points to url.Error)
G1: write data  = 0xA...   (points to pq.Error)
result: itab=*url.Error, data=pointer to pq.Error
```

This is a **torn interface value**. When the caller runs `err.Error()` or `errors.Is(err, ...)`, the `*url.Error` method runs on `pq.Error` memory. The realistic result is garbage text, a nil-pointer panic or a segfault. Because a racy program has no defined behaviour under the Go memory model, worse outcomes cannot be ruled out in principle, and the compiler may also reorder or cache these writes.

The panic makes it worse: it happens in the goroutine that reads the error, and nothing recovers it, so one bad bulk request **crashes the whole process**, not just itself.

Other effects:
- The returned error is non-deterministic: whichever write happened last wins, and every other failure disappears.
- The caller cannot tell which orders failed and which were completed. Some orders are completed and some are not, and there is no list to retry.
- `go test -race` fails, and the panic shows up only under production load, which makes it very hard to reproduce.

Fix (see `usecases/bulk_complete/interactor.go`): errors are appended to a slice under a `sync.Mutex`, each wrapped in `OrderError{OrderID, Err}`, and returned as `errors.Join(errs...)`. `errors.As` on a joined error finds only the first `OrderError`, so `FailedOrders(err)` walks the whole join and returns every failed ID. A semaphore limits concurrency so the DB is not flooded with connections, and each goroutine recovers from a panic and records it as that order's error.

## Q2. `Update` succeeds but `CreateAuditLog` fails

**State of the database:**
- `orders.customer_id` already equals `newCustomerID`. That statement ran in its own auto-commit and is **durably committed**.
- `order_audit_log` has **no row** for this transfer.
- The caller receives an error and believes the transfer failed, but it actually happened.

The order changed owner and nothing records it. Whether that is ever repaired depends on the caller. The original code has no "already transferred" check, so a retry with the same `newCustomerID` writes the same value again and then inserts the audit row; after a short outage this actually repairs the log. Without a retry, or if the audit keeps failing, the transfer stays unaudited. The opposite also happens: if the audit `INSERT` succeeds but the response is lost to a timeout, a retry adds a second audit row for a single transfer.

**Fix with the Plan pattern:**

1. The use case loads the order and calls the domain method `order.Transfer(newCustomerID)`. Invariants are checked in memory, and nothing is written.
2. The repository **does not write**. It **returns mutations**:
   - `repo.UpdateMutation(order)` gives `UPDATE orders ... WHERE id = $4 AND version = $5`, with `ExpectedRows = 1`
   - `repo.AuditMutation(entry)` gives `INSERT INTO order_audit_log ...`
3. The use case collects them into one plan:
   ```go
   plan := contracts.NewPlan().Add(
       uc.repo.UpdateMutation(order),
       uc.repo.AuditMutation(domain.AuditEntry{...}),
   )
   ```
4. `executor.Apply(ctx, plan)` runs `BEGIN`, executes every mutation, checks rows affected, and runs `COMMIT`. On **any** error it runs `ROLLBACK`.

Result: either both the order update and the audit row are persisted, or neither is. The optimistic-lock condition in the update also prevents a concurrent transfer or completion from being silently overwritten. The tests `TestTransferIsAtomicWhenAuditFails` (use case) and `TestApplyRollsBackWhenAuditFails` (real `Apply` against a recording driver) check this.

One case the plan does not cover: `COMMIT` succeeds but the response is lost. A retry then gets `ErrInvalidCustomer` ("already belongs to customer"), although the transfer happened. Making retries fully safe needs an idempotency key: a request ID sent by the client and stored with the audit row, so a repeated request returns the first result.

## Q3. Why is `Complete(ctx context.Context, db *sql.DB)` a violation? What is the correct signature?

The domain layer holds business rules and must be **pure**: no I/O, no infrastructure types, no knowledge of how or where data is stored. This signature breaks that in several ways:

- **Dependency direction.** The innermost layer (domain) imports `database/sql`, which belongs to the outermost layer. Dependencies must point inward.
- **Side effects in the entity.** The method changes state *and* writes to the DB, so the write cannot be combined with other writes in one transaction. It is the same anti-pattern as in `transfer_order`, where the repository writes each statement on its own.
- **State changes before the write.** `o.Status = "COMPLETED"` runs before `ExecContext`. If the write fails, the object in memory says `COMPLETED` while the DB still says `CONFIRMED`, and any caller that reuses the object (cache, retry, response) acts on a state that was never saved.
- **Logging in the entity.** `log.Printf("Order %s completed")` is another side effect, and it runs before the write, so the log claims success even when the update fails.
- **Testability.** Testing a one-line rule (`CONFIRMED` to `COMPLETED`) requires a real or mocked database.
- **Coupling to storage.** It assumes SQL, a specific table, a specific placeholder dialect (`?`) and a specific driver.
- **`context.Context` is not needed.** A pure state transition does no blocking work, cannot be cancelled and has no deadline. Context belongs to operations that perform I/O.

Correct signature:

```go
func (o *Order) Complete() error
```

It checks the invariant, changes in-memory state, and returns a typed error (`*TransitionError`, which unwraps to `ErrInvalidTransition`). On error the order is unchanged. Persistence goes through `repo.UpdateMutation(order)`, a `Plan` and `executor.Apply(ctx, plan)`, and `ctx` is used only there. Logging, if needed, happens in the use case after `Apply` succeeds. (Returning a new value or a domain event such as `OrderCompleted` instead of changing the receiver would also be pure; the mutating method is kept because it is simpler here.)

## Q4. `source, _ := uc.repo.Retrieve(ctx, req.FromAccountID)`: what else does ignoring the error hide?

Besides `source` being nil:

1. **Not found and infrastructure failure look the same.** "Account does not exist" (a client error, 404) and "DB is down, connection pool exhausted, query timed out" (a server error, 503) turn into the same silent path. Alerting and monitoring never see the outage.
2. **Context cancellation and deadline.** `context.Canceled` or `DeadlineExceeded` is swallowed. Further queries with the same `ctx` will fail too, but the use case keeps going: it does CPU work, calls other services, or writes through anything that does not use this `ctx` (another context, a queue, a cache), all for a client that already gave up. The final error, if any, then points at a later step instead of the cancellation.
3. **A zero-value or partial object instead of nil.** If `Retrieve` returns a value type, or a partly scanned struct on a scan error, `source` is **not nil**. It is an account with `ID = ""`, `Balance = 0`, or half-filled fields. The code then continues and **makes business decisions on bogus data**: debits from an empty account, transfers from or to an account with an empty ID, inserts a row with an empty ID, or overwrites real data with zero values. The result is silent data corruption, the worst possible outcome for money transfers.
4. **Business-rule errors are skipped.** If the repository or domain signals "account frozen", "access denied" or "soft-deleted" through an error, ignoring it skips those checks, which is a security and compliance hole.
5. **Concurrency and consistency errors.** Serialization failures, lock timeouts and deadlock-victim errors are lost, so the operation goes on with stale or invalid data instead of retrying.
6. **Wrong error later.** The failure surfaces somewhere else as an unrelated error (nil dereference, constraint violation, "insufficient funds" on a zero balance) and points to the wrong cause.
7. **No observability.** Nothing is logged or wrapped, so there is nothing to trace in production.

Correct form:

```go
source, err := uc.repo.Retrieve(ctx, req.FromAccountID)
if err != nil {
    return fmt.Errorf("transfer: load source account %s: %w", req.FromAccountID, err)
}
```
