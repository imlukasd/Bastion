package ledger

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// Side is an account's normal side (TD §3.1).
type Side string

// Normal sides.
const (
	Debit  Side = "debit"
	Credit Side = "credit"
)

// Outcome is how a hold resolves (TD §3.2).
type Outcome string

// Outcomes of a hold.
const (
	OutcomePosted  Outcome = "POSTED"
	OutcomeVoided  Outcome = "VOIDED"
	OutcomeExpired Outcome = "EXPIRED"
)

// AnyShard asks Lock or Flush to pick the batch's shard of the account:
// hash(batch id) mod N over the account's existing shards (brief D5).
const AnyShard int16 = -1

// AccountRef names an account. A zero Owner is a system account (owner_id NULL).
type AccountRef struct {
	Code     string
	Owner    uuid.UUID
	Currency string
	Shard    int16 // 0..N-1, or AnyShard
}

// Balance is an account row as read under its lock.
type Balance struct {
	ID         uuid.UUID
	NormalSide Side
	Posted     int64
	PendingDr  int64
	PendingCr  int64
	LowerBound *int64 // nil: unbounded
}

// Available is TD §3.2 available(a): outgoing holds reduce it, incoming
// holds never add to it.
func (b Balance) Available() int64 {
	if b.NormalSide == Credit {
		return -b.Posted - b.PendingDr
	}
	return b.Posted - b.PendingCr
}

// Class describes the accounts of one code (brief D7).
type Class struct {
	Code       string
	NormalSide Side
	Lazy       bool   // owner accounts (shard 0) are created on first use
	LowerBound *int64 // lower bound of lazily created accounts; nil: none
}

// Posting is one leg of an entry: + debit, − credit (INV §2.1).
type Posting struct {
	Account AccountRef
	Amount  int64
}

// Entry is a journal entry to post. A non-nil PendingUntil makes it a hold.
type Entry struct {
	Kind, ReferenceType string
	ReferenceID         uuid.UUID
	Currency            string
	Postings            []Posting
	PendingUntil        *time.Time
}

// Service is one product's ledger: its account classes.
type Service struct {
	classes map[string]Class
}

// NewService returns a ledger with the given account classes. A code
// appears once; the side is Debit or Credit; only lazy classes carry a
// lower bound (the others get theirs from OpenAccount).
func NewService(classes ...Class) (*Service, error) {
	s := &Service{classes: make(map[string]Class, len(classes))}
	for _, c := range classes {
		switch {
		case c.Code == "":
			return nil, fmt.Errorf("%w: class without code", ErrInvalid)
		case c.NormalSide != Debit && c.NormalSide != Credit:
			return nil, fmt.Errorf("%w: class %s has normal side %q", ErrInvalid, c.Code, c.NormalSide)
		case c.LowerBound != nil && !c.Lazy:
			return nil, fmt.Errorf("%w: class %s has a lower bound but is not lazy", ErrInvalid, c.Code)
		}
		if _, dup := s.classes[c.Code]; dup {
			return nil, fmt.Errorf("%w: class %s declared twice", ErrInvalid, c.Code)
		}
		s.classes[c.Code] = c
	}
	return s, nil
}

// OpenAccount creates the account ref names, or returns the existing one (brief D8).
func (s *Service) OpenAccount(ctx context.Context, tx pgx.Tx, ref AccountRef, lowerBound *int64) (uuid.UUID, error) {
	return uuid.UUID{}, errNotImplemented
}

// NewBatch starts the batch of one transaction (TD §3.3). Use one batch per
// transaction, flushed last, after the caller's own locks (E17); this is a
// convention, not enforced (brief D17).
func (s *Service) NewBatch(tx pgx.Tx) *Batch {
	return &Batch{svc: s, tx: tx, id: ids.New()}
}
