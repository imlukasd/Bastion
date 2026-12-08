package ledger

import (
	"context"
	"uuid"

	"github.com/jackc/pgx/v5"
)

// Batch collects the entries and resolutions of one transaction and writes
// them with Flush (TD §3.3).
type Batch struct {
	svc *Service
	tx  pgx.Tx
}

// Lock locks the accounts refs name and returns their balances, keyed by the refs as given.
func (b *Batch) Lock(ctx context.Context, refs ...AccountRef) (map[AccountRef]Balance, error) {
	return nil, errNotImplemented
}

// Post adds an entry to the batch.
func (b *Batch) Post(e Entry) {}

// Resolve adds the resolution of a hold to the batch.
func (b *Batch) Resolve(pendingID uuid.UUID, o Outcome, amount int64, kind string, ref uuid.UUID) {}

// Flush writes the batch and returns the ids of its entries in call order.
func (b *Batch) Flush(ctx context.Context) ([]uuid.UUID, error) {
	return nil, errNotImplemented
}
