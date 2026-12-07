package ledger_test

import (
	"testing"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
)

// Clause 3 and brief D11: the application role locks accounts only through
// ledger.lock_accounts, since FOR UPDATE and FOR SHARE need the UPDATE privilege.
func lockCases() []ledgerCase {
	return []ledgerCase{
		{name: "Lock_AppLocksOnlyThroughLockAccounts", run: testLockAppLocksOnlyThroughLockAccounts},
	}
}

func testLockAppLocksOnlyThroughLockAccounts(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, wallet := pair(t, app)
	transfer(t, app, dr, wallet, 100)
	ctx := t.Context()

	for _, clause := range []string{"FOR UPDATE", "FOR SHARE"} {
		_, err := app.Exec(ctx, `SELECT id FROM ledger.accounts WHERE id = $1 `+clause, wallet)
		wantPgError(t, err, codeInsufficient)
	}

	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var b balance
	var lowerBound *int64
	if err := tx.QueryRow(ctx,
		`SELECT posted, pending_dr, pending_cr, lower_bound FROM ledger.lock_accounts(ARRAY[$1]::uuid[])`, wallet,
	).Scan(&b.Posted, &b.PendingDr, &b.PendingCr, &lowerBound); err != nil {
		t.Fatalf("lock_accounts as %s: %v", p.appRole, err)
	}
	if want := (balance{Posted: -100}); b != want || lowerBound != nil {
		t.Errorf("lock_accounts returned %+v, lower_bound %v; want %+v, NULL", b, lowerBound, want)
	}
}
