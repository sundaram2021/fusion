package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sundaram2021/fusionDB/internal/report"
)

func invoke(t *testing.T, op string, ok bool, args ...string) (report.Result, error) {
	t.Helper()
	c := migrationCmd(op, "test")
	switch op {
	case "backup", "restore":
		c = snapshotCmd(op)
	case "backfill":
		c = backfillCmd()
	}
	c.SilenceErrors = true
	var buf bytes.Buffer
	c.SetOut(&buf)
	c.SetArgs(append(args, "--json"))
	err := c.Execute()
	var r report.Result
	if json.Unmarshal(buf.Bytes(), &r) != nil || r.Operation != op || (err == nil) != ok || (ok && r.Status != "ok") {
		t.Fatalf("%s %v: %s, %v", op, args, buf.String(), err)
	}
	return r, err
}

const v1 = "../examples/shop.yaml"
const v2 = "../examples/shop-v2.yaml"

func TestReviewedApplyAndCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shop.db")
	t.Setenv("FUSION_DB", path)
	r, _ := invoke(t, "plan", true, "-f", v1, "--check")
	if len(r.PlanID) != 64 {
		t.Fatal(r)
	}
	invoke(t, "apply", false, "-f", v1, "--yes", "--expect-plan", "")
	invoke(t, "apply", false, "-f", v2, "--yes", "--expect-plan", r.PlanID)
	invoke(t, "apply", false, "-f", v1, "--yes", "--expect-plan", r.PlanID, "--db", filepath.Join(dir, "other.db"))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unapproved creation")
	}
	invoke(t, "apply", true, "-f", v1, "--yes", "--expect-plan", r.PlanID)
	if _, err := invoke(t, "apply", false, "-f", v1, "--yes", "--expect-plan", r.PlanID); !errors.Is(err, report.ErrStale) {
		t.Fatal(err)
	}
	invoke(t, "apply", true, "-f", v2, "--yes")
	blocked, err := invoke(t, "plan", false, "-f", v1, "--check")
	if !errors.Is(err, report.ErrBlocked) || blocked.Status != "blocked" || blocked.PlanID != "" || len(blocked.Blocked) == 0 {
		t.Fatal(blocked, err)
	}
	invoke(t, "rollback", false, "--yes", "--expect-revision", "0")
	if _, err := invoke(t, "rollback", false, "--yes", "--expect-revision", "1"); !errors.Is(err, report.ErrRevision) {
		t.Fatal(err)
	}
	invoke(t, "drift", true, "-f", v2)
	invoke(t, "rollback", true, "--yes", "--expect-revision", "2")
	invoke(t, "drift", true, "-f", v1)
}

func TestArchivePopulatedColumnAndRecoverWAL(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "orders.db")
	t.Setenv("FUSION_DB", db)
	archive := filepath.Join(dir, "before.db")
	restore := filepath.Join(dir, "restored.db")
	invoke(t, "apply", true, "-f", v2, "--yes")
	writer, err := sql.Open("sqlite3", db)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; INSERT INTO orders VALUES(1,23,'payload')"); err != nil {
		t.Fatal(err)
	}
	plan, _ := invoke(t, "plan", true, "--retire-from", v2, "-f", v1, "--check")
	if len(plan.Changes) != 2 || plan.Changes[1].Action != "archive and remove column" {
		t.Fatal(plan)
	}
	invoke(t, "apply", false, "--retire-from", v2, "-f", v1, "--archive", archive, "--yes")
	invoke(t, "apply", false, "--retire-from", v2, "-f", v1, "--archive", archive, "--yes", "--expect-plan", strings.Repeat("0", 64))
	invoke(t, "apply", false, "--retire-from", v2, "-f", v1, "--archive", db, "--yes", "--expect-plan", plan.PlanID)
	invoke(t, "drift", true, "-f", v2)
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Fatal("failed approval created an archive")
	}
	invoke(t, "apply", true, "--retire-from", v2, "-f", v1, "--archive", archive, "--yes", "--expect-plan", plan.PlanID)
	info, err := os.Stat(archive)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal(info, err)
	}
	invoke(t, "drift", true, "-f", v1)
	history, _ := invoke(t, "history", true)
	if len(history.Revisions) != 2 || history.Revisions[0].State != "archived" {
		t.Fatal(history)
	}
	invoke(t, "rollback", false, "--yes")
	invoke(t, "restore", false, "--archive", archive, "--yes")
	invoke(t, "restore", true, "--archive", archive, "--db", restore, "--yes")
	invoke(t, "drift", true, "--db", restore, "-f", v2)
	r, _ := invoke(t, "history", true, "--db", restore)
	if len(r.Revisions) != 1 {
		t.Fatal(r)
	}
	reader, err := sql.Open("sqlite3", restore)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var payload string
	if err := reader.QueryRow("SELECT reference FROM orders WHERE id=1").Scan(&payload); err != nil || payload != "payload" {
		t.Fatal(err, payload)
	}
	var cents int
	if err := writer.QueryRow("SELECT total_cents FROM orders WHERE id=1").Scan(&cents); err != nil || cents != 23 {
		t.Fatal(err, cents)
	}
}

func TestSnapshotGuardsAndRetirementScope(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "test.db")
	t.Setenv("FUSION_DB", db)
	archive := filepath.Join(dir, "backup.db")
	invoke(t, "backup", false, "--archive", archive, "--yes")
	invoke(t, "apply", true, "-f", v2, "--yes")
	invoke(t, "backup", false, "--archive", archive)
	invoke(t, "backup", false, "--archive", db+"-journal", "--yes")
	invoke(t, "backup", true, "--archive", archive, "--yes")
	invoke(t, "backup", false, "--archive", archive, "--yes")
	invoke(t, "restore", false, "--db", filepath.Join(dir, "bad.db"), "--archive", v1, "--yes")
	invoke(t, "plan", false, "--retire-from", v1, "-f", v2, "--check")
	invoke(t, "plan", false, "--retire-from", v2, "-f", v2, "--check")
	doc, err := os.ReadFile(v1)
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "modified.yaml")
	if err := os.WriteFile(next, bytes.ReplaceAll(doc, []byte("total_cents"), []byte("total")), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, "plan", false, "--retire-from", v2, "-f", next, "--check")
	for _, key := range []string{"_id", "name.bad", "$field", "_fusion_test", "to"} {
		invoke(t, "backfill", false, "--collection", "orders", "--from", key, "--to", "to")
	}
}
