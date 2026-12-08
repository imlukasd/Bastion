package ledger_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/kit/ledger"
	platformdb "github.com/imlukasd/Bastion/internal/platform/db"
	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// P1-06: the Go API of TD §3.3 against the P1-05 schema, as the app role.
// Every case uses fresh owners, so accounts never collide across cases.
func batchCases() []ledgerCase {
	return []ledgerCase{
		{name: "Batch_FlushPostsEntries", run: testBatchFlushPostsEntries},
		{name: "Batch_ShardAnyShardOnePerBatch", run: testBatchShardAnyShardOnePerBatch},
		{name: "Batch_LazyOwnerAccountCreatedOnFirstUse", run: testBatchLazyOwnerAccountCreatedOnFirstUse},
		{name: "Batch_UnknownAccountRejectedBeforeWriting", run: testBatchUnknownAccountRejectedBeforeWriting},
		{name: "Batch_OpenAccountIsIdempotent", run: testBatchOpenAccountIsIdempotent},
		{name: "Batch_LockReturnsBalances", run: testBatchLockReturnsBalances},
		{name: "Batch_LockedBatchPostsOnlyToLockedAccounts", run: testBatchLockedBatchPostsOnlyToLockedAccounts},
		{name: "Batch_LockedBatchDecidesByAccountID", run: testBatchLockedBatchDecidesByAccountID},
		{name: "Batch_LockedBatchAnyShardUsesLockedShard", run: testBatchLockedBatchAnyShardUsesLockedShard},
		{name: "Batch_OpenAccountKeepsBoundedAccountsUnsharded", run: testBatchOpenAccountKeepsBoundedAccountsUnsharded},
		{name: "Batch_FlushInsertsPostingsSortedByAccount", run: testBatchFlushInsertsPostingsSortedByAccount},
		{name: "Batch_FlushInsertsUnsealed", run: testBatchFlushInsertsUnsealed},
		{name: "Batch_M4FlushMapsBoundViolation", run: testBatchM4FlushMapsBoundViolation},
		{name: "Batch_M4FlushInSavepointThenContinue", run: testBatchM4FlushInSavepointThenContinue},
		{name: "Batch_M6FlushMapsDuplicateEntry", run: testBatchM6FlushMapsDuplicateEntry},
		{name: "Batch_ResolvePostedMovesAmount", run: testBatchResolvePostedMovesAmount},
		{name: "Batch_ResolveVoidedAndExpiredRelease", run: testBatchResolveVoidedAndExpiredRelease},
		{name: "Batch_ResolvePostedAboveHeldRejected", run: testBatchResolvePostedAboveHeldRejected},
		{name: "Batch_M4ResolveFullyHeldBoundedAccount", run: testBatchM4ResolveFullyHeldBoundedAccount},
		{name: "Batch_SecondResolutionReturnsErrAlreadyResolved", run: testBatchSecondResolutionReturnsErrAlreadyResolved},
		{name: "Batch_ResolveUnknownHold", run: testBatchResolveUnknownHold},
	}
}

// Test classes: a lazy wallet bounded at 0 (like CUSTOMER_WALLET), a lazy
// unbounded debit sink, a debit bank opened explicitly, a credit account
// opened per shard (like MERCHANT_INCOMING) and a credit account opened with a
// per-owner bound (like MERCHANT_BALANCE).
const (
	codeWallet   = "T_WALLET"
	codeSink     = "T_SINK"
	codeBank     = "T_BANK"
	codeIncoming = "T_INCOMING"
	codeBalance  = "T_BALANCE"
)

func kitService(t *testing.T) *ledger.Service {
	t.Helper()
	svc, err := ledger.NewService(
		ledger.Class{Code: codeWallet, NormalSide: ledger.Credit, Lazy: true, LowerBound: bound(0)},
		ledger.Class{Code: codeSink, NormalSide: ledger.Debit, Lazy: true},
		ledger.Class{Code: codeBank, NormalSide: ledger.Debit},
		ledger.Class{Code: codeIncoming, NormalSide: ledger.Credit},
		ledger.Class{Code: codeBalance, NormalSide: ledger.Credit},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// kit is one case's view: an app connection and the service.
type kit struct {
	t    *testing.T
	conn *pgx.Conn
	svc  *ledger.Service
}

func newKit(t *testing.T, p product) kit {
	t.Helper()
	return kit{t: t, conn: dbtest.Connect(t, p.appURL), svc: kitService(t)}
}

// ref names a fresh owner's VND account of code, shard 0.
func ref(code string) ledger.AccountRef {
	return ledger.AccountRef{Code: code, Owner: ids.New(), Currency: "VND"}
}

// open opens r in its own transaction.
func (k kit) open(r ledger.AccountRef, lowerBound *int64) uuid.UUID {
	k.t.Helper()
	var id uuid.UUID
	err := pgx.BeginFunc(k.t.Context(), k.conn, func(tx pgx.Tx) error {
		var err error
		id, err = k.svc.OpenAccount(k.t.Context(), tx, r, lowerBound)
		return err
	})
	if err != nil {
		k.t.Fatalf("OpenAccount %+v: %v", r, err)
	}
	return id
}

// tryOpen opens r in its own transaction and returns OpenAccount's result.
func (k kit) tryOpen(r ledger.AccountRef, lowerBound *int64) (uuid.UUID, error) {
	var id uuid.UUID
	err := pgx.BeginFunc(k.t.Context(), k.conn, func(tx pgx.Tx) error {
		var err error
		id, err = k.svc.OpenAccount(k.t.Context(), tx, r, lowerBound)
		return err
	})
	return id, err
}

// accountsOf counts the accounts of code and owner, every shard.
func (k kit) accountsOf(code string, owner uuid.UUID) int {
	k.t.Helper()
	return count(k.t, k.conn, `SELECT count(*) FROM ledger.accounts WHERE code = $1 AND owner_id = $2`, code, owner)
}

// flushIn builds a batch on tx and flushes it.
func flushIn(ctx context.Context, svc *ledger.Service, tx pgx.Tx, build func(b *ledger.Batch)) ([]uuid.UUID, error) {
	b := svc.NewBatch(tx)
	build(b)
	return b.Flush(ctx)
}

// flush runs one batch in its own transaction: committed when Flush succeeds,
// rolled back otherwise.
func (k kit) flush(build func(b *ledger.Batch)) ([]uuid.UUID, error) {
	var got []uuid.UUID
	err := pgx.BeginFunc(k.t.Context(), k.conn, func(tx pgx.Tx) error {
		var err error
		got, err = flushIn(k.t.Context(), k.svc, tx, build)
		return err
	})
	return got, err
}

func (k kit) mustFlush(build func(b *ledger.Batch)) []uuid.UUID {
	k.t.Helper()
	got, err := k.flush(build)
	if err != nil {
		k.t.Fatalf("Flush: %v", err)
	}
	return got
}

// move is a posted VND entry: dr +amount, cr −amount.
func move(kind string, dr, cr ledger.AccountRef, amount int64) ledger.Entry {
	return ledger.Entry{
		Kind: kind, ReferenceType: "test", ReferenceID: ids.New(), Currency: "VND",
		Postings: []ledger.Posting{{Account: dr, Amount: amount}, {Account: cr, Amount: -amount}},
	}
}

// pendingUntil is one hour from the database clock (TD §1.3).
func (k kit) pendingUntil() *time.Time {
	k.t.Helper()
	var until time.Time
	if err := k.conn.QueryRow(k.t.Context(), `SELECT now() + interval '1 hour'`).Scan(&until); err != nil {
		k.t.Fatalf("now: %v", err)
	}
	return &until
}

// holdEntry is a pending VND entry: dr +amount, cr −amount.
func (k kit) holdEntry(dr, cr ledger.AccountRef, amount int64) ledger.Entry {
	e := move("test_hold", dr, cr, amount)
	e.ReferenceType = "test_hold"
	e.PendingUntil = k.pendingUntil()
	return e
}

// fundedWallet returns a lazy wallet with 100 available, funded from an opened bank.
func (k kit) fundedWallet() (wallet, bank ledger.AccountRef) {
	k.t.Helper()
	wallet, bank = ref(codeWallet), ref(codeBank)
	k.open(bank, nil)
	k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_fund", bank, wallet, 100)) })
	return wallet, bank
}

// hold commits a hold of amount from dr to cr and returns its id.
func (k kit) hold(dr, cr ledger.AccountRef, amount int64) uuid.UUID {
	k.t.Helper()
	got := k.mustFlush(func(b *ledger.Batch) { b.Post(k.holdEntry(dr, cr, amount)) })
	if len(got) != 1 {
		k.t.Fatalf("hold returned ids %v, want one", got)
	}
	return got[0]
}

// id returns the id of the account r names, or the zero UUID.
func (k kit) id(r ledger.AccountRef) uuid.UUID {
	k.t.Helper()
	var owner *uuid.UUID
	if r.Owner != (uuid.UUID{}) {
		owner = &r.Owner
	}
	var id uuid.UUID
	err := k.conn.QueryRow(k.t.Context(),
		`SELECT id FROM ledger.accounts WHERE code = $1 AND owner_id IS NOT DISTINCT FROM $2 AND shard = $3 AND currency = $4`,
		r.Code, owner, r.Shard, r.Currency).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}
	}
	if err != nil {
		k.t.Fatalf("account id of %+v: %v", r, err)
	}
	return id
}

func (k kit) wantBalance(r ledger.AccountRef, want balance) {
	k.t.Helper()
	wantBalance(k.t, k.conn, k.id(r), want)
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

// storedPosting is a postings row.
type storedPosting struct {
	Seq     int16
	Account uuid.UUID
	Amount  int64
}

func (k kit) postings(entry uuid.UUID) []storedPosting {
	k.t.Helper()
	rows, err := k.conn.Query(k.t.Context(),
		`SELECT seq, account_id, amount FROM ledger.postings WHERE entry_id = $1 ORDER BY seq`, entry)
	if err != nil {
		k.t.Fatalf("postings of %s: %v", entry, err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[storedPosting])
	if err != nil {
		k.t.Fatalf("postings of %s: %v", entry, err)
	}
	return got
}

// storedEntry is an entries row.
type storedEntry struct {
	Kind, Phase, Currency, ReferenceType string
	ReferenceID                          uuid.UUID
	PendingExpiresAt                     *time.Time
}

func (k kit) entry(id uuid.UUID) storedEntry {
	k.t.Helper()
	var e storedEntry
	if err := k.conn.QueryRow(k.t.Context(),
		`SELECT kind, phase, currency, reference_type, reference_id, pending_expires_at FROM ledger.entries WHERE id = $1`, id,
	).Scan(&e.Kind, &e.Phase, &e.Currency, &e.ReferenceType, &e.ReferenceID, &e.PendingExpiresAt); err != nil {
		k.t.Fatalf("entry %s: %v", id, err)
	}
	return e
}

func (k kit) entriesOf(reference uuid.UUID) int {
	k.t.Helper()
	return count(k.t, k.conn, `SELECT count(*) FROM ledger.entries WHERE reference_id = $1`, reference)
}

// Clause 1: Flush writes every entry, returns the ids in call order, and the
// triggers keep the balances (M2).
func testBatchFlushPostsEntries(t *testing.T, p product) {
	k := newKit(t, p)
	bank, wallet, sink := ref(codeBank), ref(codeWallet), ref(codeSink)
	k.open(bank, nil)
	fund := move("test_fund", bank, wallet, 100)
	spendIt := move("test_spend", wallet, sink, 30)

	got := k.mustFlush(func(b *ledger.Batch) {
		b.Post(fund)
		b.Post(spendIt)
	})
	if len(got) != 2 {
		t.Fatalf("Flush returned %v, want two ids", got)
	}
	for i, e := range []ledger.Entry{fund, spendIt} {
		want := storedEntry{Kind: e.Kind, Phase: posted, Currency: "VND", ReferenceType: "test", ReferenceID: e.ReferenceID}
		if s := k.entry(got[i]); s != want {
			t.Errorf("entry %d = %+v, want %+v", i, s, want)
		}
	}
	wantPostings := [][]storedPosting{
		{{1, k.id(bank), 100}, {2, k.id(wallet), -100}},
		{{1, k.id(wallet), 30}, {2, k.id(sink), -30}},
	}
	for i, want := range wantPostings {
		if s := k.postings(got[i]); !slices.Equal(s, want) {
			t.Errorf("postings of entry %d = %+v, want %+v", i, s, want)
		}
	}
	k.wantBalance(bank, balance{Posted: 100})
	k.wantBalance(wallet, balance{Posted: -70})
	k.wantBalance(sink, balance{Posted: -30})
	wantNoDrift(t, k.conn)
}

// Clause 3 (brief D5): AnyShard picks one shard per account and batch.
func testBatchShardAnyShardOnePerBatch(t *testing.T, p product) {
	k := newKit(t, p)
	bank, incoming := ref(codeBank), ref(codeIncoming)
	k.open(bank, nil)
	shards := map[uuid.UUID]int16{}
	for s := range int16(4) {
		r := incoming
		r.Shard = s
		shards[k.open(r, nil)] = s
	}
	anyShard := incoming
	anyShard.Shard = ledger.AnyShard

	// One batch, eight entries: one shard.
	got := k.mustFlush(func(b *ledger.Batch) {
		for range 8 {
			b.Post(move("test_capture", bank, anyShard, 1))
		}
	})
	if n := count(t, k.conn, `SELECT count(DISTINCT account_id) FROM ledger.postings WHERE entry_id = ANY($1) AND amount < 0`, got); n != 1 {
		t.Errorf("one batch used %d shards, want 1", n)
	}

	// Many batches: more than one shard.
	used := map[uuid.UUID]bool{}
	for range 64 {
		got := k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_capture", bank, anyShard, 1)) })
		used[k.postings(got[0])[1].Account] = true
	}
	if len(used) < 2 {
		t.Errorf("64 batches used %d shard(s), want at least 2", len(used))
	}
	for acc := range used {
		if _, ok := shards[acc]; !ok {
			t.Errorf("posting to account %s, not one of the shards", acc)
		}
	}

	// Lock and Flush of one batch resolve AnyShard to the same shard.
	var locked uuid.UUID
	got = k.mustFlush(func(b *ledger.Batch) {
		bal, err := b.Lock(t.Context(), bank, anyShard)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		locked = bal[anyShard].ID
		b.Post(move("test_capture", bank, anyShard, 1))
	})
	if acc := k.postings(got[0])[1].Account; acc != locked || locked == (uuid.UUID{}) {
		t.Errorf("Flush posted to %s, Lock locked %s", acc, locked)
	}
}

// Clause 3 (brief D7): a lazy owner account is created on first use with its
// class's side and bound, and reused afterwards.
func testBatchLazyOwnerAccountCreatedOnFirstUse(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, bank := ref(codeWallet), ref(codeBank)
	k.open(bank, nil)
	if id := k.id(wallet); id != (uuid.UUID{}) {
		t.Fatalf("wallet exists before first use: %s", id)
	}
	k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_fund", bank, wallet, 100)) })
	var side string
	var lowerBound *int64
	if err := k.conn.QueryRow(t.Context(),
		`SELECT normal_side, lower_bound FROM ledger.accounts WHERE id = $1`, k.id(wallet)).Scan(&side, &lowerBound); err != nil {
		t.Fatalf("wallet: %v", err)
	}
	if side != credit || lowerBound == nil || *lowerBound != 0 {
		t.Errorf("lazy wallet: side %s, lower bound %v; want credit, 0", side, lowerBound)
	}
	k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_fund", bank, wallet, 5)) })
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.accounts WHERE code = $1 AND owner_id = $2`, codeWallet, wallet.Owner); n != 1 {
		t.Errorf("wallet accounts after two batches = %d, want 1", n)
	}
	k.wantBalance(wallet, balance{Posted: -105})
}

// Clause 3: a reference that names no account and is not lazy fails before
// any entry is written, and the transaction stays usable.
func testBatchUnknownAccountRejectedBeforeWriting(t *testing.T, p product) {
	k := newKit(t, p)
	lazyShard1 := ref(codeWallet)
	lazyShard1.Shard = 1
	noShards := ref(codeIncoming)
	noShards.Shard = ledger.AnyShard
	cases := map[string]ledger.AccountRef{
		"not_lazy":        ref(codeBank),
		"lazy_shard_1":    lazyShard1,
		"any_shard_empty": noShards,
		"unknown_code":    ref("T_NO_CLASS"),
	}
	for name, missing := range cases {
		t.Run(name, func(t *testing.T) {
			e := move("test_transfer", ref(codeSink), missing, 10)
			err := pgx.BeginFunc(t.Context(), k.conn, func(tx pgx.Tx) error {
				_, err := flushIn(t.Context(), k.svc, tx, func(b *ledger.Batch) { b.Post(e) })
				wantErr(t, err, ledger.ErrUnknownAccount)
				_, err = tx.Exec(t.Context(), `SELECT 1`)
				return err
			})
			if err != nil {
				t.Fatalf("transaction after ErrUnknownAccount: %v", err)
			}
			if n := k.entriesOf(e.ReferenceID); n != 0 {
				t.Errorf("entries written = %d, want 0", n)
			}
		})
	}
}

// Clause 3 (brief D8): OpenAccount is idempotent and refuses a different account.
func testBatchOpenAccountIsIdempotent(t *testing.T, p product) {
	k := newKit(t, p)
	open := func(r ledger.AccountRef, lowerBound *int64) (uuid.UUID, error) {
		var id uuid.UUID
		err := pgx.BeginFunc(t.Context(), k.conn, func(tx pgx.Tx) error {
			var err error
			id, err = k.svc.OpenAccount(t.Context(), tx, r, lowerBound)
			return err
		})
		return id, err
	}
	merchant := ref(codeBalance)
	first := k.open(merchant, bound(-500))
	if again := k.open(merchant, bound(-500)); again != first {
		t.Errorf("second OpenAccount = %s, want %s", again, first)
	}
	var side string
	var lowerBound *int64
	if err := k.conn.QueryRow(t.Context(),
		`SELECT normal_side, lower_bound FROM ledger.accounts WHERE id = $1`, first).Scan(&side, &lowerBound); err != nil {
		t.Fatalf("account: %v", err)
	}
	if side != credit || lowerBound == nil || *lowerBound != -500 {
		t.Errorf("opened account: side %s, lower bound %v; want credit, -500", side, lowerBound)
	}

	_, err := open(merchant, bound(-600))
	wantErr(t, err, ledger.ErrAccountMismatch)
	_, err = open(merchant, nil)
	wantErr(t, err, ledger.ErrAccountMismatch)

	bounded := ref(codeIncoming)
	bounded.Shard = 1
	_, err = open(bounded, bound(0))
	wantErr(t, err, ledger.ErrInvalid)
	anyShard := ref(codeIncoming)
	anyShard.Shard = ledger.AnyShard
	_, err = open(anyShard, nil)
	wantErr(t, err, ledger.ErrInvalid)
	_, err = open(ref("T_NO_CLASS"), nil)
	wantErr(t, err, ledger.ErrUnknownAccount)

	// A system account (owner NULL) of a code only this case uses.
	sysCode := "T_SYS_" + ids.New().String()
	svc, err := ledger.NewService(ledger.Class{Code: sysCode, NormalSide: ledger.Debit})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	sys := ledger.AccountRef{Code: sysCode, Currency: "VND"}
	k2 := kit{t: t, conn: k.conn, svc: svc}
	if a, b := k2.open(sys, nil), k2.open(sys, nil); a != b {
		t.Errorf("system account opened twice: %s, %s", a, b)
	}
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.accounts WHERE code = $1 AND owner_id IS NULL`, sysCode); n != 1 {
		t.Errorf("system accounts = %d, want 1", n)
	}
}

// Clause 4: Lock returns the balances under the lock (TD §3.2), once per batch.
func testBatchLockReturnsBalances(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, bank := k.fundedWallet()
	sink := ref(codeSink)
	k.hold(wallet, sink, 30)

	k.mustFlush(func(b *ledger.Batch) {
		got, err := b.Lock(t.Context(), wallet, bank, sink)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		want := map[ledger.AccountRef]struct {
			b         ledger.Balance
			available int64
		}{
			wallet: {ledger.Balance{ID: k.id(wallet), NormalSide: ledger.Credit, Posted: -100, PendingDr: 30, LowerBound: bound(0)}, 70},
			bank:   {ledger.Balance{ID: k.id(bank), NormalSide: ledger.Debit, Posted: 100}, 100},
			sink:   {ledger.Balance{ID: k.id(sink), NormalSide: ledger.Debit, PendingCr: 30}, -30},
		}
		if len(got) != len(want) {
			t.Errorf("Lock returned %d balances, want %d", len(got), len(want))
		}
		for r, w := range want {
			g := got[r]
			if g.ID != w.b.ID || g.NormalSide != w.b.NormalSide || g.Posted != w.b.Posted ||
				g.PendingDr != w.b.PendingDr || g.PendingCr != w.b.PendingCr || !equalBound(g.LowerBound, w.b.LowerBound) {
				t.Errorf("Lock[%s] = %+v, want %+v", r.Code, g, w.b)
			}
			if a := g.Available(); a != w.available {
				t.Errorf("Lock[%s].Available() = %d, want %d", r.Code, a, w.available)
			}
		}
		_, err = b.Lock(t.Context(), wallet)
		wantErr(t, err, ledger.ErrBatchUsed)
	})
}

func equalBound(a, b *int64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// Clause 4 (brief D6): a batch that called Lock posts and resolves only on
// the accounts it locked.
func testBatchLockedBatchPostsOnlyToLockedAccounts(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	h := k.hold(wallet, sink, 10)

	e := move("test_spend", wallet, sink, 5)
	_, err := k.flush(func(b *ledger.Batch) {
		if _, err := b.Lock(t.Context(), wallet); err != nil {
			t.Fatalf("Lock: %v", err)
		}
		b.Post(e)
	})
	wantErr(t, err, ledger.ErrNotLocked)
	if n := k.entriesOf(e.ReferenceID); n != 0 {
		t.Errorf("entries written = %d, want 0", n)
	}

	_, err = k.flush(func(b *ledger.Batch) {
		if _, err := b.Lock(t.Context(), wallet); err != nil {
			t.Fatalf("Lock: %v", err)
		}
		b.Resolve(h, ledger.OutcomeVoided, 0, "", uuid.UUID{})
	})
	wantErr(t, err, ledger.ErrNotLocked)
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.pending_resolutions WHERE pending_entry_id = $1`, h); n != 0 {
		t.Errorf("resolutions written = %d, want 0", n)
	}

	k.mustFlush(func(b *ledger.Batch) {
		if _, err := b.Lock(t.Context(), wallet, sink); err != nil {
			t.Fatalf("Lock: %v", err)
		}
		b.Post(move("test_spend", wallet, sink, 5))
		b.Resolve(h, ledger.OutcomeVoided, 0, "", uuid.UUID{})
	})
	k.wantBalance(wallet, balance{Posted: -95})
}

// Clause 5: postings are inserted sorted by (account, entry, seq), whatever
// the call order.
func testBatchFlushInsertsPostingsSortedByAccount(t *testing.T, p product) {
	k := newKit(t, p)
	var a [4]ledger.AccountRef // opened in id order: a[0] < a[1] < a[2] < a[3]
	for i := range a {
		a[i] = ref(codeBank)
		k.open(a[i], nil)
	}
	got := k.mustFlush(func(b *ledger.Batch) {
		b.Post(move("test_transfer", a[3], a[0], 1))
		b.Post(move("test_transfer", a[2], a[1], 1))
		b.Post(move("test_transfer", a[1], a[3], 1))
	})
	type row struct {
		Account, Entry uuid.UUID
		Seq            int16
	}
	rows, err := k.conn.Query(t.Context(),
		`SELECT account_id, entry_id, seq FROM ledger.postings WHERE entry_id = ANY($1) ORDER BY ctid`, got)
	if err != nil {
		t.Fatalf("postings: %v", err)
	}
	inserted, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		t.Fatalf("postings: %v", err)
	}
	sorted := slices.Clone(inserted)
	slices.SortFunc(sorted, func(x, y row) int {
		if c := bytes.Compare(x.Account[:], y.Account[:]); c != 0 {
			return c
		}
		if c := bytes.Compare(x.Entry[:], y.Entry[:]); c != 0 {
			return c
		}
		return int(x.Seq) - int(y.Seq)
	})
	if len(inserted) != 6 || !slices.Equal(inserted, sorted) {
		t.Errorf("insertion order %+v, want sorted %+v", inserted, sorted)
	}
}

// Clause 6: every entry of a batch is in ledger.unsealed for the sealer.
func testBatchFlushInsertsUnsealed(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, bank := k.fundedWallet()
	sink := ref(codeSink)
	h := k.hold(wallet, sink, 10)
	got := k.mustFlush(func(b *ledger.Batch) {
		b.Post(move("test_fund", bank, wallet, 1))
		b.Resolve(h, ledger.OutcomePosted, 10, "test_capture", ids.New())
	})
	if len(got) != 2 {
		t.Fatalf("Flush returned %v, want two ids", got)
	}
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.unsealed WHERE entry_id = ANY($1)`, got); n != 2 {
		t.Errorf("unsealed rows = %d, want 2", n)
	}
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.unsealed WHERE entry_id = $1`, h); n != 1 {
		t.Errorf("unsealed rows of the hold = %d, want 1", n)
	}
}

// Clause 7 (INV M4): a bound violation is ErrBoundViolated, and keeps the
// db sentinel and the constraint name.
func testBatchM4FlushMapsBoundViolation(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	e := move("test_spend", wallet, ref(codeSink), 101)
	_, err := k.flush(func(b *ledger.Batch) { b.Post(e) })
	wantErr(t, err, ledger.ErrBoundViolated)
	wantErr(t, err, platformdb.ErrCheckViolation)
	wantPgError(t, err, codeCheck, "within_bound")
	if n := k.entriesOf(e.ReferenceID); n != 0 {
		t.Errorf("entries written = %d, want 0", n)
	}
	k.wantBalance(wallet, balance{Posted: -100})
}

// Clause 7 (TD §3.3, brief D18): a caller flushes inside a savepoint, rolls
// it back on ErrBoundViolated, and continues the transaction.
func testBatchM4FlushInSavepointThenContinue(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	tooMuch, enough := move("test_spend", wallet, sink, 150), move("test_spend", wallet, sink, 100)
	ctx := t.Context()

	err := pgx.BeginFunc(ctx, k.conn, func(tx pgx.Tx) error {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		_, err = flushIn(ctx, k.svc, sp, func(b *ledger.Batch) { b.Post(tooMuch) })
		wantErr(t, err, ledger.ErrBoundViolated)
		if err := sp.Rollback(ctx); err != nil {
			return err
		}
		_, err = flushIn(ctx, k.svc, tx, func(b *ledger.Batch) { b.Post(enough) })
		return err
	})
	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
	if n := k.entriesOf(tooMuch.ReferenceID); n != 0 {
		t.Errorf("entries of the rolled-back batch = %d, want 0", n)
	}
	if n := k.entriesOf(enough.ReferenceID); n != 1 {
		t.Errorf("entries of the second batch = %d, want 1", n)
	}
	if got := available(t, k.conn, k.id(wallet)); got != 0 {
		t.Errorf("available = %d, want 0", got)
	}
}

// Clause 7 (INV M6): the same (kind, reference) again is ErrAlreadyPosted.
func testBatchM6FlushMapsDuplicateEntry(t *testing.T, p product) {
	k := newKit(t, p)
	bank, sink := ref(codeBank), ref(codeSink)
	k.open(bank, nil)
	e := move("test_transfer", bank, sink, 10)
	k.mustFlush(func(b *ledger.Batch) { b.Post(e) })
	_, err := k.flush(func(b *ledger.Batch) { b.Post(e) })
	wantErr(t, err, ledger.ErrAlreadyPosted)
	wantErr(t, err, platformdb.ErrDuplicate)
	wantPgError(t, err, codeUnique, "entries_kind_reference_id_key")
	k.wantBalance(bank, balance{Posted: 10})
}

// Clause 8 (brief D13): POSTED writes a resolving entry on the hold's accounts
// and releases the hold.
func testBatchResolvePostedMovesAmount(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	h := k.hold(wallet, sink, 60)
	k.wantBalance(wallet, balance{Posted: -100, PendingDr: 60})
	k.wantBalance(sink, balance{PendingCr: 60})

	capture := ids.New()
	got := k.mustFlush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 40, "test_capture", capture) })
	if len(got) != 1 {
		t.Fatalf("Flush returned %v, want one id", got)
	}
	want := storedEntry{Kind: "test_capture", Phase: posted, Currency: "VND", ReferenceType: "test_hold", ReferenceID: capture}
	if s := k.entry(got[0]); s != want {
		t.Errorf("resolving entry = %+v, want %+v", s, want)
	}
	if s, want := k.postings(got[0]), []storedPosting{{1, k.id(wallet), 40}, {2, k.id(sink), -40}}; !slices.Equal(s, want) {
		t.Errorf("resolving postings = %+v, want %+v", s, want)
	}
	var outcome string
	var amount int64
	var resolving *uuid.UUID
	if err := k.conn.QueryRow(t.Context(),
		`SELECT outcome, posted_amount, resolving_entry_id FROM ledger.pending_resolutions WHERE pending_entry_id = $1`, h,
	).Scan(&outcome, &amount, &resolving); err != nil {
		t.Fatalf("resolution: %v", err)
	}
	if outcome != "POSTED" || amount != 40 || resolving == nil || *resolving != got[0] {
		t.Errorf("resolution = %s %d %v, want POSTED 40 %s", outcome, amount, resolving, got[0])
	}
	k.wantBalance(wallet, balance{Posted: -60})
	k.wantBalance(sink, balance{Posted: -40})
	wantNoDrift(t, k.conn)
}

// Clause 8: VOIDED and EXPIRED release the hold and write no entry.
func testBatchResolveVoidedAndExpiredRelease(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	voided, expired := k.hold(wallet, sink, 20), k.hold(wallet, sink, 30)
	k.wantBalance(wallet, balance{Posted: -100, PendingDr: 50})
	postingsBefore := count(t, k.conn, `SELECT count(*) FROM ledger.postings WHERE account_id = $1`, k.id(wallet))

	got := k.mustFlush(func(b *ledger.Batch) {
		b.Resolve(voided, ledger.OutcomeVoided, 0, "", uuid.UUID{})
		b.Resolve(expired, ledger.OutcomeExpired, 0, "", uuid.UUID{})
	})
	if len(got) != 0 {
		t.Errorf("Flush returned ids %v, want none", got)
	}
	for h, want := range map[uuid.UUID]string{voided: "VOIDED", expired: "EXPIRED"} {
		var outcome string
		var resolving *uuid.UUID
		if err := k.conn.QueryRow(t.Context(),
			`SELECT outcome, resolving_entry_id FROM ledger.pending_resolutions WHERE pending_entry_id = $1`, h,
		).Scan(&outcome, &resolving); err != nil {
			t.Fatalf("resolution of %s: %v", h, err)
		}
		if outcome != want || resolving != nil {
			t.Errorf("resolution = %s %v, want %s, no entry", outcome, resolving, want)
		}
	}
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.postings WHERE account_id = $1`, k.id(wallet)); n != postingsBefore {
		t.Errorf("wallet postings %d → %d, want unchanged", postingsBefore, n)
	}
	k.wantBalance(wallet, balance{Posted: -100})
	k.wantBalance(sink, balance{})
	wantNoDrift(t, k.conn)
}

// Clause 8 (TD §3.2: POSTED ≤ held): checked in Go, before any write.
func testBatchResolvePostedAboveHeldRejected(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	h := k.hold(wallet, sink, 100)
	capture := ids.New()
	_, err := k.flush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 101, "test_capture", capture) })
	wantErr(t, err, ledger.ErrInvalid)
	if n := k.entriesOf(capture); n != 0 {
		t.Errorf("resolving entries = %d, want 0", n)
	}
	if n := count(t, k.conn, `SELECT count(*) FROM ledger.pending_resolutions WHERE pending_entry_id = $1`, h); n != 0 {
		t.Errorf("resolutions = %d, want 0", n)
	}
	k.wantBalance(wallet, balance{Posted: -100, PendingDr: 100})
}

// Clause 8 (brief D11, INV M4): capturing a hold of the whole available
// balance passes within_bound because the resolution releases the hold before
// the resolving postings apply.
func testBatchM4ResolveFullyHeldBoundedAccount(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	h := k.hold(wallet, sink, 100)
	if got := available(t, k.conn, k.id(wallet)); got != 0 {
		t.Fatalf("available after the hold = %d, want 0", got)
	}
	k.mustFlush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 100, "test_capture", ids.New()) })
	k.wantBalance(wallet, balance{})
	k.wantBalance(sink, balance{Posted: -100})
	wantNoDrift(t, k.conn)
}

// Clause 8 (brief D12): a hold resolves once; a retried capture with the same
// (kind, reference) is ErrAlreadyResolved, not ErrAlreadyPosted.
func testBatchSecondResolutionReturnsErrAlreadyResolved(t *testing.T, p product) {
	k := newKit(t, p)
	wallet, _ := k.fundedWallet()
	sink := ref(codeSink)
	h := k.hold(wallet, sink, 50)
	capture := ids.New()
	k.mustFlush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 50, "test_capture", capture) })

	_, err := k.flush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 50, "test_capture", capture) })
	wantErr(t, err, ledger.ErrAlreadyResolved)
	if errors.Is(err, ledger.ErrAlreadyPosted) {
		t.Errorf("retried capture = %v, want only ErrAlreadyResolved", err)
	}
	_, err = k.flush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomeVoided, 0, "", uuid.UUID{}) })
	wantErr(t, err, ledger.ErrAlreadyResolved)
	_, err = k.flush(func(b *ledger.Batch) { b.Resolve(h, ledger.OutcomePosted, 50, "test_capture", ids.New()) })
	wantErr(t, err, ledger.ErrAlreadyResolved)
	k.wantBalance(wallet, balance{Posted: -50})
	k.wantBalance(sink, balance{Posted: -50})
}

// Clause 8: Resolve names a pending entry.
func testBatchResolveUnknownHold(t *testing.T, p product) {
	k := newKit(t, p)
	_, bank := k.fundedWallet()
	postedEntry := k.mustFlush(func(b *ledger.Batch) { b.Post(move("test_transfer", bank, ref(codeSink), 1)) })[0]
	for name, target := range map[string]uuid.UUID{"missing": ids.New(), "posted_entry": postedEntry} {
		t.Run(name, func(t *testing.T) {
			_, err := k.flush(func(b *ledger.Batch) { b.Resolve(target, ledger.OutcomeVoided, 0, "", uuid.UUID{}) })
			wantErr(t, err, ledger.ErrUnknownHold)
		})
	}
}

// Clause 4 (brief D6, review round 1): a batch that called Lock decides by
// account id. The concrete shard of an account locked through AnyShard is
// accepted; a fresh lazy account is ErrNotLocked and is not created.
func testBatchLockedBatchDecidesByAccountID(t *testing.T, p product) {
	k := newKit(t, p)
	bank, incoming := ref(codeBank), ref(codeIncoming)
	k.open(bank, nil)
	for s := range int16(2) {
		r := incoming
		r.Shard = s
		k.open(r, nil)
	}
	anyShard := incoming
	anyShard.Shard = ledger.AnyShard
	ctx := t.Context()

	var locked uuid.UUID
	var got []uuid.UUID
	err := pgx.BeginFunc(ctx, k.conn, func(tx pgx.Tx) error {
		b := k.svc.NewBatch(tx)
		bal, err := b.Lock(ctx, bank, anyShard)
		if err != nil {
			return err
		}
		locked = bal[anyShard].ID
		concrete := incoming
		if err := tx.QueryRow(ctx, `SELECT shard FROM ledger.accounts WHERE id = $1`, locked).Scan(&concrete.Shard); err != nil {
			return err
		}
		b.Post(move("test_capture", bank, concrete, 1))
		got, err = b.Flush(ctx)
		return err
	})
	if err != nil {
		t.Fatalf("Lock(AnyShard), then a posting by the concrete shard: %v", err)
	}
	if acc := k.postings(got[0])[1].Account; acc != locked {
		t.Errorf("posted to %s, locked %s", acc, locked)
	}

	fresh := ref(codeWallet)
	err = pgx.BeginFunc(ctx, k.conn, func(tx pgx.Tx) error {
		b := k.svc.NewBatch(tx)
		if _, err := b.Lock(ctx, bank); err != nil {
			return err
		}
		b.Post(move("test_fund", bank, fresh, 1))
		_, err := b.Flush(ctx)
		wantErr(t, err, ledger.ErrNotLocked)
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ledger.accounts WHERE code = $1 AND owner_id = $2`,
			codeWallet, fresh.Owner).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("ErrNotLocked created %d lazy account(s)", n)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transaction after ErrNotLocked: %v", err)
	}
	if n := k.accountsOf(codeWallet, fresh.Owner); n != 0 {
		t.Errorf("committed lazy accounts = %d, want 0", n)
	}
}

// Clause 3 (brief D8, review round 1; INV M4, TD §3.4): OpenAccount keeps a
// bounded account unsharded across rows, and lazy classes on their own bound.
func testBatchOpenAccountKeepsBoundedAccountsUnsharded(t *testing.T, p product) {
	k := newKit(t, p)
	shard1 := func(r ledger.AccountRef) ledger.AccountRef {
		r.Shard = 1
		return r
	}

	boundedFirst := ref(codeBalance)
	k.open(boundedFirst, bound(-500))
	_, err := k.tryOpen(shard1(boundedFirst), nil)
	wantErr(t, err, ledger.ErrInvalid)
	if n := k.accountsOf(codeBalance, boundedFirst.Owner); n != 1 {
		t.Errorf("accounts after a shard beside a bounded shard 0 = %d, want 1", n)
	}

	shardFirst := ref(codeBalance)
	k.open(shard1(shardFirst), nil)
	_, err = k.tryOpen(shardFirst, bound(-500))
	wantErr(t, err, ledger.ErrInvalid)
	if n := k.accountsOf(codeBalance, shardFirst.Owner); n != 1 {
		t.Errorf("accounts after a bounded shard 0 beside a shard = %d, want 1", n)
	}

	unbounded := ref(codeIncoming)
	k.open(unbounded, nil)
	k.open(shard1(unbounded), nil)

	wallet := ref(codeWallet)
	for name, lowerBound := range map[string]*int64{"no_bound": nil, "other_bound": bound(-1)} {
		_, err := k.tryOpen(wallet, lowerBound)
		if !errors.Is(err, ledger.ErrInvalid) {
			t.Errorf("lazy wallet with %s: %v, want ErrInvalid", name, err)
		}
	}
	_, err = k.tryOpen(shard1(ref(codeSink)), nil)
	wantErr(t, err, ledger.ErrInvalid)
	if n := k.accountsOf(codeWallet, wallet.Owner); n != 0 {
		t.Errorf("wallets after rejected opens = %d, want 0", n)
	}
	k.open(wallet, bound(0))
	k.wantBalance(wallet, balance{})
}

// Clause 4 (brief D6, review round 2): after Lock(shard 1), AnyShard resolves
// to the locked shard, whatever shard the batch id would hash to.
func testBatchLockedBatchAnyShardUsesLockedShard(t *testing.T, p product) {
	k := newKit(t, p)
	bank, incoming := ref(codeBank), ref(codeIncoming)
	k.open(bank, nil)
	var shard1 uuid.UUID
	for s := range int16(2) {
		r := incoming
		r.Shard = s
		id := k.open(r, nil)
		if s == 1 {
			shard1 = id
		}
	}
	locked := incoming
	locked.Shard = 1
	anyShard := incoming
	anyShard.Shard = ledger.AnyShard
	ctx := t.Context()

	for i := range 16 {
		var got []uuid.UUID
		err := pgx.BeginFunc(ctx, k.conn, func(tx pgx.Tx) error {
			b := k.svc.NewBatch(tx)
			if _, err := b.Lock(ctx, bank, locked); err != nil {
				return err
			}
			b.Post(move("test_capture", bank, anyShard, 1))
			var err error
			got, err = b.Flush(ctx)
			return err
		})
		if err != nil {
			t.Fatalf("batch %d: Lock(shard 1), then AnyShard: %v", i, err)
		}
		if acc := k.postings(got[0])[1].Account; acc != shard1 {
			t.Fatalf("batch %d posted to %s, want the locked shard %s", i, acc, shard1)
		}
	}
}
