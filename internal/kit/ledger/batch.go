package ledger

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/imlukasd/Bastion/internal/kit/ledger/internal/ledgerdb"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// Batch collects the entries and resolutions of one transaction and writes
// them with Flush (TD §3.3). A batch is single-use (brief D16).
type Batch struct {
	svc *Service
	tx  pgx.Tx
	id  uuid.UUID // picks the shard of AnyShard references (brief D5)

	ops       []op // Post and Resolve calls, in call order
	flushed   bool // Flush was called: every later call fails (D16)
	lockTried bool // Lock was called: a second call fails
	locked    bool // Lock succeeded: Flush writes only to the locked accounts (D6)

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
	if b.flushed || b.lockTried {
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
	b.lockTried = true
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
	b.locked = true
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
//
// Validation, unknown accounts and holds, ErrNotLocked and ErrAlreadyResolved
// are reported before any entry is written. A database error (ErrBoundViolated,
// ErrAlreadyPosted, …) aborts the transaction: callers that continue after a
// bound flush on a savepoint (tx.Begin) and roll it back (brief D18).
// The ErrAlreadyResolved check after the locks needs READ COMMITTED (AD-09).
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
	q := ledgerdb.New(b.tx)
	holds, err := readHolds(ctx, q, b.ops)
	if err != nil {
		return nil, err
	}
	w, err := b.plan(ctx, q, holds)
	if err != nil {
		return nil, err
	}
	if err := b.lockFor(ctx, q, w.accounts); err != nil {
		return nil, err
	}
	// After the locks: a concurrent resolver of the same hold has committed by
	// now, and READ COMMITTED shows its row to this statement (brief D12).
	if err := checkUnresolved(ctx, q, w.resolutions.PendingEntryIds); err != nil {
		return nil, err
	}
	if err := w.insert(ctx, q); err != nil {
		return nil, err
	}
	return w.ids, nil
}

// hold is a pending entry a batch resolves: its currency and reference type
// (copied to a resolving entry) and the accounts of its two postings.
type hold struct {
	currency, referenceType string
	debit, credit           uuid.UUID // the accounts of its + and − postings
	held                    int64
}

// readHolds reads the holds the batch resolves. A target that is not a
// pending entry is ErrUnknownHold; POSTED above the held amount is
// ErrInvalid (TD §3.2), both before any write.
func readHolds(ctx context.Context, q *ledgerdb.Queries, ops []op) (map[uuid.UUID]hold, error) {
	var targets []uuid.UUID
	for _, o := range ops {
		if o.res != nil {
			targets = append(targets, o.res.hold)
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	rows, err := q.HoldPostings(ctx, targets)
	if err != nil {
		return nil, fmt.Errorf("ledger: read holds: %w", mapError(err))
	}
	holds := holdsByID(rows)
	for _, o := range ops {
		if o.res == nil {
			continue
		}
		h, ok := holds[o.res.hold]
		if !ok {
			return nil, fmt.Errorf("%w: %s is not a pending entry", ErrUnknownHold, o.res.hold)
		}
		if o.res.amount > h.held {
			return nil, fmt.Errorf("%w: POSTED %d of hold %s, held %d", ErrInvalid, o.res.amount, o.res.hold, h.held)
		}
	}
	return holds, nil
}

// holdsByID groups the two postings of each hold.
func holdsByID(rows []ledgerdb.HoldPostingsRow) map[uuid.UUID]hold {
	holds := make(map[uuid.UUID]hold, len(rows)/2)
	for _, row := range rows {
		h := holds[row.ID]
		h.currency, h.referenceType = row.Currency, row.ReferenceType
		if row.Amount > 0 {
			h.debit, h.held = row.AccountID, row.Amount
		} else {
			h.credit = row.AccountID
		}
		holds[row.ID] = h
	}
	return holds
}

// writes are the rows one Flush inserts, and every account they touch.
type writes struct {
	ids         []uuid.UUID // entry ids in call order
	entries     ledgerdb.InsertEntriesParams
	resolutions ledgerdb.InsertResolutionsParams
	postings    ledgerdb.InsertPostingsParams
	accounts    []uuid.UUID
}

// Phases of an entry (TD §3.1).
const (
	phasePosted  = "posted"
	phasePending = "pending"
)

// plan turns the batch into rows, assigning entry ids in call order (D10).
func (b *Batch) plan(ctx context.Context, q *ledgerdb.Queries, holds map[uuid.UUID]hold) (*writes, error) {
	w := &writes{}
	for _, o := range b.ops {
		if o.res != nil {
			w.addResolution(*o.res, holds[o.res.hold])
			continue
		}
		e := o.entry
		id := ids.New()
		for i, p := range e.Postings {
			account, err := b.postingAccount(ctx, q, p.Account)
			if err != nil {
				return nil, err
			}
			w.addPosting(id, int16(i+1), account, p.Amount) // validateEntry caps postings at MaxInt16
		}
		phase, expires := phasePosted, pgtype.Timestamptz{}
		if e.PendingUntil != nil {
			phase, expires = phasePending, pgtype.Timestamptz{Time: *e.PendingUntil, Valid: true}
		}
		w.addEntry(id, e.Kind, phase, e.Currency, e.ReferenceType, e.ReferenceID, expires)
	}
	return w, nil
}

// postingAccount resolves a posting's reference. After a Lock it only looks
// accounts up and lockFor decides by id (brief D6): creating one would take a
// lock outside the single ordered lock.
func (b *Batch) postingAccount(ctx context.Context, q *ledgerdb.Queries, r AccountRef) (uuid.UUID, error) {
	if b.locked {
		return b.existingAccount(ctx, q, r)
	}
	return b.accountID(ctx, q, r)
}

// addResolution adds a resolution and, for POSTED, its resolving entry: the
// hold's accounts, currency and reference type, amount moved (brief D13).
func (w *writes) addResolution(r resolution, h hold) {
	w.accounts = append(w.accounts, h.debit, h.credit)
	var resolving uuid.UUID // zero: NULL (InsertResolutions)
	if r.outcome == OutcomePosted {
		resolving = ids.New()
		w.addEntry(resolving, r.kind, phasePosted, h.currency, h.referenceType, r.ref, pgtype.Timestamptz{})
		w.addPosting(resolving, 1, h.debit, r.amount)
		w.addPosting(resolving, 2, h.credit, -r.amount)
	}
	w.resolutions.PendingEntryIds = append(w.resolutions.PendingEntryIds, r.hold)
	w.resolutions.Outcomes = append(w.resolutions.Outcomes, string(r.outcome))
	w.resolutions.PostedAmounts = append(w.resolutions.PostedAmounts, r.amount)
	w.resolutions.ResolvingEntryIds = append(w.resolutions.ResolvingEntryIds, resolving)
}

func (w *writes) addEntry(id uuid.UUID, kind, phase, currency, referenceType string, reference uuid.UUID, expires pgtype.Timestamptz) {
	w.ids = append(w.ids, id)
	e := &w.entries
	e.Ids = append(e.Ids, id)
	e.Kinds = append(e.Kinds, kind)
	e.Phases = append(e.Phases, phase)
	e.Currencies = append(e.Currencies, currency)
	e.ReferenceTypes = append(e.ReferenceTypes, referenceType)
	e.ReferenceIds = append(e.ReferenceIds, reference)
	e.PendingExpiresAt = append(e.PendingExpiresAt, expires)
}

func (w *writes) addPosting(entry uuid.UUID, seq int16, account uuid.UUID, amount int64) {
	w.accounts = append(w.accounts, account)
	p := &w.postings
	p.Ordinals = append(p.Ordinals, int32(len(p.EntryIds))) // call order within an account (D11)
	p.EntryIds = append(p.EntryIds, entry)
	p.Seqs = append(p.Seqs, seq)
	p.AccountIds = append(p.AccountIds, account)
	p.Amounts = append(p.Amounts, amount)
}

// lockFor takes the batch's single lock (brief D6): one lock_accounts call
// for every account, or, after Lock, a check that Lock covered them all.
func (b *Batch) lockFor(ctx context.Context, q *ledgerdb.Queries, accounts []uuid.UUID) error {
	if !b.locked {
		_, err := lockAccounts(ctx, q, accounts)
		return err
	}
	for _, a := range accounts {
		if !b.lockedIDs[a] {
			return fmt.Errorf("%w: account %s", ErrNotLocked, a)
		}
	}
	return nil
}

// checkUnresolved fails with ErrAlreadyResolved when a target hold already
// has a resolution (TD §3.2: a hold resolves once; brief D12).
func checkUnresolved(ctx context.Context, q *ledgerdb.Queries, targets []uuid.UUID) error {
	if len(targets) == 0 {
		return nil
	}
	done, err := q.ResolvedHolds(ctx, targets)
	if err != nil {
		return fmt.Errorf("ledger: read resolutions: %w", mapError(err))
	}
	if len(done) > 0 {
		return fmt.Errorf("%w: hold %s", ErrAlreadyResolved, done[0])
	}
	return nil
}

// insert writes entries, then resolutions, then postings sorted by account,
// then unsealed rows (TD §3.3). Resolutions come before postings, so a
// capture of a fully held bounded account releases the hold before its
// postings meet within_bound (brief D11).
func (w *writes) insert(ctx context.Context, q *ledgerdb.Queries) error {
	if len(w.ids) > 0 {
		if err := q.InsertEntries(ctx, w.entries); err != nil {
			return fmt.Errorf("ledger: insert entries: %w", mapError(err))
		}
	}
	if len(w.resolutions.PendingEntryIds) > 0 {
		if err := q.InsertResolutions(ctx, w.resolutions); err != nil {
			return fmt.Errorf("ledger: insert resolutions: %w", mapError(err))
		}
	}
	if len(w.postings.EntryIds) > 0 {
		if err := q.InsertPostings(ctx, w.postings); err != nil {
			return fmt.Errorf("ledger: insert postings: %w", mapError(err))
		}
	}
	if len(w.ids) > 0 {
		if err := q.InsertUnsealed(ctx, w.ids); err != nil {
			return fmt.Errorf("ledger: insert unsealed: %w", mapError(err))
		}
	}
	return nil
}
