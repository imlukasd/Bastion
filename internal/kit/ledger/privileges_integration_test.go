package ledger_test

import (
	"fmt"
	"testing"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// Clauses 3 and 4: the application role cannot write balances (M2) and nobody
// rewrites the ledger (M3); brief D8, D9.
func privilegeCases() []ledgerCase {
	return []ledgerCase{
		{name: "M2_AppCannotUpdateAccounts", run: testM2AppCannotUpdateAccounts},
		{name: "M2_AppCannotInsertWithheldColumns", run: testM2AppCannotInsertWithheldColumns},
		{name: "M3_AppHasNoUpdateDeleteTruncate", run: testM3AppHasNoUpdateDeleteTruncate},
		{name: "M3_OwnerCannotRewriteLedger", run: testM3OwnerCannotRewriteLedger, serial: true},
	}
}

func ledgerTables() []string {
	return []string{"accounts", "entries", "postings", "pending_resolutions", "unsealed", "seals"}
}

// appendOnly are the tables reject_mutation guards, with a column to SET and
// the key column of the rows a case owns.
func appendOnly() []struct{ table, column, key string } {
	return []struct{ table, column, key string }{
		{"entries", "kind", "id"},
		{"postings", "amount", "entry_id"},
		{"pending_resolutions", "outcome", "pending_entry_id"},
		{"seals", "entry_hash", "entry_id"},
	}
}

func testM2AppCannotUpdateAccounts(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	transfer(t, app, dr, cr, 100)
	for _, col := range []string{"posted", "pending_dr", "pending_cr", "lower_bound", "code"} {
		_, err := app.Exec(t.Context(), fmt.Sprintf(`UPDATE ledger.accounts SET %s = %s WHERE id = $1`, col, col), cr)
		wantPgError(t, err, codeInsufficient)
	}
	if n := count(t, app, `SELECT count(*) FROM pg_attribute
		WHERE attrelid = 'ledger.accounts'::regclass AND attnum > 0 AND NOT attisdropped
		  AND has_column_privilege($1, 'ledger.accounts', attname, 'UPDATE')`, p.appRole); n != 0 {
		t.Errorf("%s may UPDATE %d columns of ledger.accounts, want 0", p.appRole, n)
	}
	wantBalance(t, app, cr, balance{Posted: -100})
}

func testM2AppCannotInsertWithheldColumns(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	dr, cr := pair(t, app)
	entry := transfer(t, app, dr, cr, 10)
	cases := []struct {
		name string
		sql  string
		args []any
	}{
		{"accounts.posted", `INSERT INTO ledger.accounts (id, code, owner_id, currency, normal_side, posted) VALUES ($1, 'TEST', $2, 'VND', 'credit', -1000000)`, []any{ids.New(), ids.New()}},
		{"accounts.pending_dr", `INSERT INTO ledger.accounts (id, code, owner_id, currency, normal_side, pending_dr) VALUES ($1, 'TEST', $2, 'VND', 'credit', 1)`, []any{ids.New(), ids.New()}},
		{"accounts.pending_cr", `INSERT INTO ledger.accounts (id, code, owner_id, currency, normal_side, pending_cr) VALUES ($1, 'TEST', $2, 'VND', 'credit', 1)`, []any{ids.New(), ids.New()}},
		{"entries.xact_id", `INSERT INTO ledger.entries (id, kind, phase, currency, reference_type, reference_id, xact_id) VALUES ($1, 'test_transfer', 'posted', 'VND', 'test', $2, '1')`, []any{ids.New(), ids.New()}},
		{"entries.created_at", `INSERT INTO ledger.entries (id, kind, phase, currency, reference_type, reference_id, created_at) VALUES ($1, 'test_transfer', 'posted', 'VND', 'test', $2, now() - interval '1 day')`, []any{ids.New(), ids.New()}},
		{"pending_resolutions.resolved_at", `INSERT INTO ledger.pending_resolutions (pending_entry_id, outcome, resolved_at) VALUES ($1, 'VOIDED', now() - interval '1 day')`, []any{ids.New()}},
		{"seals.sealed_at", `INSERT INTO ledger.seals (entry_id, entry_hash, chain_hash, sealed_at) VALUES ($1, '\x01', '\x02', now() - interval '1 day')`, []any{entry}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := app.Exec(t.Context(), c.sql, c.args...)
			wantPgError(t, err, codeInsufficient)
		})
	}
}

func testM3AppHasNoUpdateDeleteTruncate(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	for _, table := range ledgerTables() {
		for _, priv := range []string{"UPDATE", "DELETE", "TRUNCATE"} {
			var has bool
			if err := app.QueryRow(t.Context(), `SELECT has_table_privilege($1, $2, $3)`,
				p.appRole, "ledger."+table, priv).Scan(&has); err != nil {
				t.Fatalf("has_table_privilege: %v", err)
			}
			if has {
				t.Errorf("%s has %s on ledger.%s (INV M3 Detect)", p.appRole, priv, table)
			}
		}
	}
	for _, a := range appendOnly() {
		for _, sql := range []string{
			fmt.Sprintf(`UPDATE ledger.%s SET %s = %s WHERE false`, a.table, a.column, a.column),
			fmt.Sprintf(`DELETE FROM ledger.%s WHERE false`, a.table),
			fmt.Sprintf(`TRUNCATE ledger.%s`, a.table),
		} {
			_, err := app.Exec(t.Context(), sql)
			wantPgError(t, err, codeInsufficient)
		}
	}
}

// testM3OwnerCannotRewriteLedger: reject_mutation stops the owner too (D8).
// TRUNCATE of entries fails earlier on its foreign keys, so its
// reject_truncate trigger is asserted by Schema_ObjectsExist. Serial: TRUNCATE
// takes ACCESS EXCLUSIVE before its trigger rejects it, which could deadlock
// with the parallel cases' open transactions.
func testM3OwnerCannotRewriteLedger(t *testing.T, p product) {
	app := dbtest.Connect(t, p.appURL)
	owner := dbtest.Connect(t, p.ownerURL)
	bank, wallet := pair(t, app)
	clearing := account(t, app, accountSpec{normalSide: debit})
	transfer(t, app, bank, wallet, 100)
	h := hold(t, app, wallet, clearing, 30)
	if err := resolve(t.Context(), app, h, "VOIDED", 0, bank, wallet); err != nil {
		t.Fatalf("void: %v", err)
	}
	if _, err := app.Exec(t.Context(), `INSERT INTO ledger.seals (entry_id, entry_hash, chain_hash) VALUES ($1, '\x01', '\x02')`, h); err != nil {
		t.Fatalf("seal: %v", err)
	}
	snapshot := func() string {
		var s string
		if err := owner.QueryRow(t.Context(), `SELECT concat_ws('|',
			(SELECT string_agg(e::text, ',') FROM ledger.entries e WHERE id = $1),
			(SELECT string_agg(p::text, ',' ORDER BY seq) FROM ledger.postings p WHERE entry_id = $1),
			(SELECT string_agg(r::text, ',') FROM ledger.pending_resolutions r WHERE pending_entry_id = $1),
			(SELECT string_agg(s::text, ',') FROM ledger.seals s WHERE entry_id = $1))`, h).Scan(&s); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return s
	}
	before := snapshot()

	for _, a := range appendOnly() {
		for _, sql := range []string{
			fmt.Sprintf(`UPDATE ledger.%s SET %s = %s WHERE %s = $1`, a.table, a.column, a.column, a.key),
			fmt.Sprintf(`DELETE FROM ledger.%s WHERE %s = $1`, a.table, a.key),
		} {
			_, err := owner.Exec(t.Context(), sql, h)
			wantPgError(t, err, codeRestrict)
		}
		if a.table == "entries" {
			continue
		}
		_, err := owner.Exec(t.Context(), fmt.Sprintf(`TRUNCATE ledger.%s`, a.table))
		wantPgError(t, err, codeRestrict)
	}
	if _, err := owner.Exec(t.Context(), `TRUNCATE ledger.entries CASCADE`); err == nil {
		t.Error("TRUNCATE ledger.entries CASCADE succeeded as the owner")
	}
	if after := snapshot(); after != before {
		t.Errorf("ledger rows changed:\nbefore %s\n after %s", before, after)
	}
}
