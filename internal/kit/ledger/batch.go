package ledger

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/kit/ledger/internal/ledgerdb"
)

// Batch collects the entries and resolutions of one transaction and writes
// them with Flush (TD §3.3). A batch is single-use (brief D16).
type Batch struct {
	svc *Service
	tx  pgx.Tx
	id  uuid.UUID // picks the shard of AnyShard references (brief D5)

	ops     []op // Post and Resolve calls, in call order
	flushed bool // Flush was called: every later call fails (D16)
	locked  bool // Lock was called: Flush writes only to the locked accounts (D6)

	accounts  map[AccountRef]uuid.UUID // resolved references
	lockedIDs map[uuid.UUID]bool       // the accounts Lock locked
}

// op is one Post (entry) or Resolve (res) call.
type op struct {
	entry *Entry
	res   *resolution
}

// resolution is one Resolve call (brief D13).
type resolution struct {
	hold    uuid.UUID
	outcome Outcome
	amount  int64
	kind    string
	ref     uuid.UUID
}

// Lock locks the accounts refs name and returns their balances, keyed by the
// refs as given. It runs at most once per batch, and the batch then writes
// only to the accounts it locked (brief D6); missing lazy accounts are created.
func (b *Batch) Lock(ctx context.Context, refs ...AccountRef) (map[AccountRef]Balance, error) {
	if b.flushed || b.locked {
		return nil, fmt.Errorf("%w: Lock after Lock or Flush", ErrBatchUsed)
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("%w: Lock without accounts", ErrInvalid)
	}
	for _, r := range refs {
		if err := validateRef(r); err != nil {
			return nil, err
		}
	}
	b.locked = true
	q := ledgerdb.New(b.tx)
	byRef := make(map[AccountRef]uuid.UUID, len(refs))
	for _, r := range refs {
		id, err := b.accountID(ctx, q, r)
		if err != nil {
			return nil, err
		}
		byRef[r] = id
	}
	rows, err := lockAccounts(ctx, q, slices.Collect(maps.Values(byRef)))
	if err != nil {
		return nil, err
	}
	b.lockedIDs = make(map[uuid.UUID]bool, len(rows))
	balances := make(map[AccountRef]Balance, len(refs))
	for r, id := range byRef {
		b.lockedIDs[id] = true
		row := rows[id]
		balances[r] = Balance{
			ID: row.ID, NormalSide: Side(row.NormalSide), Posted: row.Posted,
			PendingDr: row.PendingDr, PendingCr: row.PendingCr, LowerBound: row.LowerBound,
		}
	}
	return balances, nil
}

// lockAccounts locks the distinct accounts of ids in one ledger.lock_accounts
// call, which takes them ORDER BY id FOR UPDATE (TD §3.3; Pay §18.1 level 6,
// Tickets §28.1 level 12), and returns the locked rows by id.
func lockAccounts(ctx context.Context, q *ledgerdb.Queries, accounts []uuid.UUID) (map[uuid.UUID]ledgerdb.LedgerAccount, error) {
	slices.SortFunc(accounts, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	accounts = slices.Compact(accounts)
	rows, err := q.LockAccounts(ctx, accounts)
	if err != nil {
		return nil, fmt.Errorf("ledger: lock accounts: %w", mapError(err))
	}
	if len(rows) != len(accounts) {
		return nil, fmt.Errorf("ledger: locked %d of %d accounts", len(rows), len(accounts))
	}
	byID := make(map[uuid.UUID]ledgerdb.LedgerAccount, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	return byID, nil
}

// Post adds an entry to the batch. A non-nil PendingUntil makes it a hold
// with exactly two postings. Errors surface in Flush.
func (b *Batch) Post(e Entry) {
	e.Postings = slices.Clone(e.Postings) // the caller may reuse its slice
	b.ops = append(b.ops, op{entry: &e})
}

// Resolve adds the resolution of a hold committed or flushed earlier:
// POSTED moves 0 < amount ≤ held with a posted entry (kind, ref) on the
// hold's accounts; VOIDED and EXPIRED take amount 0, kind "" and a zero ref.
// Errors surface in Flush.
func (b *Batch) Resolve(pendingID uuid.UUID, o Outcome, amount int64, kind string, ref uuid.UUID) {
	b.ops = append(b.ops, op{res: &resolution{hold: pendingID, outcome: o, amount: amount, kind: kind, ref: ref}})
}

// Flush validates the batch, locks every account it touches once in id
// order, writes entries, resolutions, postings (sorted by account) and
// unsealed rows, and returns the ids of the entries in call order (TD §3.3).
func (b *Batch) Flush(ctx context.Context) ([]uuid.UUID, error) {
	if b.flushed {
		return nil, fmt.Errorf("%w: Flush after Flush", ErrBatchUsed)
	}
	b.flushed = true
	if len(b.ops) == 0 {
		return nil, nil
	}
	if err := validateOps(b.ops); err != nil {
		return nil, err
	}
	return nil, errNotImplemented
}
