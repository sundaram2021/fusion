package migrate

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

const shop = `database: sqlite
metadata: {name: shop}
spec:
  charset: UTF8
  tables:
    - name: orders
      columns:
        - {name: id, type: INTEGER, primary_key: true}
        - {name: total, type: INTEGER}
`
const extended = shop + `        - {name: sku, type: TEXT, nullable: true}
      indexes:
        - {name: order_sku, columns: [sku]}
`

func withShop(t *testing.T) (*sql.DB, func(string, string) error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shop.db")
	call := func(op, data string) error {
		return Run(context.Background(), op, []byte(data), path, true, io.Discard)
	}
	if err := call("apply", shop); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("INSERT INTO orders(total) VALUES(12),(12)"); err != nil {
		t.Fatal(err)
	}
	return db, call
}

func TestRollbackPreservesRows(t *testing.T) {
	db, call := withShop(t)
	if err := call("apply", extended); err != nil {
		t.Fatal(err)
	}
	if err := call("drift", extended); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE orders SET sku='x' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if err := call("rollback", ""); err == nil {
		t.Fatal("dropped populated column")
	}
	if err := call("drift", extended); err != nil {
		t.Fatalf("failed rollback lost index: %v", err)
	}
	if _, err := db.Exec("UPDATE orders SET sku=NULL"); err != nil {
		t.Fatal(err)
	}
	if err := call("rollback", ""); err != nil {
		t.Fatal(err)
	}
	if err := call("drift", shop); err != nil {
		t.Fatal(err)
	}
	if err := call("rollback", ""); err == nil {
		t.Fatal("dropped populated table")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM orders WHERE total=12").Scan(&count); err != nil || count != 2 {
		t.Fatal("lost original data")
	}
}

func TestAtomicFailureAndExternalDrift(t *testing.T) {
	db, call := withShop(t)
	// Duplicate totals make the last index fail after the column was added.
	invalid := strings.Replace(extended, "columns: [sku]", "columns: [total], unique: true", 1)
	if err := call("apply", invalid); err == nil {
		t.Fatal("accepted impossible unique index")
	}
	if err := call("drift", shop); err != nil {
		t.Fatalf("partial migration: %v", err)
	}
	var revisions int
	if err := db.QueryRow("SELECT count(*) FROM _fusion_history").Scan(&revisions); err != nil || revisions != 1 {
		t.Fatal("rollback journal was changed")
	}
	if _, err := db.Exec("ALTER TABLE orders ADD COLUMN external TEXT"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(call("drift", shop), ErrDrift) {
		t.Fatal("external drift missed")
	}
	if err := call("apply", extended); err == nil {
		t.Fatal("applied on top of conflicting schema")
	}
	if err := call("rollback", ""); err == nil || !strings.Contains(err.Error(), "schema changed") {
		t.Fatalf("allowed rollback after drift: %v", err)
	}
}

func TestRejectUnsafeDDL(t *testing.T) {
	for _, pair := range [][2]string{
		{"name: orders", "name: _fusion_history"},
		{"name: orders", "name: 'orders; DROP TABLE orders'"},
		{"total, type: INTEGER", "total, type: 'INTEGER); SELECT 1; --'"},
		{"name: total", "name: ID"},
		{"name: total", "name: id"},
	} {
		input := strings.Replace(shop, pair[0], pair[1], 1)
		if _, err := compile([]byte(input)); err == nil {
			t.Errorf("accepted %q", pair[1])
		}
	}
}

func TestLiteralDefaultsRemainOpaque(t *testing.T) {
	const secret = "sensitive-value"
	data := strings.Replace(shop, "total, type: INTEGER", "total, type: TEXT, default: \"sensitive-value'); DROP TABLE orders; --\"", 1)
	var out bytes.Buffer
	path := filepath.Join(t.TempDir(), "shop.db")
	for _, op := range []string{"plan", "apply", "drift", "rollback"} {
		if err := Run(context.Background(), op, []byte(data), path, true, &out); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(out.String(), secret) {
		t.Fatal("leaked default")
	}
}

func TestRenameRoundTrip(t *testing.T) {
	db, run := withShop(t)
	if err := run("apply", extended); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE orders SET sku='item-A' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	renamed := strings.Replace(strings.Replace(extended, "name: sku,", "name: code, renamed_from: sku,", 1), "columns: [sku]", "columns: [code]", 1)
	for _, bad := range []string{
		strings.Replace(renamed, "type: TEXT", "type: BLOB", 1),
		strings.Replace(renamed, "renamed_from: sku", "renamed_from: missing", 1),
		strings.Replace(renamed, "      indexes:", "        - {name: note, type: TEXT, nullable: true}\n      indexes:", 1),
	} {
		if err := run("apply", bad); err == nil {
			t.Fatal("accepted mismatched rename")
		}
	}
	if err := run("plan", renamed); err != nil {
		t.Fatal(err)
	}
	if err := run("drift", extended); err != nil {
		t.Fatal("preview changed the schema", err)
	}
	for _, op := range []string{"apply", "apply", "drift", "history"} {
		if err := run(op, renamed); err != nil {
			t.Fatal(op, err)
		}
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM orders INDEXED BY order_sku WHERE code='item-A'").Scan(&count); err != nil || count != 1 {
		t.Fatal("renaming lost data or index", err)
	}
	if err := run("rollback", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM orders INDEXED BY order_sku WHERE sku='item-A'").Scan(&count); err != nil || count != 1 {
		t.Fatal("rollback lost data or index", err)
	}
	if err := run("rollback", ""); !errors.Is(err, ErrDataLoss) {
		t.Fatal("expected refusal on populated column", err)
	}
}
