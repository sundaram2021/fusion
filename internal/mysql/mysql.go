// Package mysql plans and applies schema changes on MySQL and MariaDB.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"github.com/sundaram2021/fusionDB/internal/report"
)

var (
	ErrDrift   = errors.New("schema drift detected")
	identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

// Parse the URL into a driver Config. Do not translate user input to a DSN or
// permit driver options such as multiStatements and allowAllFiles.
func connect(target string) (*sql.DB, error) {
	bad := errors.New("expected mysql://user@host:port/database with optional ?tls=true")
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "mysql" || u.Hostname() == "" || u.User.Username() == "" ||
		len(u.Path) < 2 || !identifier.MatchString(u.Path[1:]) || u.Fragment != "" || (u.RawQuery != "" && u.RawQuery != "tls=true") {
		return nil, bad
	}
	port := u.Port()
	if port == "" {
		port = "3306"
	}
	cfg := driver.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(u.Hostname(), port)
	cfg.User = u.User.Username()
	cfg.Passwd, _ = u.User.Password()
	cfg.DBName = u.Path[1:]
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 30 * time.Minute
	cfg.WriteTimeout = 30 * time.Second
	if u.RawQuery == "tls=true" {
		cfg.TLSConfig = "true"
	}
	connector, err := driver.NewConnector(cfg)
	if err != nil {
		return nil, bad
	}
	return sql.OpenDB(connector), nil
}

func dbError(err error) error {
	var e *driver.MySQLError
	if errors.As(err, &e) {
		return fmt.Errorf("MySQL error %d", e.Number)
	}
	return errors.New("MySQL operation failed, check connectivity and permissions")
}

// Run pins one connection for the entire command. Session locks are released
// when this private database handle and connection close, including on error.
func Run(ctx context.Context, operation string, data []byte, target string, yes bool, out io.Writer) error {
	write := operation == "apply" || operation == "rollback"
	if !write && operation != "plan" && operation != "diff" && operation != "drift" && operation != "history" {
		return errors.New("unknown MySQL operation")
	}
	if write && !yes {
		return errors.New("write requires --yes")
	}
	var want schema
	var err error
	if operation != "rollback" && operation != "history" {
		want, err = desired(data)
		if err != nil {
			return err
		}
	}
	db, err := connect(target)
	if err != nil {
		return err
	}
	defer db.Close()
	timeout := 60 * time.Second
	if report.Online(ctx) {
		if operation != "plan" && (operation != "apply" || !report.Approved(ctx)) {
			return errors.New("online writes require a reviewed plan")
		}
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return dbError(err)
	}
	defer conn.Close()
	if write {
		var dbname string
		var caseMode int
		var readOnly bool
		if err := conn.QueryRowContext(ctx, "SELECT DATABASE(), @@lower_case_table_names, @@global.read_only").Scan(&dbname, &caseMode, &readOnly); err != nil {
			return dbError(err)
		}
		if readOnly {
			return errors.New("MySQL target is read-only. Confirm the promoted primary and review a new plan")
		}
		switch strings.ToLower(dbname) {
		case "mysql", "sys", "performance_schema", "information_schema":
			return errors.New("choose a dedicated application database")
		}
		if caseMode != 0 {
			for name := range want {
				if strings.ToLower(name) != name {
					return errors.New("use lowercase table names on this MySQL server")
				}
			}
		}
		var acquired bool
		err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(SHA2(CONCAT('fusion:',DATABASE()),256),5)").Scan(&acquired)
		if err != nil {
			return dbError(err)
		}
		if !acquired {
			return errors.New("another Fusion migration is running")
		}
		if _, err := conn.ExecContext(ctx, "SET SESSION lock_wait_timeout=5, SESSION autocommit=1"); err != nil {
			return dbError(err)
		}
	}
	live, err := inspect(ctx, conn)
	if err != nil {
		return err
	}
	last, err := latest(ctx, conn)
	if err != nil {
		return err
	}
	if operation == "history" {
		if last == nil {
			return report.History(out, nil)
		}
		return history(ctx, conn, out)
	}
	if operation == "rollback" {
		return rollback(ctx, conn, last, live, out)
	}
	steps, blocked := plan(live, want)
	rename, previous, err := manifest.Previous(data)
	if err != nil {
		return err
	}
	var changeName *manifest.Rename
	if rename != nil && len(live) > 0 && len(steps)+len(blocked) > 0 {
		old, err := desired(previous)
		if err != nil {
			return errors.New("invalid pre-rename schema")
		}
		if !reflect.DeepEqual(live, old) {
			steps = nil
			blocked = []string{"rename requires the exact previous schema, apply other changes separately"}
		} else {
			steps = []change{{rename.Table, renameColumn(rename.Table, rename.From, rename.To)}}
			blocked = nil
			changeName = rename
		}
	}
	if report.Online(ctx) {
		for i, step := range steps {
			if live[step.table] == nil || changeName != nil || !reflect.DeepEqual(live[step.table].Foreign, want[step.table].Foreign) {
				blocked = append(blocked, "online mode requires only column or index additions on existing tables")
				break
			}
			steps[i].sql += ", ALGORITHM=INPLACE, LOCK=NONE"
		}
	}
	for _, step := range steps {
		switch {
		case changeName != nil:
			report.Add(out, "rename column", rename.Table+"."+rename.From+" to "+rename.To)
		case live[step.table] == nil:
			report.Add(out, "create table", step.table)
		default:
			for _, name := range sorted(want[step.table].Foreign) {
				if _, ok := live[step.table].Foreign[name]; !ok {
					report.Add(out, "add foreign key", step.table+"."+name)
				}
			}
			for _, name := range want[step.table].ColumnOrder {
				if _, ok := live[step.table].Columns[name]; !ok {
					report.Add(out, "add column", step.table+"."+name)
				}
			}
			for _, name := range sorted(want[step.table].Indexes) {
				if _, ok := live[step.table].Indexes[name]; !ok {
					report.Add(out, "create index", step.table+"."+name)
				}
			}
		}
		fmt.Fprintln(out, step.sql+";")
	}
	for _, reason := range blocked {
		report.Block(out, reason)
		fmt.Fprintln(out, "BLOCKED:", reason)
	}
	pending := last != nil && last.Status != "applied"
	var reviewState any = live
	resume := false
	if pending {
		if last.Online && report.Online(ctx) && last.Status == "applying" && reflect.DeepEqual(last.After, want) {
			if _, err := last.progress(live); err != nil {
				return err
			}
			resume = true
			reviewState = []any{"resume", last.ID, live}
		}
		if !write && !resume {
			report.Block(out, "unfinished MySQL revision")
		}
		fmt.Fprintf(out, "Unfinished MySQL revision %d (%s).\n", last.ID, last.Status)
	}
	if err := report.Review(ctx, out, operation, "mysql", target, data, reviewState, len(blocked) > 0 || (pending && !resume)); err != nil {
		return err
	}
	if len(steps)+len(blocked) == 0 && !pending {
		fmt.Fprintln(out, "No changes.")
		return nil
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
	if pending {
		if last.Online != report.Online(ctx) || last.Status != "applying" || !reflect.DeepEqual(last.After, want) {
			return errors.New("finish the previous MySQL migration with the original manifest or roll it back")
		}
		if len(steps) > 0 && !reflect.DeepEqual(last.Rename, changeName) {
			return errors.New("use the original column rename when resuming the migration")
		}
		if _, err := last.progress(live); err != nil {
			return err
		}
	} else {
		last, err = start(ctx, conn, live, want, changeName)
		if err != nil {
			return err
		}
	}
	for _, step := range steps {
		// Always regenerate SQL from the validated manifest. Journal contents
		// are used only to verify that the database is in a known state.
		if _, err := conn.ExecContext(ctx, step.sql); err != nil {
			return fmt.Errorf("%w on %s, review the partial revision and retry or roll back", dbError(err), q(step.table))
		}
	}
	after, err := inspect(ctx, conn)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(after, want) {
		return errDiverged
	}
	if _, err := conn.ExecContext(ctx, "UPDATE "+journal+" SET phase='applied' WHERE id=?", last.ID); err != nil {
		return dbError(err)
	}
	fmt.Fprintf(out, "Applied revision %d. Tables changed in this run: %d.\n", last.ID, len(steps))
	return nil
}

func renameColumn(table, old, next string) string {
	return "ALTER TABLE " + q(table) + " RENAME COLUMN " + q(old) + " TO " + q(next)
}
