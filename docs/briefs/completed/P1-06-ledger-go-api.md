# P1-06 — Ledger kit: Go API (Batch Lock, Post, Resolve, Flush)

Executor: strong · Owner: Claude · Started: 2026-12-08 · Approved: 2026-12-08
Skip: none (critical item)

## Goal
1. The TD §3.3 API: one `Batch` per transaction (`NewBatch(tx)`, `Lock`, `Post`, `Resolve`, `Flush`).
2. `Flush` validates Σ = 0 and two-legged holds.
3. `Flush` resolves shards and lazy owner accounts.
4. `Flush` locks all accounts once, `ORDER BY id FOR UPDATE` (through `ledger.lock_accounts`).
5. `Flush` inserts sorted by account.
6. `Flush` inserts `unsealed`.
7. `Flush` maps 23514 (`within_bound`) to `ErrBoundViolated` and 23505 (`(kind, reference_id)`) to `ErrAlreadyPosted`.
8. A hold resolves once (`POSTED` ≤ held, `VOIDED`, `EXPIRED`); a second resolution returns `ErrAlreadyResolved`.
9. Integration tests cover each path.

## Spec
- TD §3.1 (as amended by P1-05): schema of `ledger.accounts`, `entries`, `postings`, `pending_resolutions`, `unsealed`, `seals` (db/pay/migrations/0002_ledger.sql; the Tickets file is identical except the app role). "Application roles cannot update balance columns … **balances change only through these triggers** (M2). Guard violations raise `23514` with the rule as constraint name; `reject_mutation` raises `23001`." `resolutions_apply` "Rejects a target that is not pending (`resolution_of_pending`) or does not have both its postings yet (`resolution_of_complete_hold`), and a `POSTED` amount above the held amount or a non-zero amount for `VOIDED`/`EXPIRED` (`resolution_amount`)". `ledger.lock_accounts(ids)` "Locks the accounts `ORDER BY id FOR UPDATE` and returns them; the application role has no `UPDATE` privilege, so this is how it locks".
- TD §3.2: 
  ```
  posted(a)     = Σ amount    of postings of a in posted entries
  pending_dr(a) = Σ amount    of postings of a with amount > 0 in unresolved pending entries
  pending_cr(a) = Σ (−amount) of postings of a with amount < 0 in unresolved pending entries
  available(a)  = −posted − pending_dr   (credit-normal)   |   posted − pending_cr   (debit-normal)
  ```
  "Outgoing holds reduce availability; incoming holds never add to it. A hold has two postings and resolves once (`POSTED` ≤ held amount, `VOIDED`, `EXPIRED`)."
- TD §3.3 (before this item's edit, see Contracts › TD edit):
  ```go
  type Posting struct { Account AccountRef; Amount int64 }
  type Entry struct {
      Kind, ReferenceType string; ReferenceID uuid.UUID; Currency string
      Postings []Posting; PendingUntil *time.Time
  }
  func (s *Service) NewBatch(tx pgx.Tx) *Batch          // one per transaction
  func (b *Batch) Lock(ctx context.Context, refs ...AccountRef) (map[AccountRef]Balance, error)
  func (b *Batch) Post(e Entry)
  func (b *Batch) Resolve(pendingID uuid.UUID, o Outcome, amount int64, kind string, ref uuid.UUID)
  func (b *Batch) Flush(ctx context.Context) ([]uuid.UUID, error)
  var ErrBoundViolated, ErrAlreadyPosted, ErrAlreadyResolved error
  ```
  "`Flush` validates (Σ = 0; holds two-legged), resolves shards (`hash(entry_id) mod N`) and lazy owner accounts, locks all accounts once `ORDER BY id FOR UPDATE` through `ledger.lock_accounts` (the last lock level of each product), inserts entries, resolutions and postings sorted by account, inserts `unsealed`, and maps `23514 within_bound` → `ErrBoundViolated`, `23505 (kind, reference_id)` → `ErrAlreadyPosted`. Callers that may hit a bound and continue flush inside a savepoint."
- TD §3.4: "Unbounded hot accounts have N shards; `ledger.account_balances` sums them; bounded accounts cannot be sharded."
- TD §1.1: "Amounts are `int64` minor units stored as `bigint`; currency VND (exponent 0); every amount has a `currency char(3)`." "No floating point on any money path, including tests."
- TD §1.2: "Internal IDs are UUIDv7 stored as `uuid`."
- TD §1.3: "The database clock decides: expiry, leases, countdowns, locks, limit periods and windows use `now()` inside SQL; status guards decide races, time predicates only eligibility."
- TD §1.5: `23505` duplicate effect, "already done; never retried"; `23514` "a guard or bound was hit", domain error; `40001`/`40P01` "whole-transaction retry ≤ 3, jittered"; `55P03` lock timeout. "Modules export sentinel errors."
- TD §2: "Module APIs take `pgx.Tx` so callers compose transactions." "**Lock, then mutate, then post:** a transaction takes row locks in its product's lock order (§18.1, §28.1), mutates, then flushes one ledger batch."
- TD §18.1 level 6 (Pay) and §28.1 level 12 (Tickets): "`ledger.accounts` | id, once, through one batch" — the last lock level.
- TD §9.1 / §20.1 (charts, implemented by P2-01 / P4-01): account classes differ in normal side, lower bound (a constant such as `0`, or per owner such as `−refund_credit_limit`), and shards (`MERCHANT_INCOMING` per merchant `incoming_shards`; revenue accounts sharded).
- AD-15: "pgx + sqlc + SQL migrations". E16: "SQL lives in `db/<product>/queries/*.sql` and is generated with sqlc. No SQL built from strings, no ORM."
- INV M1 Prevent: "deferred triggers `entry_balanced`, `posting_balanced`; `Batch.Flush` validates in Go". Statement: "Σ postings = 0 per currency; ≥ 2 postings; exactly 2 if pending."
- INV M4 Prevent: "`CHECK within_bound`; holds first; accounts locked once per transaction in id order; bounded accounts never sharded". Pitfalls: "counting incoming holds as available; sharding a bounded account; checking in Go without the lock."
- INV M6 Ledgers: "`UNIQUE (kind, reference_id)`".
- E17: "row locks in the product's lock order …, then the changes, then exactly one ledger `Batch.Flush` per transaction." E20: transaction bodies are retry-safe. E21: business time from the database. E22/E32: every guard has a test that fails without it.

## Decisions
| # | Question | Decision | By | Why |
| --- | --- | --- | --- | --- |
| D1 | sqlc now, or hand-written SQL in the kit? | sqlc now (AD-15), pinned in `tools.mod`. | owner (2026-12-08) | Follows AD-15 and sets the convention in Phase 1. |
| D2 | Where do the kit's queries and generated code live? | Queries in `internal/kit/ledger/queries.sql`; generated package `internal/kit/ledger/internal/ledgerdb` (Go `internal`: only the kit imports it, E4); `sqlc.yaml` at the repository root reads the schema from `db/pay/migrations` (the ledger is identical in both products, `TestMigrations_LedgerIdentical`). E16 gains one sentence for kits. The product question (NOW.md Open questions) stays open. | writer | A kit serves both products, so its SQL belongs to neither `db/pay` nor `db/tickets`; `internal` keeps the API small. |
| D3 | How is generated code kept in sync? | `task gen` runs `go tool -modfile=tools.mod sqlc generate`; `task check` gains a step `sqlc` = `go tool -modfile=tools.mod sqlc diff` after `vet`. | writer | Spike: `sqlc diff` exits 0 when clean and 1 when a generated file differs. |
| D4 | sqlc spike results (v1.31.1, scratch module, schema = both Pay migrations) | Parses 0002 (plpgsql, `NULLS NOT DISTINCT`, constraint triggers) and infers `lock_accounts` rows as `LedgerAccount`. Multi-argument `unnest(a, b, …)` is rejected ("function unnest(unknown, …) does not exist"), so bulk inserts use one `unnest` per column in the select list. Overrides: `uuid` → stdlib `uuid.UUID`, nullable `uuid` → `*uuid.UUID`, nullable `timestamptz` → `*time.Time`; `timestamptz[]` stays `[]pgtype.Timestamptz` (so posted entries pass NULL). A nullable `uuid[]` is not expressible, so `resolving_entry_id` passes the zero UUID and the query applies `NULLIF(…, '00000000-…'::uuid)`. sqlc needs cgo (gcc, already a prerequisite). | spike | Settles every query shape in Contracts. Runtime behaviour is covered by the item's integration tests. |
| D5 | Shard choice | One shard per sharded account per batch: `fnv64a(batch id) mod N`, where the batch id is a UUIDv7 made by `NewBatch` and N is the number of existing shards of (code, owner, currency), ordered by shard. TD §3.3 is amended. | owner (2026-12-08) | Spreads concurrent transactions as well as per-entry hashing does, locks fewer rows per transaction, and works for `Lock`, which runs before any entry id exists. |
| D6 | `Lock` and "locks all accounts once" | `Lock` is optional and at most once per batch (`ErrBatchUsed`). It locks the named accounts through `lock_accounts`. A batch that called `Lock` posts only to locked accounts: every posting account and every account of a resolved hold must be in the locked set, else `Flush` returns `ErrNotLocked` before writing. A batch without `Lock` is locked by `Flush` in one `lock_accounts` call. Review round 1: in a batch that called `Lock`, `Flush` looks references up without creating any account (a reference that names no account is `ErrNotLocked`) and decides by account id, so `AnyShard` and the concrete shard of a locked account are both accepted. `Lock` counts as done only when its lock succeeded. Review round 2: after `Lock`, an `AnyShard` reference not passed to `Lock` resolves to the lowest locked shard of that account (`ErrNotLocked` when none is locked), not to the batch-id hash. | owner (2026-12-08; rounds 1 and 2 2026-12-08) | A second lock call can take a lower id after a higher one and deadlock; this keeps one ordered lock per transaction (M4 Prevent). |
| D7 | Account creation | `NewService(classes ...Class)`; a `Class` names a code, its normal side, and for lazy classes the constant lower bound. `Flush` and `Lock` create a missing account when its class is `Lazy`, the ref has an owner and shard 0. Every other account is opened with `Service.OpenAccount` (system accounts by P2-01/P4-01, per-owner bounds and shards by P3-02 and the Tickets items). | owner (2026-12-08) | Per-owner bounds and shard counts are business data the kit cannot read (E3). |
| D8 | `OpenAccount` on an existing account | Idempotent: same normal side and lower bound → its id; different → `ErrAccountMismatch`. A code without a class → `ErrUnknownAccount`. `lowerBound != nil` with shard ≠ 0, or `AnyShard` → `ErrInvalid` (checked in Go; the `bounded_accounts_unsharded` constraint is P1-05's). Review round 1 (M4, TD §3.4 across rows): under `pg_advisory_xact_lock(hashtextextended(code‖owner‖currency, 0))`, taken first, `OpenAccount` also returns `ErrInvalid` for a shard ≠ 0 when shard 0 of (code, owner, currency) is bounded, for a bounded shard 0 when another shard exists, and for a lazy class unless shard is 0 and `lowerBound` equals the class's bound. | writer; round 1 owner (2026-12-08) | Onboarding retries must not fail; a silently different bound would break M4. |
| D9 | Lazy insert and locking | Lazy accounts are inserted with `ON CONFLICT ON CONSTRAINT accounts_code_owner_shard_currency_key DO NOTHING`, then read back, before the single `lock_accounts` call. Two first uses of the same new account wait on the unique index outside the id order; the rare deadlock is `40P01`, which `db.InTx` retries (TD §1.5), and the retry finds the committed account. | writer | No other way to create without UPDATE privilege; the window exists only on an account's first use. |
| D10 | Entry ids | `Flush` assigns `ids.New()` to every entry and returns them in call order (each `Post`, and each `Resolve` with `POSTED`, one id). So `Resolve` can only name a hold committed earlier or flushed earlier in the transaction: creating and resolving one hold in one batch is impossible by construction (the P1-05 `resolution_of_complete_hold` concern). | writer | TD §3.3 `Post` returns nothing and `Flush` returns the ids. |
| D11 | Insert order | Entries (call order), then resolutions, then postings sorted by (account id, call ordinal), then `unsealed`. Resolutions come before postings so a capture of a fully held bounded account passes `within_bound` (P1-05 handoff). Postings of one account apply in `Post` order: the call ordinal (each posting's position in the batch) is passed to the insert, so the order does not depend on entry ids being monotonic (review round 1: UUIDv7 is not when the clock moves back). | writer | TD §3.3 order; NOW.md note. |
| D12 | How `ErrAlreadyResolved` is decided | After `lock_accounts` (which includes the hold's accounts), `Flush` reads `pending_resolutions` for its targets; any row → `ErrAlreadyResolved` before writing. A concurrent resolver of the same hold waits on the same account locks and then, READ COMMITTED, sees the committed row. `23505 pending_resolutions_pkey` is still mapped to `ErrAlreadyResolved` as a fallback; that mutation is equivalent (unreachable), recorded at G4. | writer | Without the check, a retried capture with the same (kind, reference) would get `ErrAlreadyPosted` from its entry before its resolution. |
| D13 | `Resolve` semantics | `POSTED`: 0 < amount ≤ held (checked in Go after reading the hold); a posted resolving entry with `kind` and `ref`, the hold's currency and reference type, postings `+amount` on the hold's debit account (seq 1) and `−amount` on its credit account (seq 2). `VOIDED`/`EXPIRED`: amount 0, kind `""`, ref zero, no entry. Target not a pending entry → `ErrUnknownHold`. | writer | P8 template: same accounts as the hold (TD §9.2); `resolutions_posted_has_entry`. |
| D14 | Validation | Everything that needs no database is checked in `Flush` before any statement, returned as `ErrInvalid` (wrapped with the rule): kind, reference type, reference id, currency non-empty; ≥ 2 postings; no zero amount; every posting's `Account.Currency` = entry currency; Σ = 0 with overflow detection; pending (`PendingUntil != nil`) ⇒ exactly 2 postings; `Resolve` outcome known, amounts and kind/ref per D13, no hold resolved twice in one batch; refs: code non-empty, shard ≥ 0 or `AnyShard`. | writer | M1 Prevent: "`Batch.Flush` validates in Go"; an invalid batch never aborts the caller's transaction. |
| D15 | Expiry | The kit does not compare `pending_expires_at` with `now()`; callers guard their own rows (TD §1.3: status guards decide, time only eligibility). `PendingUntil` is a value the caller read from the database. | writer | No ledger rule asks for it; E21 holds because the kit never reads Go's clock. |
| D16 | Single use | A batch flushes once. `Lock` after `Lock` or after `Flush`, and a second `Flush`, return `ErrBatchUsed`; a `Post`/`Resolve` after `Flush` is recorded and makes any later `Flush` return `ErrBatchUsed`. An empty batch flushes to `(nil, nil)` without touching the database. | writer | TD signatures have no error on `Post`/`Resolve`. |
| D17 | "One batch per transaction" | API convention (doc comment), not enforced: enforcing needs an index on `entries.xact_id` (a schema change). | writer | Out of proportion now; P1-14's auditor can detect it. |
| D18 | Savepoints | The kit opens none. Callers that continue after `ErrBoundViolated` run the batch on `tx.Begin(ctx)` (a pgx savepoint) and roll it back; a test shows the pattern. | writer | TD §3.3 puts the savepoint on the caller. |
| D19 | Error mapping | Only `Flush`, `Lock` and `OpenAccount` see SQLSTATEs; they wrap `db.MapError(err)` with the kit sentinel chosen by `ConstraintName`: `within_bound` → `ErrBoundViolated`; `entries_kind_reference_id_key` → `ErrAlreadyPosted`; `pending_resolutions_pkey` → `ErrAlreadyResolved`; anything else stays the `db` sentinel. `errors.Is` finds both the kit and the `db` sentinel, `errors.As` the `*pgconn.PgError` (E13, E14). | writer | E14: SQLSTATEs mapped once in `platform/db`, modules add their sentinels. |
| D20 | Tests | Validation as unit tests (`-short`, nil `tx`: `Flush` returns before any statement). Everything else as cases of the existing `TestLedger` (one container, both products, P1-05 D14), run as the app role. Races use the P1-05 helpers (`background`, `waitForLockWait`, `result`), no sleeps (E33). | writer | Fast feedback for pure rules; real PostgreSQL for the rest (E29). |
| D21 | Executor | `strong` (critical item, Phase 1, sets the sqlc convention). | writer | docs/briefs/README.md › Choosing the executor. |

## Files
Create:
- `sqlc.yaml`
- `internal/kit/ledger/queries.sql`
- `internal/kit/ledger/internal/ledgerdb/*.go` (generated by sqlc)
- `internal/kit/ledger/ledger.go`: types, `Class`, `Service`, `NewService`, `OpenAccount`
- `internal/kit/ledger/errors.go`: sentinels and constraint mapping
- `internal/kit/ledger/batch.go`: `Batch`, `Lock`, `Post`, `Resolve`, `Flush`
- `internal/kit/ledger/accounts.go`: ref resolution, shards, lazy creation
- `internal/kit/ledger/validate.go`: D14
- `internal/kit/ledger/batch_test.go`: unit tests
- `internal/kit/ledger/batch_integration_test.go`
- `internal/kit/ledger/batch_race_integration_test.go`
Modify:
- `internal/kit/ledger/ledger_integration_test.go`: add `batchCases()` and `batchRaceCases()` to the case list; shared helpers if needed
- `internal/kit/ledger/doc.go`: the Go API
- `tools.mod`, `tools.sum`: sqlc v1.31.1
- `go.mod`, `go.sum`: only if `go mod tidy` changes them (no new module expected)
- `Taskfile.yml`: `gen` task
- `scripts/check/main.go`, `scripts/check/main_test.go`: `sqlc` step
- `AGENTS.md`: Commands: `task gen`, sqlc pin
- `docs/ENGINEERING.md`: E16 sentence for kits (D2)
- `docs/03-technical-design.md`: §3.3 (Contracts › TD edit)

## Contracts

### Go API (`package ledger`)
```go
// Side is an account's normal side (TD §3.1).
type Side string
const ( Debit Side = "debit"; Credit Side = "credit" )

// Outcome of a hold (TD §3.2).
type Outcome string
const ( OutcomePosted Outcome = "POSTED"; OutcomeVoided Outcome = "VOIDED"; OutcomeExpired Outcome = "EXPIRED" )

// AnyShard asks Flush or Lock to pick the batch's shard of the account (D5).
const AnyShard int16 = -1

// AccountRef names an account. Owner zero = system account (owner_id NULL).
type AccountRef struct {
    Code     string
    Owner    uuid.UUID
    Currency string
    Shard    int16 // 0..N-1, or AnyShard
}

// Balance is an account row read under its lock.
type Balance struct {
    ID         uuid.UUID
    NormalSide Side
    Posted, PendingDr, PendingCr int64
    LowerBound *int64
}
func (b Balance) Available() int64 // TD §3.2

// Class describes the accounts of one code (D7).
type Class struct {
    Code       string
    NormalSide Side
    Lazy       bool   // owner accounts (shard 0) are created on first use
    LowerBound *int64 // lower bound of lazily created accounts; nil = none
}

type Posting struct { Account AccountRef; Amount int64 }      // + debit, − credit
type Entry struct {
    Kind, ReferenceType string
    ReferenceID         uuid.UUID
    Currency            string
    Postings            []Posting
    PendingUntil        *time.Time // non-nil: a pending entry (hold)
}

type Service struct{ /* classes by code */ }
func NewService(classes ...Class) (*Service, error) // ErrInvalid: empty or duplicate code, side not Debit/Credit, LowerBound without Lazy
func (s *Service) OpenAccount(ctx context.Context, tx pgx.Tx, ref AccountRef, lowerBound *int64) (uuid.UUID, error) // D8
func (s *Service) NewBatch(tx pgx.Tx) *Batch // one per transaction (D17)

type Batch struct{ /* tx, batch id, entries, resolutions, locked set */ }
func (b *Batch) Lock(ctx context.Context, refs ...AccountRef) (map[AccountRef]Balance, error) // keyed by the refs as given
func (b *Batch) Post(e Entry)
func (b *Batch) Resolve(pendingID uuid.UUID, o Outcome, amount int64, kind string, ref uuid.UUID)
func (b *Batch) Flush(ctx context.Context) ([]uuid.UUID, error)
```

### Errors
| Sentinel | When |
| --- | --- |
| `ErrBoundViolated` | 23514 `within_bound` (M4) |
| `ErrAlreadyPosted` | 23505 `entries_kind_reference_id_key` (M6) |
| `ErrAlreadyResolved` | the hold already has a resolution (D12); fallback 23505 `pending_resolutions_pkey` |
| `ErrInvalid` | D14 validation, `NewService`, `OpenAccount` arguments, `Lock` with no refs |
| `ErrUnknownAccount` | a ref names no account and is not lazy (D7); `AnyShard` with no shard; `OpenAccount` of a code without a class |
| `ErrUnknownHold` | `Resolve` target is not a pending entry |
| `ErrNotLocked` | a batch that called `Lock` touches an account outside the locked set (D6) |
| `ErrAccountMismatch` | `OpenAccount` of an existing account with another side or bound (D8) |
| `ErrBatchUsed` | D16 |

Validation errors and `ErrUnknownAccount`/`ErrUnknownHold`/`ErrNotLocked`/`ErrAlreadyResolved` (by the D12 check) are returned before any write, so the caller's transaction stays usable. A mapped SQLSTATE aborts the transaction (or the savepoint, D18).

### `Flush` algorithm
1. Used → `ErrBatchUsed`; mark used. No entries and no resolutions → `(nil, nil)`.
2. Validate (D14).
3. Read the holds (`HoldPostings`); missing → `ErrUnknownHold`; POSTED amount > held → `ErrInvalid`.
4. Resolve every ref (D5, D7, D9): explicit shard → `FindAccount`, lazily `CreateAccount` then `FindAccount`; `AnyShard` → `ListShards`, pick `fnv64a(batch id) mod N`, cache per (code, owner, currency) for the batch.
5. Locked batch: every posting and hold account ∈ locked ids, else `ErrNotLocked`. Otherwise `LockAccounts(sorted distinct ids)` once.
6. `ResolvedHolds(targets)` non-empty → `ErrAlreadyResolved`.
7. `InsertEntries`, `InsertResolutions`, `InsertPostings` (sorted in SQL), `InsertUnsealed`; map errors (D19).
8. Return the entry ids in call order.

`Lock`: used/locked/flushed → `ErrBatchUsed`; no refs → `ErrInvalid`; resolve refs as in step 4; `LockAccounts`; return balances keyed by the given refs; remember the locked ids and the ref → id resolution (so `Flush` reuses the same shards).

### Queries (`internal/kit/ledger/queries.sql`)
| Name | Kind | SQL shape |
| --- | --- | --- |
| `FindAccount` | `:one` | `SELECT id, normal_side, lower_bound FROM ledger.accounts WHERE code = $ AND (owner_id = $o OR ($o IS NULL AND owner_id IS NULL)) AND shard = $ AND currency = $` (not `IS NOT DISTINCT FROM`, which cannot use the unique index: Surprises) |
| `ListShards` | `:many` | `SELECT id, shard, lower_bound … WHERE code, owner (same predicate), currency ORDER BY shard` |
| `LockAccountKey` | `:exec` | `SELECT pg_advisory_xact_lock(hashtextextended($key, 0))`, key = code, owner and currency joined (D8) |
| `CreateAccount` | `:exec` | `INSERT … (id, code, owner_id, shard, currency, normal_side, lower_bound) VALUES (…) ON CONFLICT ON CONSTRAINT accounts_code_owner_shard_currency_key DO NOTHING` |
| `LockAccounts` | `:many` | `SELECT * FROM ledger.lock_accounts(sqlc.arg(ids)::uuid[])` |
| `HoldPostings` | `:many` | `SELECT e.id, e.currency, e.reference_type, p.seq, p.account_id, p.amount FROM ledger.entries e JOIN ledger.postings p ON p.entry_id = e.id WHERE e.id = ANY($::uuid[]) AND e.phase = 'pending'` |
| `ResolvedHolds` | `:many` | `SELECT pending_entry_id FROM ledger.pending_resolutions WHERE pending_entry_id = ANY($::uuid[])` |
| `InsertEntries` | `:exec` | select-list `unnest` per column; `pending_expires_at` from `timestamptz[]` (NULL for posted) |
| `InsertResolutions` | `:exec` | select-list `unnest`; `NULLIF(unnest(resolving_entry_ids), '00000000-0000-0000-0000-000000000000'::uuid)` |
| `InsertPostings` | `:exec` | `SELECT … FROM (SELECT unnest(…) AS entry_id, …, unnest(ordinals) AS ordinal) p ORDER BY p.account_id, p.ordinal` |
| `InsertUnsealed` | `:exec` | `INSERT INTO ledger.unsealed (entry_id) SELECT unnest($::uuid[])` |

### `sqlc.yaml`
```yaml
version: "2"
sql:
  - engine: postgresql
    schema: db/pay/migrations
    queries: internal/kit/ledger/queries.sql
    gen:
      go:
        package: ledgerdb
        out: internal/kit/ledger/internal/ledgerdb
        sql_package: pgx/v5
        emit_pointers_for_null_types: true
        overrides:
          - db_type: uuid
            go_type: {import: "uuid", type: "UUID"}
          - db_type: uuid
            nullable: true
            go_type: {import: "uuid", type: "UUID", pointer: true}
          - db_type: timestamptz
            nullable: true
            go_type: {import: "time", type: "Time", pointer: true}
```

### Commands
- `task gen`: `go tool -modfile=tools.mod sqlc generate`.
- `task check` steps: build, vet, **sqlc** (`go tool -modfile=tools.mod sqlc diff`), lint, vuln, unit, plan.
- AGENTS.md Commands gains: "`task gen`: regenerate sqlc code after changing a `queries.sql` or a migration; `task check` fails when generated code is stale."
- docs/ENGINEERING.md E16 appends: "A kit's SQL lives in its package (`internal/kit/<kit>/queries.sql`) and is generated into `internal/kit/<kit>/internal/<kit>db`."

### TD edit (§3.3, same commit as the code)
- Signature block adds `func (s *Service) OpenAccount(ctx context.Context, tx pgx.Tx, ref AccountRef, lowerBound *int64) (uuid.UUID, error)` and `var ErrBoundViolated, ErrAlreadyPosted, ErrAlreadyResolved, ErrNotLocked error`.
- The paragraph becomes: "`Flush` validates (Σ = 0; holds two-legged), resolves shards (one per account and batch: `hash(batch id) mod N`) and lazy owner accounts, locks all accounts once `ORDER BY id FOR UPDATE` through `ledger.lock_accounts` (the last lock level of each product), inserts entries, resolutions and postings sorted by account, inserts `unsealed`, and maps `23514 within_bound` → `ErrBoundViolated`, `23505 (kind, reference_id)` → `ErrAlreadyPosted`; a hold that already has a resolution → `ErrAlreadyResolved`. `Lock` reads balances under the same single lock: a batch that calls it posts only to the accounts it locked (`ErrNotLocked`). Accounts with per-owner bounds or shards are opened with `OpenAccount`; lazy classes are created on first use. Callers that may hit a bound and continue flush inside a savepoint."

## Steps
1. Tooling: add sqlc v1.31.1 to `tools.mod` (`go get -tool -modfile=tools.mod github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1`), `sqlc.yaml`, `task gen`, the `sqlc` baseline step. Verify: `go test ./scripts/check/` → ok (the G2 test expects the step).
2. `queries.sql` and generated `ledgerdb`. Verify: `task gen` then `go tool -modfile=tools.mod sqlc diff` → exit 0; `go build ./...` → ok.
3. Types, `NewService`, errors, validation (D14, D16). Verify: `go test -short ./internal/kit/ledger/` → unit tests pass.
4. `OpenAccount` and ref resolution (shards, lazy). Verify: `go test -run 'TestLedger/.*/(OpenAccount|Shard|Lazy|UnknownAccount)' ./internal/kit/ledger/` → pass.
5. `Lock`. Verify: `go test -run 'TestLedger/.*/Lock' ./internal/kit/ledger/` → pass.
6. `Flush` writes, `Resolve`, error mapping. Verify: `go test ./internal/kit/ledger/...` → ok.
7. Docs: TD §3.3, E16, AGENTS.md, `doc.go`. Verify: `task check` → `check OK`; `task test` → all ok.
8. Review round 1: D6, D8, D11 amendments; `queries.sql` (`LockAccountKey`, `ListShards` bound, postings ordinal), `task gen`; the `queries.sql` header becomes `FindAccount`'s own doc. Verify: `go test ./internal/kit/ledger/...` → ok; `go test -race -count=20 -run 'TestLedger/.*/BatchRace' ./internal/kit/ledger/` → ok.
9. Review round 2: in a locked batch, `AnyShard` resolves to the lowest locked shard and is remembered; READ COMMITTED (AD-09) noted on `OpenAccount` and `Flush`. Verify: `go test ./internal/kit/ledger/...` → ok.

## Test map
| Clause | Test (file › name) | Asserts |
| --- | --- | --- |
| 1, 2 | batch_test.go › `TestM1_FlushValidatesBeforeAnyWrite` (subtests: unbalanced, one_posting, zero_amount, sum_overflow, currency_mismatch, empty_kind, empty_reference_type, zero_reference_id, pending_three_postings, resolve_posted_zero, resolve_voided_with_amount, resolve_voided_with_kind, resolve_posted_without_kind, unknown_outcome, hold_resolved_twice, bad_shard) | `errors.Is(err, ErrInvalid)`, nil tx untouched |
| 1 | batch_test.go › `TestNewService_RejectsInvalidClasses` | duplicate/empty code, bad side, bound without lazy → `ErrInvalid` |
| 1 | batch_test.go › `TestBatch_FlushesOnce` | empty batch → `(nil, nil)`; second `Flush` and `Post` after `Flush` → `ErrBatchUsed` |
| 1 | batch_integration_test.go › `FlushPostsEntries` | ids in call order; entries, postings (seq, amounts), reference fields stored; balances = Σ postings (M2) |
| 3 | › `ShardAnyShardOnePerBatch` | 4 shards via `OpenAccount`; one batch with 8 entries → one shard; 64 batches → ≥ 2 shards used; `Lock` and `Flush` of one batch use the same shard |
| 3 | › `LazyOwnerAccountCreatedOnFirstUse` | missing lazy owner account created with the class side and bound; a second batch reuses it |
| 3 | › `UnknownAccountRejectedBeforeWriting` | non-lazy missing account, `AnyShard` with no shard → `ErrUnknownAccount`, no entry written, tx usable |
| 3 | › `OpenAccountIsIdempotent` | same args → same id; other bound → `ErrAccountMismatch`; bound with shard 1, `AnyShard` → `ErrInvalid`; unknown code → `ErrUnknownAccount` |
| 4 | › `LockReturnsBalances` | balances and `Available()` per TD §3.2; second `Lock` → `ErrBatchUsed` |
| 4 | › `LockedBatchPostsOnlyToLockedAccounts` | `Lock(A)` then post to B → `ErrNotLocked`, nothing written |
| 4 | › `LockedBatchDecidesByAccountID` | after `Lock(AnyShard)`, a posting to the same account by its concrete shard commits; a posting to a fresh lazy account is `ErrNotLocked`, and in the still-open transaction no such account row exists |
| 4 | › `LockedBatchAnyShardUsesLockedShard` | two shards; `Lock(shard 1)`, then a posting with `AnyShard` commits to shard 1, in 16 batches (the hash would pick shard 0 in about half) |
| 3 | › `OpenAccountKeepsBoundedAccountsUnsharded` | bounded shard 0 then shard 1 → `ErrInvalid`; shard 1 then bounded shard 0 → `ErrInvalid`; lazy class with no bound, another bound, or shard 1 → `ErrInvalid`; lazy class with its own bound → ok |
| 3 | batch_race_integration_test.go › `ConcurrentOpenAccountsKeepBoundUnsharded` | A opens bounded shard 0 (open), B opening shard 1 waits on the advisory lock, A commits → B `ErrInvalid` |
| 4 | batch_race_integration_test.go › `LockHoldsUntilCommit` | A `Lock` holds; B `Flush` on the account waits (lock wait observed), completes after A commits |
| 4 | › `FlushLocksEveryAccountBeforeFirstWrite` | C holds Z (lowest id) through `lock_accounts`; A `Flush` resolves a hold on X, Y and posts to Z → A waits on Z; B `Flush` on X completes while A waits; A completes after C commits |
| 5 | batch_integration_test.go › `FlushInsertsPostingsSortedByAccount` | postings of the batch in `ctid` order = sorted by (account id, entry id, seq) |
| 6 | › `FlushInsertsUnsealed` | every returned id in `ledger.unsealed` |
| 7 | › `M4FlushMapsBoundViolation` | debit beyond bound → `ErrBoundViolated` and `db.ErrCheckViolation`, constraint `within_bound` |
| 7 | › `M4FlushInSavepointThenContinue` | savepoint flush fails with `ErrBoundViolated`, rollback to savepoint, a second batch commits; only the second entry exists |
| 7 | › `M6FlushMapsDuplicateEntry` | second (kind, reference) in a later tx → `ErrAlreadyPosted` |
| 7 | batch_race_integration_test.go › `M4ConcurrentFlushesCannotOverdraw` | A debits 60 of 100 (open), B debits 60 waits, A commits → B `ErrBoundViolated` |
| 7 | › `M6ConcurrentDuplicateEntries` | A posts (kind, ref) open, B same waits, A commits → B `ErrAlreadyPosted` |
| 8 | batch_integration_test.go › `ResolvePostedMovesAmount` | hold 100, POSTED 70 → resolving entry on the hold's accounts with its currency and reference type; pending released; posted ±70; resolution row links it |
| 8 | › `ResolveVoidedAndExpiredRelease` | VOIDED, EXPIRED → pending released, no entry, resolution row |
| 8 | › `ResolvePostedAboveHeldRejected` | POSTED 101 of 100 → `ErrInvalid`, nothing written |
| 8 | › `M4ResolveFullyHeldBoundedAccount` | bound 0, balance 100, hold 100, POSTED 100 → commits (resolution before postings) |
| 8 | › `SecondResolutionReturnsErrAlreadyResolved` | POSTED then POSTED with the same (kind, ref) → `ErrAlreadyResolved` (not `ErrAlreadyPosted`); VOIDED after POSTED → `ErrAlreadyResolved` |
| 8 | › `ResolveUnknownHold` | random id; a posted entry's id → `ErrUnknownHold` |
| 8 | batch_race_integration_test.go › `ConcurrentResolutionsResolveOnce` | A POSTED open, B POSTED same (kind, ref) waits, A commits → B `ErrAlreadyResolved`; same with B VOIDED; balances reflect A only |
| 9 | all of the above | `go test ./internal/kit/ledger/...` |

## Locks
| Transaction | Rows, in order | Level |
| --- | --- | --- |
| `Flush` without `Lock` | new lazy accounts (own uncommitted rows, D9), then every posting account and every resolved hold's account, one `ledger.lock_accounts` call, id order | Pay §18.1 level 6, Tickets §28.1 level 12 (last) |
| `Lock`, then `Flush` | `Lock`: lazy inserts, then the named accounts in one `lock_accounts` call; `Flush`: no further lock (D6) | same |
| `OpenAccount` | the advisory lock of (code, owner, currency) (D8), then one insert | outside the order: callers open accounts in transactions that lock nothing else, or before their first lock; several in one transaction take their advisory locks in call order, so callers open them in a fixed order (two orders can deadlock: 40P01, retried by `InTx`). Needs READ COMMITTED (AD-09): the sibling check must see a commit made while it waited |
Callers take their own levels (1 … 5 / 1 … 11) before `Lock` or `Flush`. The triggers' row updates touch only accounts already locked.

## Race table
| Operation A | Operation B | Decided by (guard, constraint or lock) | Test |
| --- | --- | --- | --- |
| Debit 60 of 100 on a bounded account | Debit 60 on the same account | `lock_accounts` serializes; `within_bound` fails B | `M4ConcurrentFlushesCannotOverdraw` |
| Post (kind, ref) | Post the same (kind, ref) | unique index `entries_kind_reference_id_key` (B waits, then 23505) | `M6ConcurrentDuplicateEntries` |
| Resolve hold H (POSTED) | Resolve H (POSTED same key, or VOIDED) | lock on H's accounts, then the D12 check (fallback `pending_resolutions_pkey`) | `ConcurrentResolutionsResolveOnce` |
| `Lock` reads balances | Any `Flush` on those accounts | `lock_accounts` held until commit | `LockHoldsUntilCommit` |
| `Flush` with a resolution on X, Y and a posting on Z < X | `Flush` on X | all locks taken before the first write, id order | `FlushLocksEveryAccountBeforeFirstWrite` |
| `OpenAccount` bounded shard 0 | `OpenAccount` shard 1 of the same (code, owner, currency) | advisory lock, then the D8 sibling check | `ConcurrentOpenAccountsKeepBoundUnsharded` |
| `OpenAccount` with bound b1 | `OpenAccount` of the same account with bound b2 | advisory lock; `ON CONFLICT DO NOTHING`, then `ErrAccountMismatch` | `OpenAccountIsIdempotent` (sequential) |
| First use of a lazy account | First use of the same account | unique index; rare deadlock → `40P01` retried by `InTx` (D9) | none (documented; P1-09 CC1 exercises concurrency at scale) |

## Mutations
| Guard, constraint or lock ordering | Test that must fail |
| --- | --- |
| Go Σ = 0 check removed | `TestM1_FlushValidatesBeforeAnyWrite/unbalanced` |
| Pending two-postings check removed | `TestM1_FlushValidatesBeforeAnyWrite/pending_three_postings` |
| Overflow detection removed | `TestM1_FlushValidatesBeforeAnyWrite/sum_overflow` |
| `within_bound` → `ErrBoundViolated` mapping removed | `M4FlushMapsBoundViolation` |
| `entries_kind_reference_id_key` → `ErrAlreadyPosted` mapping removed | `M6FlushMapsDuplicateEntry`, `M6ConcurrentDuplicateEntries` |
| D12 check removed | `SecondResolutionReturnsErrAlreadyResolved` |
| D12 check moved before `lock_accounts` | `ConcurrentResolutionsResolveOnce` (same-key case) |
| `pending_resolutions_pkey` mapping removed | equivalent: unreachable behind D12; recorded |
| Postings inserted before resolutions | `M4ResolveFullyHeldBoundedAccount` |
| `lock_accounts` call removed from `Flush` (or after the inserts) | `FlushLocksEveryAccountBeforeFirstWrite` |
| `Lock` reads without locking | `LockHoldsUntilCommit` |
| `ErrNotLocked` check removed | `LockedBatchPostsOnlyToLockedAccounts` |
| Shard always 0 / per entry | `ShardAnyShardOnePerBatch` |
| Lazy creation removed | `LazyOwnerAccountCreatedOnFirstUse` |
| POSTED ≤ held Go check removed | `ResolvePostedAboveHeldRejected` (DB `resolution_amount` gives `db.ErrCheckViolation`, not `ErrInvalid`) |
| `InsertUnsealed` removed | `FlushInsertsUnsealed` |
| Postings `ORDER BY` removed (call order) | `FlushInsertsPostingsSortedByAccount` |
| `OpenAccount` mismatch check removed | `OpenAccountIsIdempotent` |
| D8 sibling checks removed | `OpenAccountKeepsBoundedAccountsUnsharded` |
| D8 lazy-class check removed | `OpenAccountKeepsBoundedAccountsUnsharded` |
| D8 advisory lock removed | `ConcurrentOpenAccountsKeepBoundUnsharded` |
| D6 locked batch creates lazy accounts | `LockedBatchDecidesByAccountID` |
| D6 decision by reference instead of id | `LockedBatchDecidesByAccountID` |
| D6 `AnyShard` after Lock ignores the locked shards | `LockedBatchAnyShardUsesLockedShard` |
| Postings ordered by entry id instead of the ordinal | equivalent while UUIDv7 is monotonic; recorded |

## Out of scope
- Chart of accounts and entry templates: P2-01 (Pay), P4-01 (Tickets).
- Merchant and organizer accounts with per-owner bounds and shards: P3-02 and the Tickets merchant items (they call `OpenAccount`).
- `ledger.account_balances` (sum over shards): the item that first reads a sharded balance (incoming sweep, P3-09).
- Sealer and how rows leave `ledger.unsealed`: P1-07.
- Property tests M1, M2, M4, M6: P1-08. CC1 concurrent transfers: P1-09.
- Enforcing one flush per transaction (D17), drift checks: P1-14.
- `lock_timeout` value (NOW.md open question).
- sqlc for product code and its location (NOW.md open question).

## Stop rules
Stop and report instead of choosing when:
- a decision is needed that this brief does not make;
- a file outside Files must change, a dependency not named here is needed, or a test seems wrong;
- the code or the spec contradicts this brief;
- sqlc generates a type other than Contracts shows, or a query shape fails at runtime (D4);
- a migration would need to change (0002 is applied; E23);
- an archtest or lint rule rejects the generated package.

## Progress
- 2026-12-08 — G2 written (strong): unit tests (batch_test.go), 18 integration and 5 race cases (batch_integration_test.go, batch_race_integration_test.go), the `sqlc` step in scripts/check/main_test.go; stubs from Contracts (ledger.go, batch.go, errors.go). `go test -short ./internal/kit/ledger/ ./scripts/check/` → FAIL (stubs: `not implemented`, no `sqlc` step); `go test -run TestLedger ./internal/kit/ledger/` → 46 Batch cases FAIL on the stubs, P1-05 cases pass; lint 0 issues. Owner: `ok tests`. Added `TestBalance_Available` (TD §3.2) beyond the Test map.
- 2026-12-08 — step 1 done (strong): sqlc v1.31.1 in tools.mod (shared indirect deps bumped: x/text, protobuf, multierr; golangci-lint and govulncheck still build), `sqlc.yaml`, `task gen`, `sqlc` step. `go test ./scripts/check/` → ok.
- 2026-12-08 — step 2 done (strong): `queries.sql`, generated `internal/ledgerdb`. `task gen` + `sqlc diff` → exit 0; `go build ./...` → ok; lint 0 issues.
- 2026-12-08 — step 3 done (strong): `NewService` checks, `Balance.Available`, `validate.go` (D14), batch bookkeeping and single use (D16); `Post` clones the postings slice. `go test -short ./internal/kit/ledger/` → ok; lint 0 issues.
- 2026-12-08 — steps 4 and 5 done together (strong; `accountID` is unused until `Lock`, so step 4 alone is not lint-clean): `OpenAccount`, `accountID` (AnyShard, lazy creation), `mapError` (D19), `Lock`. `go test -run 'TestLedger/.*/Batch_OpenAccountIsIdempotent$'` → ok; the Lock cases need `Flush` for their setup and are verified with step 6.
- 2026-12-08 — step 6 done (strong): `Flush` (read holds, plan rows with ids in call order, single lock or the Lock-coverage check, D12 check, inserts entries → resolutions → postings → unsealed), `Resolve` POSTED entries, G2 stub sentinel removed. `go test ./internal/kit/ledger/...` → ok (62 Batch cases and subtests pass in both products, P1-05 cases unchanged); lint 0 issues.
- 2026-12-08 — step 7 done (strong): TD §3.3 edit (Contracts › TD edit), E16 kit sentence, AGENTS.md (`task gen`, sqlc step, sqlc pin), `doc.go`. `task check` → `check OK`; `task test` (`-race`) → all ok.
- 2026-12-08 — steps 6 and 7 squashed into one commit (31cd694): AGENTS.md wants the TD edit in the same commit as the code, and a `docs(P1-06)` commit that changes the brief reads as an approval.
- 2026-12-08 — G4 (strong): 21 mutations, one test run each (pay product), every file restored with `git checkout`. Killed 19: Σ = 0 check (nil-tx panic: the batch reached the database), pending two-postings check (same), overflow detection (plain `+=`; a first attempt that kept `addInt64` was masked because it returns 0 on overflow), within_bound mapping, entries-key mapping, D12 check removed, D12 check before the lock, postings before resolutions, lock_accounts removed, lock_accounts after the inserts, Lock without locking (LockAccounts SQL edited in the generated file), lockFor coverage check, AnyShard always 0, AnyShard per entry, lazy creation, POSTED ≤ held check, InsertUnsealed, postings ORDER BY (generated SQL), OpenAccount mismatch. Survived 2: `pending_resolutions_pkey` mapping (equivalent, unreachable behind D12, as planned); `postingAccount` reference check (the `lockFor` check still returns ErrNotLocked; only the lazy account created before the error differs, which no test asserts): owner to decide.
- 2026-12-08 — G5 round 1 (reviewer): CHANGES NEEDED, no blocker; 2 majors (D8 bounded accounts sharded across rows and lazy classes opened without their bound; D6 reference check untested and stricter than TD), 6 minors. Owner chose: sibling checks under an advisory lock; decide by account id in a locked batch. Brief updated (51715f3).
- 2026-12-08 — G5 round 2 (reviewer): APPROVE, all round 1 findings resolved; 1 major (after `Lock(shard k)`, `AnyShard` used the batch-id hash and failed with `ErrNotLocked` in about (N−1)/N of batches), 4 minors (remember `AnyShard` lookups; READ COMMITTED; advisory lock order; stale Surprises). Owner chose: `AnyShard` resolves to the lowest locked shard.
- 2026-12-08 — round 2 test (strong): `LockedBatchAnyShardUsesLockedShard` fails for the right reason (batch 6: `account not locked by this batch`). Owner approved the test with the round 2 decision.
- 2026-12-08 — round 1 tests (strong): `LockedBatchDecidesByAccountID`, `OpenAccountKeepsBoundedAccountsUnsharded`, `BatchRace_ConcurrentOpenAccountsKeepBoundUnsharded`; each fails for the right reason (`nil` for a shard beside a bound; `was not passed to Lock`; B never waits on a lock). Owner approved the test change with the round 1 decisions.
- 2026-12-08 — step 8 (strong): `LockAccountKey` and the sibling check in `OpenAccount`; lazy classes open only shard 0 with their bound; a locked batch looks references up with `existingAccount` (no creation) and `lockFor` decides by id; `locked` is set only after `lock_accounts` succeeds (`lockTried` guards a second call); postings carry an ordinal; the `queries.sql` header is now `FindAccount`'s doc. `go test ./internal/kit/ledger/...` → ok; `task check` → `check OK`; `go test -race -count=20 -run 'TestLedger/.*/BatchRace'` → ok twice (71.9 s, 71.4 s; a first run failed on the known testcontainers start timeout, NOW.md).
- 2026-12-08 — G4 round 1 (strong): 6 mutations of the round 1 table, files restored with `git checkout`. Killed 5: D8 sibling checks (`nil`, want ErrInvalid), D8 lazy-class check (wallet with no bound opened), D8 advisory lock (B never waited), D6 lazy creation after Lock (1 account created), D6 decision by reference (concrete shard rejected). Survived 1, equivalent as planned: postings ordered by entry id instead of the ordinal (same order while UUIDv7 ids increase). The round 1 `postingAccount` mutation (#14 of the first run) no longer applies: the reference check is gone.

## Surprises
- Step 2 (query shape, brief gap): Contracts › Queries wrote the owner predicate as `owner_id IS NOT DISTINCT FROM $x`. A spike (PostgreSQL 18.6, 200k accounts) showed it never uses the `(code, owner_id, shard, currency)` unique index (parallel seq scan, custom and generic plans), so every lookup of a customer account would scan all of them. `FindAccount` and `ListShards` use `owner_id = $x OR ($x IS NULL AND owner_id IS NULL)` instead (bitmap OR of two index probes); names, parameters and results are unchanged. Reported to the owner.
- Step 6 (implementation detail within D14/D6): `validateEntry` also rejects more than 32 767 postings (`postings.seq` is `smallint`). In a batch that called `Lock`, a posting must use a reference that was passed to `Lock`; a different reference to the same account (e.g. `AnyShard` vs its concrete shard) is `ErrNotLocked` without a database lookup, so `ErrNotLocked` never creates a lazy account first. Superseded by D6 rounds 1 and 2: a locked batch looks references up by id without creating accounts.

## Outcome

## Item report — P1-06 Ledger kit: Go API (Batch Lock, Post, Resolve, Flush)

Writer's assessment: ready for approval.

0. Executor: strong (main session, no implementer runs, no stops). Skipped gates: none (critical item).
1. Scope: `git diff --stat main...HEAD`: 26 files, +3434 −18. Core: `internal/kit/ledger/{ledger,accounts,batch,validate,errors}.go`, `queries.sql`, generated `internal/ledgerdb`; tooling `sqlc.yaml`, `tools.mod` (sqlc v1.31.1, AD-15 / E39), `Taskfile.yml` `gen`, `scripts/check` `sqlc` step. Every path is in Files (`-check` passes).
   Tests changed after `test(P1-06)` 3a6bcb2: `0b3f1d7 test(P1-06): cover review round 1 fixes` (3 cases) and `8281d6b test(P1-06): cover anyshard after lock` (1 case), both added with the owner's review decisions; no test removed or weakened.
2. Traceability (`done_when` clauses as numbered in Goal; tests in Test map):
   | Clause | Test (file › name) | Result |
   | --- | --- | --- |
   | 1 one Batch per transaction | batch_test.go › `TestBatch_FlushesOnce`, `TestNewService_RejectsInvalidClasses`; batch_integration_test.go › `FlushPostsEntries` | pass |
   | 2 Σ = 0, two-legged holds | batch_test.go › `TestM1_FlushValidatesBeforeAnyWrite` (16 subtests) | pass |
   | 3 shards, lazy owner accounts | › `ShardAnyShardOnePerBatch`, `LazyOwnerAccountCreatedOnFirstUse`, `UnknownAccountRejectedBeforeWriting`, `OpenAccountIsIdempotent`, `OpenAccountKeepsBoundedAccountsUnsharded`; race › `ConcurrentOpenAccountsKeepBoundUnsharded` | pass |
   | 4 lock all accounts once, id order | › `LockReturnsBalances`, `LockedBatchPostsOnlyToLockedAccounts`, `LockedBatchDecidesByAccountID`, `LockedBatchAnyShardUsesLockedShard`; race › `LockHoldsUntilCommit`, `FlushLocksEveryAccountBeforeFirstWrite` | pass |
   | 5 inserts sorted by account | › `FlushInsertsPostingsSortedByAccount` | pass |
   | 6 unsealed | › `FlushInsertsUnsealed` | pass |
   | 7 23514 → ErrBoundViolated, 23505 → ErrAlreadyPosted | › `M4FlushMapsBoundViolation`, `M4FlushInSavepointThenContinue`, `M6FlushMapsDuplicateEntry`; race › `M4ConcurrentFlushesCannotOverdraw`, `M6ConcurrentDuplicateEntries` | pass |
   | 8 a hold resolves once | › `ResolvePostedMovesAmount`, `ResolveVoidedAndExpiredRelease`, `ResolvePostedAboveHeldRejected`, `M4ResolveFullyHeldBoundedAccount`, `SecondResolutionReturnsErrAlreadyResolved`, `ResolveUnknownHold`; race › `ConcurrentResolutionsResolveOnce` | pass |
   | 9 integration tests cover each path | all of the above, in both products (`TestLedger/{pay,tickets}`) | pass |
3. Guards (each mutated once, file restored with `git checkout`; details in Progress):
   | Guard | Invariant | Location | Test | Mutation |
   | --- | --- | --- | --- | --- |
   | Σ = 0 | M1 | validate.go:64 | `TestM1_…/unbalanced` | killed |
   | hold has two postings | M1, TD §3.2 | validate.go:50 | `TestM1_…/pending_three_postings` | killed |
   | int64 overflow of Σ | M1, E8 | validate.go:58 | `TestM1_…/sum_overflow` | killed |
   | `within_bound` → ErrBoundViolated | M4 | errors.go:55 | `M4FlushMapsBoundViolation`, `M4ConcurrentFlushesCannotOverdraw` | killed |
   | entries key → ErrAlreadyPosted | M6 | errors.go:57 | `M6FlushMapsDuplicateEntry`, `M6ConcurrentDuplicateEntries` | killed |
   | D12 check after the lock | TD §3.2 | batch.go:161 | `SecondResolutionReturnsErrAlreadyResolved`, `ConcurrentResolutionsResolveOnce` | killed (removed; moved before the lock) |
   | `pending_resolutions_pkey` mapping | TD §3.2 | errors.go:59 | — | survived: equivalent, unreachable behind D12 (planned) |
   | resolutions before postings | M4 | batch.go:359 | `M4ResolveFullyHeldBoundedAccount` | killed |
   | one `lock_accounts` before the first write | M4 Prevent, Pay §18.1 / Tickets §28.1 | batch.go:156, 321 | `FlushLocksEveryAccountBeforeFirstWrite` | killed (removed; moved after inserts) |
   | `Lock` locks (FOR UPDATE) | M4 | ledgerdb/queries.sql.go:276 | `LockHoldsUntilCommit` | killed |
   | locked batch decides by id | D6 | batch.go:273, 325 | `LockedBatchPostsOnlyToLockedAccounts`, `LockedBatchDecidesByAccountID` | killed (coverage check; lazy creation; reference instead of id) |
   | `AnyShard` after Lock → locked shard | D6 | accounts.go:123, 150 | `LockedBatchAnyShardUsesLockedShard` | killed |
   | shard per batch | D5 | accounts.go:177 | `ShardAnyShardOnePerBatch` | killed (always 0; per entry) |
   | lazy creation | D7 | accounts.go:192 | `LazyOwnerAccountCreatedOnFirstUse` | killed |
   | POSTED ≤ held in Go | TD §3.2, D14 | batch.go:204 | `ResolvePostedAboveHeldRejected` | killed |
   | unsealed insert | TD §3.3 | batch.go:369 | `FlushInsertsUnsealed` | killed |
   | postings sorted by account | TD §3.3 | ledgerdb/queries.sql.go:163 | `FlushInsertsPostingsSortedByAccount` | killed (ORDER BY removed); ordinal → entry id survived: equivalent while UUIDv7 increases |
   | OpenAccount mismatch | D8 | accounts.go:60 | `OpenAccountIsIdempotent` | killed |
   | lazy class: shard 0, class bound | M4, D8 | accounts.go:42 | `OpenAccountKeepsBoundedAccountsUnsharded` | killed |
   | bounded account unsharded across rows | M4, TD §3.4 | accounts.go:50 | `OpenAccountKeepsBoundedAccountsUnsharded` | killed |
   | advisory lock before the sibling check | M4, D8 | accounts.go:47 | `ConcurrentOpenAccountsKeepBoundUnsharded` | killed |
4. Verify (on cb52ddc):
   - `go test ./internal/kit/ledger/...` → `ok github.com/imlukasd/Bastion/internal/kit/ledger 5.535s`; `-v`: 226 PASS, 0 FAIL (70 Batch cases across pay and tickets).
   - `task check` → `check OK`.
   - `task test` (`-race`, full suite) → 10 packages ok.
   - `go test -race -count=20 -run 'TestLedger/.*/BatchRace' ./internal/kit/ledger/` → ok 83.5 s (earlier runs 71.9 s, 71.4 s; failures seen only in container start-up, the known testcontainers flake in NOW.md).
5. Spec: TD §3.3 updated in 31cd694 per Contracts › TD edit (OpenAccount, ErrNotLocked, per-batch shards, Lock rule, lazy classes); E16 gains the kit SQL location; AGENTS.md lists `task gen`. Deviation from the brief's Contracts: the owner predicate of `FindAccount`/`ListShards` (`owner_id = $x OR ($x IS NULL AND owner_id IS NULL)` instead of `IS NOT DISTINCT FROM`, which seq-scans), reported to the owner on 2026-12-08 and written into Contracts in 51715f3. No change to docs/01, 02, 04.
6. Decisions during the item: owner decided sqlc now, shard per batch with a complete Lock, Class + OpenAccount (brief D5–D8). Review round 1 (owner): sibling checks under an advisory lock; a locked batch decides by account id and creates no account. Review round 2 (owner): `AnyShard` after `Lock` resolves to the lowest locked shard. Writer: postings carry a call ordinal (D11); a 32 767-posting cap per entry (smallint `seq`); `OpenAccount` and `Flush` need READ COMMITTED (AD-09), noted in their doc comments and Locks.
7. Review: round 1 CHANGES NEEDED → 2 majors fixed (D8 bounds across rows, E32/D6 untested reference check), 6 minors fixed (ordinal; `locked` after success; FindAccount doc, E37; race row for concurrent OpenAccount; predicate recorded; `-race -count=20` recorded). Round 2 APPROVE with 1 major fixed (D6 `AnyShard` after `Lock(shard k)` failed at random) and 4 minors fixed (remember `AnyShard` lookups; READ COMMITTED, AD-09; advisory lock order in Locks; stale Surprises marked superseded).
8. Follow-ups:
   - Open (NOW.md): integration tests flake on testcontainers start-up (about 1 run in 4); `lock_timeout` spec gap (P1-03 D15).
   - Resolved here: the P1-04 open question on where generated sqlc code lives (`internal/kit/ledger/internal/ledgerdb`, E16).
   - Next: P1-07 Ledger sealer and chain verification, or P1-08 Ledger property tests (both critical, both depend on this item).
