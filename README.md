# Order review

Code review and corrected implementation of the order use cases (complete, bulk complete, transfer).

- [REVIEW.md](REVIEW.md): every issue found in the PR, with severity, impact and fix.
- [ANSWERS.md](ANSWERS.md): answers to Q1–Q4.

## Layout

| Path | Role |
|---|---|
| `domain/` | Pure entity: status rules, `Money`, typed errors. No I/O. |
| `contracts/` | Interfaces the use cases depend on: `OrderRepository`, `PlanExecutor`, `Plan`, `Mutation`. |
| `repo/` | PostgreSQL implementation: reads, mutation builders, `Apply` runs a plan in one transaction. |
| `usecases/` | `complete_order`, `bulk_complete` (bounded, thread-safe), `transfer_order` (atomic). |
| `internal/fake/` | In-memory repository for use case tests. |

## Run

```
go vet ./...
go test -race ./...
```

## Assumed schema (PostgreSQL)

```sql
CREATE TABLE orders (
    id          TEXT PRIMARY KEY,
    customer_id TEXT        NOT NULL,
    status      TEXT        NOT NULL,
    total_cents BIGINT      NOT NULL,
    version     BIGINT      NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE order_audit_log (
    id         BIGSERIAL PRIMARY KEY,
    order_id   TEXT        NOT NULL REFERENCES orders(id),
    action     TEXT        NOT NULL,
    details    TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL
);
```
