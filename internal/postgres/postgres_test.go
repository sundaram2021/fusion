package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
func scratchPostgres(t *testing.T) (string, *sql.DB) {
	t.Helper()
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
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("fusion_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + quote(name) + " TEMPLATE template0"); err != nil {
		t.Fatal(dbError(err))
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + quote(name)); err != nil {
			t.Error(dbError(err))
		}
	})
	u.Path = "/" + name
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(dbError(err))
	}
	t.Cleanup(func() { db.Close() })
	return u.String(), db
}
func TestPostgresLifecycle(t *testing.T) {
	dsn, db := scratchPostgres(t)

	exec := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(dbError(err))
		}
	}
	check := func(op, doc, want string, fail bool) {
		t.Helper()
		var buf bytes.Buffer
		err := Run(context.Background(), op, []byte(doc), dsn, true, &buf)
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
	if err := Run(context.Background(), "plan", doc, dsn, false, review); err != nil || review.PlanID == "" {
		t.Fatalf("plan: %+v %v", review, err)
	}
	approved, err := report.WithReview(context.Background(), review.PlanID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(approved, "apply", append(doc, '\n'), dsn, true, report.New("apply")); !errors.Is(err, report.ErrStale) {
		t.Fatalf("accepted altered manifest: %v", err)
	}
	check("apply", inventory, "Applied 2", false)
	if err := Run(approved, "apply", doc, dsn, true, report.New("apply")); !errors.Is(err, report.ErrStale) {
		t.Fatal("approved plan should be stale after apply", err)
	}
	rollbackCtx, err := report.WithRevision(context.Background(), 999)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(rollbackCtx, "rollback", nil, dsn, true, report.New("rollback")); !errors.Is(err, report.ErrRevision) {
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

func TestConstraintGrammar(t *testing.T) {
	raw, err := os.ReadFile("../../examples/ledger.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := desired(raw)
	if err != nil {
		t.Fatal(err)
	}
	steps, blocked := plan(nil, schema)
	if len(blocked) > 0 || len(steps) != 4 || steps[2].Constraint == "" {
		t.Fatal(steps, blocked)
	}
	for _, bad := range [][2]string{{"cents >= 0", "cents >= 0 OR true"}, {"cents >= 0", "cost < 0"}, {"RESTRICT", "SET NULL"}, {"RESTRICT", "invalid"}, {"table: accounts", "table: missing"}, {"name: nonnegative", "name: entry_account"}} {
		if _, err := desired(bytes.Replace(raw, []byte(bad[0]), []byte(bad[1]), 1)); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestOnlineLifecycle(t *testing.T) {
	dsn, db := scratchPostgres(t)
	raw, err := os.ReadFile("../../examples/ledger.yaml")
	if err != nil {
		t.Fatal(err)
	}
	next, err := os.ReadFile("../../examples/ledger-index.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	online := report.WithOnline(ctx)
	call := func(ctx context.Context, op string, doc []byte) *report.Result {
		t.Helper()
		r := report.New(op)
		if err := Run(ctx, op, doc, dsn, true, r); err != nil {
			t.Fatalf("%s: %s %+v", op, err, r)
		}
		return r
	}
	if r := call(online, "plan", raw); r.PlanID != "" || len(r.Blocked) == 0 {
		t.Fatal(r)
	}
	call(ctx, "apply", raw)
	call(ctx, "drift", raw)
	if _, err = db.Exec("INSERT INTO accounts VALUES (1); INSERT INTO entries VALUES(1,1,100)"); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"INSERT INTO entries VALUES(2,9,10)", "INSERT INTO entries VALUES(2,1,-1)", "DELETE FROM accounts"} {
		if _, err := db.Exec(sql); err == nil {
			t.Fatal("constraint not enforced", sql)
		}
	}
	plan := call(online, "plan", next)
	if plan.PlanID == "" || plan.PlanID == call(ctx, "plan", next).PlanID {
		t.Fatal("mode mismatch")
	}
	reviewed, err := report.WithReview(online, plan.PlanID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(reviewed, "apply", append(next, '\n'), dsn, true, io.Discard); !errors.Is(err, report.ErrStale) {
		t.Fatal(err)
	}
	call(reviewed, "apply", next)
	call(ctx, "drift", next)
	call(ctx, "rollback", nil)
	call(ctx, "drift", raw)
	// Recreate a process exit between CONCURRENTLY and finalization.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	prior, err := inspect(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	rev := revision{Prior: prior, Stage: "fusion_build_orphan", Manifest: manifestID(next), Added: []change{{Table: "entries", Index: "entries_account"}}}
	record, err := json.Marshal(rev)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("INSERT INTO fusion_meta.revisions(record) VALUES ($1)", string(record)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE INDEX CONCURRENTLY fusion_build_orphan ON entries(account_id)"); err != nil {
		t.Fatal(err)
	}
	if r := call(ctx, "history", nil); r.Revisions[0].State != "pending" {
		t.Fatal(r)
	}
	if err := Run(ctx, "apply", next, dsn, true, io.Discard); !errors.Is(err, errPending) {
		t.Fatal(err)
	}
	call(reviewed, "apply", next)
	call(ctx, "drift", next)
	call(ctx, "rollback", nil)
	if _, err = db.Exec("DELETE FROM entries; DELETE FROM accounts"); err != nil {
		t.Fatal(err)
	}
	call(ctx, "rollback", nil)
	if r := call(ctx, "history", nil); len(r.Revisions) > 0 {
		t.Fatal(r)
	}
}

func TestInvalidStageRequiresNewApproval(t *testing.T) {
	prior := schema{"orders": newTable()}
	prior["orders"].OID = 12
	target := schema{"orders": newTable()}
	target["orders"].Indexes["orders_amount"] = index{Columns: []string{"amount"}}
	current := schema{"orders": newTable()}
	current["orders"].OID = 12
	data := []byte("online manifest")
	r := revision{Prior: prior, Stage: "fusion_build_000000000000000000000001", Manifest: manifestID(data), Added: []change{{Table: "orders", Index: "orders_amount"}}}
	ctx := report.WithOnline(context.Background())
	uri := "postgres://localhost/shop"
	original := report.New("plan")
	if err := report.Review(ctx, original, "plan", "postgresql", uri, data, prior, false); err != nil {
		t.Fatal(err)
	}
	idx := index{Columns: []string{"amount"}, OID: 20, Invalid: true}
	current["orders"].Indexes[r.Stage] = idx
	review := report.New("plan")
	if err := onlineIndex(ctx, nil, nil, current, target, "plan", uri, data, review, 2, r); err != nil {
		t.Fatal(err)
	}
	if review.PlanID == original.PlanID || len(review.Changes) != 2 || review.Changes[0].Action != "replace invalid staging index" {
		t.Fatalf("missing explicit approval: %+v", review)
	}
	stale := func(id string) {
		t.Helper()
		approved, err := report.WithReview(ctx, id, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := onlineIndex(approved, nil, nil, current, target, "apply", uri, data, io.Discard, 2, r); !errors.Is(err, report.ErrStale) {
			t.Fatal(err)
		}
	}
	stale(original.PlanID)
	idx.OID++
	current["orders"].Indexes[r.Stage] = idx
	stale(review.PlanID)
	for _, wrong := range []index{{OID: 30, Invalid: true, Columns: []string{"id"}}, {OID: 31, Invalid: true, Unique: true, Columns: idx.Columns}} {
		current["orders"].Indexes[r.Stage] = wrong
		if _, err := staged(current, r, target); !errors.Is(err, errChanged) {
			t.Fatal("unexpected stage accepted", err)
		}
	}
	current["orders"].Indexes[r.Stage] = idx
	current["orders"].OID++
	if _, err := staged(current, r, target); !errors.Is(err, errChanged) {
		t.Fatal("recreated table accepted", err)
	}
}
