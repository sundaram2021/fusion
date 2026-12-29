package migrate

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriterReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	holder, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	holder.SetMaxOpenConns(1)
	if _, err = holder.Exec("PRAGMA journal_mode=WAL; CREATE TABLE tally(n INT); BEGIN IMMEDIATE; INSERT INTO tally VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	dsn, err := connection(path, "apply")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	ctx := context.Background()
	if _, err = beginMigration(ctx, db, true, 40*time.Millisecond); err == nil || !strings.Contains(err.Error(), "writer reservation timed out") {
		t.Fatalf("expected timeout, got %v", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err = beginMigration(short, db, true, 30*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, err := holder.Exec("COMMIT")
		done <- err
	}()
	tx, err := beginMigration(ctx, db, true, 3*time.Second)
	if release := <-done; release != nil {
		t.Fatal(release)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var timeout, n int
	if err = tx.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("timeout = %d, err = %v", timeout, err)
	}
	if err = tx.QueryRow("SELECT SUM(n) FROM tally").Scan(&n); err != nil || n != 1 {
		t.Fatalf("unexpected contents %d, err = %v", n, err)
	}
	if _, err = tx.Exec("UPDATE tally SET n=n+1"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = holder.QueryRow("SELECT SUM(n) FROM tally").Scan(&n); err != nil || n != 2 {
		t.Fatalf("mutation count mismatch %d, err = %v", n, err)
	}
}
