package ledger

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/kit/ledger/internal/ledgerdb"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// OpenAccount creates the account ref names with its class's normal side and
// lowerBound, or returns the existing one when it has the same side and
// bound (ErrAccountMismatch otherwise). It is how accounts with per-owner
// bounds or shards, and system accounts, come to exist (brief D7, D8).
//
// A bounded account has no other shard (TD §3.4, INV M4): OpenAccount
// refuses a shard beside a bounded shard 0 and a bounded shard 0 beside other
// shards, under an advisory lock of (code, owner, currency) held to commit. A
// lazy class opens only shard 0, with the class's bound. Call it in a
// READ COMMITTED transaction (AD-09), so the check sees a shard committed
// while it waited, that locks nothing else or before its first lock; open
// several accounts in a fixed order.
func (s *Service) OpenAccount(ctx context.Context, tx pgx.Tx, ref AccountRef, lowerBound *int64) (uuid.UUID, error) {
	if err := validateRef(ref); err != nil {
		return uuid.UUID{}, err
	}
	if ref.Shard == AnyShard {
		return uuid.UUID{}, fmt.Errorf("%w: OpenAccount %s needs a concrete shard", ErrInvalid, ref.Code)
	}
	if lowerBound != nil && ref.Shard != 0 {
		return uuid.UUID{}, fmt.Errorf("%w: bounded account %s cannot be sharded (TD §3.4)", ErrInvalid, ref.Code)
	}
	class, ok := s.classes[ref.Code]
	if !ok {
		return uuid.UUID{}, fmt.Errorf("%w: no class for code %s", ErrUnknownAccount, ref.Code)
	}
	if class.Lazy && (ref.Shard != 0 || !sameBound(lowerBound, class.LowerBound)) {
		return uuid.UUID{}, fmt.Errorf("%w: lazy class %s opens shard 0 with bound %s, got shard %d with bound %s",
			ErrInvalid, ref.Code, boundString(class.LowerBound), ref.Shard, boundString(lowerBound))
	}
	q := ledgerdb.New(tx)
	if err := q.LockAccountKey(ctx, accountKey(ref)); err != nil {
		return uuid.UUID{}, fmt.Errorf("ledger: lock account key %s: %w", ref.Code, mapError(err))
	}
	if err := checkSiblings(ctx, q, ref, lowerBound); err != nil {
		return uuid.UUID{}, err
	}
	if err := createAccount(ctx, q, ref, class.NormalSide, lowerBound); err != nil {
		return uuid.UUID{}, err
	}
	row, err := q.FindAccount(ctx, findParams(ref))
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("ledger: find account %s: %w", ref.Code, mapError(err))
	}
	if Side(row.NormalSide) != class.NormalSide || !sameBound(row.LowerBound, lowerBound) {
		return uuid.UUID{}, fmt.Errorf("%w: %s is %s with bound %v, want %s with bound %v",
			ErrAccountMismatch, ref.Code, row.NormalSide, boundString(row.LowerBound), class.NormalSide, boundString(lowerBound))
	}
	return row.ID, nil
}

// checkSiblings refuses to open a shard beside a bounded shard 0, or a
// bounded shard 0 beside other shards (brief D8). The caller holds the
// account key's advisory lock, so a concurrent OpenAccount cannot slip in.
func checkSiblings(ctx context.Context, q *ledgerdb.Queries, ref AccountRef, lowerBound *int64) error {
	shards, err := q.ListShards(ctx, ledgerdb.ListShardsParams{Code: ref.Code, OwnerID: ownerParam(ref.Owner), Currency: ref.Currency})
	if err != nil {
		return fmt.Errorf("ledger: shards of %s: %w", ref.Code, mapError(err))
	}
	for _, sh := range shards {
		switch {
		case sh.Shard == ref.Shard:
		case lowerBound != nil:
			return fmt.Errorf("%w: bounded %s cannot have shard %d beside it (TD §3.4)", ErrInvalid, ref.Code, sh.Shard)
		case sh.Shard == 0 && sh.LowerBound != nil:
			return fmt.Errorf("%w: %s shard 0 is bounded, so it has no shard %d (TD §3.4)", ErrInvalid, ref.Code, ref.Shard)
		}
	}
	return nil
}

// accountKey names (code, owner, currency) for the advisory lock; a system
// account's owner is the zero UUID.
func accountKey(r AccountRef) string {
	return r.Code + "|" + r.Owner.String() + "|" + r.Currency
}

// accountID returns the id of the account r names, resolving AnyShard to the
// batch's shard (D5) and creating a missing lazy owner account (D7, D9). The
// result is cached, so Lock and Flush of one batch agree.
func (b *Batch) accountID(ctx context.Context, q *ledgerdb.Queries, r AccountRef) (uuid.UUID, error) {
	if id, ok := b.accounts[r]; ok {
		return id, nil
	}
	var id uuid.UUID
	var err error
	if r.Shard == AnyShard {
		id, err = b.anyShard(ctx, q, r)
	} else {
		id, err = b.svc.findOrCreate(ctx, q, r)
	}
	if err != nil {
		return uuid.UUID{}, err
	}
	b.remember(r, id)
	return id, nil
}

// existingAccount returns the id of the account r names without creating
// one: a batch that called Lock creates no account after its lock (brief D6),
// so a reference that names no account cannot be locked. AnyShard resolves
// to the lowest locked shard of the account.
func (b *Batch) existingAccount(ctx context.Context, q *ledgerdb.Queries, r AccountRef) (uuid.UUID, error) {
	if id, ok := b.accounts[r]; ok {
		return id, nil
	}
	if r.Shard == AnyShard {
		id, err := b.lockedShard(ctx, q, r)
		if err != nil {
			return uuid.UUID{}, err
		}
		b.remember(r, id)
		return id, nil
	}
	row, err := q.FindAccount(ctx, findParams(r))
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, fmt.Errorf("%w: %s (owner %s, shard %d) does not exist; a locked batch creates no account",
			ErrNotLocked, r.Code, r.Owner, r.Shard)
	}
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("ledger: find account %s: %w", r.Code, mapError(err))
	}
	b.remember(r, row.ID)
	return row.ID, nil
}

// lockedShard returns the lowest shard of r's account that this batch locked
// (brief D6, review round 2), or ErrNotLocked when it locked none.
func (b *Batch) lockedShard(ctx context.Context, q *ledgerdb.Queries, r AccountRef) (uuid.UUID, error) {
	shards, err := q.ListShards(ctx, ledgerdb.ListShardsParams{Code: r.Code, OwnerID: ownerParam(r.Owner), Currency: r.Currency})
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("ledger: shards of %s: %w", r.Code, mapError(err))
	}
	for _, sh := range shards {
		if b.lockedIDs[sh.ID] {
			return sh.ID, nil
		}
	}
	return uuid.UUID{}, fmt.Errorf("%w: no shard of %s (%s, owner %s) was locked", ErrNotLocked, r.Code, r.Currency, r.Owner)
}

// remember caches a resolved reference for the rest of the batch.
func (b *Batch) remember(r AccountRef, id uuid.UUID) {
	if b.accounts == nil {
		b.accounts = make(map[AccountRef]uuid.UUID)
	}
	b.accounts[r] = id
}

// anyShard picks shard fnv64a(batch id) mod N among the account's existing
// shards, ordered by shard (brief D5, TD §3.3).
func (b *Batch) anyShard(ctx context.Context, q *ledgerdb.Queries, r AccountRef) (uuid.UUID, error) {
	shards, err := q.ListShards(ctx, ledgerdb.ListShardsParams{Code: r.Code, OwnerID: ownerParam(r.Owner), Currency: r.Currency})
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("ledger: shards of %s: %w", r.Code, mapError(err))
	}
	if len(shards) == 0 {
		return uuid.UUID{}, fmt.Errorf("%w: %s (%s, owner %s) has no shards", ErrUnknownAccount, r.Code, r.Currency, r.Owner)
	}
	h := fnv.New64a()
	_, _ = h.Write(b.id[:]) // hash.Hash.Write never fails
	return shards[h.Sum64()%uint64(len(shards))].ID, nil
}

// findOrCreate returns the account r names; a missing one is created when
// its class is lazy, r has an owner and r.Shard is 0 (brief D7). The insert
// skips a concurrent creator's row (ON CONFLICT DO NOTHING), then reads it.
func (s *Service) findOrCreate(ctx context.Context, q *ledgerdb.Queries, r AccountRef) (uuid.UUID, error) {
	row, err := q.FindAccount(ctx, findParams(r))
	if err == nil {
		return row.ID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, fmt.Errorf("ledger: find account %s: %w", r.Code, mapError(err))
	}
	class, ok := s.classes[r.Code]
	if !ok || !class.Lazy || r.Owner == (uuid.UUID{}) || r.Shard != 0 {
		return uuid.UUID{}, fmt.Errorf("%w: %s (%s, owner %s, shard %d)", ErrUnknownAccount, r.Code, r.Currency, r.Owner, r.Shard)
	}
	if err := createAccount(ctx, q, r, class.NormalSide, class.LowerBound); err != nil {
		return uuid.UUID{}, err
	}
	row, err = q.FindAccount(ctx, findParams(r))
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("ledger: find lazy account %s: %w", r.Code, mapError(err))
	}
	return row.ID, nil
}

func createAccount(ctx context.Context, q *ledgerdb.Queries, r AccountRef, side Side, lowerBound *int64) error {
	err := q.CreateAccount(ctx, ledgerdb.CreateAccountParams{
		ID: ids.New(), Code: r.Code, OwnerID: ownerParam(r.Owner), Shard: r.Shard,
		Currency: r.Currency, NormalSide: string(side), LowerBound: lowerBound,
	})
	if err != nil {
		return fmt.Errorf("ledger: create account %s: %w", r.Code, mapError(err))
	}
	return nil
}

func findParams(r AccountRef) ledgerdb.FindAccountParams {
	return ledgerdb.FindAccountParams{Code: r.Code, OwnerID: ownerParam(r.Owner), Shard: r.Shard, Currency: r.Currency}
}

// ownerParam maps the zero owner of a system account to NULL.
func ownerParam(owner uuid.UUID) *uuid.UUID {
	if owner == (uuid.UUID{}) {
		return nil
	}
	return &owner
}

func sameBound(a, b *int64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func boundString(b *int64) string {
	if b == nil {
		return "none"
	}
	return fmt.Sprint(*b)
}
