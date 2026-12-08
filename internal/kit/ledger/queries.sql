-- name: FindAccount :one
-- FindAccount returns the account (code, owner, shard, currency). A NULL
-- owner is a system account. The owner predicate is written so PostgreSQL
-- uses the unique index (IS NOT DISTINCT FROM cannot; P1-06 Surprises).
SELECT id, normal_side, lower_bound
FROM ledger.accounts
WHERE code = sqlc.arg(code)
  AND (owner_id = sqlc.narg(owner_id)::uuid OR (sqlc.narg(owner_id)::uuid IS NULL AND owner_id IS NULL))
  AND shard = sqlc.arg(shard)
  AND currency = sqlc.arg(currency);

-- name: ListShards :many
-- ListShards returns every shard of (code, owner, currency), ordered by shard.
SELECT id, shard, lower_bound
FROM ledger.accounts
WHERE code = sqlc.arg(code)
  AND (owner_id = sqlc.narg(owner_id)::uuid OR (sqlc.narg(owner_id)::uuid IS NULL AND owner_id IS NULL))
  AND currency = sqlc.arg(currency)
ORDER BY shard;

-- name: LockAccountKey :exec
-- LockAccountKey serializes OpenAccount calls on one (code, owner, currency)
-- until commit, so its shard checks see each other (P1-06 brief D8).
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(key)::text, 0));

-- name: CreateAccount :exec
INSERT INTO ledger.accounts (id, code, owner_id, shard, currency, normal_side, lower_bound)
VALUES (sqlc.arg(id), sqlc.arg(code), sqlc.narg(owner_id), sqlc.arg(shard), sqlc.arg(currency),
        sqlc.arg(normal_side), sqlc.narg(lower_bound))
ON CONFLICT ON CONSTRAINT accounts_code_owner_shard_currency_key DO NOTHING;

-- name: LockAccounts :many
-- TD §3.3: one call per batch; the function locks ORDER BY id FOR UPDATE.
SELECT * FROM ledger.lock_accounts(sqlc.arg(ids)::uuid[]);

-- name: HoldPostings :many
SELECT e.id, e.currency, e.reference_type, p.seq, p.account_id, p.amount
FROM ledger.entries e
JOIN ledger.postings p ON p.entry_id = e.id
WHERE e.id = ANY (sqlc.arg(ids)::uuid[]) AND e.phase = 'pending'
ORDER BY e.id, p.seq;

-- name: ResolvedHolds :many
SELECT pending_entry_id
FROM ledger.pending_resolutions
WHERE pending_entry_id = ANY (sqlc.arg(ids)::uuid[]);

-- name: InsertEntries :exec
-- One unnest per column: sqlc rejects the multi-argument unnest (brief D4).
INSERT INTO ledger.entries (id, kind, phase, currency, reference_type, reference_id, pending_expires_at)
SELECT unnest(sqlc.arg(ids)::uuid[]), unnest(sqlc.arg(kinds)::text[]), unnest(sqlc.arg(phases)::text[]),
       unnest(sqlc.arg(currencies)::text[]), unnest(sqlc.arg(reference_types)::text[]),
       unnest(sqlc.arg(reference_ids)::uuid[]), unnest(sqlc.arg(pending_expires_at)::timestamptz[]);

-- name: InsertResolutions :exec
-- The zero UUID stands for NULL: sqlc cannot type a nullable uuid[] (brief D4).
INSERT INTO ledger.pending_resolutions (pending_entry_id, outcome, posted_amount, resolving_entry_id)
SELECT unnest(sqlc.arg(pending_entry_ids)::uuid[]), unnest(sqlc.arg(outcomes)::text[]),
       unnest(sqlc.arg(posted_amounts)::bigint[]),
       NULLIF(unnest(sqlc.arg(resolving_entry_ids)::uuid[]), '00000000-0000-0000-0000-000000000000'::uuid);

-- name: InsertPostings :exec
-- Sorted by account (TD §3.3); within an account, postings apply in call
-- order: ordinal is each posting's position in the batch (brief D11).
INSERT INTO ledger.postings (entry_id, seq, account_id, amount)
SELECT p.entry_id, p.seq, p.account_id, p.amount
FROM (SELECT unnest(sqlc.arg(entry_ids)::uuid[]) AS entry_id, unnest(sqlc.arg(seqs)::smallint[]) AS seq,
             unnest(sqlc.arg(account_ids)::uuid[]) AS account_id, unnest(sqlc.arg(amounts)::bigint[]) AS amount,
             unnest(sqlc.arg(ordinals)::int[]) AS ordinal) p
ORDER BY p.account_id, p.ordinal;

-- name: InsertUnsealed :exec
INSERT INTO ledger.unsealed (entry_id)
SELECT unnest(sqlc.arg(entry_ids)::uuid[]);
