# P1-05 — Ledger kit: schema, triggers and privileges

Executor: strong · Owner: Claude · Started: 2026-12-07 · Approved: 2026-12-07
Skip: none

## Goal
The item's `done_when`, one clause per line:
1. The TD §3.1 schema and triggers exist in both databases.
2. Integration tests show: an unbalanced entry fails at commit (M1).
3. Balances change only through the triggers, and the application role cannot update balance columns (M2).
4. UPDATE and DELETE on entries, postings, resolutions and seals are rejected (M3).
5. `within_bound` rejects a bound violation with 23514 (M4).
6. A second entry with the same (kind, reference_id) fails with 23505 (M6).

## Spec
- TD §1.1: "Amounts are `int64` minor units stored as `bigint`; currency VND (exponent 0); every amount has a `currency char(3)`." "No floating point on any money path, including tests."
- TD §1.3: "The database clock decides: expiry, leases, countdowns, locks, limit periods and windows use `now()` inside SQL".
- TD §1.4: "one schema per module; … ledger kinds `lower_snake`."
- TD §1.5: "`23505` | Duplicate effect | "Already done"; never retried"; "`23514` | A guard or bound was hit | Domain error"; "`40001` / `40P01` | Serialization failure / deadlock | Whole-transaction retry ≤ 3".
- TD §2: "**Lock, then mutate, then post:** a transaction takes row locks in its product's lock order (§18.1, §28.1), mutates, then flushes one ledger batch."
- TD §3: "Each product runs its own instance, with its own chart (§9, §20) and hash chain."
- TD §3.1 Schema (DDL, quoted as the base of Contracts):
  ```sql
  CREATE TABLE ledger.accounts (
    id uuid PRIMARY KEY, code text NOT NULL, owner_id uuid, shard smallint NOT NULL DEFAULT 0,
    currency char(3) NOT NULL, normal_side text NOT NULL CHECK (normal_side IN ('debit','credit')),
    posted bigint NOT NULL DEFAULT 0,
    pending_dr bigint NOT NULL DEFAULT 0 CHECK (pending_dr >= 0),
    pending_cr bigint NOT NULL DEFAULT 0 CHECK (pending_cr >= 0),
    lower_bound bigint,                                                    -- on the available balance
    UNIQUE NULLS NOT DISTINCT (code, owner_id, shard, currency),
    CONSTRAINT within_bound CHECK (lower_bound IS NULL OR
      (CASE normal_side WHEN 'credit' THEN -posted - pending_dr ELSE posted - pending_cr END) >= lower_bound),  -- M4
    CONSTRAINT bounded_accounts_unsharded CHECK (lower_bound IS NULL OR shard = 0)
  );
  CREATE TABLE ledger.entries (
    id uuid PRIMARY KEY, kind text NOT NULL, phase text NOT NULL CHECK (phase IN ('pending','posted')),
    currency char(3) NOT NULL, reference_type text NOT NULL, reference_id uuid NOT NULL,
    pending_expires_at timestamptz,
    xact_id xid8 NOT NULL DEFAULT pg_current_xact_id(),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (kind, reference_id),                                           -- M6
    CHECK ((phase = 'pending') = (pending_expires_at IS NOT NULL))
  );
  CREATE TABLE ledger.postings (
    entry_id uuid NOT NULL REFERENCES ledger.entries(id), seq smallint NOT NULL,
    account_id uuid NOT NULL REFERENCES ledger.accounts(id),
    amount bigint NOT NULL CHECK (amount <> 0),                            -- + debit, − credit
    PRIMARY KEY (entry_id, seq)
  );
  CREATE TABLE ledger.pending_resolutions (
    pending_entry_id uuid PRIMARY KEY REFERENCES ledger.entries(id),
    outcome text NOT NULL CHECK (outcome IN ('POSTED','VOIDED','EXPIRED')),
    posted_amount bigint NOT NULL DEFAULT 0 CHECK (posted_amount >= 0),
    resolving_entry_id uuid REFERENCES ledger.entries(id),
    resolved_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((outcome = 'POSTED') = (resolving_entry_id IS NOT NULL))
  );
  CREATE TABLE ledger.unsealed (entry_id uuid PRIMARY KEY);
  CREATE TABLE ledger.seals (seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    entry_id uuid NOT NULL UNIQUE REFERENCES ledger.entries(id),
    entry_hash bytea NOT NULL, chain_hash bytea NOT NULL, sealed_at timestamptz NOT NULL DEFAULT now());
  ```
- TD §3.1 triggers (`SECURITY DEFINER`): "`postings_apply` | Applies a posting to `posted` (posted entries) or `pending_dr`/`pending_cr` (pending entries); `within_bound` fires immediately"; "`resolutions_apply` | Releases the pending amounts of a resolved hold"; "`entry_balanced`, `posting_balanced` (deferred) | At commit: ≥ 2 postings (2 if pending), Σ = 0 (M1)"; "`reject_mutation` | Rejects updates and deletes on entries, postings, resolutions, seals (M3)". "Application roles cannot update balance columns: **balances change only through these triggers** (M2)."
- TD §3.2:
  ```
  posted(a)     = Σ amount    of postings of a in posted entries
  pending_dr(a) = Σ amount    of postings of a with amount > 0 in unresolved pending entries
  pending_cr(a) = Σ (−amount) of postings of a with amount < 0 in unresolved pending entries
  available(a)  = −posted − pending_dr   (credit-normal)   |   posted − pending_cr   (debit-normal)
  ```
  "Outgoing holds reduce availability; incoming holds never add to it. A hold has two postings and resolves once (`POSTED` ≤ held amount, `VOIDED`, `EXPIRED`)."
- TD §3.3 (context for `lock_accounts`; the Go API is P1-06): "`Flush` validates (Σ = 0; holds two-legged), resolves shards (`hash(entry_id) mod N`) and lazy owner accounts, locks all accounts once `ORDER BY id FOR UPDATE` (the last lock level of each product), inserts entries, resolutions and postings sorted by account, inserts `unsealed`, and maps `23514 within_bound` → `ErrBoundViolated`, `23505 (kind, reference_id)` → `ErrAlreadyPosted`. Callers that may hit a bound and continue flush inside a savepoint."
- TD §3.4: "Unbounded hot accounts have N shards; `ledger.account_balances` sums them; bounded accounts cannot be sharded." "The sealer (250 ms singleton) appends `(entry_hash, chain_hash)` rows in sealing order; the auditor re-verifies."
- TD §8.3 Roles: "`pay_owner` (schemas, `SECURITY DEFINER` functions, migrations); `pay_app` (`SELECT`, `INSERT`; `UPDATE` only on status, counter and lease columns; no `UPDATE`/`DELETE` on ledger tables, …)". TD §19: "Roles: `tickets_owner`, `tickets_app`, `tickets_auditor`, `tickets_ops`, with the same rules as Pay".
- TD §18.1 level 6 and TD §28.1 level 12: "`ledger.accounts` | id, once, through one batch" (the last lock level in each product).
- INV §2.1: "Postings are signed (**+ debit, − credit**); a pending entry has two postings and resolves once."
- INV M1: "For every entry: Σ postings = 0 per currency; ≥ 2 postings; exactly 2 if pending. Corollaries: Σ posted = 0 and Σ pending_dr = Σ pending_cr over each ledger." Pitfalls: "posting two halves in different transactions." Detect (ledger-wide): `SELECT currency FROM ledger.accounts GROUP BY currency HAVING SUM(posted) <> 0 OR SUM(pending_dr) <> SUM(pending_cr);`
- INV M2: "`posted`, `pending_dr`, `pending_cr` equal §2.1 for every account." Prevent: "no application role may update balance columns; only `SECURITY DEFINER` triggers change them, with the postings; resolutions keyed by the pending entry." Detect:
  ```sql
  WITH open_pending AS (
    SELECT e.id FROM ledger.entries e
    LEFT JOIN ledger.pending_resolutions r ON r.pending_entry_id = e.id
    WHERE e.phase = 'pending' AND r.pending_entry_id IS NULL
  ), calc AS (
    SELECT p.account_id,
           COALESCE(SUM(p.amount)  FILTER (WHERE e.phase = 'posted'), 0)                AS posted,
           COALESCE(SUM(p.amount)  FILTER (WHERE o.id IS NOT NULL AND p.amount > 0), 0)  AS pending_dr,
           COALESCE(-SUM(p.amount) FILTER (WHERE o.id IS NOT NULL AND p.amount < 0), 0)  AS pending_cr
    FROM ledger.postings p JOIN ledger.entries e ON e.id = p.entry_id
    LEFT JOIN open_pending o ON o.id = e.id GROUP BY p.account_id
  )
  SELECT a.id FROM ledger.accounts a LEFT JOIN calc c ON c.account_id = a.id
  WHERE (a.posted, a.pending_dr, a.pending_cr)
     <> (COALESCE(c.posted, 0), COALESCE(c.pending_dr, 0), COALESCE(c.pending_cr, 0));
  ```
- INV M3: "Entries, postings, resolutions and seals are never updated or deleted". Prevent: "privileges; `reject_mutation`; corrections as new entries". Detect: "`has_table_privilege` for `pay_app` and `tickets_app` must be false for `UPDATE`/`DELETE` on ledger tables". Pitfalls: "migrations that rewrite ledger rows."
- INV M4: "Pay: `CUSTOMER_WALLET` available ≥ 0 …" Prevent: "`CHECK within_bound`; holds first; accounts locked once per transaction in id order; bounded accounts never sharded". Pitfalls: "counting incoming holds as available; sharding a bounded account; checking in Go without the lock."
- INV M6, Ledgers row: "`UNIQUE (kind, reference_id)`".
- ARCH §7.1 rule 2: "each kit instance owns its schema in its product's database."
- ENGINEERING: E16 "SQL lives in `db/<product>/queries/*.sql` and is generated with sqlc"; E22 "A constraint that protects an invariant is named and has a test that fails without it"; E23 "Migrations are forward-only; an applied migration is never edited"; E29 real PostgreSQL; E30 test names `TestM4_…`; E31 "Assertions check stored facts"; E32 mutation check; E33 "no `time.Sleep` for synchronization (poll with a deadline)"; E34 tests never weakened.
- AGENTS.md › Commands: "A migration file never contains `COMMIT`, `ROLLBACK` or `END`"; migrations run as `pay_owner` / `tickets_owner`. Baseline `0001_baseline.sql` (P1-02 D8) already revokes `EXECUTE` on functions from `PUBLIC` by default.

## Decisions
| # | Question | Decision | By | Why |
| --- | --- | --- | --- | --- |
| D1 | One source or two migration files | Two hand-written files `db/pay/migrations/0002_ledger.sql` and `db/tickets/migrations/0002_ledger.sql`, byte-identical except that `pay_app` reads `tickets_app`. The unit test `TestMigrations_LedgerIdentical` (runs under `-short`, so in `task check`) fails when they drift. | owner (2026-12-07) | Applied migrations are immutable (E23), so a shared template would not stay the source of later changes; every later ledger change is a new pair of files. The test keeps both kit instances on one schema, which P1-06's single Go package needs. |
| D2 | Constraint names | TD's anonymous table-level constraints get names: `accounts_code_owner_shard_currency_key`, `entries_kind_reference_id_key` (M6), `entries_pending_expiry`, `resolutions_posted_has_entry`. Column checks, keys and foreign keys keep PostgreSQL's default names (`accounts_pending_dr_check`, `postings_pkey`, `postings_account_id_fkey`, …), listed in Contracts. | writer | E22: a constraint protecting an invariant is named. P1-06 maps errors by constraint name, so the names are contract. The DDL is otherwise TD §3.1 verbatim. |
| D3 | SQLSTATEs raised by the triggers | Guard violations raise `23514` (`check_violation`) with `CONSTRAINT` set to the rule name (`entry_balanced`, `posting_balanced`, `posting_same_transaction`, `posting_currency`, `resolution_of_pending`, `resolution_amount`). `reject_mutation` raises `23001` (`restrict_violation`). | writer, spike | `platform/db.MapError` already maps 23514 to `ErrCheckViolation`, and P1-06 tells `within_bound` apart by constraint name (spiked: the server reports `RAISE … USING CONSTRAINT` in the error's constraint field, which pgx exposes as `pgconn.PgError.ConstraintName`). 23001 is not mapped, because an attempt to rewrite the ledger is a bug, not a domain outcome. The tests can also tell the privilege layer (42501) from the trigger layer (23001). |
| D4 | How M1 is checked | Both deferred constraint triggers call one function, `ledger.assert_entry_balanced(entry, rule)`: `entry_balanced` (after INSERT on entries) and `posting_balanced` (after INSERT on postings), both `DEFERRABLE INITIALLY DEFERRED`. Rule: count ≥ 2, Σ = 0 (`numeric`, no overflow), count = 2 if pending. | writer, spike | `entry_balanced` alone catches an entry with no postings. `posting_balanced` catches a posting added after `SET CONSTRAINTS ledger.entry_balanced IMMEDIATE` already passed. Spiked: that case commits without `posting_balanced`, so neither trigger is redundant. |
| D5 | A posting written in a later transaction | `postings_apply` rejects a posting whose entry's `xact_id` is not `pg_current_xact_id()` (`posting_same_transaction`). | writer (addition to TD §3.1) | M1 pitfall "posting two halves in different transactions"; an entry is complete at its commit. A later balanced pair (+x, −x) would pass M1 but change an entry that the sealer may already have hashed (M3). `pg_current_xact_id()` is the top-level id, so savepoints (TD §3.3) still pass. Spiked. |
| D6 | A posting in another currency | `postings_apply` rejects a posting whose account currency differs from the entry's currency (`posting_currency`). | writer (addition to TD §3.1) | M1 is "Σ = 0 per currency", and an entry carries one currency. Without this guard, a VND entry could post to a USD account and still sum to 0. Spiked. |
| D7 | Guards on resolutions | `resolutions_apply` rejects (a) a target entry that is not pending (`resolution_of_pending`); (a2) a hold that does not have both its postings yet (`resolution_of_complete_hold`; added after G5 round 1, D20); (b) a `posted_amount` above the held amount (the positive posting), or a non-zero `posted_amount` with `VOIDED`/`EXPIRED` (`resolution_amount`). Then it releases both postings' pending amounts. Resolving once is the primary key (23505). Not checked here: whether an `EXPIRED` resolution comes after `pending_expires_at` (owned by the pending expirer, P2-02), and whether the resolving entry moves exactly `posted_amount` (Go validation, P1-06). | writer (addition to TD §3.1) | (a) protects M2: releasing a posted entry would subtract amounts that were never held. (b) is TD §3.2 "POSTED ≤ held amount". (a2): without it a resolution inserted before the hold's postings sees no held amount (NULL), passes (b) and releases nothing (G5 round 1 blocker, reproduced). A posting added after the resolution would be a third posting of a pending entry, which M1 rejects at commit, so no second guard in `postings_apply` is needed. Consequence: one batch cannot create and resolve the same hold. Spiked. |
| D8 | Whom `reject_mutation` stops | Every role, the owner included (row trigger `reject_mutation` BEFORE UPDATE OR DELETE). Plus a statement trigger `reject_truncate` BEFORE TRUNCATE on the same four tables, because row triggers do not see TRUNCATE. The owner (and a superuser) can still disable triggers (`ALTER TABLE … DISABLE TRIGGER`) or update balance columns directly; detecting that is the auditor's job (P1-14: `pg_trigger.tgenabled`, trigger and function definitions, privileges). | owner (2026-12-07) | INV M3 pitfall: "migrations that rewrite ledger rows" run as the owner. Spiked: owner UPDATE, DELETE and TRUNCATE (also `TRUNCATE accounts CASCADE`) raise 23001. |
| D9 | Application-role privileges | `USAGE` on schema `ledger`; `SELECT` on all six tables; `INSERT` column by column where a column is a balance, the database clock or the transaction id: accounts without `posted`, `pending_dr`, `pending_cr`; entries without `xact_id`, `created_at`; resolutions without `resolved_at`; seals without `seq`, `sealed_at`; postings and unsealed in full. No `UPDATE`, `DELETE` or `TRUNCATE` on any ledger table. `EXECUTE` only on `ledger.lock_accounts`. | owner (2026-12-07) | M2: with table-wide INSERT the app could create an account with `posted = −1 000 000` (money from nothing; spiked: column grants deny it with 42501). TD §1.3: timestamps come from the database clock. Trigger functions need no `EXECUTE` grant to fire (spiked as `pay_app`). |
| D10 | Rows leaving `ledger.unsealed` | Not in this item: `pay_app` has `SELECT` and `INSERT` only. P1-07 decides how the sealer removes rows (the writer will propose an AFTER INSERT trigger on `seals` that deletes the matching `unsealed` row, so no role needs `DELETE`). | owner (2026-12-07) | TD §8.3 gives `pay_app` no DELETE on ledger tables, and the sealer does not exist yet. |
| D11 | How the app locks accounts, given that `FOR UPDATE` and `FOR SHARE` need the UPDATE privilege (spiked: 42501 for `pay_app`) | `ledger.lock_accounts(ids uuid[]) RETURNS SETOF ledger.accounts`, `SECURITY DEFINER`, body `SELECT * … WHERE id = ANY (ids) ORDER BY id FOR UPDATE`, `EXECUTE` granted to the app role. Row locks belong to the caller's transaction (spiked: a second session waits, `lock_timeout` 1 s fires). Alternative rejected: column UPDATE on a harmless column plus a trigger blocking direct updates (more surface, and a direct UPDATE would still lock and fire). TD §3.1 and §3.3 are updated in the feat commit. | owner (2026-12-07) | Without it P1-06 cannot lock accounts at all; with it the lock order lives in one place in SQL. |
| D12 | `SECURITY DEFINER` hygiene | Every ledger function sets `SET search_path = ''` and schema-qualifies every name; `pg_catalog` stays implicit. | writer | Otherwise a role that can create objects earlier in the search path could hijack an owner function. The catalog test asserts it for every function. |
| D13 | `TestStack_MigrationsApplied` expects exactly one migration row, so `0002` breaks it | `checkBaselineRecorded` asserts the first row is version 1 with the baseline file's SHA-256, and no longer asserts the row count. The change is in the `test(P1-05)` commit. | owner (2026-12-07) | The test's purpose (P1-02 clause 2) is the baseline, not the number of migrations. Each later migration is checked by its own item's tests (here `Schema_*`). |
| D14 | Test layout | One container for the package: `TestLedger` calls `dbtest.StartPostgres` once and runs subtests `TestLedger/{pay,tickets}/<Case>`. Each case creates its own accounts and entries with fresh `ids.New()` ids, so cases are independent and run `t.Parallel()`. Case names start with the invariant (E30): `M1_…`, `M2_…`, `Schema_…`, `Lock_…`. | writer | About 30 cases × 2 products. One container instead of 60 keeps the suite fast and lowers the Docker flake rate noted in NOW.md. |
| D15 | Synchronizing the race tests | The blocked statement runs in a goroutine on its own connection. The test polls `pg_stat_activity` from an observer connection until that backend's pid shows `wait_event_type = 'Lock'`, with a 30 s deadline, and never sleeps (E33). Every blocking call has a 30 s context deadline. | writer | Deterministic; spiked with psql. |
| D16 | Lock-order test independent of the plan | `Lock_LockAccountsInIDOrder` inserts the higher id first, and the waiting session sets `enable_indexscan`, `enable_bitmapscan` and `enable_indexonlyscan` to `off`, so the scan follows physical order and only `ORDER BY id` decides the lock order. | writer, spike | Spiked: with `ORDER BY` the higher id stays free while the call waits on the lower one. Without it, the higher id is locked first (`NOWAIT` fails), so the mutant is caught. An index scan could return id order by accident and hide the mutant. |
| D17 | sqlc | Not used in this item. Tests write raw SQL through pgx, because they test the schema itself, including statements that must fail. sqlc arrives with the first module queries (P1-06; the open question on its location is decided there). | writer | E16 is about module queries; the archtest consequence for generated code does not arise yet. |
| D18 | Spec text | TD §3.1 gets the additions of D5–D9 and D11 (Contracts › TD edits), and TD §3.3 names `ledger.lock_accounts`, in the same commit as the SQL. INV is unchanged: the additions implement M1–M4 as stated. | writer (owner approves with the brief) | AGENTS.md: spec changes go in with the code, after owner approval. |
| D19 | Executor and gates | `Executor: strong`; no skipped gate. | writer | Critical item (README › Choosing the executor). |
| D20 | G5 round 1 findings (2026-12-07) | Blocker: add guard (a2) of D7 in `resolutions_apply` only. Fix it by editing `0002_ledger.sql` in place, not with a `0003`: the file has never left this branch (applied only to the local stack and to test containers), so the local volume is reset with `task down -- -v`, `task up`, `task migrate`. Minor findings, all taken: `Lock_LockAccountsHoldsUntilCommit` blocks B while A has only called `lock_accounts`; new `Lock_PostingWaitsForLockAccounts` and `M6_ConcurrentDuplicateSucceedsAfterRollback`; `Schema_ObjectsExist` asserts the app's EXECUTE only on `lock_accounts`; D8 and `doc.go` wording; notes for P1-06 (insert the resolution before the resolving entry's postings, TD §3.3 order) and P1-14 (trigger drift). The mutant `FOR UPDATE` → `FOR NO KEY UPDATE` in `lock_accounts` is accepted as equivalent: every writer of an account row also UPDATEs it, which conflicts with either lock. | owner (blocker guard, edit in place); writer (minor findings, delegated by the owner) | E23 protects migrations that others have applied; this one has not been. One guard is enough (D7). |

## Files
Create:
- `db/pay/migrations/0002_ledger.sql`
- `db/tickets/migrations/0002_ledger.sql`
- `internal/kit/ledger/migrations_test.go`
- `internal/kit/ledger/*_integration_test.go`
Modify:
- `internal/platform/db/dbtest/stack_test.go`: `checkBaselineRecorded` per D13
- `internal/kit/ledger/doc.go`: names the schema files and the triggers that own the balances
- `docs/03-technical-design.md`: TD §3.1 trigger table, privileges sentence and `lock_accounts`; TD §3.3 lock wording (D18)

## Contracts

### Migration `0002_ledger.sql` (Pay; the Tickets file has `tickets_app` in place of `pay_app`)

```sql
-- Ledger kit schema (P1-05; TD §3.1, §3.2; INV M1–M4, M6). Runs as the owner.
-- db/pay and db/tickets hold the same file except the application role;
-- internal/kit/ledger TestMigrations_LedgerIdentical keeps them so.

CREATE SCHEMA ledger;

CREATE TABLE ledger.accounts (
  id uuid PRIMARY KEY, code text NOT NULL, owner_id uuid, shard smallint NOT NULL DEFAULT 0,
  currency char(3) NOT NULL, normal_side text NOT NULL CHECK (normal_side IN ('debit','credit')),
  posted bigint NOT NULL DEFAULT 0,
  pending_dr bigint NOT NULL DEFAULT 0 CHECK (pending_dr >= 0),
  pending_cr bigint NOT NULL DEFAULT 0 CHECK (pending_cr >= 0),
  lower_bound bigint,                                                    -- on the available balance
  CONSTRAINT accounts_code_owner_shard_currency_key UNIQUE NULLS NOT DISTINCT (code, owner_id, shard, currency),
  CONSTRAINT within_bound CHECK (lower_bound IS NULL OR
    (CASE normal_side WHEN 'credit' THEN -posted - pending_dr ELSE posted - pending_cr END) >= lower_bound),  -- M4
  CONSTRAINT bounded_accounts_unsharded CHECK (lower_bound IS NULL OR shard = 0)
);

CREATE TABLE ledger.entries (
  id uuid PRIMARY KEY, kind text NOT NULL, phase text NOT NULL CHECK (phase IN ('pending','posted')),
  currency char(3) NOT NULL, reference_type text NOT NULL, reference_id uuid NOT NULL,
  pending_expires_at timestamptz,
  xact_id xid8 NOT NULL DEFAULT pg_current_xact_id(),
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT entries_kind_reference_id_key UNIQUE (kind, reference_id),  -- M6
  CONSTRAINT entries_pending_expiry CHECK ((phase = 'pending') = (pending_expires_at IS NOT NULL))
);

CREATE TABLE ledger.postings (
  entry_id uuid NOT NULL REFERENCES ledger.entries(id), seq smallint NOT NULL,
  account_id uuid NOT NULL REFERENCES ledger.accounts(id),
  amount bigint NOT NULL CHECK (amount <> 0),                            -- + debit, − credit
  PRIMARY KEY (entry_id, seq)
);

CREATE TABLE ledger.pending_resolutions (
  pending_entry_id uuid PRIMARY KEY REFERENCES ledger.entries(id),
  outcome text NOT NULL CHECK (outcome IN ('POSTED','VOIDED','EXPIRED')),
  posted_amount bigint NOT NULL DEFAULT 0 CHECK (posted_amount >= 0),
  resolving_entry_id uuid REFERENCES ledger.entries(id),
  resolved_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT resolutions_posted_has_entry CHECK ((outcome = 'POSTED') = (resolving_entry_id IS NOT NULL))
);

CREATE TABLE ledger.unsealed (entry_id uuid PRIMARY KEY);

CREATE TABLE ledger.seals (seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  entry_id uuid NOT NULL UNIQUE REFERENCES ledger.entries(id),
  entry_hash bytea NOT NULL, chain_hash bytea NOT NULL, sealed_at timestamptz NOT NULL DEFAULT now());

-- postings_apply (TD §3.1): applies a posting to the cached balances (M2).
-- Guards: the posting is written in its entry's transaction, and its account
-- has the entry's currency (M1 per currency). within_bound fires on the UPDATE.
CREATE FUNCTION ledger.postings_apply() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  e_phase text; e_currency char(3); e_xact xid8; a_currency char(3);
BEGIN
  SELECT phase, currency, xact_id INTO e_phase, e_currency, e_xact
    FROM ledger.entries WHERE id = NEW.entry_id;
  IF e_xact <> pg_current_xact_id() THEN
    RAISE EXCEPTION 'ledger: posting % of entry % is not written in the entry''s transaction', NEW.seq, NEW.entry_id
      USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_same_transaction';
  END IF;
  SELECT currency INTO a_currency FROM ledger.accounts WHERE id = NEW.account_id;
  IF a_currency <> e_currency THEN
    RAISE EXCEPTION 'ledger: account % has currency %, entry % has %', NEW.account_id, a_currency, NEW.entry_id, e_currency
      USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_currency';
  END IF;
  IF e_phase = 'posted' THEN
    UPDATE ledger.accounts SET posted = posted + NEW.amount WHERE id = NEW.account_id;
  ELSIF NEW.amount > 0 THEN
    UPDATE ledger.accounts SET pending_dr = pending_dr + NEW.amount WHERE id = NEW.account_id;
  ELSE
    UPDATE ledger.accounts SET pending_cr = pending_cr - NEW.amount WHERE id = NEW.account_id;
  END IF;
  RETURN NULL;
END $$;
CREATE TRIGGER postings_apply AFTER INSERT ON ledger.postings
  FOR EACH ROW EXECUTE FUNCTION ledger.postings_apply();

-- resolutions_apply (TD §3.1, §3.2): releases the pending amounts of a resolved
-- hold. Guards: the target is a pending entry with both its postings; POSTED
-- moves at most the held amount; VOIDED and EXPIRED move nothing.
CREATE FUNCTION ledger.resolutions_apply() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  e_phase text; n bigint; held bigint;
BEGIN
  SELECT phase INTO e_phase FROM ledger.entries WHERE id = NEW.pending_entry_id;
  IF e_phase <> 'pending' THEN
    RAISE EXCEPTION 'ledger: entry % is not pending', NEW.pending_entry_id
      USING ERRCODE = 'check_violation', CONSTRAINT = 'resolution_of_pending';
  END IF;
  SELECT count(*), max(amount) INTO n, held FROM ledger.postings WHERE entry_id = NEW.pending_entry_id;
  IF n <> 2 THEN
    RAISE EXCEPTION 'ledger: hold % has % postings; a hold is resolved after both are written', NEW.pending_entry_id, n
      USING ERRCODE = 'check_violation', CONSTRAINT = 'resolution_of_complete_hold';
  END IF;
  IF NEW.posted_amount > held OR (NEW.outcome <> 'POSTED' AND NEW.posted_amount <> 0) THEN
    RAISE EXCEPTION 'ledger: resolution % of entry % moves %, held %', NEW.outcome, NEW.pending_entry_id, NEW.posted_amount, held
      USING ERRCODE = 'check_violation', CONSTRAINT = 'resolution_amount';
  END IF;
  UPDATE ledger.accounts a SET
      pending_dr = a.pending_dr - CASE WHEN p.amount > 0 THEN p.amount ELSE 0 END,
      pending_cr = a.pending_cr - CASE WHEN p.amount < 0 THEN -p.amount ELSE 0 END
    FROM ledger.postings p
   WHERE p.entry_id = NEW.pending_entry_id AND a.id = p.account_id;
  RETURN NULL;
END $$;
CREATE TRIGGER resolutions_apply AFTER INSERT ON ledger.pending_resolutions
  FOR EACH ROW EXECUTE FUNCTION ledger.resolutions_apply();

-- entry_balanced, posting_balanced (TD §3.1, INV M1): at commit, an entry has
-- at least 2 postings, exactly 2 if pending, and sums to 0.
CREATE FUNCTION ledger.assert_entry_balanced(entry uuid, rule text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  e_phase text; n bigint; total numeric;
BEGIN
  SELECT phase INTO e_phase FROM ledger.entries WHERE id = entry;
  SELECT count(*), coalesce(sum(amount), 0) INTO n, total FROM ledger.postings WHERE entry_id = entry;
  IF n < 2 OR total <> 0 OR (e_phase = 'pending' AND n <> 2) THEN
    RAISE EXCEPTION 'ledger: entry % (%) is unbalanced: % postings, sum %', entry, e_phase, n, total
      USING ERRCODE = 'check_violation', CONSTRAINT = rule;
  END IF;
END $$;

CREATE FUNCTION ledger.entry_balanced() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
BEGIN
  PERFORM ledger.assert_entry_balanced(NEW.id, 'entry_balanced');
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entry_balanced AFTER INSERT ON ledger.entries
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.entry_balanced();

CREATE FUNCTION ledger.posting_balanced() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
BEGIN
  PERFORM ledger.assert_entry_balanced(NEW.entry_id, 'posting_balanced');
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER posting_balanced AFTER INSERT ON ledger.postings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.posting_balanced();

-- reject_mutation (TD §3.1, INV M3): entries, postings, resolutions and seals
-- are append-only for every role, the owner included; TRUNCATE too.
CREATE FUNCTION ledger.reject_mutation() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
BEGIN
  RAISE EXCEPTION 'ledger: % on ledger.% is rejected: the ledger is append-only (INV M3)', TG_OP, TG_TABLE_NAME
    USING ERRCODE = 'restrict_violation';
END $$;
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.entries
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.postings
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.pending_resolutions
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.seals
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.entries
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.postings
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.pending_resolutions
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.seals
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();

-- lock_accounts (TD §3.3, §18.1 level 6, §28.1 level 12): locks the given
-- accounts once, in id order, and returns their balances. FOR UPDATE needs the
-- UPDATE privilege, which the application role must not have (M2), so the lock
-- is taken by this owner function; row locks belong to the caller's transaction.
CREATE FUNCTION ledger.lock_accounts(ids uuid[]) RETURNS SETOF ledger.accounts
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
  SELECT * FROM ledger.accounts WHERE id = ANY (ids) ORDER BY id FOR UPDATE
$$;

-- Application role (TD §8.3): SELECT and INSERT, no UPDATE, DELETE or
-- TRUNCATE on any ledger table (INV M3 Detect). INSERT is column-level where a
-- column is a balance (M2), the database clock (TD §1.3) or the transaction id.
GRANT USAGE ON SCHEMA ledger TO pay_app;
GRANT SELECT ON ledger.accounts, ledger.entries, ledger.postings,
  ledger.pending_resolutions, ledger.unsealed, ledger.seals TO pay_app;
GRANT INSERT (id, code, owner_id, shard, currency, normal_side, lower_bound) ON ledger.accounts TO pay_app;
GRANT INSERT (id, kind, phase, currency, reference_type, reference_id, pending_expires_at) ON ledger.entries TO pay_app;
GRANT INSERT ON ledger.postings, ledger.unsealed TO pay_app;
GRANT INSERT (pending_entry_id, outcome, posted_amount, resolving_entry_id) ON ledger.pending_resolutions TO pay_app;
GRANT INSERT (entry_id, entry_hash, chain_hash) ON ledger.seals TO pay_app;
GRANT EXECUTE ON FUNCTION ledger.lock_accounts(uuid[]) TO pay_app;
```

### Errors other code relies on

| Rule | When | SQLSTATE | `ConstraintName` |
| --- | --- | --- | --- |
| M1 | At COMMIT: an entry with < 2 postings, Σ ≠ 0, or a pending entry with ≠ 2 postings | 23514 | `entry_balanced` or `posting_balanced` |
| M1 | INSERT posting outside its entry's transaction | 23514 | `posting_same_transaction` |
| M1 | INSERT posting whose account currency ≠ entry currency | 23514 | `posting_currency` |
| M2 | INSERT resolution of an entry that is not pending | 23514 | `resolution_of_pending` |
| M2 | INSERT resolution of a hold that does not have both its postings yet | 23514 | `resolution_of_complete_hold` |
| M2 | INSERT resolution with `posted_amount` > held, or ≠ 0 for VOIDED/EXPIRED | 23514 | `resolution_amount` |
| M2/M3 | App role UPDATE/DELETE/TRUNCATE on a ledger table, INSERT into a withheld column, or `SELECT … FOR UPDATE/SHARE` on accounts | 42501 | — |
| M3 | Any role: UPDATE/DELETE/TRUNCATE on entries, postings, pending_resolutions, seals | 23001 | — |
| M4 | A posting or resolution drives available below `lower_bound`; raised at that INSERT, before commit | 23514 | `within_bound` |
| M4 | Account with `lower_bound` and `shard <> 0` | 23514 | `bounded_accounts_unsharded` |
| M6 | Second entry with the same (kind, reference_id) | 23505 | `entries_kind_reference_id_key` |
| M6 | Second resolution of a hold | 23505 | `pending_resolutions_pkey` |

Default-named constraints the tests cover: `accounts_normal_side_check`, `accounts_pending_dr_check`, `accounts_pending_cr_check`, `accounts_code_owner_shard_currency_key` (23505, NULL owners compare equal), `entries_phase_check`, `entries_pending_expiry`, `postings_amount_check`, `postings_pkey`, `postings_entry_id_fkey`, `postings_account_id_fkey` (23503), `pending_resolutions_outcome_check`, `pending_resolutions_posted_amount_check`, `resolutions_posted_has_entry`, `seals_entry_id_key`, `unsealed_pkey`.

### TD edits (D18)

TD §3.1, the trigger table becomes:

| Trigger or function (`SECURITY DEFINER`) | Effect |
| --- | --- |
| `postings_apply` | Applies a posting to `posted` (posted entries) or `pending_dr`/`pending_cr` (pending entries); `within_bound` fires immediately. Rejects a posting written outside its entry's transaction (`posting_same_transaction`) or to an account in another currency (`posting_currency`) |
| `resolutions_apply` | Releases the pending amounts of a resolved hold. Rejects a target that is not pending (`resolution_of_pending`) or does not have both its postings yet (`resolution_of_complete_hold`), and a `POSTED` amount above the held amount or a non-zero amount for `VOIDED`/`EXPIRED` (`resolution_amount`) |
| `entry_balanced`, `posting_balanced` (deferred) | At commit: ≥ 2 postings (2 if pending), Σ = 0 (M1) |
| `reject_mutation`, `reject_truncate` | Rejects updates, deletes and truncation of entries, postings, resolutions and seals, for every role (M3) |
| `ledger.lock_accounts(ids)` | Locks the accounts `ORDER BY id FOR UPDATE` and returns them; the application role has no `UPDATE` privilege, so this is how it locks |

The sentence after it becomes: "Application roles cannot update balance columns and insert accounts, entries, resolutions and seals without the balance, clock and transaction-id columns: **balances change only through these triggers** (M2). Guard violations raise `23514` with the rule as constraint name; `reject_mutation` raises `23001`."

TD §3.3: "locks all accounts once `ORDER BY id FOR UPDATE`" becomes "locks all accounts once `ORDER BY id FOR UPDATE` through `ledger.lock_accounts`".

### `TestStack_MigrationsApplied` (D13)
`checkBaselineRecorded` reports an error unless `schema_migrations` has at least one row, and the first row (by version) is version 1 with the SHA-256 of `0001_baseline.sql`. Its comment says so.

### Test helpers (package `ledger_test`, in `ledger_integration_test.go`)
- `type product struct{ name, ownerURL, appURL, appRole string }`, giving `pay` and `tickets` from `dbtest.Postgres`.
- Account and entry builders that insert through the app role with `ids.New()` ids, currency `VND`, kinds `test_*`, `reference_type` `test`.
- `pgCode(err) (code, constraint string)` via `errors.As(*pgconn.PgError)`.
- `waitForLockWait(t, observer, pid)` per D15.
- `m2Drift(t, conn) []uuid.UUID` runs the INV M2 Detect query; `m1Drift` runs the INV M1 ledger-wide query.

## Steps
1. G2: write `migrations_test.go`, the `*_integration_test.go` files of the Test map, and the D13 change. Verify:
   - `go test -short ./internal/kit/ledger/...` → FAIL, `TestMigrations_LedgerIdentical`: `open …/db/pay/migrations/0002_ledger.sql: no such file`.
   - `go test ./internal/kit/ledger/...` → every `TestLedger/*` case fails with 42P01 or 3F000 (`ledger` relations or schema do not exist).
   - `go test ./internal/platform/db/dbtest/ -run TestStack_MigrationsApplied` → ok.
   - `task check` → red only on `TestMigrations_LedgerIdentical`.
   Show the owner; on `ok tests` commit `test(P1-05): add ledger schema tests`.
2. Write `db/pay/migrations/0002_ledger.sql` exactly as Contracts, and the Tickets copy with `tickets_app`. Verify: `go test -short ./internal/kit/ledger/...` → ok.
3. Verify: `go test ./internal/kit/ledger/...` → ok (all cases, both products).
4. Apply the TD edits and `doc.go`. Verify: `task check` → `check OK`. Commit `feat(P1-05): add ledger schema migration` (SQL, TD, doc.go together).
5. Local stack: `task up && task migrate` → `migrate db/pay/migrations: applied 0002` and the same for tickets.
6. G3: `task test` → all ok under `-race`.
7. G4: apply each row of Mutations to a working copy of the migration (Pay file), run the named test with `go test ./internal/kit/ledger/ -run 'TestLedger/pay/<Case>'`, see it fail, then restore with `git checkout -- db/`. Record each result in the item report.
8. G5: `reviewer` subagent with P1-05 and the base commit; fix or raise its findings.
9. After G5 round 1 (D20): tests of the new Test map rows in a `test(P1-05)` commit (the guard's case fails before the fix); the guard in both `0002_ledger.sql` files, the TD row and `doc.go` in a `fix(P1-05)` commit; `task down -- -v && task up && task migrate`; then G3, G4 (all mutants again) and G5 round 2.

## Test map
All `TestLedger/…` cases run for both `pay` and `tickets`. Files are `internal/kit/ledger/<file>`.

| Clause | Test (file › name) | Asserts |
| --- | --- | --- |
| 1 | `migrations_test.go › TestMigrations_LedgerIdentical` | The Tickets file equals the Pay file once `tickets_app` is replaced by `pay_app`, and the Pay file grants to `pay_app` |
| 1 | `schema_integration_test.go › TestLedger/*/Schema_ObjectsExist` | 6 tables; the named constraints of Contracts; the 12 triggers with their tables, timing and deferrability; 7 functions, all `prosecdef` and `proconfig = {search_path=""}`; the app role has EXECUTE on `lock_accounts` and on no other ledger function |
| 1 | `schema_integration_test.go › TestLedger/*/Schema_ConstraintsRejectInvalidRows` | One subcase per default-named constraint in Contracts: the invalid row fails with the listed SQLSTATE and constraint name (owner connection for the `pending_dr`/`pending_cr` checks) |
| 1 | `internal/platform/db/dbtest/stack_test.go › TestStack_MigrationsApplied` | Baseline still recorded first with its checksum (D13) |
| 2 | `balance_integration_test.go › TestLedger/*/M1_UnbalancedEntryFailsAtCommit` | Inserts of (+100, −90) succeed, COMMIT fails 23514 (`entry_balanced`/`posting_balanced`); no entry, posting or balance change remains |
| 2 | `… › M1_EntryWithoutPostingsFailsAtCommit` | COMMIT fails 23514 `entry_balanced` |
| 2 | `… › M1_PendingEntryNeedsExactlyTwoPostings` | Pending (+20, −10, −10) fails at COMMIT with 23514 |
| 2 | `… › M1_PostingAfterEarlyCheckFailsAtCommit` | After `SET CONSTRAINTS ledger.entry_balanced IMMEDIATE`, an extra posting makes COMMIT fail 23514 `posting_balanced` |
| 2 | `… › M1_PostingOutsideEntryTransactionFails` | A posting for a committed entry fails 23514 `posting_same_transaction`; balances unchanged |
| 2 | `… › M1_PostingCurrencyMustMatchEntry` | Posting to a USD account in a VND entry fails 23514 `posting_currency` |
| 2 | `… › M1_BalancedEntryCommits` | A balanced entry commits; the INV M1 ledger-wide query returns no rows |
| 3 | `balance_integration_test.go › TestLedger/*/M2_PostedEntryMovesPosted` | `posted` of both accounts moves by the amounts; pending columns unchanged; INV M2 Detect empty |
| 3 | `… › M2_HoldThenResolve` | Hold → `pending_dr`/`pending_cr`; `VOIDED` releases both; a second hold `POSTED` with a resolving entry releases and moves `posted`; INV M2 Detect empty after each step |
| 3 | `… › M2_ResolutionGuards` | Resolving a posted entry → 23514 `resolution_of_pending`; resolving a hold before its postings, and between its two postings → `resolution_of_complete_hold`; `POSTED` above held → `resolution_amount`; `VOIDED` with amount 5 → `resolution_amount`; balances unchanged |
| 3 | `privileges_integration_test.go › TestLedger/*/M2_AppCannotUpdateAccounts` | App UPDATE of `posted`, `pending_dr`, `pending_cr`, `lower_bound`, `code` → 42501; `has_column_privilege(app, accounts, col, 'UPDATE')` false for every column |
| 3 | `… › M2_AppCannotInsertWithheldColumns` | App INSERT naming `posted`, `pending_dr`, `pending_cr` (accounts), `xact_id`, `created_at` (entries), `resolved_at` (resolutions), `sealed_at` (seals) → 42501 |
| 3 | `lock_integration_test.go › TestLedger/*/Lock_AppLocksOnlyThroughLockAccounts` | App `SELECT … FOR UPDATE` and `FOR SHARE` on accounts → 42501; `ledger.lock_accounts` returns the rows with their balances |
| 4 | `privileges_integration_test.go › TestLedger/*/M3_AppHasNoUpdateDeleteTruncate` | `has_table_privilege(app, t, p)` false for the 6 tables × UPDATE, DELETE, TRUNCATE; app UPDATE/DELETE on the 4 append-only tables → 42501 |
| 4 | `… › M3_OwnerCannotRewriteLedger` | Owner UPDATE, DELETE, TRUNCATE on each of the 4 tables → 23001; the rows are still there, unchanged |
| 5 | `balance_integration_test.go › TestLedger/*/M4_BoundViolationFails23514` | Credit-normal account with bound 0 and 100 available spends 150 → 23514 `within_bound` at the posting INSERT; the same for a debit-normal account with a bound; balances unchanged |
| 5 | `… › M4_OutgoingHoldReducesAvailable` | After a hold of 30 on 100, a hold of 80 fails `within_bound` and a hold of 70 succeeds |
| 5 | `… › M4_IncomingHoldDoesNotAddToAvailable` | Account at 0 with an incoming hold of 50 cannot spend 10 (`within_bound`) |
| 5 | `… › M4_BoundedAccountCannotBeSharded` | `lower_bound` with `shard = 1` → 23514 `bounded_accounts_unsharded` |
| 5 | `race_integration_test.go › TestLedger/*/M4_ConcurrentDebitsCannotOverdraw` | A posts 60 of 100 (open); B posts 60 and waits on the row lock (D15); A commits; B fails 23514 `within_bound`; final available 40 |
| 6 | `balance_integration_test.go › TestLedger/*/M6_DuplicateEntryFails23505` | Second entry with the same (kind, reference_id) → 23505 `entries_kind_reference_id_key`; a different kind with the same reference succeeds |
| 6 | `race_integration_test.go › TestLedger/*/M6_ConcurrentDuplicateWaitsThenFails` | B's duplicate waits on A's open entry; A commits; B fails 23505 |
| 6 | `… › M6_ConcurrentResolutionsOneWins` | `POSTED` (A, open) and `EXPIRED` (B) on one hold: B waits, A commits, B fails 23505 `pending_resolutions_pkey`; pending released once |
| Locks | `race_integration_test.go › TestLedger/*/Lock_LockAccountsInIDOrder` | D16: while A holds the lower id, B's `lock_accounts([higher, lower])` waits, and the higher id is still free (`FOR UPDATE NOWAIT` as owner succeeds) |
| Locks | `… › Lock_LockAccountsHoldsUntilCommit` | B's `lock_accounts` blocks while A has only called `lock_accounts`; A then posts and commits; B returns A's committed balance |
| Locks | `… › Lock_PostingWaitsForLockAccounts` | While A holds an account through `lock_accounts`, B's posting to it waits; A commits; B's entry commits and both balances are exact |
| 6 | `race_integration_test.go › TestLedger/*/M6_ConcurrentDuplicateSucceedsAfterRollback` | B's duplicate waits on A's open entry; A rolls back; B commits; only B's entry exists |

## Locks
This item adds no business transaction; it defines the locks on the last level of each product's order (Pay TD §18.1 level 6, Tickets TD §28.1 level 12: `ledger.accounts`, by id, once).
- `ledger.lock_accounts(ids)`: `FOR UPDATE` on the given accounts, `ORDER BY id`, in one statement. P1-06 calls it once per batch, before inserting anything.
- `postings_apply` and `resolutions_apply` UPDATE account rows, which takes `FOR NO KEY UPDATE` locks in posting insertion order. After `lock_accounts` these rows are already locked by the same transaction, so the triggers acquire no new account locks. Without `lock_accounts` (raw inserts, as in these tests) the insertion order is the lock order.
- Inserting a posting or resolution takes `FOR KEY SHARE` on the referenced entries and accounts rows (foreign keys). `KEY SHARE` conflicts with `FOR UPDATE`, so a posting to an account another transaction holds through `lock_accounts` waits for it. That serializes on the account, as intended, and cannot deadlock against a transaction that took all its account locks up front.
- Entries, postings, resolutions, unsealed and seals rows are only inserted, so they are never locked for update.

## Race table
| Operation A | Operation B | Decided by (guard, constraint or lock) | Test |
| --- | --- | --- | --- |
| Entry (kind K, reference R), open | Entry (K, R) | Unique index `entries_kind_reference_id_key`: B waits; A commits → B 23505; A rolls back → B succeeds | `M6_ConcurrentDuplicateWaitsThenFails`, `M6_ConcurrentDuplicateSucceedsAfterRollback` |
| `POSTED` resolution of hold H, open | `EXPIRED` resolution of H | Primary key `pending_resolutions_pkey`: one wins; pending released once | `M6_ConcurrentResolutionsOneWins` |
| Debit 60 on a bounded account with 100 available, open | Debit 60 on the same account | Row lock taken by `postings_apply`'s UPDATE; B re-evaluates `posted = posted + amount` on A's committed row; `within_bound` → 23514 | `M4_ConcurrentDebitsCannotOverdraw` |
| `lock_accounts([X, Y])` | `lock_accounts([Y, X])` | `ORDER BY id` inside the function: both lock the lower id first, so no deadlock | `Lock_LockAccountsInIDOrder` |
| `lock_accounts([X])`, open | `lock_accounts([X])` | `FOR UPDATE`: B waits and then reads A's committed balance | `Lock_LockAccountsHoldsUntilCommit` |
| `lock_accounts([X])`, open | Posting to X | `FOR UPDATE` (the posting's foreign-key `KEY SHARE`, then its UPDATE, wait): B commits after A | `Lock_PostingWaitsForLockAccounts` |
| Entry E committed | A later transaction adds postings to E | `posting_same_transaction` | `M1_PostingOutsideEntryTransactionFails` |

## Mutations
| Guard, constraint or lock ordering | Test that must fail |
| --- | --- |
| Drop trigger `entry_balanced` | `M1_EntryWithoutPostingsFailsAtCommit` |
| Drop trigger `posting_balanced` | `M1_PostingAfterEarlyCheckFailsAtCommit` |
| `assert_entry_balanced`: remove `n <> 2` for pending | `M1_PendingEntryNeedsExactlyTwoPostings` |
| `assert_entry_balanced`: remove `total <> 0` | `M1_UnbalancedEntryFailsAtCommit` |
| `postings_apply`: remove the `posting_same_transaction` check | `M1_PostingOutsideEntryTransactionFails` |
| `postings_apply`: remove the `posting_currency` check | `M1_PostingCurrencyMustMatchEntry` |
| Drop trigger `postings_apply` | `M2_PostedEntryMovesPosted` |
| `postings_apply`: swap `pending_dr` and `pending_cr` | `M2_HoldThenResolve` |
| Drop trigger `resolutions_apply` | `M2_HoldThenResolve` |
| `resolutions_apply`: remove `resolution_of_pending` | `M2_ResolutionGuards` |
| `resolutions_apply`: remove `resolution_of_complete_hold` | `M2_ResolutionGuards` |
| `resolutions_apply`: remove `posted_amount > held` | `M2_ResolutionGuards` |
| `resolutions_apply`: remove the non-zero check for `VOIDED`/`EXPIRED` | `M2_ResolutionGuards` |
| `GRANT UPDATE (posted) ON ledger.accounts` to the app | `M2_AppCannotUpdateAccounts` |
| `GRANT INSERT ON ledger.accounts` (all columns) to the app | `M2_AppCannotInsertWithheldColumns` |
| `GRANT INSERT ON ledger.entries` (all columns) to the app | `M2_AppCannotInsertWithheldColumns` |
| `GRANT DELETE ON ledger.unsealed` to the app | `M3_AppHasNoUpdateDeleteTruncate` |
| Drop `reject_mutation` on each of the 4 tables (one mutant each) | `M3_OwnerCannotRewriteLedger` |
| Drop `reject_truncate` on each of the 4 tables (one mutant each) | `M3_OwnerCannotRewriteLedger` |
| Drop `within_bound` | `M4_BoundViolationFails23514` |
| `within_bound`: `- pending_dr` removed from the credit branch | `M4_OutgoingHoldReducesAvailable` |
| `within_bound`: `- pending_cr` replaced by `+ pending_dr` in the debit branch | `M4_BoundViolationFails23514` (debit case) or `M4_IncomingHoldDoesNotAddToAvailable` |
| Drop `bounded_accounts_unsharded` | `M4_BoundedAccountCannotBeSharded` |
| Drop `entries_kind_reference_id_key` | `M6_DuplicateEntryFails23505`, `M6_ConcurrentDuplicateWaitsThenFails` |
| Drop `pending_resolutions` primary key | `M6_ConcurrentResolutionsOneWins` |
| `lock_accounts`: remove `ORDER BY id` | `Lock_LockAccountsInIDOrder` |
| `lock_accounts`: remove `SECURITY DEFINER` | `Lock_AppLocksOnlyThroughLockAccounts` |
| `GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ledger` to the app | `Schema_ObjectsExist` |
| `lock_accounts`: `FOR UPDATE` → `FOR NO KEY UPDATE` | none: equivalent mutant, accepted (D20) |
| Remove `SET search_path = ''` from one function | `Schema_ObjectsExist` |
| Each default-named constraint of Contracts dropped (one mutant each) | its `Schema_ConstraintsRejectInvalidRows` subcase |
| Tickets file: one grant changed | `TestMigrations_LedgerIdentical` |

## Out of scope
- Go API `Batch` (`Lock`, `Post`, `Resolve`, `Flush`), sqlc queries, `ErrBoundViolated`/`ErrAlreadyPosted`/`ErrAlreadyResolved`, shards, lazy owner accounts, `ledger.account_balances` (P1-06).
- Sealer, hash chain, verifier, how rows leave `unsealed` (P1-07).
- Property tests of M1, M2, M4, M6 (P1-08); CC1 (P1-09).
- `*_auditor` and `*_ops` roles, auditor queries and trigger or privilege drift checks (P1-14, `bastionctl`).
- `EXPIRED` only after `pending_expires_at`, and the pending expirer (P2-02).
- Charts of accounts and entry templates (TD §9 Pay, §20 Tickets: product items).
- `bastionctl rebuild-balances` (its item).
- `lock_timeout` (open question in NOW.md).

## Stop rules
Stop and report instead of choosing when:
- a decision is needed that this brief does not make;
- a file outside Files must change, a dependency not named here is needed, or a test seems wrong;
- the code or the spec contradicts this brief;
- a Test map case behaves differently on the real stack than the spike recorded in Decisions;
- the migration runner refuses the file, or the migration needs a privilege the owner role lacks;
- an existing test other than `TestStack_MigrationsApplied` fails because of `0002`;
- a mutation survives (record it, do not change the test without the owner).

## Progress
- 2026-12-07 — Step 1 (G2) written (strong): `migrations_test.go`, `{ledger,schema,balance,privileges,lock,race}_integration_test.go`, D13 change in `stack_test.go`. Without the migration: `go test -short ./internal/kit/ledger/...` → FAIL `TestMigrations_LedgerIdentical` (`0002_ledger.sql: no such file`); `go test ./internal/kit/ledger/...` → every case fails with 42P01, 3F000 or "ledger tables = []"; `go test ./internal/platform/db/dbtest/...` → ok. Dry run with the spiked SQL in place (not committed, removed after): `go test -race -count=1` → 112 subtests PASS; `-race -count=2` → ok.
- 2026-12-07 — Steps 2–4 done (strong): migrations extracted verbatim from Contracts (Tickets = Pay with `tickets_app`); `go test -short ./internal/kit/ledger/...` → ok; `go test ./internal/kit/ledger/... ./internal/platform/db/...` → ok; TD §3.1/§3.3 and `doc.go` edited; `task check` → `check OK`; commit 5399c3c `feat(P1-05): add ledger schema migration`.
- 2026-12-07 — Step 5: `task up && task migrate` → `migrate db/pay/migrations: applied 0002`, `migrate db/tickets/migrations: applied 0002`.
- 2026-12-07 — Step 6 (G3): `task test` (`-race`) → all packages ok, exit 0.
- 2026-12-07 — Step 7 (G4): 49 mutants (scratch script applying each to the Pay file, or the Tickets file for the last, running the named test in a fresh container, restoring with `git checkout`): 49 killed, 0 survived; `git status db/` clean afterwards. Per-mutant results go into the item report.
- 2026-12-07 — Step 8 (G5 round 1, `reviewer`): CHANGES NEEDED. 1 blocker (a resolution inserted before the hold's postings passes the guards and releases nothing; reproduced by the writer on the local stack: VOIDED hold left `pending_dr = 30`), 5 minor. Owner decisions recorded as D20; Step 9 added.
- 2026-12-07 — Step 9 (strong): `test(P1-05): cover review round 1 findings` (before the fix `M2_ResolutionGuards` failed with `error = <nil>`: the resolution-first transaction committed, and other cases' INV M2 Detect saw 2 drifted accounts); `fix(P1-05)` 5e58a77 (guard, TD row, `doc.go`); `task down -- -v && task up && task migrate` → `applied 0001 0002` for both; `task check` → `check OK`; G3 `task test` → all ok, exit 0.
- 2026-12-07 — G4 round 2: 53 mutants → 51 killed, 2 survived: `FOR NO KEY UPDATE` (equivalent, accepted in D20) and "drop unique, rollback branch" (B also waited on A's account rows). The writer fixed that test within the owner's delegation for the minor findings (B posts to its own accounts) in `test(P1-05): make rollback race wait on unique index`; rerun → killed. Final: 52 killed, 1 accepted equivalent.

## Surprises
- Brief gap (Contracts): the migration's header comment names both roles ("(pay_app / tickets_app)"), so the two files cannot be identical except the app role, as D1 and `TestMigrations_LedgerIdentical` require; the dry run failed on it. Owner approved the fix on 2026-12-07 (with `ok tests`): the comment reads "db/pay and db/tickets hold the same file except the application role; internal/kit/ledger TestMigrations_LedgerIdentical keeps them so.".
- `TRUNCATE ledger.entries` fails on its foreign keys (0A000) before `reject_truncate` fires, so that trigger is reachable only through `TRUNCATE … CASCADE`, where the other tables' triggers fire too. Its mutant is caught by `Schema_ObjectsExist` (exact trigger list), not by `M3_OwnerCannotRewriteLedger`.
- `TRUNCATE` takes ACCESS EXCLUSIVE before its trigger rejects it, so `M3_OwnerCannotRewriteLedger` runs serially in its database (a `serial` flag on the case; D14 otherwise unchanged): run in parallel it could deadlock with the race cases' open transactions.
- G4: the mutant "`within_bound` debit branch `+ pending_dr`" is killed by `M4_OutgoingHoldReducesAvailable` (debit subcase), not by `M4_BoundViolationFails23514` or `M4_IncomingHoldDoesNotAddToAvailable` as the Mutations table guessed: those cases have no debit-side pending amount.
- G4: two mutants are killed by a second guard before the named one: without `resolution_of_pending`, releasing a posted entry hits `accounts_pending_dr_check`; without the `pending_resolutions` primary key, the second resolution hits `accounts_pending_dr_check` (double release). The named tests fail either way; the pending ≥ 0 checks are a second line of defence for M2.
- G5 round 1 blocker (spec-level gap in D7): `SELECT … INTO` leaves `held` NULL when the hold has no positive posting yet, and `x > NULL` is NULL, so the guard passes. TD §3.3's Flush order (entries, resolutions, postings) reaches it when one batch creates and resolves a hold. Fixed by D20.
- PostgreSQL 18 lists NOT NULL constraints in `pg_constraint` (`accounts_code_not_null`, …); `Schema_ObjectsExist` checks only the named constraints, so this has no effect.

## Outcome

## Item report — P1-05 Ledger kit: schema, triggers and privileges

Writer's assessment: ready for approval

Owner: `approve`, 2026-12-07.

0. Executor: strong (main session, Opus); no implementer runs, no stops. Skipped gates: none (critical item).
1. Scope: `git diff --stat fa66eb2...HEAD` → 15 files, +2400 −17; without `docs/`: 11 files, +1856 −4. Core files: `db/{pay,tickets}/migrations/0002_ledger.sql` (identical except the app role), `internal/kit/ledger/{ledger,schema,balance,privileges,lock,race}_integration_test.go`, `migrations_test.go`; `doc.go`; TD §3.1 trigger table and §3.3 lock wording; `internal/platform/db/dbtest/stack_test.go` (D13). No new dependency. Every path is in Files (`-check` → `plan OK, item P1-05 OK`).
   Tests changed after the first `test(P1-05)` commit (4c4a24f):
   - 4c8eb91 `test(P1-05): cover review round 1 findings`: owner decisions after G5 round 1 (D20): `M2_ResolutionGuards` covers a resolution before and between the hold's postings; new `Lock_PostingWaitsForLockAccounts`, `M6_ConcurrentDuplicateSucceedsAfterRollback`; `Lock_LockAccountsHoldsUntilCommit` blocks B while A holds only `lock_accounts`; `Schema_ObjectsExist` asserts EXECUTE only on `lock_accounts` (function checks moved to `checkFunctions` for E11).
   - e50a06d `test(P1-05): make rollback race wait on unique index`: from G4 round 2 (the mutant survived because B also waited on A's account rows); within the owner's delegation for the minor findings.
   No assertion was removed or loosened.
2. Traceability (each `TestLedger` case runs for `pay` and `tickets`):
   | Clause | Test (file › name) | Result |
   | --- | --- | --- |
   | 1 schema and triggers in both databases | `schema_integration_test.go › Schema_ObjectsExist` (6 tables, named constraints, 12 trigger definitions verbatim, 7 functions `SECURITY DEFINER` + `search_path=""`, EXECUTE only on `lock_accounts`), `Schema_ConstraintsRejectInvalidRows` (17 subcases); `migrations_test.go › TestMigrations_LedgerIdentical`; `stack_test.go › TestStack_MigrationsApplied` | pass |
   | 2 M1 unbalanced entry fails at commit | `balance_integration_test.go › M1_UnbalancedEntryFailsAtCommit`, `M1_EntryWithoutPostingsFailsAtCommit`, `M1_PendingEntryNeedsExactlyTwoPostings`, `M1_PostingAfterEarlyCheckFailsAtCommit`, `M1_PostingOutsideEntryTransactionFails`, `M1_PostingCurrencyMustMatchEntry`, `M1_BalancedEntryCommits` | pass |
   | 3 M2 balances only through triggers; app cannot update balances | `M2_PostedEntryMovesPosted`, `M2_HoldThenResolve`, `M2_ResolutionGuards`; `privileges_integration_test.go › M2_AppCannotUpdateAccounts`, `M2_AppCannotInsertWithheldColumns`; `lock_integration_test.go › Lock_AppLocksOnlyThroughLockAccounts`; INV M2 Detect empty after each balance case | pass |
   | 4 M3 UPDATE/DELETE rejected | `M3_AppHasNoUpdateDeleteTruncate` (INV M3 Detect: `has_table_privilege` false, 6 tables × 3), `M3_OwnerCannotRewriteLedger` (23001 for the owner; rows unchanged) | pass |
   | 5 M4 `within_bound` → 23514 | `M4_BoundViolationFails23514` (credit and debit), `M4_OutgoingHoldReducesAvailable`, `M4_IncomingHoldDoesNotAddToAvailable`, `M4_BoundedAccountCannotBeSharded`; `race_integration_test.go › M4_ConcurrentDebitsCannotOverdraw` | pass |
   | 6 M6 duplicate (kind, reference_id) → 23505 | `M6_DuplicateEntryFails23505`, `M6_ConcurrentDuplicateWaitsThenFails`, `M6_ConcurrentDuplicateSucceedsAfterRollback`, `M6_ConcurrentResolutionsOneWins` | pass |
   | Locks | `Lock_LockAccountsInIDOrder`, `Lock_LockAccountsHoldsUntilCommit`, `Lock_PostingWaitsForLockAccounts` | pass |
3. Guards (all in `db/pay/migrations/0002_ledger.sql`, same lines in the Tickets file). G4: 53 mutants, each in a fresh container; 52 killed, 1 accepted as equivalent:
   | Guard | Invariant | Location | Test | Mutation |
   | --- | --- | --- | --- | --- |
   | `entry_balanced` / `posting_balanced` (deferred) and their rule (n ≥ 2, Σ = 0, pending n = 2) | M1 | :124, :136, :145 | `M1_*` | 4 mutants killed |
   | `posting_same_transaction` | M1, M3 | :62 | `M1_PostingOutsideEntryTransactionFails` | killed |
   | `posting_currency` | M1 | :67 | `M1_PostingCurrencyMustMatchEntry` | killed |
   | `postings_apply` (drop; swap pending_dr/cr) | M2 | :80 | `M2_PostedEntryMovesPosted`, `M2_HoldThenResolve` | 2 killed |
   | `resolutions_apply` (drop), `resolution_of_pending`, `resolution_of_complete_hold`, `resolution_amount` (> held; non-zero) | M2 | :112, :92, :97, :101 | `M2_HoldThenResolve`, `M2_ResolutionGuards` | 5 killed |
   | App grants: UPDATE (posted), INSERT all columns on accounts / entries, DELETE on unsealed, EXECUTE on all functions | M2, M3 | :185–193 | `M2_AppCannotUpdateAccounts`, `M2_AppCannotInsertWithheldColumns`, `M3_AppHasNoUpdateDeleteTruncate`, `Schema_ObjectsExist` | 5 killed |
   | `reject_mutation` ×4, `reject_truncate` ×4 | M3 | :156–170 | `M3_OwnerCannotRewriteLedger`; `reject_truncate` on entries by `Schema_ObjectsExist` (TRUNCATE entries fails earlier on its foreign keys) | 8 killed |
   | `within_bound` (drop; credit without pending_dr; debit + pending_dr), `bounded_accounts_unsharded` | M4 | :15, :17 | `M4_BoundViolationFails23514`, `M4_OutgoingHoldReducesAvailable`, `M4_BoundedAccountCannotBeSharded` | 4 killed |
   | `entries_kind_reference_id_key` | M6 | :26 | `M6_DuplicateEntryFails23505`, `M6_ConcurrentDuplicateWaitsThenFails`, `M6_ConcurrentDuplicateSucceedsAfterRollback` | 2 killed |
   | `pending_resolutions` primary key | M6 | :38 | `M6_ConcurrentResolutionsOneWins` | killed (by `accounts_pending_dr_check`: double release) |
   | `lock_accounts` `ORDER BY id`; `SECURITY DEFINER`; `search_path = ''` | lock order, D11, D12 | :179 | `Lock_LockAccountsInIDOrder`, `Lock_AppLocksOnlyThroughLockAccounts`, `Schema_ObjectsExist` | 3 killed |
   | `lock_accounts` `FOR UPDATE` → `FOR NO KEY UPDATE` | — | :179 | — | survived; equivalent, accepted (D20) |
   | 15 default-named constraints (`accounts_*_check`, `…_pkey`, `…_fkey`, `entries_phase_check`, `entries_pending_expiry`, `resolutions_posted_has_entry`, `seals_entry_id_key`, `unsealed_pkey`, …) | schema | DDL :8–51 | `Schema_ConstraintsRejectInvalidRows/<name>` | 15 killed |
   | Tickets file drift | D1 | tickets :190 | `TestMigrations_LedgerIdentical` | killed |
4. Verify (WSL2, Docker Engine 29.9.2, PostgreSQL 18.6):
   - `go test ./internal/kit/ledger/...` (at c9b5482, `-count=1`) → `ok github.com/imlukasd/Bastion/internal/kit/ledger 4.443s`; 116 PASS lines with `-v`.
   - `task check` (at 5e58a77) → `check OK`.
   - `task test` (`-race -count=1 ./...`, at 5e58a77) → all 10 packages with tests `ok`, exit 0. Reviewer at c9b5482: `go test -race -count=2 ./internal/kit/ledger/... ./internal/platform/db/dbtest/...` → ok.
   - `task down -- -v && task up && task migrate` → `migrate db/pay/migrations: applied 0001 0002`, `migrate db/tickets/migrations: applied 0001 0002`.
5. Spec: additions approved with the brief and recorded in TD §3.1/§3.3 (D18): guards `posting_same_transaction`, `posting_currency`, `resolution_of_pending`, `resolution_of_complete_hold`, `resolution_amount`; `reject_truncate`; column-level INSERT; `ledger.lock_accounts`. INV unchanged.
6. Decisions during the item: D11 `lock_accounts` and D13 baseline test (owner, before approval); header comment fix (owner, with `ok tests`); D20 after G5 round 1: one guard in `resolutions_apply`, `0002` edited in place because it never left this branch (owner), minor findings delegated to the writer; `M3_OwnerCannotRewriteLedger` runs serially (Surprises).
7. Review (G5, `reviewer`, 2 rounds):
   - Round 1, CHANGES NEEDED. Blocker (INV M2, TD §3.2): a resolution inserted before the hold's postings passed the guards (`held` NULL) and released nothing; reproduced by the writer; fixed by `resolution_of_complete_hold` (5e58a77). Minor: E32 lock strength untested and `HoldsUntilCommit` ambiguous; race row "A rolls back" untested; D9 EXECUTE untested; D8/`doc.go` wording (the owner can disable triggers); P1-06 insertion-order note. All resolved (6b0b4c2 → c9b5482).
   - Round 2, APPROVE. Blocker closed in both orderings; adjacent NULL cases spiked (also REPEATABLE READ: the foreign key stops the insert). 2 cosmetic minors: P1-06 note extended in NOW.md; the stale NOW.md header is fixed at handoff; the Test map row order (`M6_ConcurrentDuplicateSucceedsAfterRollback` listed after the Locks rows) is left as is.
8. Follow-ups:
   - P1-06: `Flush` inserts a resolution before the resolving entry's postings (TD §3.3 order), and rejects or documents creating and resolving one hold in the same batch (`resolution_of_complete_hold`); decides the sqlc location (open question).
   - P1-07: how rows leave `ledger.unsealed` (proposal: AFTER INSERT trigger on `seals`, D10).
   - P1-14: drift checks for `pg_trigger.tgenabled`, trigger and function definitions and privileges (the owner can disable triggers).
   - P2-02: `EXPIRED` only after `pending_expires_at`.
   - Next item: P1-06 Ledger kit Go API (depends on P1-05).
