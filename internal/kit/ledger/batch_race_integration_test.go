package ledger_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/kit/ledger"
	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// P1-06 brief Race table through the Go API. Session A acts first and stays
// open; session B blocks on a lock (observed, no sleeps: E33); the test ends
// A and checks B's outcome.
func batchRaceCases() []ledgerCase {
	return []ledgerCase{
		{name: "BatchRace_M4ConcurrentFlushesCannotOverdraw", run: testBatchRaceM4ConcurrentFlushesCannotOverdraw},
		{name: "BatchRace_M6ConcurrentDuplicateEntries", run: testBatchRaceM6ConcurrentDuplicateEntries},
		{name: "BatchRace_ConcurrentResolutionsResolveOnce", run: testBatchRaceConcurrentResolutionsResolveOnce},
		{name: "BatchRace_LockHoldsUntilCommit", run: testBatchRaceLockHoldsUntilCommit},
		{name: "BatchRace_FlushLocksEveryAccountBeforeFirstWrite", run: testBatchRaceFlushLocksEveryAccountBeforeFirstWrite},
		{name: "BatchRace_ConcurrentOpenAccountsKeepBoundUnsharded", run: testBatchRaceConcurrentOpenAccountsKeepBoundUnsharded},
	}
}

// flushB runs build's batch on session B in the background (see inB).
func flushB(t *testing.T, s sessions, svc *ledger.Service, build func(b *ledger.Batch)) <-chan error {
	t.Helper()
	return inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := flushIn(ctx, svc, tx, build)
		return err
	})
}

// flushA runs build's batch in A's open transaction.
func flushA(t *testing.T, svc *ledger.Service, txA pgx.Tx, build func(b *ledger.Batch)) {
	t.Helper()
	if _, err := flushIn(t.Context(), svc, txA, build); err != nil {
		t.Fatalf("A's Flush: %v", err)
	}
}

// Race 1: two debits of 60 on a wallet with 100; the account lock and
// within_bound decide (INV M4).
func testBatchRaceM4ConcurrentFlushesCannotOverdraw(t *testing.T, p product) {
	k := newKit(t, p)
	s := openSessions(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)

	txA := beginA(t, s)
	flushA(t, k.svc, txA, func(b *ledger.Batch) { b.Post(move("test_spend", wallet, sink, 60)) })
	done := flushB(t, s, k.svc, func(b *ledger.Batch) { b.Post(move("test_spend", wallet, sink, 60)) })
	commitA(t, txA)
	wantErr(t, result(t, done), ledger.ErrBoundViolated)
	if got := available(t, k.conn, k.id(wallet)); got != 40 {
		t.Errorf("available = %d, want 40", got)
	}
	wantNoDrift(t, k.conn)
}

// Race 2: the same (kind, reference) from two sessions; B waits on the
// account locks, then the unique index fails it (INV M6).
func testBatchRaceM6ConcurrentDuplicateEntries(t *testing.T, p product) {
	k := newKit(t, p)
	s := openSessions(t, p)
	bank, sink := ref(codeBank), ref(codeSink)
	k.open(bank, nil)
	e := move("test_transfer", bank, sink, 10)

	txA := beginA(t, s)
	flushA(t, k.svc, txA, func(b *ledger.Batch) { b.Post(e) })
	done := flushB(t, s, k.svc, func(b *ledger.Batch) { b.Post(e) })
	commitA(t, txA)
	wantErr(t, result(t, done), ledger.ErrAlreadyPosted)
	k.wantBalance(bank, balance{Posted: 10})
	if n := k.entriesOf(e.ReferenceID); n != 1 {
		t.Errorf("entries = %d, want 1", n)
	}
}

// Race 3 (brief D12): two resolutions of one hold. B waits on the hold's
// account locks and then sees A's resolution: ErrAlreadyResolved, also for a
// retried capture with A's (kind, reference).
func testBatchRaceConcurrentResolutionsResolveOnce(t *testing.T, p product) {
	cases := map[string]func(capture uuid.UUID) (ledger.Outcome, int64, string, uuid.UUID){
		"posted_same_key": func(capture uuid.UUID) (ledger.Outcome, int64, string, uuid.UUID) {
			return ledger.OutcomePosted, 30, "test_capture", capture
		},
		"voided": func(uuid.UUID) (ledger.Outcome, int64, string, uuid.UUID) {
			return ledger.OutcomeVoided, 0, "", uuid.UUID{}
		},
	}
	for name, second := range cases {
		t.Run(name, func(t *testing.T) {
			k := newKit(t, p)
			s := openSessions(t, p)
			wallet, _ := k.fundedWallet()
			sink := ref(codeSink)
			h := k.hold(wallet, sink, 30)
			capture := ids.New()

			txA := beginA(t, s)
			flushA(t, k.svc, txA, func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 30, "test_capture", capture) })
			o, amount, kind, reference := second(capture)
			done := flushB(t, s, k.svc, func(b *ledger.Batch) { b.Resolve(h, o, amount, kind, reference) })
			commitA(t, txA)
			wantErr(t, result(t, done), ledger.ErrAlreadyResolved)
			k.wantBalance(wallet, balance{Posted: -70})
			k.wantBalance(sink, balance{Posted: -30})
			wantNoDrift(t, k.conn)
		})
	}
}

// Race 4: Lock holds its accounts until commit; a Flush on them waits.
func testBatchRaceLockHoldsUntilCommit(t *testing.T, p product) {
	k := newKit(t, p)
	s := openSessions(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_spend", wallet, sink, 1)) }) // sink exists

	txA := beginA(t, s)
	b := k.svc.NewBatch(txA)
	if _, err := b.Lock(t.Context(), wallet, sink); err != nil {
		t.Fatalf("A's Lock: %v", err)
	}
	done := flushB(t, s, k.svc, func(b *ledger.Batch) { b.Post(move("test_spend", wallet, sink, 30)) })
	commitA(t, txA)
	if err := result(t, done); err != nil {
		t.Fatalf("B's Flush after A: %v", err)
	}
	k.wantBalance(wallet, balance{Posted: -69})
}

// Race 5 (brief Locks): Flush takes every account lock before its first
// write. Session C holds Z, the lowest id of A's batch; A's batch resolves a
// hold on X and Y and posts to Z, so A must wait on Z before touching X, and
// B's Flush on X goes through while A waits.
func testBatchRaceFlushLocksEveryAccountBeforeFirstWrite(t *testing.T, p product) {
	k := newKit(t, p)
	s := openSessions(t, p)
	c := dbtest.Connect(t, p.appURL)
	z, w := ref(codeBank), ref(codeBank) // opened first: the lowest ids
	k.open(z, nil)
	k.open(w, nil)
	x, _ := k.fundedWallet()
	y, v := ref(codeSink), ref(codeSink)
	h := k.hold(x, y, 10)
	k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_transfer", w, v, 1)) }) // v exists
	ctx := t.Context()

	txC, err := c.Begin(ctx)
	if err != nil {
		t.Fatalf("begin C: %v", err)
	}
	t.Cleanup(func() { _ = txC.Rollback(context.WithoutCancel(ctx)) })
	if _, err := lockAccounts(ctx, txC, k.id(z)); err != nil {
		t.Fatalf("C locks Z: %v", err)
	}

	doneA := background(t, func(ctx context.Context) error {
		return pgx.BeginFunc(ctx, s.a, func(tx pgx.Tx) error {
			_, err := flushIn(ctx, k.svc, tx, func(b *ledger.Batch) {
				b.Resolve(h, ledger.OutcomeVoided, 0, "", uuid.UUID{})
				b.Post(move("test_transfer", z, w, 1))
			})
			return err
		})
	})
	waitForLockWait(t, s.observer, s.a.PgConn().PID())

	doneB := background(t, func(ctx context.Context) error {
		return pgx.BeginFunc(ctx, s.b, func(tx pgx.Tx) error {
			_, err := flushIn(ctx, k.svc, tx, func(b *ledger.Batch) { b.Post(move("test_spend", x, v, 1)) })
			return err
		})
	})
	if err := result(t, doneB); err != nil {
		t.Fatalf("B's Flush on X while A waits on Z: %v (A touched X before locking Z?)", err)
	}
	if err := txC.Commit(ctx); err != nil {
		t.Fatalf("commit C: %v", err)
	}
	if err := result(t, doneA); err != nil {
		t.Fatalf("A's Flush after C: %v", err)
	}
	k.wantBalance(x, balance{Posted: -99})
	k.wantBalance(y, balance{})
	k.wantBalance(z, balance{Posted: 1})
	wantNoDrift(t, k.conn)
}

// Race 6 (brief D8, review round 1): a bounded shard 0 and a shard 1 of the
// same account opened at once; the advisory lock serializes them and the
// sibling check refuses the second.
func testBatchRaceConcurrentOpenAccountsKeepBoundUnsharded(t *testing.T, p product) {
	k := newKit(t, p)
	s := openSessions(t, p)
	merchant := ref(codeBalance)
	shard1 := merchant
	shard1.Shard = 1

	txA := beginA(t, s)
	if _, err := k.svc.OpenAccount(t.Context(), txA, merchant, bound(-500)); err != nil {
		t.Fatalf("A opens the bounded shard 0: %v", err)
	}
	done := inB(t, s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := k.svc.OpenAccount(ctx, tx, shard1, nil)
		return err
	})
	commitA(t, txA)
	wantErr(t, result(t, done), ledger.ErrInvalid)
	if n := k.accountsOf(codeBalance, merchant.Owner); n != 1 {
		t.Errorf("accounts = %d, want 1", n)
	}
}
