package ledger_test

import (
	"context"
	"slices"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
	"github.com/imlukasd/Bastion/internal/platform/ids"
)

// Clause 1: the TD §3.1 schema and triggers exist (brief Contracts).
func schemaCases() []ledgerCase {
	return []ledgerCase{
		{name: "Schema_ObjectsExist", run: testSchemaObjectsExist},
		{name: "Schema_ConstraintsRejectInvalidRows", run: testSchemaConstraintsRejectInvalidRows},
	}
}

// wantTriggers is pg_get_triggerdef of every ledger trigger, ordered by
// table and name (PostgreSQL 18 formatting).
func wantTriggers() []string {
	return []string{
		"CREATE CONSTRAINT TRIGGER entry_balanced AFTER INSERT ON ledger.entries DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.entry_balanced()",
		"CREATE TRIGGER reject_mutation BEFORE DELETE OR UPDATE ON ledger.entries FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.entries FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER reject_mutation BEFORE DELETE OR UPDATE ON ledger.pending_resolutions FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.pending_resolutions FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER resolutions_apply AFTER INSERT ON ledger.pending_resolutions FOR EACH ROW EXECUTE FUNCTION ledger.resolutions_apply()",
		"CREATE CONSTRAINT TRIGGER posting_balanced AFTER INSERT ON ledger.postings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.posting_balanced()",
		"CREATE TRIGGER postings_apply AFTER INSERT ON ledger.postings FOR EACH ROW EXECUTE FUNCTION ledger.postings_apply()",
		"CREATE TRIGGER reject_mutation BEFORE DELETE OR UPDATE ON ledger.postings FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.postings FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER reject_mutation BEFORE DELETE OR UPDATE ON ledger.seals FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation()",
		"CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.seals FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation()",
	}
}

func testSchemaObjectsExist(t *testing.T, p product) {
	owner := dbtest.Connect(t, p.ownerURL)

	tables := column(t, owner, `SELECT tablename FROM pg_tables WHERE schemaname = 'ledger' ORDER BY 1`)
	if want := []string{"accounts", "entries", "pending_resolutions", "postings", "seals", "unsealed"}; !slices.Equal(tables, want) {
		t.Errorf("ledger tables = %v, want %v", tables, want)
	}

	constraints := column(t, owner, `SELECT conname FROM pg_constraint WHERE connamespace = 'ledger'::regnamespace`)
	for _, name := range []string{
		"within_bound", "bounded_accounts_unsharded", "accounts_code_owner_shard_currency_key",
		"entries_kind_reference_id_key", "entries_pending_expiry", "resolutions_posted_has_entry",
	} {
		if !slices.Contains(constraints, name) {
			t.Errorf("constraint %s is missing", name)
		}
	}

	triggers := column(t, owner, `SELECT pg_get_triggerdef(oid) FROM pg_trigger
		WHERE NOT tgisinternal AND tgrelid::regclass::text LIKE 'ledger.%'
		ORDER BY tgrelid::regclass::text, tgname`)
	if want := wantTriggers(); !slices.Equal(triggers, want) {
		t.Errorf("ledger triggers:\n got %q\nwant %q", triggers, want)
	}

	checkFunctions(t, owner)

	// D9: the app role may execute lock_accounts and no other ledger function.
	executable := column(t, owner, `SELECT proname FROM pg_proc
		WHERE pronamespace = 'ledger'::regnamespace AND has_function_privilege($1, oid, 'EXECUTE')
		ORDER BY proname`, p.appRole)
	if want := []string{"lock_accounts"}; !slices.Equal(executable, want) {
		t.Errorf("%s may execute %v, want %v", p.appRole, executable, want)
	}
}

// checkFunctions asserts the 7 ledger functions, each SECURITY DEFINER with
// an empty search_path (D12).
func checkFunctions(t *testing.T, owner *pgx.Conn) {
	t.Helper()
	rows, err := owner.Query(t.Context(), `SELECT proname, prosecdef, coalesce(proconfig, '{}')
		FROM pg_proc WHERE pronamespace = 'ledger'::regnamespace ORDER BY proname`)
	if err != nil {
		t.Fatalf("functions: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		var secdef bool
		var config []string
		if err := rows.Scan(&name, &secdef, &config); err != nil {
			t.Fatalf("functions: %v", err)
		}
		names = append(names, name)
		if !secdef || !slices.Equal(config, []string{`search_path=""`}) {
			t.Errorf("function %s: SECURITY DEFINER = %v, config = %v; want true, [search_path=\"\"]", name, secdef, config)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("functions: %v", err)
	}
	if want := []string{
		"assert_entry_balanced", "entry_balanced", "lock_accounts", "posting_balanced",
		"postings_apply", "reject_mutation", "resolutions_apply",
	}; !slices.Equal(names, want) {
		t.Errorf("ledger functions = %v, want %v", names, want)
	}
}

// column returns the first column of every row.
func column(t *testing.T, c *pgx.Conn, sql string, args ...any) []string {
	t.Helper()
	rows, err := c.Query(t.Context(), sql, args...)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return out
}

// constraintCase is an invalid write that one constraint must reject.
type constraintCase struct {
	constraint string
	code       string
	write      func(ctx context.Context, tx pgx.Tx) error
}

// testSchemaConstraintsRejectInvalidRows runs, as the owner and inside a
// rolled-back transaction, one invalid write per default-named constraint of
// the brief's Contracts.
func testSchemaConstraintsRejectInvalidRows(t *testing.T, p product) {
	owner := dbtest.Connect(t, p.ownerURL)
	acc := account(t, owner, accountSpec{normalSide: debit})
	other := account(t, owner, accountSpec{normalSide: credit})
	entry := transfer(t, owner, acc, other, 10)

	for _, c := range constraintCases(acc, entry) {
		t.Run(c.constraint, func(t *testing.T) {
			tx, err := owner.Begin(t.Context())
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			wantPgError(t, c.write(t.Context(), tx), c.code, c.constraint)
		})
	}
}

func constraintCases(acc, entry uuid.UUID) []constraintCase {
	exec := func(sql string, args ...any) func(context.Context, pgx.Tx) error {
		return func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		}
	}
	twice := func(sql string, args ...any) func(context.Context, pgx.Tx) error {
		return func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, sql, args...); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, sql, args...)
			return err
		}
	}
	insertResolution := `INSERT INTO ledger.pending_resolutions (pending_entry_id, outcome, posted_amount, resolving_entry_id) VALUES ($1, $2, $3, $4)`
	return []constraintCase{
		{"accounts_normal_side_check", codeCheck, func(ctx context.Context, tx pgx.Tx) error {
			_, err := insertAccount(ctx, tx, accountSpec{normalSide: "both"})
			return err
		}},
		{"accounts_pending_dr_check", codeCheck, exec(`UPDATE ledger.accounts SET pending_dr = -1 WHERE id = $1`, acc)},
		{"accounts_pending_cr_check", codeCheck, exec(`UPDATE ledger.accounts SET pending_cr = -1 WHERE id = $1`, acc)},
		{"accounts_code_owner_shard_currency_key", codeUnique, twice(
			`INSERT INTO ledger.accounts (id, code, currency, normal_side) VALUES (uuidv7(), $1, 'VND', 'debit')`,
			"TEST_"+ids.New().String())},
		{"entries_phase_check", codeCheck, func(ctx context.Context, tx pgx.Tx) error {
			_, err := insertEntry(ctx, tx, entrySpec{phase: "draft"})
			return err
		}},
		{"entries_pending_expiry", codeCheck, exec(
			`INSERT INTO ledger.entries (id, kind, phase, currency, reference_type, reference_id) VALUES ($1, 'test_hold', 'pending', 'VND', 'test', $2)`,
			ids.New(), ids.New())},
		{"entries_pending_expiry", codeCheck, exec(
			`INSERT INTO ledger.entries (id, kind, phase, currency, reference_type, reference_id, pending_expires_at)
			 VALUES ($1, 'test_transfer', 'posted', 'VND', 'test', $2, now() + interval '1 hour')`,
			ids.New(), ids.New())},
		{"postings_amount_check", codeCheck, func(ctx context.Context, tx pgx.Tx) error {
			_, err := insertEntry(ctx, tx, entrySpec{phase: posted, postings: []posting{{acc, 0}}})
			return err
		}},
		{"postings_pkey", codeUnique, func(ctx context.Context, tx pgx.Tx) error {
			id, err := insertEntry(ctx, tx, entrySpec{phase: posted, postings: []posting{{acc, 5}}})
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO ledger.postings (entry_id, seq, account_id, amount) VALUES ($1, 1, $2, -5)`, id, acc)
			return err
		}},
		{"postings_entry_id_fkey", codeForeignKey, exec(
			`INSERT INTO ledger.postings (entry_id, seq, account_id, amount) VALUES ($1, 1, $2, 5)`, ids.New(), acc)},
		{"postings_account_id_fkey", codeForeignKey, func(ctx context.Context, tx pgx.Tx) error {
			_, err := insertEntry(ctx, tx, entrySpec{phase: posted, postings: []posting{{ids.New(), 5}}})
			return err
		}},
		{"pending_resolutions_outcome_check", codeCheck, exec(insertResolution, ids.New(), "DONE", int64(0), nil)},
		{"pending_resolutions_posted_amount_check", codeCheck, exec(insertResolution, ids.New(), "POSTED", int64(-1), entry)},
		{"resolutions_posted_has_entry", codeCheck, exec(insertResolution, ids.New(), "POSTED", int64(1), nil)},
		{"resolutions_posted_has_entry", codeCheck, exec(insertResolution, ids.New(), "VOIDED", int64(0), entry)},
		{"seals_entry_id_key", codeUnique, twice(
			`INSERT INTO ledger.seals (entry_id, entry_hash, chain_hash) VALUES ($1, '\x01', '\x02')`, entry)},
		{"unsealed_pkey", codeUnique, twice(`INSERT INTO ledger.unsealed (entry_id) VALUES ($1)`, ids.New())},
	}
}
