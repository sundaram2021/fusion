package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Snapshot backs up or restores a database to a new path. A normal file copy
// can silently lose commits that are still in the WAL. Use SQLite's pager.
func Snapshot(ctx context.Context, source, destination string) error {
	return snapshot(ctx, source, destination, "")
}

func snapshot(ctx context.Context, source, destination, expectedHash string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if source == "" || destination == "" || strings.Contains(source, "://") || strings.Contains(destination, "://") || destination == ":memory:" || strings.HasPrefix(destination, "file:") {
		return errors.New("use local SQLite file paths")
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if strings.HasSuffix(strings.ToLower(destination), suffix) {
			return errors.New("destination cannot be a SQLite sidecar path")
		}
	}
	info, err := os.Stat(source)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("source must be an existing nonempty SQLite file")
	}
	if err := unused(destination); err != nil {
		return err
	}
	from, err := connection(source, "backup")
	if err != nil {
		return err
	}
	if from == ":memory:" {
		return errors.New("missing SQLite source")
	}
	dir := filepath.Dir(destination)
	tmp, err := os.CreateTemp(dir, ".fusion-backup-*")
	if err != nil {
		return err
	}
	path := tmp.Name()
	defer os.Remove(path)
	if err := tmp.Close(); err != nil {
		return err
	}
	to, err := connection(path, "apply")
	if err != nil {
		return err
	}
	if err := copyDB(ctx, from, to, expectedHash); err != nil {
		return fmt.Errorf("SQLite snapshot: %w", err)
	}
	// Publish only after both connections have closed. A hard link cannot
	// replace a file created by another process while we copied the database.
	if err := unused(destination); err != nil {
		return err
	}
	if err := os.Link(path, destination); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func unused(path string) error {
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); !os.IsNotExist(err) {
			return errors.New("choose a new database path without existing files or SQLite sidecars")
		}
	}
	return nil
}

func copyDB(ctx context.Context, from, to, expectedHash string) error {
	src, err := sql.Open("sqlite3", from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := sql.Open("sqlite3", to)
	if err != nil {
		return err
	}
	defer dst.Close()
	reader, err := src.Conn(ctx)
	if err != nil {
		return err
	}
	defer reader.Close()
	writer, err := dst.Conn(ctx)
	if err != nil {
		return err
	}
	defer writer.Close()
	// Hold a consistent read snapshot even if the source keeps receiving writes.
	view, err := reader.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer view.Rollback()
	var n int
	if err := view.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
		return err
	}
	if _, err := writer.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return err
	}
	err = reader.Raw(func(src any) error {
		return writer.Raw(func(dst any) error {
			backup, err := dst.(*sqlite3.SQLiteConn).Backup("main", src.(*sqlite3.SQLiteConn), "main")
			if err != nil {
				return err
			}
			for {
				if err := ctx.Err(); err != nil {
					backup.Close()
					return err
				}
				before := backup.Remaining()
				done, err := backup.Step(256)
				if err != nil {
					backup.Close()
					return err
				}
				if done {
					return backup.Finish()
				}
				if backup.Remaining() == before {
					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	})
	if err != nil {
		return err
	}
	var mode string
	if err := writer.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return errors.New("snapshot is not self-contained")
	}
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var result string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("snapshot failed integrity check")
	}
	if err := checkReferences(ctx, tx); err != nil {
		return err
	}
	if expectedHash != "" {
		catalog, err := inspect(ctx, tx)
		if err != nil {
			return err
		}
		if catalog.hash != expectedHash {
			return errors.New("archive differs from the reviewed schema")
		}
	}
	return tx.Commit()
}
