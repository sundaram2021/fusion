package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"

	"github.com/sundaram2021/fusionDB/internal/report"
)

var errPending = errors.New("pending online build: use the same manifest and --online to resume, or inspect history before rollback")

// Carry intent across the transaction boundary required by CONCURRENTLY.
// A random staging name distinguishes our build from an unrelated final index.
func pendingBuild(ctx context.Context, tx *sql.Tx) (int64, revision, error) {
	var r revision
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_namespace WHERE nspname='fusion_meta')").Scan(&exists); err != nil {
		return 0, r, dbError(err)
	}
	if !exists {
		return 0, r, nil
	}
	if err := journal(ctx, tx, false); err != nil {
		return 0, r, err
	}
	var id int64
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT id,record FROM fusion_meta.revisions ORDER BY id DESC LIMIT 1").Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, r, nil
	}
	if err != nil {
		return 0, r, dbError(err)
	}
	if json.Unmarshal(raw, &r) != nil || len(r.Added) == 0 {
		return 0, r, errChanged
	}
	if r.Stage == "" {
		return 0, revision{}, nil
	}
	if len(r.Added) != 1 || r.Prior == nil || !strings.HasPrefix(r.Stage, "fusion_build_") || !identifier.MatchString(r.Stage) {
		return 0, r, errChanged
	}
	return id, r, nil
}

var generatedStage = regexp.MustCompile(`^fusion_build_[0-9a-f]{24}$`)

type stageState int

const (
	absent stageState = iota
	complete
	invalid
)

func staged(live schema, r revision, want schema) (stageState, error) {
	c := r.Added[0]
	if live[c.Table] == nil || want[c.Table] == nil || r.Prior[c.Table] == nil {
		return absent, errChanged
	}
	idx, ok := live[c.Table].Indexes[r.Stage]
	if !ok {
		if !reflect.DeepEqual(live, r.Prior) {
			return absent, errChanged
		}
		return absent, nil
	}
	delete(live[c.Table].Indexes, r.Stage)
	defer func() { live[c.Table].Indexes[r.Stage] = idx }()
	candidate := idx
	candidate.OID = 0
	candidate.Invalid = false
	if !reflect.DeepEqual(live, r.Prior) || !reflect.DeepEqual(candidate, want[c.Table].Indexes[c.Index]) {
		return absent, fmt.Errorf("inspect staging index %s before retrying: %w", quote(r.Stage), errChanged)
	}
	if idx.Invalid {
		// Limit cleanup to a generated, non-unique artifact of this intent.
		if idx.Unique || idx.OID <= 0 || !generatedStage.MatchString(r.Stage) || r.Stage == c.Index {
			return absent, errChanged
		}
		return invalid, nil
	}
	return complete, nil
}

// The connection holds the same advisory lock as transactional migrations,
// including while no transaction is open. Only one plain index per revision.
func onlineIndex(ctx context.Context, conn *sql.Conn, tx *sql.Tx, live, want schema, op, target string, data []byte, out io.Writer, id int64, r revision) error {
	prior := live
	if id != 0 {
		prior = r.Prior
	}
	steps, blocked := plan(prior, want)
	if len(steps) > 1 || (len(steps) == 1 && (steps[0].Index == "" || want[steps[0].Table].Indexes[steps[0].Index].Unique)) {
		blocked = append(blocked, "online mode requires one non-unique index on an existing table")
	}
	if id != 0 && (len(steps) != 1 || steps[0].Table != r.Added[0].Table || steps[0].Index != r.Added[0].Index || r.Manifest != manifestID(data)) {
		return errPending
	}
	for _, reason := range blocked {
		report.Block(out, reason)
		fmt.Fprintln(out, "BLOCKED:", reason)
	}
	stage := absent
	if id != 0 {
		var err error
		stage, err = staged(live, r, want)
		if err != nil {
			return err
		}
	}
	var approval any = prior
	if len(blocked) == 0 && stage == invalid {
		// Bind a fresh approval to the exact invalid index OID, original
		// snapshot and pending revision. A pre-failure plan cannot drop it.
		approval = []any{"replace-invalid-v1", id, prior, live}
		report.Add(out, "replace invalid staging index", r.Stage)
		fmt.Fprintln(out, "DROP INDEX CONCURRENTLY "+relation(r.Stage)+";")
	}
	if len(blocked) == 0 && len(steps) == 1 {
		c := steps[0]
		report.Add(out, "create index concurrently", c.Table+"."+c.Index)
		fmt.Fprintln(out, strings.Replace(c.sql, "CREATE INDEX ", "CREATE INDEX CONCURRENTLY ", 1)+";")
	}
	if err := report.Review(ctx, out, op, "postgresql", target, data, approval, len(blocked) > 0); err != nil {
		return err
	}
	if op == "plan" {
		return nil
	}
	if len(blocked) > 0 {
		return errors.New("online plan blocked")
	}
	if len(steps) == 0 {
		fmt.Fprintln(out, "No changes.")
		return nil
	}
	c := steps[0]
	if id == 0 {
		if err := journal(ctx, tx, true); err != nil {
			return err
		}
		var nonce [12]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		r = revision{Prior: prior, Added: steps, Manifest: manifestID(data), Stage: fmt.Sprintf("fusion_build_%x", nonce)}
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "INSERT INTO fusion_meta.revisions (record) VALUES ($1) RETURNING id", string(raw)).Scan(&id); err != nil {
			return dbError(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return dbError(err)
	}
	if stage == invalid {
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY "+relation(r.Stage)); err != nil {
			return fmt.Errorf("could not remove invalid staging index, inspect history and re-plan: %w", dbError(err))
		}
	}
	if stage != complete {
		ddl := strings.Replace(c.sql, "CREATE INDEX "+quote(c.Index), "CREATE INDEX CONCURRENTLY "+quote(r.Stage), 1)
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("pending build %s, inspect before retry: %w", quote(r.Stage), dbError(err))
		}
	}
	// Rename, verify and finalize together. A failed commit leaves the
	// staging name intact and the exact same approved command can resume.
	finish, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return dbError(err)
	}
	defer finish.Rollback()
	if _, err = finish.ExecContext(ctx, "LOCK TABLE "+relation(c.Table)+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		return dbError(err)
	}
	state, err := inspect(ctx, finish)
	if err != nil {
		return dbError(err)
	}
	if ok, err := staged(state, r, want); err != nil {
		return err
	} else if ok != complete {
		return errChanged
	}
	if _, err = finish.ExecContext(ctx, "ALTER INDEX "+relation(r.Stage)+" RENAME TO "+quote(c.Index)); err != nil {
		return dbError(err)
	}
	after, err := inspect(ctx, finish)
	if err != nil {
		return dbError(err)
	}
	if todo, conflicts := plan(after, want); len(todo)+len(conflicts) != 0 {
		return errChanged
	}
	raw, err := json.Marshal(revision{Prior: prior, After: after, Added: steps})
	if err != nil {
		return err
	}
	res, err := finish.ExecContext(ctx, "UPDATE fusion_meta.revisions SET record=$1 WHERE id=$2", string(raw), id)
	if err != nil {
		return dbError(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errChanged
	}
	if err := finish.Commit(); err != nil {
		return dbError(err)
	}
	fmt.Fprintf(out, "Online index verified. Applied revision %d.\n", id)
	return nil
}

func manifestID(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
