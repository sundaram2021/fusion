package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"github.com/sundaram2021/fusionDB/internal/report"
)

var ErrDrift = errors.New("schema drift detected")
var ErrDataLoss = errors.New("rollback refused to discard data")

// Run holds one snapshot from inspection through verification. Writable
// transactions acquire SQLite's writer reservation before computing the plan.
func Run(ctx context.Context, op string, data []byte, target string, yes bool, out io.Writer) error {
	return run(ctx, op, data, target, yes, out, nil)
}

func run(ctx context.Context, op string, data []byte, target string, yes bool, out io.Writer, retire *retirement) error {
	write := op == "apply" || op == "rollback"
	if !write && op != "plan" && op != "diff" && op != "drift" && op != "history" {
		return errors.New("unknown SQLite operation")
	}
	if write && !yes {
		return errors.New("database changes require --yes")
	}
	var desired schema
	var err error
	if op != "rollback" && op != "history" {
		desired, err = compile(data)
		if err != nil {
			return err
		}
	}
	mode := op
	if retire != nil && write {
		mode = "retire"
	} else if op == "apply" && report.Approved(ctx) {
		// Reject stale creation approvals before SQLite can create an empty
		// file. Repeat under the writer reservation in case a creator raced us.
		if _, err := os.Stat(target); os.IsNotExist(err) {
			if err := report.Review(ctx, out, op, "sqlite", target, data, fmt.Sprintf("%x", sha256.Sum256(nil)), false); err != nil {
				return err
			}
		}
	}
	dsn, err := connection(target, mode)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := beginMigration(ctx, db, write, 30*time.Second)
	if err != nil {
		return fmt.Errorf("open SQLite database: %w", err)
	}
	defer tx.Rollback()
	live, err := inspect(ctx, tx)
	if err != nil {
		return err
	}
	if op == "history" {
		if !live.journal {
			return report.History(out, nil)
		}
		rows, err := tx.QueryContext(ctx, "SELECT id,changes FROM _fusion_history ORDER BY id DESC LIMIT 50")
		if err != nil {
			return err
		}
		defer rows.Close()
		var entries []report.Revision
		for rows.Next() {
			var id int64
			var payload []byte
			if err := rows.Scan(&id, &payload); err != nil {
				return err
			}
			var steps []step
			if json.Unmarshal(payload, &steps) != nil || len(steps) == 0 {
				return errors.New("invalid migration history")
			}
			state := "applied"
			if steps[len(steps)-1].Kind == "retire" {
				state = "archived"
			}
			entries = append(entries, report.Revision{ID: id, State: state, Steps: len(steps)})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return report.History(out, entries)
	}
	if op == "rollback" {
		return undo(ctx, tx, live, out)
	}
	p, err := compare(ctx, tx, desired, live)
	if err != nil {
		return err
	}
	rename, previous, err := manifest.Previous(data)
	if err != nil {
		return err
	}
	var reviewState any = live.hash
	if retire != nil {
		if rename != nil {
			return errors.New("remove renamed_from before retiring a column")
		}
		p, err = retirePlan(ctx, tx, retire.prior, desired, live)
		if err != nil {
			return err
		}
		reviewState = []any{live.hash, "retire", retire.prior}
	} else if rename != nil && len(live.objects) > 0 && len(p.steps)+len(p.blocked) > 0 {
		old, err := compile(previous)
		if err != nil {
			return errors.New("unsupported pre-rename schema, check indexes and constraints")
		}
		before, err := compare(ctx, tx, old, live)
		if err != nil {
			return err
		}
		if len(before.steps)+len(before.blocked) > 0 {
			p = plan{blocked: []string{"rename requires the exact previous schema, apply other changes separately"}}
		} else {
			p = plan{steps: []step{{Kind: "rename", Table: rename.Table, Name: rename.To, From: rename.From,
				statement: renameColumn(rename.Table, rename.From, rename.To)}}}
		}
	}
	if op != "apply" {
		p.report(out)
	}
	if err := report.Review(ctx, out, op, "sqlite", target, data, reviewState, len(p.blocked) > 0); err != nil {
		return err
	}
	if op != "apply" {
		if op == "drift" && (len(p.steps) > 0 || len(p.blocked) > 0) {
			return ErrDrift
		}
		return nil
	}
	if len(p.blocked) > 0 {
		p.report(out)
		return errors.New("incompatible changes. No changes applied")
	}
	if len(p.steps) == 0 {
		p.report(out)
		return nil
	}
	if retire != nil {
		// A separate reader sees exactly the pre-migration contents while our
		// BEGIN IMMEDIATE reservation excludes all other writers.
		if err := snapshot(ctx, target, retire.archive, live.hash); err != nil {
			return err
		}
	}
	for _, s := range p.steps {
		if _, err := tx.ExecContext(ctx, s.statement); err != nil {
			return fmt.Errorf("migrate %s (%s): %w", s.Table, s.Kind, err)
		}
	}
	after, err := inspect(ctx, tx)
	if err != nil {
		return err
	}
	remaining, err := compare(ctx, tx, desired, after)
	if err != nil {
		return err
	}
	if len(remaining.steps)+len(remaining.blocked) != 0 {
		return errors.New("result did not match manifest. Migration reverted")
	}
	if err := checkReferences(ctx, tx); err != nil {
		return err
	}
	if !live.journal {
		if _, err := tx.ExecContext(ctx, historySQL); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(p.steps)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO _fusion_history(before_hash, after_hash, changes) VALUES(?,?,?)", live.hash, after.hash, string(payload)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.report(out)
	fmt.Fprintln(out, "Migration committed")
	return nil
}

// SQLite's default busy handler eventually polls every 100 ms. Under
// continuous WAL writes this can miss every short gap between transactions.
// Retry only BEGIN IMMEDIATE. Once it succeeds, never replay the migration.
func beginMigration(ctx context.Context, db *sql.DB, write bool, wait time.Duration) (*sql.Tx, error) {
	if !write {
		return db.BeginTx(ctx, nil)
	}
	// run owns this single-connection pool for the duration of one command.
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=5"); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err == nil {
			// Preserve SQLite's normal five-second wait for reads and commit.
			if _, err = tx.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
				_ = tx.Rollback()
				return nil, err
			}
			return tx, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var sqliteErr sqlite3.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrBusy {
			return nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("writer reservation timed out after %s: %w", wait, err)
		}
		// Desynchronize competing CLI processes without a busy loop.
		delay := min(remaining, time.Millisecond+rand.N(3*time.Millisecond))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func connection(target, op string) (string, error) {
	if target == "" || target == ":memory:" || strings.HasPrefix(target, "file:") {
		return "", errors.New("supply a SQLite file path")
	}
	path, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err == nil && !info.Mode().IsRegular() {
		return "", errors.New("SQLite target must be a regular file")
	}
	if os.IsNotExist(err) && op != "apply" {
		if op == "retire" {
			return "", errors.New("no database for retirement")
		}
		if op == "rollback" {
			return "", errors.New("no database to roll back")
		}
		// Inspect an in-memory empty schema, leaving the requested path untouched.
		return ":memory:", nil
	}
	q := url.Values{"mode": {"ro"}, "_foreign_keys": {"on"}, "_busy_timeout": {"5000"}}
	if op == "apply" || op == "rollback" || op == "retire" {
		q.Set("mode", "rw")
		if op == "apply" && os.IsNotExist(err) {
			q.Set("mode", "rwc")
		}
		q.Set("_txlock", "immediate")
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}).String(), nil
}

func checkReferences(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return errors.New("foreign key validation failed")
	}
	return rows.Err()
}

func undo(ctx context.Context, tx *sql.Tx, live catalog, out io.Writer) error {
	if !live.journal {
		return errors.New("no migration to roll back")
	}
	var id int64
	var before, after, payload string
	err := tx.QueryRowContext(ctx, "SELECT id,before_hash,after_hash,changes FROM _fusion_history ORDER BY id DESC LIMIT 1").Scan(&id, &before, &after, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("no migration to roll back")
	}
	if err != nil {
		return err
	}
	if err := report.CheckRevision(ctx, id); err != nil {
		return err
	}
	if live.hash != after {
		return errors.New("schema changed since migration. Rollback refused")
	}
	var steps []step
	if json.Unmarshal([]byte(payload), &steps) != nil || len(steps) == 0 {
		return errors.New("invalid migration history")
	}
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		if !allowed(s.Table) || (s.Kind != "table" && !allowed(s.Name)) {
			return errors.New("invalid object in migration history")
		}
		var statement, check string
		switch s.Kind {
		case "table":
			statement = "DROP TABLE " + quote(s.Table)
			check = "SELECT EXISTS(SELECT 1 FROM " + quote(s.Table) + ")"
		case "column":
			statement = "ALTER TABLE " + quote(s.Table) + " DROP COLUMN " + quote(s.Name)
			check = "SELECT EXISTS(SELECT 1 FROM " + quote(s.Table) + " WHERE " + quote(s.Name) + " IS NOT NULL)"
		case "retire", "retire index":
			return errors.New("retirement requires restoring its archive to a new database. In-place rollback refused")
		case "rename":
			if !allowed(s.From) {
				return errors.New("invalid source column in migration history")
			}
			statement = renameColumn(s.Table, s.Name, s.From)
		case "index":
			statement = "DROP INDEX " + quote(s.Name)
		default:
			return errors.New("unknown operation in migration history")
		}
		if check != "" {
			var hasData bool
			if err := tx.QueryRowContext(ctx, check).Scan(&hasData); err != nil {
				return err
			}
			if hasData {
				return fmt.Errorf("%w in %s", ErrDataLoss, s.Table)
			}
		}
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	restored, err := inspect(ctx, tx)
	if err != nil {
		return err
	}
	if restored.hash != before {
		return errors.New("rollback verification failed")
	}
	if err := checkReferences(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM _fusion_history WHERE id=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintf(out, "Rolled back migration %d\n", id)
	return nil
}

func renameColumn(table, old, next string) string {
	return "ALTER TABLE " + quote(table) + " RENAME COLUMN " + quote(old) + " TO " + quote(next)
}
