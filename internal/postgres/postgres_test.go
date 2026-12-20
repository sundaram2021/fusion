package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sundaram2021/fusionDB/internal/report"
)

const inventory = `database: postgresql
metadata:
  name: inventory
spec:
  charset: UTF8
  collation: C
  tables:
    - name: products
      columns:
        - {name: id, type: SERIAL, primary_key: true}
        - {name: sku, type: VARCHAR(30), unique: true}
        - {name: cost, type: "DECIMAL(8, 2)"}
        - {name: added, type: TIMESTAMP DEFAULT CURRENT_TIMESTAMP}
      indexes:
        - {name: products_cost, columns: [cost]}
`

func TestPlan(t *testing.T) {
	want, err := desired([]byte(inventory))
	if err != nil {
		t.Fatal(err)
	}
	sql, blocked := plan(schema{}, want)
	if len(sql) != 2 || len(blocked) > 0 || !strings.Contains(sql[0].sql, `CREATE TABLE public."products"`) ||
		!strings.Contains(sql[1].sql, `CREATE INDEX "products_cost"`) {
		t.Fatalf("unexpected plan %+v %v", sql, blocked)
	}
	for _, pair := range [][2]string{
		{"SERIAL", `"INT); DROP TABLE t; --"`},
		{"sku", "unsafe\""},
		{"CURRENT_TIMESTAMP", "now()"},
		{"products_cost", "x); SELECT 1"},
		{"columns: [cost]", "columns: [missing]"},
		{"postgresql", "sqlite"},
	} {
		doc := strings.Replace(inventory, pair[0], pair[1], 1)
		if _, err := desired([]byte(doc)); err == nil {
			t.Errorf("accepted unsupported %q", pair[1])
		}
	}
}

func TestGuardWritesAndRedactDSN(t *testing.T) {
	for _, op := range []string{"apply", "rollback"} {
		if err := Run(context.Background(), op, nil, "", false, io.Discard); err == nil || !strings.Contains(err.Error(), "--yes") {
			t.Error("missing confirmation gate")
		}
	}
	err := Run(context.Background(), "plan", []byte(inventory), "postgres://user:secret%@localhost", false, io.Discard)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Error("unexpected connection diagnostic")
	}
}

// Integration tests always create their own disposable database. A role with
// CREATEDB and a local PostgreSQL URL are required to opt in.
func TestPostgresLifecycle(t *testing.T) {
	dsn := os.Getenv("FUSION_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set FUSION_TEST_POSTGRES to test against a local PostgreSQL server")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
		t.Fatal("expected a local PostgreSQL URL")
	}
	for key := range u.Query() {
		if key != "sslmode" {
			t.Fatal("only sslmode is supported in the test URL")
		}
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(dbError(err))
	}
	defer admin.Close()
	name := fmt.Sprintf("fusion_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + quote(name) + " TEMPLATE template0"); err != nil {
		t.Fatal(dbError(err))
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + quote(name)); err != nil {
			t.Error(dbError(err))
		}
	}()
	u.Path = "/" + name
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(dbError(err))
	}
	defer db.Close()
	exec := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(dbError(err))
		}
	}
	check := func(op, doc, want string, fail bool) {
		t.Helper()
		var buf bytes.Buffer
		err := Run(context.Background(), op, []byte(doc), u.String(), true, &buf)
		if (err != nil) != fail || !strings.Contains(buf.String()+fmt.Sprint(err), want) || (op == "drift" && fail && !errors.Is(err, ErrDrift)) {
			t.Fatalf("%s: %v, output %s", op, err, buf.String())
		}
	}
	check("history", "", "No active", false)
	check("plan", inventory, "CREATE TABLE", false)
	check("diff", inventory, "CREATE TABLE", false)
	check("drift", inventory, "CREATE TABLE", true)
	review := report.New("plan")
	doc := []byte(inventory)
	if err := Run(context.Background(), "plan", doc, u.String(), false, review); err != nil || review.PlanID == "" {
		t.Fatalf("plan: %+v %v", review, err)
	}
	approved, err := report.WithReview(context.Background(), review.PlanID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(approved, "apply", append(doc, '\n'), u.String(), true, report.New("apply")); !errors.Is(err, report.ErrStale) {
		t.Fatalf("accepted altered manifest: %v", err)
	}
	check("apply", inventory, "Applied 2", false)
	if err := Run(approved, "apply", doc, u.String(), true, report.New("apply")); !errors.Is(err, report.ErrStale) {
		t.Fatal("approved plan should be stale after apply", err)
	}
	rollbackCtx, err := report.WithRevision(context.Background(), 999)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(rollbackCtx, "rollback", nil, u.String(), true, report.New("rollback")); !errors.Is(err, report.ErrRevision) {
		t.Fatal("rolled back unexpected revision", err)
	}
	check("apply", inventory, "No changes", false)
	check("drift", inventory, "No changes", false)
	exec("INSERT INTO public.products (sku,cost) VALUES ('a',1),('b',1)")
	renamed := strings.ReplaceAll(strings.Replace(inventory, "name: cost,", "name: price, renamed_from: cost,", 1), "columns: [cost]", "columns: [price]")
	check("plan", renamed, "RENAME COLUMN", false)
	check("drift", renamed, "RENAME COLUMN", true)
	check("apply", renamed, "RENAME COLUMN", false)
	check("apply", renamed, "No changes", false)
	check("drift", renamed, "No changes", false)
	check("history", "", "applied", false)
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM products WHERE price=1").Scan(&count); err != nil || count != 2 {
		t.Fatal("renaming lost values", err)
	}
	check("rollback", "", "Rolled back", false)
	check("drift", inventory, "No changes", false)
	if err := db.QueryRow("SELECT COUNT(*) FROM products WHERE cost=1").Scan(&count); err != nil || count != 2 {
		t.Fatal("undoing rename lost values", err)
	}
	mixed := strings.Replace(renamed, "      indexes:", "        - {name: note, type: TEXT, nullable: true}\n      indexes:", 1)
	check("apply", mixed, "BLOCKED", true)
	check("drift", inventory, "No changes", false)
	next := strings.Replace(inventory, "      indexes:", "        - {name: notes, type: TEXT, nullable: true}\n      indexes:", 1)
	// The failed unique index must also undo the preceding column addition.
	check("apply", next+"        - {name: cost_unique, columns: [cost], unique: true}\n", "23505", true)
	check("drift", inventory, "No changes", false)
	check("apply", next, "ADD COLUMN", false)
	exec("ALTER TABLE public.products ADD COLUMN outside text")
	check("drift", next, "unexpected column", true)
	check("rollback", "", "schema changed", true)
	check("apply", next, "BLOCKED", true)
	exec("ALTER TABLE public.products DROP COLUMN outside")
	exec("UPDATE public.products SET notes='keep'")
	check("rollback", "", "discard data", true)
	exec("UPDATE public.products SET notes=NULL")
	check("rollback", "", "Rolled back", false)
	check("drift", inventory, "No changes", false)
	check("rollback", "", "discard data", true)
	exec("DELETE FROM public.products")
	check("rollback", "", "Rolled back", false)
	check("rollback", "", "no PostgreSQL migration", true)
	check("plan", inventory, "CREATE TABLE", false)
}
