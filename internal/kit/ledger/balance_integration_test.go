package ledger_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// Clauses 2, 3, 5 and 6: M1, the M2 balance effects, M4 and M6 (brief Test map).
func balanceCases() []ledgerCase {
	return []ledgerCase{
		{name: "M1_UnbalancedEntryFailsAtCommit", run: testM1UnbalancedEntryFailsAtCommit},
		{name: "M1_EntryWithoutPostingsFailsAtCommit", run: testM1EntryWithoutPostingsFailsAtCommit},
		{name: "M1_PendingEntryNeedsExactlyTwoPostings", run: testM1PendingEntryNeedsExactlyTwoPostings},
		{name: "M1_PostingAfterEarlyCheckFailsAtCommit", run: testM1PostingAfterEarlyCheckFailsAtCommit},
		{name: "M1_PostingOutsideEntryTransactionFails", run: testM1PostingOutsideEntryTransactionFails},
		{name: "M1_PostingCurrencyMustMatchEntry", run: testM1PostingCurrencyMustMatchEntry},
		{name: "M1_BalancedEntryCommits", run: testM1BalancedEntryCommits},
		{name: "M2_PostedEntryMovesPosted", run: testM2PostedEntryMovesPosted},
		{name: "M2_HoldThenResolve", run: testM2HoldThenResolve},
		{name: "M2_ResolutionGuards", run: testM2ResolutionGuards},
		{name: "M4_BoundViolationFails23514", run: testM4BoundViolationFails23514},
		{name: "M4_OutgoingHoldReducesAvailable", run: testM4OutgoingHoldReducesAvailable},
		{name: "M4_IncomingHoldDoesNotAddToAvailable", run: testM4IncomingHoldDoesNotAddToAvailable},
		{name: "M4_BoundedAccountCannotBeSharded", run: testM4BoundedAccountCannotBeSharded},
		{name: "M6_DuplicateEntryFails23505", run: testM6DuplicateEntryFails23505},
	}
}

// pair returns a debit-normal and a credit-normal unbounded account.
func pair(t *testing.T, c *pgx.Conn) (dr, cr uuid.UUID) {
	t.Helper()
	return account(t, c, accountSpec{normalSide: debit}), account(t, c, accountSpec{normalSide: credit})
}

// commitFails inserts e in a transaction; the inserts must succeed and the
// COMMIT must fail with code and one of constraints.
func commitFails(t *testing.T, conn *pgx.Conn, e entrySpec, code string, constraints ...string) {
	t.Helper()
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := insertEntry(t.Context(), tx, e); err != nil {
		_ = tx.Rollback(context.WithoutCancel(t.Context()))
		t.Fatalf("insert %+v failed before commit: %v", e, err)
	}
	wantPgError(t, tx.Commit(t.Context()), code, constraints...)
}

func entryExists(t *testing.T, c *pgx.Conn, id uuid.UUID) bool {
	t.Helper()
	return count(t, c, `SELECT count(*) FROM ledger.entries WHERE id = $1`, id) > 0
}

func testM1UnbalancedEntryFailsAtCommit(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	id := ids.New()
	commitFails(t, app, entrySpec{id: id, phase: posted, postings: []posting{{dr, 100}, {cr, -90}}},
		codeCheck, "entry_balanced", "posting_balanced")
	if entryExists(t, app, id) || count(t, app, `SELECT count(*) FROM ledger.postings WHERE entry_id = $1`, id) != 0 {
		t.Error("the unbalanced entry or its postings remain after the failed commit")
	}
	wantBalance(t, app, dr, balance{})
	wantBalance(t, app, cr, balance{})
}

func testM1EntryWithoutPostingsFailsAtCommit(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	commitFails(t, app, entrySpec{phase: posted}, codeCheck, "entry_balanced")
}

func testM1PendingEntryNeedsExactlyTwoPostings(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	commitFails(t, app, entrySpec{phase: pending, postings: []posting{{cr, 20}, {dr, -10}, {dr, -10}}},
		codeCheck, "entry_balanced", "posting_balanced")
	wantBalance(t, app, cr, balance{})
}

// D4: a posting added after entry_balanced was forced early is caught by
// posting_balanced at commit.
func testM1PostingAfterEarlyCheckFailsAtCommit(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	ctx := t.Context()
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	id, err := insertEntry(ctx, tx, entrySpec{phase: posted, postings: []posting{{dr, 10}, {cr, -10}}})
	if err != nil {
		t.Fatalf("insert entry: %v", err)
	}
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ledger.entry_balanced IMMEDIATE`); err != nil {
		t.Fatalf("SET CONSTRAINTS: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.postings (entry_id, seq, account_id, amount) VALUES ($1, 3, $2, -5)`, id, cr); err != nil {
		t.Fatalf("extra posting: %v", err)
	}
	wantPgError(t, tx.Commit(ctx), codeCheck, "posting_balanced")
	wantBalance(t, app, cr, balance{})
}

// D5: postings join an entry only in the entry's transaction.
func testM1PostingOutsideEntryTransactionFails(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	id := transfer(t, app, dr, cr, 10)
	_, err := app.Exec(t.Context(),
		`INSERT INTO ledger.postings (entry_id, seq, account_id, amount) VALUES ($1, 3, $2, 5), ($1, 4, $3, -5)`, id, dr, cr)
	wantPgError(t, err, codeCheck, "posting_same_transaction")
	wantBalance(t, app, dr, balance{Posted: 10})
	wantBalance(t, app, cr, balance{Posted: -10})
}

// D6: M1 holds per currency.
func testM1PostingCurrencyMustMatchEntry(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, _ := pair(t, app)
	usd := account(t, app, accountSpec{normalSide: credit, currency: "USD"})
	err := tryEntry(t.Context(), app, entrySpec{phase: posted, postings: []posting{{dr, 10}, {usd, -10}}})
	wantPgError(t, err, codeCheck, "posting_currency")
	wantBalance(t, app, dr, balance{})
	wantBalance(t, app, usd, balance{})
}

func testM1BalancedEntryCommits(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	id := transfer(t, app, dr, cr, 100)
	if n := count(t, app, `SELECT count(*) FROM ledger.postings WHERE entry_id = $1`, id); n != 2 {
		t.Errorf("entry has %d postings, want 2", n)
	}
	wantNoDrift(t, app)
}

func testM2PostedEntryMovesPosted(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	transfer(t, app, dr, cr, 100)
	wantBalance(t, app, dr, balance{Posted: 100})
	wantBalance(t, app, cr, balance{Posted: -100})
	transfer(t, app, cr, dr, 30)
	wantBalance(t, app, dr, balance{Posted: 70})
	wantBalance(t, app, cr, balance{Posted: -70})
	wantNoDrift(t, app)
}

// resolve commits a resolution of hold; for POSTED it first posts the
// resolving entry (debitAcc +amount, creditAcc −amount) in the same transaction.
func resolve(ctx context.Context, conn *pgx.Conn, holdID uuid.UUID, outcome string, amount int64, debitAcc, creditAcc uuid.UUID) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return insertResolution(ctx, tx, holdID, outcome, amount, debitAcc, creditAcc) })
}

func insertResolution(ctx context.Context, tx pgx.Tx, holdID uuid.UUID, outcome string, amount int64, debitAcc, creditAcc uuid.UUID) error {
	var resolving *uuid.UUID
	if outcome == "POSTED" {
		id, err := insertEntry(ctx, tx, entrySpec{phase: posted, postings: []posting{{debitAcc, amount}, {creditAcc, -amount}}})
		if err != nil {
			return err
		}
		resolving = &id
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO ledger.pending_resolutions (pending_entry_id, outcome, posted_amount, resolving_entry_id) VALUES ($1, $2, $3, $4)`,
		holdID, outcome, amount, resolving)
	return err
}

func testM2HoldThenResolve(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	bank, wallet := pair(t, app)
	clearing := account(t, app, accountSpec{normalSide: debit})
	transfer(t, app, bank, wallet, 100)

	h1 := hold(t, app, wallet, clearing, 30)
	wantBalance(t, app, wallet, balance{Posted: -100, PendingDr: 30})
	wantBalance(t, app, clearing, balance{PendingCr: 30})
	wantNoDrift(t, app)

	if err := resolve(t.Context(), app, h1, "VOIDED", 0, uuid.UUID{}, uuid.UUID{}); err != nil {
		t.Fatalf("void: %v", err)
	}
	wantBalance(t, app, wallet, balance{Posted: -100})
	wantBalance(t, app, clearing, balance{})
	wantNoDrift(t, app)

	h2 := hold(t, app, wallet, clearing, 40)
	if err := resolve(t.Context(), app, h2, "POSTED", 40, wallet, clearing); err != nil {
		t.Fatalf("post: %v", err)
	}
	wantBalance(t, app, wallet, balance{Posted: -60})
	wantBalance(t, app, clearing, balance{Posted: -40})
	wantNoDrift(t, app)
}

// D7: what a resolution may do.
func testM2ResolutionGuards(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	bank, wallet := pair(t, app)
	clearing := account(t, app, accountSpec{normalSide: debit})
	postedEntry := transfer(t, app, bank, wallet, 100)
	h := hold(t, app, wallet, clearing, 30)
	ctx := t.Context()

	wantPgError(t, resolve(ctx, app, postedEntry, "VOIDED", 0, uuid.UUID{}, uuid.UUID{}), codeCheck, "resolution_of_pending")
	legs := []posting{{wallet, 30}, {clearing, -30}}
	for split := range 2 { // the resolution before both postings, then between them
		err := resolveIncompleteHold(ctx, app, legs[:split], legs[split:])
		wantPgError(t, err, codeCheck, "resolution_of_complete_hold")
	}
	wantPgError(t, resolve(ctx, app, h, "POSTED", 31, wallet, clearing), codeCheck, "resolution_amount")
	for _, outcome := range []string{"VOIDED", "EXPIRED"} {
		_, err := app.Exec(ctx,
			`INSERT INTO ledger.pending_resolutions (pending_entry_id, outcome, posted_amount) VALUES ($1, $2, 5)`, h, outcome)
		wantPgError(t, err, codeCheck, "resolution_amount")
	}
	wantBalance(t, app, wallet, balance{Posted: -100, PendingDr: 30})
	wantBalance(t, app, clearing, balance{PendingCr: 30})
	wantNoDrift(t, app)
}

// resolveIncompleteHold commits, in one transaction, a pending entry with the
// legs before, a VOIDED resolution of it, then the legs after (D20: a hold
// resolves only after both its postings exist; without the guard this commits
// with the hold's amounts never released).
func resolveIncompleteHold(ctx context.Context, conn *pgx.Conn, before, after []posting) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		id, err := insertEntry(ctx, tx, entrySpec{phase: pending, postings: before})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ledger.pending_resolutions (pending_entry_id, outcome) VALUES ($1, 'VOIDED')`, id); err != nil {
			return err
		}
		for i, p := range after {
			if _, err := tx.Exec(ctx, `INSERT INTO ledger.postings (entry_id, seq, account_id, amount) VALUES ($1, $2, $3, $4)`,
				id, int16(len(before)+i+1), p.account, p.amount); err != nil {
				return err
			}
		}
		return nil
	})
}

// fundedBounded returns an account of side with lower bound 0 and 100
// available, its counterparty, and a spare unbounded account of the opposite
// side to spend into.
func fundedBounded(t *testing.T, c *pgx.Conn, side string) (acc, counter uuid.UUID) {
	t.Helper()
	acc = account(t, c, accountSpec{normalSide: side, lowerBound: bound(0)})
	if side == credit {
		counter = account(t, c, accountSpec{normalSide: debit})
		transfer(t, c, counter, acc, 100)
	} else {
		counter = account(t, c, accountSpec{normalSide: credit})
		transfer(t, c, acc, counter, 100)
	}
	return acc, counter
}

// spend returns the postings that take amount out of acc into counter:
// a credit-normal account is debited, a debit-normal one credited.
func spend(side string, acc, counter uuid.UUID, amount int64) []posting {
	if side == credit {
		return []posting{{acc, amount}, {counter, -amount}}
	}
	return []posting{{counter, amount}, {acc, -amount}}
}

func testM4BoundViolationFails23514(t *testing.T, p product) {
	for _, side := range []string{credit, debit} {
		t.Run(side, func(t *testing.T) {
			app := dbtest.Connect(t, p.appURL)
			acc, counter := fundedBounded(t, app, side)
			before := balanceOf(t, app, acc)
			// The bound is checked at the posting INSERT, before COMMIT.
			tx, err := app.Begin(t.Context())
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			_, err = insertEntry(t.Context(), tx, entrySpec{phase: posted, postings: spend(side, acc, counter, 150)})
			_ = tx.Rollback(context.WithoutCancel(t.Context()))
			wantPgError(t, err, codeCheck, "within_bound")
			wantBalance(t, app, acc, before)
			if got := available(t, app, acc); got != 100 {
				t.Errorf("available = %d, want 100", got)
			}
		})
	}
}

func testM4OutgoingHoldReducesAvailable(t *testing.T, p product) {
	for _, side := range []string{credit, debit} {
		t.Run(side, func(t *testing.T) {
			app := dbtest.Connect(t, p.appURL)
			acc, counter := fundedBounded(t, app, side)
			commitEntry(t, app, entrySpec{phase: pending, postings: spend(side, acc, counter, 30)})
			if got := available(t, app, acc); got != 70 {
				t.Errorf("available after a hold of 30 = %d, want 70", got)
			}
			err := tryEntry(t.Context(), app, entrySpec{phase: pending, postings: spend(side, acc, counter, 80)})
			wantPgError(t, err, codeCheck, "within_bound")
			commitEntry(t, app, entrySpec{phase: pending, postings: spend(side, acc, counter, 70)})
			if got := available(t, app, acc); got != 0 {
				t.Errorf("available after holds of 30 and 70 = %d, want 0", got)
			}
		})
	}
}

func testM4IncomingHoldDoesNotAddToAvailable(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	wallet := account(t, app, accountSpec{normalSide: credit, lowerBound: bound(0)})
	bank, sink := pair(t, app)
	hold(t, app, bank, wallet, 50)
	wantBalance(t, app, wallet, balance{PendingCr: 50})
	if got := available(t, app, wallet); got != 0 {
		t.Errorf("available with an incoming hold of 50 = %d, want 0", got)
	}
	err := tryEntry(t.Context(), app, entrySpec{phase: posted, postings: []posting{{wallet, 10}, {sink, -10}}})
	wantPgError(t, err, codeCheck, "within_bound")
}

func testM4BoundedAccountCannotBeSharded(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	_, err := insertAccount(t.Context(), app, accountSpec{normalSide: credit, lowerBound: bound(0), shard: 1})
	wantPgError(t, err, codeCheck, "bounded_accounts_unsharded")
}

func testM6DuplicateEntryFails23505(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	ref := ids.New()
	commitEntry(t, app, entrySpec{kind: "test_transfer", reference: ref, phase: posted, postings: []posting{{dr, 10}, {cr, -10}}})
	err := tryEntry(t.Context(), app, entrySpec{kind: "test_transfer", reference: ref, phase: posted, postings: []posting{{dr, 10}, {cr, -10}}})
	wantPgError(t, err, codeUnique, "entries_kind_reference_id_key")
	commitEntry(t, app, entrySpec{kind: "test_fee", reference: ref, phase: posted, postings: []posting{{dr, 1}, {cr, -1}}})
	wantBalance(t, app, dr, balance{Posted: 11})
}
