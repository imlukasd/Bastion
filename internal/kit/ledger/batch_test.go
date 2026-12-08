package ledger_test

import (
	"errors"
	"math"
	"testing"
	"time"
	"uuid"

	"github.com/imlukasd/Bastion/internal/kit/ledger"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// P1-06 unit tests (brief D20): rules Flush checks before any statement, so a
// batch on a nil transaction returns before touching it.

// unitService has one class of each side; unit tests never reach the database.
func unitService(t *testing.T) *ledger.Service {
	t.Helper()
	svc, err := ledger.NewService(
		ledger.Class{Code: "U_CREDIT", NormalSide: ledger.Credit},
		ledger.Class{Code: "U_DEBIT", NormalSide: ledger.Debit},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func unitRef(code string) ledger.AccountRef {
	return ledger.AccountRef{Code: code, Owner: ids.New(), Currency: "VND"}
}

// validEntry is a balanced posted entry; cases break one rule each.
func validEntry() ledger.Entry {
	return ledger.Entry{
		Kind: "test_transfer", ReferenceType: "test", ReferenceID: ids.New(), Currency: "VND",
		Postings: []ledger.Posting{{Account: unitRef("U_DEBIT"), Amount: 10}, {Account: unitRef("U_CREDIT"), Amount: -10}},
	}
}

// Clauses 1 and 2 (brief D14, INV M1 Prevent: Batch.Flush validates in Go).
func TestM1_FlushValidatesBeforeAnyWrite(t *testing.T) {
	until := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) // any value: the kit never compares it (D15)
	hold := ids.New()
	cases := []struct {
		name  string
		build func(b *ledger.Batch)
	}{
		{"unbalanced", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings[1].Amount = -9
			b.Post(e)
		}},
		{"one_posting", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings = e.Postings[:1]
			e.Postings[0].Amount = 0
			b.Post(e)
		}},
		{"no_postings", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings = nil
			b.Post(e)
		}},
		{"zero_amount", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings = append(e.Postings, ledger.Posting{Account: unitRef("U_DEBIT"), Amount: 0})
			b.Post(e)
		}},
		{"sum_overflow", func(b *ledger.Batch) { // wraps to 0 in int64 arithmetic
			e := validEntry()
			e.Postings = []ledger.Posting{
				{Account: unitRef("U_DEBIT"), Amount: math.MaxInt64},
				{Account: unitRef("U_DEBIT"), Amount: math.MaxInt64},
				{Account: unitRef("U_CREDIT"), Amount: 2},
			}
			b.Post(e)
		}},
		{"currency_mismatch", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings[0].Account.Currency = "USD"
			b.Post(e)
		}},
		{"empty_currency", func(b *ledger.Batch) {
			e := validEntry()
			e.Currency = ""
			for i := range e.Postings {
				e.Postings[i].Account.Currency = ""
			}
			b.Post(e)
		}},
		{"empty_kind", func(b *ledger.Batch) {
			e := validEntry()
			e.Kind = ""
			b.Post(e)
		}},
		{"empty_reference_type", func(b *ledger.Batch) {
			e := validEntry()
			e.ReferenceType = ""
			b.Post(e)
		}},
		{"zero_reference_id", func(b *ledger.Batch) {
			e := validEntry()
			e.ReferenceID = uuid.UUID{}
			b.Post(e)
		}},
		{"empty_account_code", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings[0].Account.Code = ""
			b.Post(e)
		}},
		{"bad_shard", func(b *ledger.Batch) {
			e := validEntry()
			e.Postings[0].Account.Shard = -2
			b.Post(e)
		}},
		{"pending_three_postings", func(b *ledger.Batch) {
			e := validEntry()
			e.PendingUntil = &until
			e.Postings = []ledger.Posting{
				{Account: unitRef("U_DEBIT"), Amount: 10},
				{Account: unitRef("U_CREDIT"), Amount: -4},
				{Account: unitRef("U_CREDIT"), Amount: -6},
			}
			b.Post(e)
		}},
		{"resolve_posted_zero", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomePosted, 0, "test_capture", ids.New()) }},
		{"resolve_posted_negative", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomePosted, -5, "test_capture", ids.New()) }},
		{"resolve_posted_without_kind", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomePosted, 5, "", ids.New()) }},
		{"resolve_posted_without_reference", func(b *ledger.Batch) {
			b.Resolve(ids.New(), ledger.OutcomePosted, 5, "test_capture", uuid.UUID{})
		}},
		{"resolve_voided_with_amount", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomeVoided, 5, "", uuid.UUID{}) }},
		{"resolve_expired_with_amount", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomeExpired, 5, "", uuid.UUID{}) }},
		{"resolve_voided_with_kind", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomeVoided, 0, "test_void", uuid.UUID{}) }},
		{"resolve_voided_with_reference", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.OutcomeVoided, 0, "", ids.New()) }},
		{"resolve_zero_hold", func(b *ledger.Batch) { b.Resolve(uuid.UUID{}, ledger.OutcomeVoided, 0, "", uuid.UUID{}) }},
		{"unknown_outcome", func(b *ledger.Batch) { b.Resolve(ids.New(), ledger.Outcome("CAPTURED"), 0, "", uuid.UUID{}) }},
		{"hold_resolved_twice", func(b *ledger.Batch) {
			b.Resolve(hold, ledger.OutcomeVoided, 0, "", uuid.UUID{})
			b.Resolve(hold, ledger.OutcomeExpired, 0, "", uuid.UUID{})
		}},
	}
	svc := unitService(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := svc.NewBatch(nil) // nil: any statement would panic
			c.build(b)
			ids, err := b.Flush(t.Context())
			if !errors.Is(err, ledger.ErrInvalid) {
				t.Fatalf("Flush = %v, %v; want ErrInvalid", ids, err)
			}
			if ids != nil {
				t.Errorf("Flush returned ids %v with an error", ids)
			}
		})
	}
}

// Clause 1 (brief D16): a batch flushes once; an empty batch writes nothing.
func TestBatch_FlushesOnce(t *testing.T) {
	svc := unitService(t)

	t.Run("empty", func(t *testing.T) {
		b := svc.NewBatch(nil)
		got, err := b.Flush(t.Context())
		if err != nil || got != nil {
			t.Fatalf("empty Flush = %v, %v; want nil, nil", got, err)
		}
		if _, err := b.Flush(t.Context()); !errors.Is(err, ledger.ErrBatchUsed) {
			t.Errorf("second Flush = %v, want ErrBatchUsed", err)
		}
	})
	t.Run("post_after_flush", func(t *testing.T) {
		b := svc.NewBatch(nil)
		if _, err := b.Flush(t.Context()); err != nil {
			t.Fatalf("empty Flush: %v", err)
		}
		b.Post(validEntry())
		if _, err := b.Flush(t.Context()); !errors.Is(err, ledger.ErrBatchUsed) {
			t.Errorf("Flush after Post after Flush = %v, want ErrBatchUsed", err)
		}
	})
	t.Run("lock_after_flush", func(t *testing.T) {
		b := svc.NewBatch(nil)
		if _, err := b.Flush(t.Context()); err != nil {
			t.Fatalf("empty Flush: %v", err)
		}
		if _, err := b.Lock(t.Context(), unitRef("U_DEBIT")); !errors.Is(err, ledger.ErrBatchUsed) {
			t.Errorf("Lock after Flush = %v, want ErrBatchUsed", err)
		}
	})
	t.Run("lock_without_refs", func(t *testing.T) {
		b := svc.NewBatch(nil)
		if _, err := b.Lock(t.Context()); !errors.Is(err, ledger.ErrInvalid) {
			t.Errorf("Lock() = %v, want ErrInvalid", err)
		}
	})
}

// Clause 1 (brief Contracts: NewService).
func TestNewService_RejectsInvalidClasses(t *testing.T) {
	cases := map[string][]ledger.Class{
		"empty_code":       {{Code: "", NormalSide: ledger.Debit}},
		"duplicate_code":   {{Code: "A", NormalSide: ledger.Debit}, {Code: "A", NormalSide: ledger.Credit}},
		"bad_side":         {{Code: "A", NormalSide: ledger.Side("both")}},
		"bound_not_lazy":   {{Code: "A", NormalSide: ledger.Credit, LowerBound: new(int64)}},
		"missing_side":     {{Code: "A"}},
		"one_bad_of_three": {{Code: "A", NormalSide: ledger.Debit}, {Code: "B", NormalSide: ledger.Credit}, {Code: "C", NormalSide: "x"}},
	}
	for name, classes := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ledger.NewService(classes...); !errors.Is(err, ledger.ErrInvalid) {
				t.Errorf("NewService(%+v) = %v, want ErrInvalid", classes, err)
			}
		})
	}
	if _, err := ledger.NewService(ledger.Class{Code: "W", NormalSide: ledger.Credit, Lazy: true, LowerBound: new(int64)}); err != nil {
		t.Errorf("NewService(lazy bounded class) = %v, want nil", err)
	}
}

// TD §3.2 available(a).
func TestBalance_Available(t *testing.T) {
	cases := []struct {
		b    ledger.Balance
		want int64
	}{
		{ledger.Balance{NormalSide: ledger.Credit, Posted: -100, PendingDr: 30, PendingCr: 50}, 70},
		{ledger.Balance{NormalSide: ledger.Debit, Posted: 100, PendingDr: 50, PendingCr: 30}, 70},
		{ledger.Balance{NormalSide: ledger.Credit}, 0},
	}
	for _, c := range cases {
		if got := c.b.Available(); got != c.want {
			t.Errorf("%+v.Available() = %d, want %d", c.b, got, c.want)
		}
	}
}
