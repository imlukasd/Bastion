// Package ledger is the double-entry ledger kit: accounts, postings and one batch per transaction (TD §3).
//
// The schema lives in db/pay/migrations/0002_ledger.sql and
// db/tickets/migrations/0002_ledger.sql, one instance per product (identical
// except the application role). Balances belong to the database: the
// SECURITY DEFINER triggers postings_apply and resolutions_apply are the only
// writers of posted, pending_dr and pending_cr (INV M2); entry_balanced and
// posting_balanced check every entry at commit (M1); reject_mutation keeps the
// ledger append-only (M3); within_bound guards availability (M4). The
// application role locks accounts through ledger.lock_accounts, in id order.
package ledger
