package ledger_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// P1-05: the ledger schema of TD §3.1 (db/*/migrations/0002_ledger.sql) in
// both databases. One container serves every case (brief D14); each case
// builds its own accounts and entries, so the cases run in parallel.

// product is one kit instance: a database with its owner and app roles.
type product struct {
	name     string
	appRole  string
	ownerURL string
	appURL   string
}

// ledgerCase is one subtest, run once per product. A serial case runs alone
// in its database before the parallel cases start (it takes table locks).
type ledgerCase struct {
	name   string
	run    func(t *testing.T, p product)
	serial bool
}

func TestLedger(t *testing.T) {
	pg := dbtest.StartPostgres(t)
	products := []product{
		{name: "pay", appRole: dbtest.PayApp, ownerURL: pg.PayOwnerURL, appURL: pg.PayAppURL},
		{name: "tickets", appRole: dbtest.TicketsApp, ownerURL: pg.TicketsOwnerURL, appURL: pg.TicketsAppURL},
	}
	cases := slices.Concat(schemaCases(), balanceCases(), privilegeCases(), lockCases(), raceCases(),
		batchCases(), batchRaceCases())
	for _, p := range products {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					if !c.serial {
						t.Parallel()
					}
					c.run(t, p)
				})
			}
		})
	}
}

// SQLSTATEs the cases assert (TD §1.5 and brief Contracts › Errors).
const (
	codeCheck        = "23514" // guard or bound
	codeUnique       = "23505" // duplicate effect
	codeForeignKey   = "23503"
	codeRestrict     = "23001" // reject_mutation
	codeInsufficient = "42501" // privilege
)

// Normal sides and phases of TD §3.1.
const (
	credit  = "credit"
	debit   = "debit"
	posted  = "posted"
	pending = "pending"
)

// waitTimeout bounds every wait on another session (brief D15).
const waitTimeout = 30 * time.Second

// db is what the helpers need from a *pgx.Conn or a pgx.Tx.
type db interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// accountSpec describes an account to create; the zero value is an
// unbounded VND account.
type accountSpec struct {
	normalSide string
	currency   string
	lowerBound *int64
	shard      int16
}

func bound(v int64) *int64 { return &v }

// insertAccount inserts an account through c with a fresh id and owner, so
// cases never collide on (code, owner_id, shard, currency).
func insertAccount(ctx context.Context, c db, s accountSpec) (uuid.UUID, error) {
	if s.currency == "" {
		s.currency = "VND"
	}
	id := ids.New()
	_, err := c.Exec(ctx,
		`INSERT INTO ledger.accounts (id, code, owner_id, shard, currency, normal_side, lower_bound)
		 VALUES ($1, 'TEST', $2, $3, $4, $5, $6)`,
		id, ids.New(), s.shard, s.currency, s.normalSide, s.lowerBound)
	return id, err
}

// account creates an account as the app role, failing the test on error.
func account(t *testing.T, c db, s accountSpec) uuid.UUID {
	t.Helper()
	id, err := insertAccount(t.Context(), c, s)
	if err != nil {
		t.Fatalf("insert account %+v: %v", s, err)
	}
	return id
}

// posting is one leg of an entry: + debit, − credit (INV §2.1).
type posting struct {
	account uuid.UUID
	amount  int64
}

// entrySpec describes an entry; reference zero means a fresh one.
type entrySpec struct {
	id        uuid.UUID
	kind      string
	phase     string
	reference uuid.UUID
	postings  []posting
}

// insertEntry inserts the entry (VND) and its postings through c and returns
// the entry id. A pending entry expires in one hour, by the database clock.
func insertEntry(ctx context.Context, c db, e entrySpec) (uuid.UUID, error) {
	if e.id == (uuid.UUID{}) {
		e.id = ids.New()
	}
	if e.reference == (uuid.UUID{}) {
		e.reference = ids.New()
	}
	if e.kind == "" {
		e.kind = "test_transfer"
	}
	if _, err := c.Exec(ctx,
		`INSERT INTO ledger.entries (id, kind, phase, currency, reference_type, reference_id, pending_expires_at)
		 VALUES ($1, $2, $3::text, 'VND', 'test', $4, CASE WHEN $3::text = 'pending' THEN now() + interval '1 hour' END)`,
		e.id, e.kind, e.phase, e.reference); err != nil {
		return e.id, err
	}
	for i, p := range e.postings {
		if _, err := c.Exec(ctx,
			`INSERT INTO ledger.postings (entry_id, seq, account_id, amount) VALUES ($1, $2, $3, $4)`,
			e.id, int16(i+1), p.account, p.amount); err != nil {
			return e.id, err
		}
	}
	return e.id, nil
}

// commitEntry inserts e in its own transaction on conn and commits it,
// failing the test on any error.
func commitEntry(t *testing.T, conn *pgx.Conn, e entrySpec) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pgx.BeginFunc(t.Context(), conn, func(tx pgx.Tx) error {
		var err error
		id, err = insertEntry(t.Context(), tx, e)
		return err
	})
	if err != nil {
		t.Fatalf("commit entry %+v: %v", e, err)
	}
	return id
}

// transfer commits a posted entry moving amount from the credit side to the
// debit side: (debitAcc, +amount), (creditAcc, −amount).
func transfer(t *testing.T, conn *pgx.Conn, debitAcc, creditAcc uuid.UUID, amount int64) uuid.UUID {
	t.Helper()
	return commitEntry(t, conn, entrySpec{phase: posted, postings: []posting{{debitAcc, amount}, {creditAcc, -amount}}})
}

// hold commits a pending entry with the legs of transfer.
func hold(t *testing.T, conn *pgx.Conn, debitAcc, creditAcc uuid.UUID, amount int64) uuid.UUID {
	t.Helper()
	return commitEntry(t, conn, entrySpec{phase: pending, postings: []posting{{debitAcc, amount}, {creditAcc, -amount}}})
}

// tryEntry inserts e in a transaction and commits it; it returns the first
// error, from an INSERT or from COMMIT, and rolls back on an INSERT error.
func tryEntry(ctx context.Context, conn *pgx.Conn, e entrySpec) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		_, err := insertEntry(ctx, tx, e)
		return err
	})
}

// balance is an account's cached balance columns (TD §3.2).
type balance struct {
	Posted, PendingDr, PendingCr int64
}

func balanceOf(t *testing.T, c db, id uuid.UUID) balance {
	t.Helper()
	var b balance
	if err := c.QueryRow(t.Context(),
		`SELECT posted, pending_dr, pending_cr FROM ledger.accounts WHERE id = $1`, id,
	).Scan(&b.Posted, &b.PendingDr, &b.PendingCr); err != nil {
		t.Fatalf("balance of %s: %v", id, err)
	}
	return b
}

func wantBalance(t *testing.T, c db, id uuid.UUID, want balance) {
	t.Helper()
	if got := balanceOf(t, c, id); got != want {
		t.Errorf("balance of %s = %+v, want %+v", id, got, want)
	}
}

// available is TD §3.2 available(a), computed from the stored columns.
func available(t *testing.T, c db, id uuid.UUID) int64 {
	t.Helper()
	var v int64
	if err := c.QueryRow(t.Context(),
		`SELECT CASE normal_side WHEN 'credit' THEN -posted - pending_dr ELSE posted - pending_cr END
		 FROM ledger.accounts WHERE id = $1`, id).Scan(&v); err != nil {
		t.Fatalf("available of %s: %v", id, err)
	}
	return v
}

// pgError returns err's SQLSTATE and constraint name, or "" for both.
func pgError(err error) (code, constraint string) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "", ""
	}
	return pgErr.Code, pgErr.ConstraintName
}

// wantPgError fails unless err carries code and, when constraints are given,
// one of them as its constraint name.
func wantPgError(t *testing.T, err error, code string, constraints ...string) {
	t.Helper()
	gotCode, gotConstraint := pgError(err)
	if gotCode != code || (len(constraints) > 0 && !slices.Contains(constraints, gotConstraint)) {
		t.Fatalf("error = %v (code %q, constraint %q), want code %s, constraint in %v",
			err, gotCode, gotConstraint, code, constraints)
	}
}

// count returns the result of a count(*) query.
func count(t *testing.T, c db, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := c.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// m2Drift is the INV M2 Detect query: accounts whose cached balances differ
// from their postings.
const m2Drift = `
WITH open_pending AS (
  SELECT e.id FROM ledger.entries e
  LEFT JOIN ledger.pending_resolutions r ON r.pending_entry_id = e.id
  WHERE e.phase = 'pending' AND r.pending_entry_id IS NULL
), calc AS (
  SELECT p.account_id,
         COALESCE(SUM(p.amount)  FILTER (WHERE e.phase = 'posted'), 0)                AS posted,
         COALESCE(SUM(p.amount)  FILTER (WHERE o.id IS NOT NULL AND p.amount > 0), 0)  AS pending_dr,
         COALESCE(-SUM(p.amount) FILTER (WHERE o.id IS NOT NULL AND p.amount < 0), 0)  AS pending_cr
  FROM ledger.postings p JOIN ledger.entries e ON e.id = p.entry_id
  LEFT JOIN open_pending o ON o.id = e.id GROUP BY p.account_id
)
SELECT count(*) FROM ledger.accounts a LEFT JOIN calc c ON c.account_id = a.id
WHERE (a.posted, a.pending_dr, a.pending_cr)
   <> (COALESCE(c.posted, 0), COALESCE(c.pending_dr, 0), COALESCE(c.pending_cr, 0))`

// m1Drift is the INV M1 ledger-wide Detect query.
const m1Drift = `
SELECT count(*) FROM (
  SELECT currency FROM ledger.accounts GROUP BY currency
  HAVING SUM(posted) <> 0 OR SUM(pending_dr) <> SUM(pending_cr)) d`

func wantNoDrift(t *testing.T, c db) {
	t.Helper()
	if n := count(t, c, m2Drift); n != 0 {
		t.Errorf("INV M2 Detect: %d accounts differ from their postings", n)
	}
	if n := count(t, c, m1Drift); n != 0 {
		t.Errorf("INV M1 Detect: %d currencies do not sum to zero", n)
	}
}

// background runs f on its own goroutine with a waitTimeout deadline and
// returns its result on the channel.
func background(t *testing.T, f func(ctx context.Context) error) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	go func() {
		defer cancel()
		done <- f(ctx)
	}()
	return done
}

// waitForLockWait polls observer until the backend pid waits on a lock
// (brief D15). observer must log in as the same role as pid's session.
func waitForLockWait(t *testing.T, observer *pgx.Conn, pid uint32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		err := observer.QueryRow(ctx,
			`SELECT coalesce(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = $1`, int64(pid),
		).Scan(&waiting)
		if err != nil {
			t.Fatalf("waiting for backend %d to wait on a lock: %v", pid, err)
		}
		if waiting {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("backend %d never waited on a lock: %v", pid, ctx.Err())
		case <-tick.C:
		}
	}
}

// result waits for a background result.
func result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-t.Context().Done():
		t.Fatal("test ended before the background statement returned")
		return nil
	}
}
