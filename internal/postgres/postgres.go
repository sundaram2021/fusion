// Package postgres plans transactional, additive migrations of the public schema.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/lib/pq"
)

var (
	ErrDrift   = errors.New("schema drift detected")
	errChanged = errors.New("PostgreSQL schema changed, review the plan again")
)

// Driver errors can quote passwords, connection strings and failing row values.
// Expose only the SQLSTATE, including for malformed URLs and rejected logins.
func dbError(err error) error {
	var e *pq.Error
	if errors.As(err, &e) {
		return fmt.Errorf("PostgreSQL operation failed (%s, %s)", e.Code, e.Code.Name())
	}
	return errors.New("PostgreSQL operation failed, check the connection and permissions")
}

// Changes contain unexported forward SQL. Only the validated names and
// catalog snapshots are serialized, never executable rollback instructions.
type revision struct {
	Prior, After schema
	Added        []change
}

// Run accepts a validated manifest. Rollback reads the latest revision instead.
func Run(ctx context.Context, operation string, data []byte, target string, yes bool, out io.Writer) error {
	write := operation == "apply" || operation == "rollback"
	if !write && operation != "plan" && operation != "diff" && operation != "drift" {
		return errors.New("unknown PostgreSQL operation")
	}
	if write && !yes {
		return errors.New("review the plan and pass --yes to write changes")
	}
	var want schema
	var err error
	if operation != "rollback" {
		want, err = desired(data)
		if err != nil {
			return err
		}
	}
	if !strings.HasPrefix(target, "postgres://") && !strings.HasPrefix(target, "postgresql://") {
		return errors.New("expected PostgreSQL URL")
	}
	db, err := sql.Open("postgres", target)
	if err != nil {
		return dbError(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	opts := &sql.TxOptions{ReadOnly: !write, Isolation: sql.LevelRepeatableRead}
	if write {
		opts.Isolation = sql.LevelReadCommitted
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return dbError(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog; SET LOCAL row_security = off; SET LOCAL lock_timeout = '5s'`); err != nil {
		return dbError(err)
	}
	if write {
		var locked bool
		if err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(174273, 837471)`).Scan(&locked); err != nil {
			return dbError(err)
		}
		if !locked {
			return errors.New("another Fusion migration is running")
		}
	}
	live, err := inspect(ctx, tx)
	if err != nil {
		return dbError(err)
	}
	if operation == "rollback" {
		return rollback(ctx, tx, live, out)
	}
	changes, blocked := plan(live, want)
	if len(changes)+len(blocked) == 0 {
		fmt.Fprintln(out, "No changes.")
		return nil
	}
	for _, c := range changes {
		fmt.Fprintln(out, c.sql+";")
	}
	for _, reason := range blocked {
		fmt.Fprintln(out, "BLOCKED:", reason)
	}
	if operation == "drift" {
		return ErrDrift
	}
	if !write {
		return nil
	}
	if len(blocked) > 0 {
		return errors.New("resolve incompatible changes before applying")
	}
	if err := journal(ctx, tx, true); err != nil {
		return err
	}
	for _, c := range changes {
		if _, err := tx.ExecContext(ctx, c.sql); err != nil {
			return dbError(err)
		}
	}
	after, err := inspect(ctx, tx)
	if err != nil {
		return dbError(err)
	}
	if pending, conflicts := plan(after, want); len(pending)+len(conflicts) != 0 {
		return errChanged
	}
	record, err := json.Marshal(revision{Prior: live, After: after, Added: changes})
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO fusion_meta.revisions (record) VALUES ($1)`, string(record)); err != nil {
		return dbError(err)
	}
	if err = tx.Commit(); err != nil {
		return dbError(err)
	}
	fmt.Fprintf(out, "Applied %d change(s).\n", len(changes))
	return nil
}

func journal(ctx context.Context, tx *sql.Tx, create bool) error {
	var present, owned bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_namespace WHERE nspname='fusion_meta'),
		EXISTS (SELECT FROM pg_namespace n JOIN pg_class c ON n.oid=c.relnamespace
		WHERE n.nspname='fusion_meta' AND c.relname='revisions' AND c.relkind='r'
		AND n.nspowner=current_user::regrole AND c.relowner=n.nspowner)`).Scan(&present, &owned)
	if err != nil {
		return dbError(err)
	}
	if present {
		if !owned {
			return errors.New("reserved fusion_meta schema or migration owner mismatch")
		}
		return nil
	}
	if !create {
		return errors.New("no PostgreSQL migration to roll back")
	}
	_, err = tx.ExecContext(ctx, `CREATE SCHEMA fusion_meta;
	CREATE TABLE fusion_meta.revisions (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		record text NOT NULL)`)
	if err != nil {
		return dbError(err)
	}
	return nil
}

func rollback(ctx context.Context, tx *sql.Tx, live schema, out io.Writer) error {
	if err := journal(ctx, tx, false); err != nil {
		return err
	}
	var id int64
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT id,record FROM fusion_meta.revisions ORDER BY id DESC LIMIT 1 FOR UPDATE`).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("no PostgreSQL migration to roll back")
	}
	if err != nil {
		return dbError(err)
	}
	var rev revision
	if json.Unmarshal(raw, &rev) != nil || len(rev.Added) == 0 || !reflect.DeepEqual(live, rev.After) {
		return errChanged
	}
	// Lock before checking for data. A concurrent insert cannot slip between
	// this check and the DDL. No CASCADE and no SQL from migration history.
	for _, c := range rev.Added {
		if !identifier.MatchString(c.Table) || live[c.Table] == nil {
			return errChanged
		}
		if _, err := tx.ExecContext(ctx, "LOCK TABLE ONLY "+relation(c.Table)+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return dbError(err)
		}
	}
	locked, err := inspect(ctx, tx)
	if err != nil {
		return dbError(err)
	}
	if !reflect.DeepEqual(locked, rev.After) {
		return errChanged
	}
	for i := len(rev.Added) - 1; i >= 0; i-- {
		c := rev.Added[i]
		table := relation(c.Table)
		var ddl string
		if c.Index != "" {
			if !identifier.MatchString(c.Index) || live[c.Table].Indexes[c.Index].OID == 0 {
				return errChanged
			}
			ddl = "DROP INDEX " + relation(c.Index)
		} else {
			query := "SELECT EXISTS (SELECT FROM ONLY " + table
			ddl = "DROP TABLE " + table
			if c.Column != "" {
				if !identifier.MatchString(c.Column) || live[c.Table].Columns[c.Column].Number == 0 {
					return errChanged
				}
				query += " WHERE " + quote(c.Column) + " IS NOT NULL"
				ddl = "ALTER TABLE " + table + " DROP COLUMN " + quote(c.Column)
			}
			var data bool
			if err := tx.QueryRowContext(ctx, query+")").Scan(&data); err != nil {
				return dbError(err)
			}
			if data {
				return errors.New("rollback would discard data in " + table)
			}
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return dbError(err)
		}
	}
	restored, err := inspect(ctx, tx)
	if err != nil {
		return dbError(err)
	}
	if !reflect.DeepEqual(restored, rev.Prior) {
		return errChanged
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM fusion_meta.revisions WHERE id=$1", id); err != nil {
		return dbError(err)
	}
	if err := tx.Commit(); err != nil {
		return dbError(err)
	}
	fmt.Fprintf(out, "Rolled back revision %d.\n", id)
	return nil
}
