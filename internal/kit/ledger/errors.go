package ledger

import "errors"

// Sentinel errors of the ledger kit (TD §3.3, brief P1-06 Contracts › Errors).
// Errors from the database also wrap the platform/db sentinel of their
// SQLSTATE and the *pgconn.PgError (E13, E14).
var (
	// ErrBoundViolated: a posting or resolution would take an account below its lower bound (23514 within_bound, INV M4).
	ErrBoundViolated = errors.New("ledger: bound violated")
	// ErrAlreadyPosted: an entry with the same (kind, reference_id) exists (23505, INV M6).
	ErrAlreadyPosted = errors.New("ledger: entry already posted")
	// ErrAlreadyResolved: the hold already has a resolution (TD §3.2: a hold resolves once).
	ErrAlreadyResolved = errors.New("ledger: hold already resolved")
	// ErrInvalid: an entry, resolution, account reference, class or argument breaks a rule checked before any write.
	ErrInvalid = errors.New("ledger: invalid")
	// ErrUnknownAccount: a reference names no account and cannot be created lazily, or a code has no class.
	ErrUnknownAccount = errors.New("ledger: unknown account")
	// ErrUnknownHold: a resolution names an entry that is not pending.
	ErrUnknownHold = errors.New("ledger: unknown hold")
	// ErrNotLocked: a batch that called Lock touches an account it did not lock.
	ErrNotLocked = errors.New("ledger: account not locked by this batch")
	// ErrAccountMismatch: OpenAccount found the account with another normal side or lower bound.
	ErrAccountMismatch = errors.New("ledger: account exists with other attributes")
	// ErrBatchUsed: the batch was already flushed, or Lock was called twice.
	ErrBatchUsed = errors.New("ledger: batch already used")
)

// errNotImplemented marks the G2 stubs; the implementation removes it.
var errNotImplemented = errors.New("ledger: not implemented (P1-06 G2 stub)")
