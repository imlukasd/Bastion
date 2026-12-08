// Package ledger is the double-entry ledger kit: accounts, postings and one batch per transaction (TD §3).
//
// The schema lives in db/pay/migrations/0002_ledger.sql and
// db/tickets/migrations/0002_ledger.sql, one instance per product (identical
// except the application role). Balances belong to the database: the
// application role cannot write posted, pending_dr or pending_cr, so the
// SECURITY DEFINER triggers postings_apply and resolutions_apply change them
// (INV M2); entry_balanced and posting_balanced check every entry at commit
// (M1); reject_mutation keeps the ledger append-only for every role (M3);
// within_bound guards availability (M4). The owner role can still disable
// triggers or update balances directly; the auditor detects that (P1-14).
// The application role locks accounts through ledger.lock_accounts, in id order.
//
// The Go API (TD §3.3) writes through one Batch per transaction, last, after
// the caller's own locks (E17):
//
//	b := svc.NewBatch(tx)
//	b.Post(entry)                                     // posted, or a hold when PendingUntil is set
//	b.Resolve(holdID, ledger.OutcomePosted, amount, kind, ref)
//	ids, err := b.Flush(ctx)
//
// Flush validates in Go (M1), resolves AnyShard references to one shard per
// batch and creates lazy owner accounts, locks every account once in id
// order, refuses a hold that already has a resolution (ErrAlreadyResolved),
// and inserts entries, resolutions, postings sorted by account and unsealed
// rows. Lock reads balances under that same single lock; a batch that called
// it writes only to the accounts it locked (ErrNotLocked). OpenAccount opens
// accounts whose bound or shards depend on their owner. Queries live in
// queries.sql, generated into internal/ledgerdb by sqlc (task gen).
package ledger
