package ledger

import (
	"fmt"
	"math"
	"uuid"
)

// Validation that needs no database (brief D14, INV M1 Prevent: Batch.Flush
// validates in Go). Every error wraps ErrInvalid and is returned before any
// statement, so the caller's transaction stays usable.

// validateOps checks every entry and resolution of a batch.
func validateOps(ops []op) error {
	holds := make(map[uuid.UUID]bool)
	for i, o := range ops {
		var err error
		if o.entry != nil {
			err = validateEntry(*o.entry)
		} else {
			err = validateResolution(*o.res)
			if err == nil && holds[o.res.hold] {
				err = fmt.Errorf("%w: hold %s resolved twice in one batch", ErrInvalid, o.res.hold)
			}
			holds[o.res.hold] = true
		}
		if err != nil {
			return fmt.Errorf("call %d: %w", i, err)
		}
	}
	return nil
}

// validateEntry checks one entry: its identity, its postings, Σ = 0 and the
// shape of a hold (TD §3.1, INV M1).
func validateEntry(e Entry) error {
	switch {
	case e.Kind == "":
		return fmt.Errorf("%w: entry without kind", ErrInvalid)
	case e.ReferenceType == "":
		return fmt.Errorf("%w: entry %s without reference type", ErrInvalid, e.Kind)
	case e.ReferenceID == uuid.UUID{}:
		return fmt.Errorf("%w: entry %s without reference id", ErrInvalid, e.Kind)
	case e.Currency == "":
		return fmt.Errorf("%w: entry %s without currency", ErrInvalid, e.Kind)
	case len(e.Postings) < 2:
		return fmt.Errorf("%w: entry %s has %d postings, want at least 2", ErrInvalid, e.Kind, len(e.Postings))
	case len(e.Postings) > math.MaxInt16:
		return fmt.Errorf("%w: entry %s has %d postings, at most %d", ErrInvalid, e.Kind, len(e.Postings), math.MaxInt16)
	case e.PendingUntil != nil && len(e.Postings) != 2:
		return fmt.Errorf("%w: hold %s has %d postings, want 2", ErrInvalid, e.Kind, len(e.Postings))
	}
	var sum int64
	for _, p := range e.Postings {
		if err := validatePosting(e, p); err != nil {
			return err
		}
		next, ok := addInt64(sum, p.Amount)
		if !ok {
			return fmt.Errorf("%w: entry %s: postings overflow int64", ErrInvalid, e.Kind)
		}
		sum = next
	}
	if sum != 0 {
		return fmt.Errorf("%w: entry %s sums to %d, want 0 (INV M1)", ErrInvalid, e.Kind, sum)
	}
	return nil
}

func validatePosting(e Entry, p Posting) error {
	if p.Amount == 0 {
		return fmt.Errorf("%w: entry %s has a zero posting", ErrInvalid, e.Kind)
	}
	if p.Account.Currency != e.Currency {
		return fmt.Errorf("%w: entry %s in %s posts to a %s account", ErrInvalid, e.Kind, e.Currency, p.Account.Currency)
	}
	return validateRef(p.Account)
}

// validateRef checks an account reference: a code, a currency, and shard ≥ 0 or AnyShard.
func validateRef(r AccountRef) error {
	switch {
	case r.Code == "":
		return fmt.Errorf("%w: account reference without code", ErrInvalid)
	case r.Currency == "":
		return fmt.Errorf("%w: account %s without currency", ErrInvalid, r.Code)
	case r.Shard < 0 && r.Shard != AnyShard:
		return fmt.Errorf("%w: account %s shard %d", ErrInvalid, r.Code, r.Shard)
	}
	return nil
}

// validateResolution checks the arguments of Resolve (brief D13).
func validateResolution(r resolution) error {
	if r.hold == (uuid.UUID{}) {
		return fmt.Errorf("%w: resolution without hold id", ErrInvalid)
	}
	switch r.outcome {
	case OutcomePosted:
		if r.amount <= 0 || r.kind == "" || r.ref == (uuid.UUID{}) {
			return fmt.Errorf("%w: POSTED of %s needs a positive amount, a kind and a reference (got %d, %q, %s)",
				ErrInvalid, r.hold, r.amount, r.kind, r.ref)
		}
	case OutcomeVoided, OutcomeExpired:
		if r.amount != 0 || r.kind != "" || r.ref != (uuid.UUID{}) {
			return fmt.Errorf("%w: %s of %s takes no amount, kind or reference", ErrInvalid, r.outcome, r.hold)
		}
	default:
		return fmt.Errorf("%w: outcome %q", ErrInvalid, r.outcome)
	}
	return nil
}

// addInt64 returns a+b and whether it did not overflow.
func addInt64(a, b int64) (int64, bool) {
	s := a + b
	if (b > 0 && s < a) || (b < 0 && s > a) {
		return 0, false
	}
	return s, true
}
