package ledger

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/imlukasd/Bastion/internal/platform/db"
)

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

// Constraint names the kit maps to its sentinels (P1-05 brief Contracts › Errors).
const (
	constraintWithinBound   = "within_bound"                  // 23514, INV M4
	constraintEntryKey      = "entries_kind_reference_id_key" // 23505, INV M6
	constraintResolutionKey = "pending_resolutions_pkey"      // 23505, a hold resolves once
	sqlstateCheckViolation  = "23514"
	sqlstateUniqueViolation = "23505"
)

// mapError maps a database error once: the platform/db sentinel of its
// SQLSTATE (TD §1.5, E14), and the kit sentinel of its constraint (brief
// D19). errors.Is finds both; errors.As finds the *pgconn.PgError.
func mapError(err error) error {
	err = db.MapError(err)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch {
	case pgErr.Code == sqlstateCheckViolation && pgErr.ConstraintName == constraintWithinBound:
		return fmt.Errorf("%w: %w", ErrBoundViolated, err)
	case pgErr.Code == sqlstateUniqueViolation && pgErr.ConstraintName == constraintEntryKey:
		return fmt.Errorf("%w: %w", ErrAlreadyPosted, err)
	case pgErr.Code == sqlstateUniqueViolation && pgErr.ConstraintName == constraintResolutionKey:
		return fmt.Errorf("%w: %w", ErrAlreadyResolved, err)
	}
	return err
}
