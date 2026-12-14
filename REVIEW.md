# Code Review

Line numbers are counted from the first line (`package ...`) of each file as given in the PR. When an issue spans several files, each line reference is prefixed with the file's short name (`order.go`, `complete_order`, `bulk_complete`, `transfer_order`).

---

# Architecture Violations

## Issue 1: Domain depends on infrastructure (`database/sql`, `context`)
- File: `domain/order.go`
- Line: 4-5, 18
- Severity: CRITICAL
- Problem: The domain entity imports `database/sql` and `context`, and `Complete` takes `ctx context.Context, db *sql.DB`. The domain layer must be pure and must not know about storage, transport or cancellation. `*sql.DB` brings storage into the entity. `context.Context` is a separate problem: a state transition does no I/O, so it has nothing to cancel or time out. Cancellation is the use case's concern.
- Impact: Business rules cannot be unit-tested without a database. The domain is tied to a specific driver and SQL dialect. Every layer can now reach the DB through the entity, so the layering is gone.
- Fix: `func (o *Order) Complete() error`. It only validates the transition and changes in-memory state. Persistence moves to the repository.

## Issue 2: Domain performs persistence (I/O inside an entity method)
- File: `domain/order.go`
- Line: 26-27
- Severity: CRITICAL
- Problem: `Complete` runs `UPDATE orders ...` itself. A state transition and a side effect are combined in one method.
- Impact: The use case cannot put this write into a transaction together with other writes. The entity cannot be reused in a batch or plan, and the write cannot be retried or composed.
- Fix: The repository returns a mutation (`UpdateMutation(order)`). The use case adds it to a `Plan`, and the plan is applied atomically by `PlanExecutor.Apply`.

## Issue 3: Logging inside the domain
- File: `domain/order.go`
- Line: 6, 24
- Severity: WARNING
- Problem: `log.Printf` in an entity is a side effect. It also logs "completed" **before** the DB write, so the log says "completed" even when the update fails.
- Impact: Misleading logs. A global logger is hard-wired into the domain.
- Fix: Remove it from the domain. Log in the use case or delivery layer after a successful `Apply`.

## Issue 4: Use cases depend on a concrete repository instead of a contract
- File: `usecases/complete_order/interactor.go`, `usecases/bulk_complete/interactor.go`, `usecases/transfer_order/interactor.go`
- Line: complete_order:6, 10; bulk_complete:9; transfer_order:6
- Severity: CRITICAL
- Problem: `repo *repo.OrderRepo` is a concrete infrastructure type, and `complete_order` imports the infrastructure package `internal/app/order/repo` directly. Use cases must depend on interfaces declared in `contracts`.
- Impact: Use cases cannot be tested with fakes. The dependency direction is inverted: application code depends on infrastructure.
- Fix: `contracts.OrderRepository` and `contracts.PlanExecutor` interfaces, injected through `New(...)` constructors.

## Issue 5: Repository leaks the raw DB handle (`uc.repo.DB()`)
- File: `usecases/complete_order/interactor.go`, `usecases/bulk_complete/interactor.go`
- Line: complete_order:19; bulk_complete:27
- Severity: CRITICAL
- Problem: The repository exposes `*sql.DB`, and the use case passes it into the domain.
- Impact: Any layer can run arbitrary SQL and bypass the repository: no mapping, no error translation, no transactions.
- Fix: Remove `DB()`. Only the repository and executor touch `*sql.DB`.

## Issue 6: Repository executes writes instead of returning mutations
- File: `usecases/transfer_order/interactor.go`
- Line: 17, 21
- Severity: CRITICAL
- Problem: `repo.Update` and `repo.CreateAuditLog` each write immediately and independently. By the architecture rule, the repository builds mutations and the use case decides how they are applied. `complete_order` and `bulk_complete` break the same rule in another way: the write happens inside `order.Complete(ctx, uc.repo.DB())` (Issues 2 and 5).
- Impact: Writes cannot be grouped into one transaction (see Issue 12).
- Fix: `UpdateMutation(order)` and `AuditMutation(entry)` return `contracts.Mutation`, and `PlanExecutor.Apply` runs a plan in one transaction.

## Issue 7: Use case mutates the entity directly and bypasses domain invariants
- File: `usecases/transfer_order/interactor.go`
- Line: 15
- Severity: WARNING
- Problem: `order.CustomerID = newCustomerID` has no validation. An empty ID, the same customer, or a completed or cancelled order are all accepted.
- Impact: Invalid data is persisted. The business rule for transfers is scattered across use cases.
- Fix: Domain method `order.Transfer(newCustomerID) error`, which enforces the invariants.

---

# Concurrency Bugs

## Issue 8: Data race on `lastErr`
- File: `usecases/bulk_complete/interactor.go`
- Line: 14, 23, 28
- Severity: CRITICAL
- Problem: Many goroutines write the shared variable `lastErr` with no synchronization. This is a data race by the Go memory model.
- Impact: `error` is an interface, which is two machine words (type pointer and data pointer), and the write is not atomic. Concurrent writes can interleave and produce a **torn value**: the itab of one error with the data pointer of another. Calling `err.Error()` on it calls a method of type A on memory of type B. The result is garbage, a panic or a segfault. In addition, all errors but one are silently lost, the result is non-deterministic, and `go test -race` fails.
- Fix: Errors are collected into a slice under a `sync.Mutex`, wrapped in `OrderError{OrderID, Err}`, and returned via `errors.Join`. `FailedOrders(err)` gives the caller the IDs to retry. Each goroutine also recovers from a panic and records it as that order's error: in the original code a panic in any goroutine kills the whole process, not just the request.

## Issue 9: Unbounded goroutine fan-out
- File: `usecases/bulk_complete/interactor.go`
- Line: 16-18
- Severity: CRITICAL
- Problem: One goroutine per order ID, with no limit.
- Impact: A request with 10,000 IDs starts 10,000 goroutines that all hit the DB at once. `database/sql` has no limit on open connections by default (`MaxOpenConns = 0`), so the service tries to open thousands of connections and runs into the server's `max_connections`. The DB rejects new connections with "too many clients" for every service that uses it, not only this one. If a limit is set with `SetMaxOpenConns`, the goroutines queue for the pool instead and starve other endpoints of this service.
- Fix: A semaphore (buffered channel) limits concurrency (configurable, default 8).

## Issue 10: Context cancellation ignored when scheduling work
- File: `usecases/bulk_complete/interactor.go`
- Line: 16-31
- Severity: WARNING
- Problem: The loop starts every goroutine at once and never looks at `ctx`. `ctx` is passed to `Retrieve` and `ExecContext`, so queries already sent are cancelled by the driver. What is missing is a place where the use case itself stops: with bounded concurrency (Issue 9), IDs wait for a free slot, and without a check they would still be started after the caller is gone.
- Impact: Once concurrency is limited, the remaining IDs are started one by one after cancellation and each fails with `context canceled`. The caller gets many identical errors and no list of the orders that were never attempted.
- Fix: `select` on `ctx.Done()` while waiting for a worker slot, then check `ctx.Err()` again after the slot is taken (when both cases are ready, `select` picks one at random, so the check is needed to never start work after cancellation). The orders that were not started are returned in `InterruptedError{Skipped}`. If every order was started, no interruption is reported, even when the context is cancelled after the work finished.

## Issue 11: Lost update: no concurrency control on read-modify-write
- File: `domain/order.go`, `usecases/transfer_order/interactor.go`
- Line: order.go:26; transfer_order:10-17
- Severity: CRITICAL
- Problem: The order is read, changed in memory and written back with `UPDATE ... WHERE id = ?`. Nothing checks that the row is unchanged since the read. Example: `transfer_order` and `complete_order` run at the same time on one order, and the last writer silently overwrites the other's change. `bulk_complete` with duplicate IDs has the same problem.
- Impact: Changes are silently lost, and status transitions can skip invariants (for example, an order cancelled in parallel becomes `COMPLETED`).
- Fix: Optimistic locking: a `version` column, `UPDATE ... WHERE id = $4 AND version = $5`, and a check of `RowsAffected() == 1`. Otherwise `domain.ErrConcurrentModification` is returned. `bulk_complete` also drops duplicate IDs before starting, so one request never races with itself.

---

# Transaction Integrity Bugs

## Issue 12: Order update and audit log are not atomic
- File: `usecases/transfer_order/interactor.go`
- Line: 17-23
- Severity: CRITICAL
- Problem: `Update` and `CreateAuditLog` are two separate auto-committed statements.
- Impact: If `Update` succeeds and `CreateAuditLog` fails (constraint, timeout, ctx cancelled, network), the order **is already transferred** to the new customer and committed, but **there is no audit record**. The caller gets an error although the transfer happened. Whether the audit trail is ever repaired depends on the caller: the original code has no "already transferred" check, so a retry writes the same `customer_id` again and inserts the audit row. Without a retry, or if the audit keeps failing, the transfer stays unaudited for good. The reverse case is also possible: the audit `INSERT` succeeds but the response is lost to a timeout, and a retry adds a second audit row for one transfer. In both cases the audit log does not match what happened, which is a compliance problem.
- Fix: Plan pattern. Both mutations go into one `Plan`, and `Apply` runs them in one DB transaction: `BEGIN`, both statements, then `COMMIT`, or `ROLLBACK` on any error.

## Issue 13: In-memory state changed before persistence
- File: `domain/order.go`
- Line: 23-27
- Severity: WARNING
- Problem: `o.Status = "COMPLETED"` is set before the write. When the write fails, the object reports `COMPLETED` while the DB still has `CONFIRMED`.
- Impact: Callers that reuse the object (caches, retries, response building) act on a state that was never saved.
- Fix: The domain only changes state. The use case treats the entity as uncommitted until `Apply` succeeds and does not use it after a failed apply.

## Issue 14: `UPDATE` result is not checked
- File: `domain/order.go`
- Line: 26
- Severity: WARNING
- Problem: `ExecContext` returns `nil` error even if 0 rows were updated (row deleted in the meantime, wrong ID).
- Impact: The method reports success when nothing was written.
- Fix: Check `RowsAffected()` for each mutation (`Mutation.ExpectedRows`).

---

# Other Issues

## Issue 15: Money stored as `float64`
- File: `domain/order.go`
- Line: 14
- Severity: CRITICAL
- Problem: Binary floating point cannot represent most decimal amounts exactly (`0.1 + 0.2 != 0.3`).
- Impact: Rounding errors pile up in sums, discounts and taxes. Totals stop matching payments, and reconciliation fails.
- Fix: `type Money int64` in minor units (cents), stored as `total_cents BIGINT`.

## Issue 16: Code does not compile
- File: `domain/order.go`, `usecases/complete_order/interactor.go`, `usecases/bulk_complete/interactor.go`, `usecases/transfer_order/interactor.go`
- Line: order.go:3-8 (no `errors` import); complete_order:6 (`"internal/app/order/repo"` has no module prefix); bulk_complete:3-6 and transfer_order:3 (`repo` is used but not imported)
- Severity: CRITICAL
- Problem: Missing or invalid imports.
- Impact: The PR cannot be built, which means it was never run or tested.
- Fix: Correct imports with a module path. CI should run `go build`, `go vet` and `go test -race`.

## Issue 17: Statuses as magic strings
- File: `domain/order.go`
- Line: 13, 19, 23
- Severity: WARNING
- Problem: `Status string` with literals `"CONFIRMED"` and `"COMPLETED"` scattered in the code.
- Impact: A typo compiles and turns into a silent logic bug, and there is no single list of valid states.
- Fix: `type Status string` with constants `StatusPending`, `StatusConfirmed`, `StatusCompleted` and `StatusCancelled`.

## Issue 18: Untyped, context-free domain error
- File: `domain/order.go`
- Line: 20
- Severity: WARNING
- Problem: `errors.New("cannot complete")` is created on every call. Callers cannot detect it with `errors.Is` or `errors.As`, and it does not say which order or which status.
- Impact: The delivery layer cannot map it to the correct response (409/422 instead of 500). Debugging is hard.
- Fix: Sentinel `ErrInvalidTransition` plus `*TransitionError{OrderID, Action, Status}`, which implements `Unwrap()`. Both `Complete()` and `Transfer()` return it.

## Issue 19: Poor error wrapping and propagation
- File: `usecases/complete_order/interactor.go`, `usecases/transfer_order/interactor.go`
- Line: complete_order:16, 20; transfer_order:12, 18, 22
- Severity: WARNING
- Problem: `"failed: %w"` is not informative. `usecases/transfer_order/interactor.go` returns errors without any context.
- Impact: Logs like `failed: sql: no rows in result set` do not say which operation or which order.
- Fix: Wrap with the operation and ID: `fmt.Errorf("transfer order %s: %w", id, err)`. The use case adds the order ID once; lower layers add only the step (`retrieve: ...`, `apply: ...`), so the ID is not repeated.

## Issue 20: "Not found" is not distinguished from infrastructure errors
- File: `usecases/complete_order/interactor.go`, `usecases/bulk_complete/interactor.go`, `usecases/transfer_order/interactor.go`
- Line: complete_order:14; bulk_complete:21; transfer_order:10
- Severity: WARNING
- Problem: `Retrieve` (as used) leaks `sql.ErrNoRows` or arbitrary driver errors to use cases.
- Impact: The use case cannot tell "order does not exist" (404) from "DB is down" (503), and storage details leak upward.
- Fix: The repository translates `sql.ErrNoRows` into `domain.ErrOrderNotFound` and wraps everything else.

## Issue 21: No constructors, zero-value interactors
- File: `usecases/complete_order/interactor.go`, `usecases/bulk_complete/interactor.go`, `usecases/transfer_order/interactor.go`
- Line: complete_order:9; bulk_complete:8; transfer_order:5
- Severity: WARNING
- Problem: `Interactor{}` can be created with a nil repository, which panics on the first call.
- Impact: A wiring mistake is not caught at startup. It shows up as a nil-pointer panic on the first production request, far from its cause.
- Fix: `New(repo, executor)` constructors with explicit dependencies. They panic on a nil dependency, so the service fails at startup. `bulk_complete` also falls back to the default concurrency if it is zero, so a zero-value interactor cannot deadlock on an unbuffered semaphore.

## Issue 22: Audit entry has no previous owner and uses a magic string
- File: `usecases/transfer_order/interactor.go`
- Line: 21
- Severity: WARNING
- Problem: `CreateAuditLog(ctx, orderID, "TRANSFERRED", newCustomerID)` records only the new customer. The previous owner is not saved, and the action is a bare string literal.
- Impact: The audit log cannot answer "who owned this order before", which is the main question for a transfer. A typo in the action name compiles and breaks audit queries.
- Fix: `domain.AuditTransferred` constant. The use case saves the previous customer before `Transfer()` and writes `from=<old> to=<new>` in the entry.

---

# Corrected Code

| File | What changed |
|---|---|
| `domain/order.go` | Pure entity: `Status` type, `Money int64`, `Version`, typed errors, `Complete()` and `Transfer()` with invariants |
| `contracts/repository.go` | `OrderRepository`, `PlanExecutor`, `Mutation`, `Plan` |
| `repo/order_repo.go` | `Retrieve` with error translation, mutation builders with optimistic locking, `Apply` = one transaction with rollback on error and on panic |
| `usecases/complete_order` | Retrieve, domain transition, plan, apply |
| `usecases/bulk_complete` | Bounded worker pool, mutex-protected error collection, `errors.Join` + `FailedOrders`, duplicate IDs dropped, panic recovery, ctx-aware with a list of skipped orders |
| `usecases/transfer_order` | Order update and audit entry (with the previous owner) in one atomic plan |

Assumptions: PostgreSQL (`$1` placeholders, `NOW()`), money in `total_cents BIGINT`, a `version` column for optimistic locking and an `order_audit_log` table. The schema is in [README.md](README.md).

Verification:

```
go vet ./...
go test -race ./...
```

Tests cover:
- `repo`: the real `OrderRepo` against a recording `database/sql` driver: `BEGIN`, both statements, `COMMIT`; `ROLLBACK` when the audit insert fails, on a version conflict (`ErrConcurrentModification`) and on a panic; a failed `COMMIT` is reported; the version read with the order is passed to the `WHERE` clause; `Retrieve` maps a row and turns "no rows" into `ErrOrderNotFound`.
- `transfer_order`: order update and audit entry are written together or not at all; empty or same customer, finished order, missing order and a concurrent transfer write nothing.
- `complete_order`: success, invalid transition from every non-confirmed status, missing order, concurrent modification, apply failure.
- `bulk_complete`: all errors are collected under `-race` and `FailedOrders` lists every failed ID; no more than `concurrency` orders run at once (measured with `atomic`); cancellation before and during the run reports the skipped orders; no false interruption when the context is cancelled after the last order; duplicate IDs are completed once; a panic in one order fails only that order.
- `domain`: transition rules for `Complete()` and `Transfer()`, including that state is unchanged on error.

Known limitations of the corrected code:
- **No idempotency key.** If `COMMIT` succeeds but the response is lost, a retried transfer returns `ErrInvalidCustomer` ("already belongs to customer"), although the transfer happened. A client-supplied request ID stored with the audit row would make retries safe.
- **Deleted order and version conflict look the same.** `UPDATE ... WHERE id AND version` matching 0 rows returns `ErrConcurrentModification` in both cases. Telling them apart needs a second read; the caller re-reads anyway before retrying.
- **`Mutation` carries SQL.** `Query` and `Args` are opaque to use cases (they only pass mutations through), but the type lives in `contracts`. A storage-neutral mutation type would remove that, at the cost of more code.
- **The in-memory `Version` is not refreshed after `Apply`.** Each use case reads, changes and applies once, so this is never used; reusing an order object for a second plan would fail with a version conflict.
