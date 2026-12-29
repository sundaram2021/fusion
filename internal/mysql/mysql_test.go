package mysql

import (
	"bytes"
	"context"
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

func example(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../cmdControllers/mysql/live.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPlan(t *testing.T) {
	doc := example(t)
	want, err := desired([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	changes, blocked := plan(schema{}, want)
	if len(changes) != 1 || len(blocked) > 0 || !strings.Contains(changes[0].sql, "AUTO_INCREMENT PRIMARY KEY") {
		t.Fatalf("unexpected plan: %v, %v", changes, blocked)
	}
	for _, pair := range [][2]string{{"BIGINT", "BIGINT); DROP TABLE t"}, {"sku", "bad name"}, {"CURRENT_TIMESTAMP", "now()"}, {"utf8mb4_unicode_ci", "utf8mb4_ci; select 1"}, {"by_cost", "primary"}, {"mysql", "sqlite"}, {"products", journal}} {
		if _, err := desired([]byte(strings.Replace(doc, pair[0], pair[1], 1))); err == nil {
			t.Errorf("accepted invalid %q", pair[1])
		}
	}
}

func TestConnectionAndWriteGuards(t *testing.T) {
	for _, op := range []string{"apply", "rollback"} {
		if err := Run(context.Background(), op, nil, "", false, io.Discard); err == nil || !strings.Contains(err.Error(), "--yes") {
			t.Errorf("confirmation missing for %s", op)
		}
	}
	for _, target := range []string{"mysql://user:secret%@localhost/test", "mysql://user:secret@localhost/test?multiStatements=true", "mysql://localhost/test", "mysql://user:secret@localhost/test/more"} {
		if _, err := connect(target); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("unsafe connection input or diagnostic")
		}
	}
}

func TestMySQLLifecycle(t *testing.T) {
	target := os.Getenv("FUSION_TEST_MYSQL")
	if target == "" {
		t.Skip("set FUSION_TEST_MYSQL to a local test server URL")
	}
	u, err := url.Parse(target)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
		t.Fatal("expected local MySQL test URL")
	}
	admin, err := connect(target)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	n := fmt.Sprintf("fusion_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + q(n)); err != nil {
		t.Fatal(dbError(err))
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + q(n)); err != nil {
			t.Error(dbError(err))
		}
	}()
	u.Path = "/" + n
	u.RawPath = ""
	db, err := connect(u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(dbError(err))
		}
	}
	check := func(op, doc, contains string, fail bool) {
		t.Helper()
		var out bytes.Buffer
		err := Run(context.Background(), op, []byte(doc), u.String(), true, &out)
		if (err != nil) != fail || !strings.Contains(out.String()+fmt.Sprint(err), contains) || (op == "drift" && fail && !errors.Is(err, ErrDrift)) {
			t.Fatalf("%s: %v, output %s", op, err, out.String())
		}
	}
	base := example(t)
	check("history", "", "No active", false)
	check("plan", base, "CREATE TABLE", false)
	check("drift", base, "CREATE TABLE", true)
	review := report.New("plan")
	doc := []byte(base)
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
	check("apply", base, "Applied", false)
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
	check("apply", base, "No changes", false)
	check("drift", base, "No changes", false)
	exec("INSERT INTO products (sku,cost) VALUES ('a',1),('b',1)")
	renamed := strings.ReplaceAll(strings.Replace(base, "name: cost,", "name: price, renamed_from: cost,", 1), "columns: [cost]", "columns: [price]")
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
	check("drift", base, "No changes", false)
	if err := db.QueryRow("SELECT COUNT(*) FROM products WHERE cost=1").Scan(&count); err != nil || count != 2 {
		t.Fatal("undoing rename lost values", err)
	}
	mixed := strings.Replace(renamed, "      indexes:", "        - {name: note, type: TEXT, nullable: true}\n      indexes:", 1)
	check("apply", mixed, "BLOCKED", true)
	check("drift", base, "No changes", false)
	next := strings.Replace(base, "      indexes:", "        - {name: notes, type: TEXT, nullable: true}\n      indexes:", 1)
	check("diff", next, "ADD COLUMN", false)
	online := report.WithOnline(context.Background())
	preview := report.New("plan")
	if err := Run(online, "plan", []byte(next), u.String(), false, preview); err != nil || preview.PlanID == "" {
		t.Fatal(err)
	}
	online, err = report.WithReview(online, preview.PlanID, true)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := Run(online, "apply", []byte(next), u.String(), true, &output); err != nil || !strings.Contains(output.String(), "LOCK=NONE") {
		t.Fatal(err, output.String())
	}
	exec("ALTER TABLE products ADD COLUMN outside TEXT")
	check("drift", next, "BLOCKED", true)
	check("rollback", "", "differs", true)
	check("apply", next, "BLOCKED", true)
	exec("ALTER TABLE products DROP COLUMN outside")
	exec("UPDATE products SET notes='keep'")
	check("rollback", "", "discard data", true)
	exec("UPDATE products SET notes=NULL")
	check("rollback", "", "Rolled back", false)
	check("drift", base, "No changes", false)
	// A rejected online unique index records a resumable revision. The
	// retry must have an updated online approval and cannot switch modes.
	unique := base + "        - {name: unique_cost, columns: [cost], unique: true}\n"
	retryOnline := func() error {
		t.Helper()
		ctx := report.WithOnline(context.Background())
		proposed := report.New("plan")
		if err := Run(ctx, "plan", []byte(unique), u.String(), false, proposed); err != nil || proposed.PlanID == "" {
			t.Fatal(err, proposed)
		}
		ctx, err := report.WithReview(ctx, proposed.PlanID, true)
		if err != nil {
			t.Fatal(err)
		}
		return Run(ctx, "apply", []byte(unique), u.String(), true, io.Discard)
	}
	if err := retryOnline(); err == nil || !strings.Contains(err.Error(), "partial revision") {
		t.Fatal(err)
	}
	check("apply", unique, "original manifest", true)
	exec("UPDATE products SET cost=2 WHERE sku='b'")
	if err := retryOnline(); err != nil {
		t.Fatal(err)
	}
	check("rollback", "", "Rolled back", false)
	exec("UPDATE products SET cost=1 WHERE sku='b'")
	// The first table commits before the second fails on duplicate values.
	// Only an exact prefix can be resumed or undone.
	partial := base + "        - {name: unique_cost, columns: [cost], unique: true}\n    - name: archive\n      columns:\n        - {name: id, type: INT, primary_key: true}\n"
	check("apply", partial, "partial revision", true)
	check("apply", base, "BLOCKED", true)
	check("drift", partial, "Unfinished", true)
	check("rollback", "", "Rolled back", false)
	check("drift", base, "No changes", false)
	check("apply", partial, "partial revision", true)
	exec("UPDATE products SET cost=2 WHERE sku='b'")
	check("apply", partial, "Applied", false)
	check("drift", partial, "No changes", false)
	check("rollback", "", "Rolled back", false)
	check("rollback", "", "discard data", true)
	exec("DELETE FROM products")
	check("rollback", "", "Rolled back", false)
	check("rollback", "", "no MySQL revision", true)
	raw, err := os.ReadFile("../../examples/mysql-orders.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fk := string(raw)
	noFK := fk[:strings.Index(fk, "      foreign_keys:")] + fk[strings.Index(fk, "    - name: products"):]
	check("apply", fk, "FOREIGN KEY", false)
	check("drift", fk, "No changes", false)
	if _, err := db.Exec("INSERT INTO orders VALUES(1,99)"); err == nil {
		t.Fatal("missing FK enforcement")
	}
	check("rollback", "", "Rolled back", false)
	check("apply", noFK, "Applied", false)
	check("apply", fk, "FOREIGN KEY", false)
	check("drift", noFK, "BLOCKED", true)
	check("rollback", "", "Rolled back", false)
	check("drift", noFK, "No changes", false)
	check("rollback", "", "Rolled back", false)
}

func TestForeignKeyDependencies(t *testing.T) {
	raw, err := os.ReadFile("../../examples/mysql-orders.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	schema, err := desired(raw)
	if err != nil {
		t.Fatal(err)
	}
	steps, blocked := plan(nil, schema)
	if len(blocked) > 0 || len(steps) != 2 || steps[0].table != "products" || steps[1].table != "orders" {
		t.Fatal(steps, blocked)
	}
	for _, pair := range [][2]string{{"columns: [product_id]", "columns: [id]"}, {"RESTRICT", "SET NULL"}, {"table: products", "table: orders"}, {"table: products", "table: missing"}, {"RESTRICT", "unknown"}} {
		if _, err := desired([]byte(strings.Replace(doc, pair[0], pair[1], 1))); err == nil {
			t.Fatal(pair)
		}
	}
}
