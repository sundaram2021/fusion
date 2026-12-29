package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/sundaram2021/fusionDB/internal/manifest"
	"github.com/sundaram2021/fusionDB/internal/report"
)

type revision struct {
	ID            int64  `json:"-"`
	Status        string `json:"-"`
	Before, After schema
	Online        bool             `json:",omitempty"`
	Rename        *manifest.Rename `json:",omitempty"`
}

func latest(ctx context.Context, c *sql.Conn) (*revision, error) {
	var valid bool
	err := c.QueryRowContext(ctx, `SELECT ENGINE='InnoDB' AND TABLE_COMMENT='Fusion MySQL journal v1'
		FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?`, journal).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, dbError(err)
	}
	if !valid {
		return nil, errors.New("reserved MySQL journal table already in use")
	}
	var r revision
	var raw []byte
	err = c.QueryRowContext(ctx, "SELECT id, phase, snapshot FROM "+journal+" ORDER BY id DESC LIMIT 1").Scan(&r.ID, &r.Status, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, dbError(err)
	}
	if json.Unmarshal(raw, &r) != nil || r.Before == nil || len(r.After) == 0 {
		return nil, errors.New("invalid MySQL revision")
	}
	return &r, nil
}

func start(ctx context.Context, c *sql.Conn, before, after schema, rename *manifest.Rename) (*revision, error) {
	_, err := c.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+journal+` (
		id BIGINT AUTO_INCREMENT PRIMARY KEY, phase VARCHAR(12) NOT NULL,
		snapshot LONGTEXT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='Fusion MySQL journal v1'`)
	if err != nil {
		return nil, dbError(err)
	}
	r := &revision{Status: "applying", Online: report.Online(ctx), Before: before, After: after, Rename: rename}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	result, err := c.ExecContext(ctx, "INSERT INTO "+journal+" (phase,snapshot) VALUES ('applying',?)", raw)
	if err != nil {
		return nil, dbError(err)
	}
	r.ID, err = result.LastInsertId()
	return r, err
}

// MySQL commits DDL individually. Recover a lost connection before or after
// any statement by accepting only a prefix of the expected table changes.
func (r *revision) progress(live schema) ([]string, error) {
	if r.Status == "applied" && !reflect.DeepEqual(live, r.After) {
		return nil, errDiverged
	}
	if r.Status != "applied" && r.Status != "applying" && r.Status != "reverting" {
		return nil, errDiverged
	}
	trial := schema{}
	for n, t := range r.Before {
		trial[n] = t
	}
	done := []string{}
	incomplete := false
	order, err := ordered(r.After)
	if err != nil {
		return nil, errDiverged
	}
	for _, n := range order {
		if !identifier.MatchString(n) || strings.EqualFold(n, journal) || r.After[n] == nil {
			return nil, errDiverged
		}
		if reflect.DeepEqual(r.Before[n], r.After[n]) {
			continue
		}
		if !reflect.DeepEqual(live[n], r.After[n]) {
			incomplete = true
			continue
		}
		if incomplete {
			return nil, errDiverged
		}
		trial[n] = r.After[n]
		done = append(done, n)
	}
	if !reflect.DeepEqual(trial, live) {
		return nil, errDiverged
	}
	return done, nil
}

func rollback(ctx context.Context, c *sql.Conn, r *revision, live schema, out io.Writer) error {
	if r == nil {
		return errors.New("no MySQL revision to roll back")
	}
	if err := report.CheckRevision(ctx, r.ID); err != nil {
		return err
	}
	done, err := r.progress(live)
	if err != nil {
		return err
	}
	// Block concurrent inserts before the first data check. All affected
	// tables must pass before any destructive DDL runs.
	if len(done) > 0 {
		locks := []string{journal + " WRITE"}
		for _, n := range done {
			locks = append(locks, q(n)+" WRITE")
		}
		if _, err := c.ExecContext(ctx, "LOCK TABLES "+strings.Join(locks, ", ")); err != nil {
			return dbError(err)
		}
		locked, err := inspect(ctx, c)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(locked, live) {
			return errDiverged
		}
	}
	var undo []string
	for i := len(done) - 1; i >= 0; i-- {
		n := done[i]
		old := r.Before[n]
		if r.Rename != nil {
			change := r.Rename
			if !change.Valid() || change.Table != n || old == nil || len(done) != 1 || old.Columns[change.From].Type == "" || live[n].Columns[change.To].Type == "" {
				return errDiverged
			}
			undo = append(undo, renameColumn(n, change.To, change.From))
			continue
		}
		check := "SELECT EXISTS (SELECT 1 FROM " + q(n)
		ddl := "DROP TABLE " + q(n)
		if old != nil {
			var drops, conditions []string
			for _, name := range sorted(live[n].Foreign) {
				if _, ok := old.Foreign[name]; !ok {
					drops = append(drops, "DROP FOREIGN KEY "+q(name))
				}
			}
			for _, name := range sorted(live[n].Indexes) {
				if _, ok := old.Indexes[name]; !ok {
					drops = append(drops, "DROP INDEX "+q(name))
				}
			}
			for _, name := range live[n].ColumnOrder {
				if _, ok := old.Columns[name]; !ok {
					drops = append(drops, "DROP COLUMN "+q(name))
					conditions = append(conditions, q(name)+" IS NOT NULL")
				}
			}
			if len(drops) == 0 {
				return errDiverged
			}
			ddl = "ALTER TABLE " + q(n) + " " + strings.Join(drops, ", ")
			if len(conditions) == 0 {
				check = ""
			} else {
				check += " WHERE " + strings.Join(conditions, " OR ")
			}
		}
		if check != "" {
			var populated bool
			if err := c.QueryRowContext(ctx, check+")").Scan(&populated); err != nil {
				return dbError(err)
			}
			if populated {
				return fmt.Errorf("rollback would discard data in %s", q(n))
			}
		}
		undo = append(undo, ddl)
	}
	if _, err := c.ExecContext(ctx, "UPDATE "+journal+" SET phase='reverting' WHERE id=?", r.ID); err != nil {
		return dbError(err)
	}
	for _, ddl := range undo {
		if _, err := c.ExecContext(ctx, ddl); err != nil {
			return dbError(err)
		}
	}
	restored, err := inspect(ctx, c)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(restored, r.Before) {
		return errDiverged
	}
	if _, err := c.ExecContext(ctx, "DELETE FROM "+journal+" WHERE id=?", r.ID); err != nil {
		return dbError(err)
	}
	fmt.Fprintf(out, "Rolled back revision %d.\n", r.ID)
	return nil
}

func history(ctx context.Context, c *sql.Conn, out io.Writer) error {
	var entries []report.Revision
	err := rows(ctx, c, "SELECT id,phase,snapshot FROM "+journal+" ORDER BY id DESC LIMIT 50", func(row *sql.Rows) error {
		var entry report.Revision
		var raw []byte
		if err := row.Scan(&entry.ID, &entry.State, &raw); err != nil {
			return dbError(err)
		}
		var rev revision
		if json.Unmarshal(raw, &rev) != nil || rev.Before == nil || len(rev.After) == 0 {
			return errDiverged
		}
		switch entry.State {
		case "applying", "applied", "reverting":
		default:
			return errDiverged
		}
		for n, t := range rev.After {
			if !reflect.DeepEqual(t, rev.Before[n]) {
				entry.Steps++
			}
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return err
	}
	return report.History(out, entries)
}
