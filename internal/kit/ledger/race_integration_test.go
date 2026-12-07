package ledger_test

import (
	"bytes"
	"context"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// Brief Race table: each pair of concurrent operations and what decides it.
// Session A acts first and stays open; session B blocks; the test sees B wait
// on a lock (D15), ends A, and checks B's outcome.
func raceCases() []ledgerCase {
	return []ledgerCase{
		{name: "M4_ConcurrentDebitsCannotOverdraw", run: testM4ConcurrentDebitsCannotOverdraw},
		{name: "M6_ConcurrentDuplicateWaitsThenFails", run: testM6ConcurrentDuplicateWaitsThenFails},
		{name: "M6_ConcurrentDuplicateSucceedsAfterRollback", run: testM6ConcurrentDuplicateSucceedsAfterRollback},
		{name: "M6_ConcurrentResolutionsOneWins", run: testM6ConcurrentResolutionsOneWins},
		{name: "Lock_LockAccountsInIDOrder", run: testLockLockAccountsInIDOrder},
		{name: "Lock_LockAccountsHoldsUntilCommit", run: testLockLockAccountsHoldsUntilCommit},
		{name: "Lock_PostingWaitsForLockAccounts", run: testLockPostingWaitsForLockAccounts},
	}
}

// sessions are three app connections: A, B and an observer of B.
type sessions struct {
	a, b, observer *pgx.Conn
}

func openSessions(t *testing.T, p product) sessions {
	t.Helper()
	return sessions{
		a:        dbtest.Connect(t, p.appURL),
		b:        dbtest.Connect(t, p.appURL),
		observer: dbtest.Connect(t, p.appURL),
	}
}

// beginA opens session A's transaction, rolled back at the end if still open.
func beginA(t *testing.T, s sessions) pgx.Tx {
	t.Helper()
	tx, err := s.a.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	return tx
}

// inB runs f in a transaction on session B in the background; B commits when
// f succeeds. The test waits until B blocks on a lock.
func inB(t *testing.T, s sessions, f func(ctx context.Context, tx pgx.Tx) error) <-chan error {
	t.Helper()
	done := background(t, func(ctx context.Context) error {
		return pgx.BeginFunc(ctx, s.b, func(tx pgx.Tx) error { return f(ctx, tx) })
	})
	waitForLockWait(t, s.observer, s.b.PgConn().PID())
	return done
}

func commitA(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("commit A: %v", err)
	}
}

// Race 3: two debits on one bounded account; the row lock and within_bound decide.
func testM4ConcurrentDebitsCannotOverdraw(t *testing.T, p product) {
	s := openSessions(t, p)
	wallet, bank := fundedBounded(t, s.a, credit)
	sink := account(t, s.a, accountSpec{normalSide: debit})
	debit60 := entrySpec{phase: posted, postings: []posting{{wallet, 60}, {sink, -60}}}
	ctx := t.Context()

	txA := beginA(t, s)
	if _, err := insertEntry(ctx, txA, debit60); err != nil {
		t.Fatalf("A debits 60: %v", err)
	}
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertEntry(ctx, tx, debit60withNewID(debit60))
		return err
	})
	commitA(t, txA)
	wantPgError(t, result(t, done), codeCheck, "within_bound")
	if got := available(t, s.a, wallet); got != 40 {
		t.Errorf("available = %d, want 40", got)
	}
	wantBalance(t, s.a, bank, balance{Posted: 100})
	wantNoDrift(t, s.a)
}

// debit60withNewID copies e for a second, distinct entry.
func debit60withNewID(e entrySpec) entrySpec {
	e.id, e.reference = ids.New(), ids.New()
	return e
}

// Race 1: the same (kind, reference_id) from two sessions; the unique index decides.
func testM6ConcurrentDuplicateWaitsThenFails(t *testing.T, p product) {
	s := openSessions(t, p)
	dr, cr := pair(t, s.a)
	ref := ids.New()
	e := entrySpec{kind: "test_transfer", reference: ref, phase: posted, postings: []posting{{dr, 10}, {cr, -10}}}
	ctx := t.Context()

	txA := beginA(t, s)
	if _, err := insertEntry(ctx, txA, e); err != nil {
		t.Fatalf("A inserts the entry: %v", err)
	}
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertEntry(ctx, tx, entrySpec{kind: e.kind, reference: ref, phase: posted, postings: e.postings})
		return err
	})
	commitA(t, txA)
	wantPgError(t, result(t, done), codeUnique, "entries_kind_reference_id_key")
	wantBalance(t, s.a, dr, balance{Posted: 10})
}

// Race 1, other branch: when A rolls back, B's waiting duplicate succeeds.
func testM6ConcurrentDuplicateSucceedsAfterRollback(t *testing.T, p product) {
	s := openSessions(t, p)
	dr, cr := pair(t, s.a)
	ref := ids.New()
	legs := []posting{{dr, 10}, {cr, -10}}
	ctx := t.Context()

	txA := beginA(t, s)
	if _, err := insertEntry(ctx, txA, entrySpec{kind: "test_transfer", reference: ref, phase: posted, postings: legs}); err != nil {
		t.Fatalf("A inserts the entry: %v", err)
	}
	// B posts to other accounts, so it can wait only on the unique index.
	drB, crB := pair(t, s.b)
	idB := ids.New()
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertEntry(ctx, tx, entrySpec{id: idB, kind: "test_transfer", reference: ref, phase: posted, postings: []posting{{drB, 10}, {crB, -10}}})
		return err
	})
	if err := txA.Rollback(ctx); err != nil {
		t.Fatalf("rollback A: %v", err)
	}
	if err := result(t, done); err != nil {
		t.Fatalf("B after A's rollback: %v", err)
	}
	if n := count(t, s.a, `SELECT count(*) FROM ledger.entries WHERE kind = 'test_transfer' AND reference_id = $1 AND id = $2`, ref, idB); n != 1 {
		t.Errorf("entries for the reference with B's id = %d, want 1", n)
	}
	wantBalance(t, s.a, dr, balance{})
	wantBalance(t, s.a, drB, balance{Posted: 10})
}

// Race 2: POSTED and EXPIRED on one hold; the primary key decides.
func testM6ConcurrentResolutionsOneWins(t *testing.T, p product) {
	s := openSessions(t, p)
	wallet, _ := fundedBounded(t, s.a, credit)
	clearing := account(t, s.a, accountSpec{normalSide: debit})
	h := hold(t, s.a, wallet, clearing, 30)
	ctx := t.Context()

	txA := beginA(t, s)
	if err := insertResolution(ctx, txA, h, "POSTED", 30, wallet, clearing); err != nil {
		t.Fatalf("A posts the hold: %v", err)
	}
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		return insertResolution(ctx, tx, h, "EXPIRED", 0, uuid.UUID{}, uuid.UUID{})
	})
	commitA(t, txA)
	wantPgError(t, result(t, done), codeUnique, "pending_resolutions_pkey")
	wantBalance(t, s.a, wallet, balance{Posted: -70})
	wantBalance(t, s.a, clearing, balance{Posted: -30})
	wantNoDrift(t, s.a)
}

// lockAccounts locks ids through ledger.lock_accounts and returns their
// posted balances in the order the function returned them.
func lockAccounts(ctx context.Context, tx pgx.Tx, accs ...uuid.UUID) ([]int64, error) {
	rows, err := tx.Query(ctx, `SELECT posted FROM ledger.lock_accounts($1)`, accs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// Race 4 and brief D16: lock_accounts locks in id order whatever the argument
// order and the plan. The higher id is inserted first and B scans in physical
// order, so without ORDER BY B would lock the higher id before waiting.
func testLockLockAccountsInIDOrder(t *testing.T, p product) {
	s := openSessions(t, p)
	owner := dbtest.Connect(t, p.ownerURL)
	lo, hi := ids.New(), ids.New()
	if bytes.Compare(lo[:], hi[:]) > 0 {
		lo, hi = hi, lo
	}
	ctx := t.Context()
	if _, err := s.a.Exec(ctx, `INSERT INTO ledger.accounts (id, code, owner_id, currency, normal_side)
		VALUES ($1, 'TEST', $1, 'VND', 'debit'), ($2, 'TEST', $2, 'VND', 'debit')`, hi, lo); err != nil {
		t.Fatalf("insert accounts: %v", err)
	}
	if _, err := s.b.Exec(ctx, `SET enable_indexscan = off; SET enable_bitmapscan = off; SET enable_indexonlyscan = off`); err != nil {
		t.Fatalf("plan settings: %v", err)
	}

	txA := beginA(t, s)
	if _, err := lockAccounts(ctx, txA, lo); err != nil {
		t.Fatalf("A locks the lower id: %v", err)
	}
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := lockAccounts(ctx, tx, hi, lo)
		return err
	})
	// B waits on the lower id; the higher one must still be free.
	probe, err := owner.Begin(ctx)
	if err != nil {
		t.Fatalf("begin probe: %v", err)
	}
	_, probeErr := probe.Exec(ctx, `SELECT id FROM ledger.accounts WHERE id = $1 FOR UPDATE NOWAIT`, hi)
	_ = probe.Rollback(ctx)
	commitA(t, txA)
	if err := result(t, done); err != nil {
		t.Fatalf("B lock_accounts: %v", err)
	}
	if probeErr != nil {
		t.Errorf("while B waited on the lower id, the higher id was locked: %v", probeErr)
	}
}

// Race 5: a lock taken through lock_accounts holds until commit, and the
// waiter then reads the committed balance.
func testLockLockAccountsHoldsUntilCommit(t *testing.T, p product) {
	s := openSessions(t, p)
	wallet, _ := fundedBounded(t, s.a, credit)
	sink := account(t, s.a, accountSpec{normalSide: debit})
	ctx := t.Context()

	txA := beginA(t, s)
	if _, err := lockAccounts(ctx, txA, wallet, sink); err != nil {
		t.Fatalf("A locks: %v", err)
	}
	// B blocks while A holds only the lock_accounts lock (D20).
	var seen []int64
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		seen, err = lockAccounts(ctx, tx, wallet)
		return err
	})
	if _, err := insertEntry(ctx, txA, entrySpec{phase: posted, postings: []posting{{wallet, 30}, {sink, -30}}}); err != nil {
		t.Fatalf("A debits 30: %v", err)
	}
	commitA(t, txA)
	if err := result(t, done); err != nil {
		t.Fatalf("B lock_accounts: %v", err)
	}
	if len(seen) != 1 || seen[0] != -70 {
		t.Errorf("B saw posted = %v, want [-70] (A's committed balance)", seen)
	}
}

// Race table: a posting to an account held through lock_accounts waits for
// the holder (brief Locks).
func testLockPostingWaitsForLockAccounts(t *testing.T, p product) {
	s := openSessions(t, p)
	wallet, _ := fundedBounded(t, s.a, credit)
	sink := account(t, s.a, accountSpec{normalSide: debit})
	ctx := t.Context()

	txA := beginA(t, s)
	if _, err := lockAccounts(ctx, txA, wallet); err != nil {
		t.Fatalf("A locks: %v", err)
	}
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertEntry(ctx, tx, entrySpec{phase: posted, postings: []posting{{wallet, 30}, {sink, -30}}})
		return err
	})
	commitA(t, txA)
	if err := result(t, done); err != nil {
		t.Fatalf("B's posting after A: %v", err)
	}
	wantBalance(t, s.a, wallet, balance{Posted: -70})
	wantBalance(t, s.a, sink, balance{Posted: -30})
	wantNoDrift(t, s.a)
}
