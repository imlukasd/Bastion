package ledger_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imlukasd/Bastion/internal/platform/db/dbtest"
)

// TestMigrations_LedgerIdentical keeps both kit instances on one schema
// (brief D1): the Tickets migration is the Pay migration with tickets_app in
// place of pay_app. A unit test, so task check catches drift without Docker.
func TestMigrations_LedgerIdentical(t *testing.T) {
	root := dbtest.ModuleRoot(t)
	read := func(product string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, "db", product, "migrations", "0002_ledger.sql"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	pay, tickets := read("pay"), read("tickets")

	if !strings.Contains(pay, " TO "+dbtest.PayApp+";") {
		t.Errorf("the Pay migration grants nothing to %s", dbtest.PayApp)
	}
	if strings.Contains(pay, "tickets_") {
		t.Error("the Pay migration names a tickets_ role")
	}
	if strings.Contains(tickets, "pay_") {
		t.Error("the Tickets migration names a pay_ role")
	}
	got := strings.ReplaceAll(tickets, dbtest.TicketsApp, dbtest.PayApp)
	if got == pay {
		return
	}
	payLines, gotLines := strings.Split(pay, "\n"), strings.Split(got, "\n")
	for i := range max(len(payLines), len(gotLines)) {
		var p, g string
		if i < len(payLines) {
			p = payLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if p != g {
			t.Fatalf("db/tickets/migrations/0002_ledger.sql differs from the Pay file at line %d:\n pay:     %q\n tickets: %q", i+1, p, g)
		}
	}
}
