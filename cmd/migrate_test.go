package cmd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the same root wiring and process exit codes as the installed CLI.
func TestMigrationCLI(t *testing.T) {
	if os.Getenv("FUSION_TEST_CHILD") == "1" {
		for i, a := range os.Args {
			if a == "--" {
				os.Args = append([]string{"fusion"}, os.Args[i+1:]...)
				Execute()
				return
			}
		}
		t.Fatal("no arguments")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "shop #1.db")
	desired := filepath.Join("..", "cmdControllers", "sqlite", "sqlite.yaml")
	t.Setenv("FUSION_TEST_CHILD", "1")
	t.Setenv("FUSION_DB", db)
	run := func(code int, expected string, args ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMigrationCLI$", "--"}, args...)...)
		out, err := cmd.CombinedOutput()
		actual := 0
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatal(err)
			}
			actual = exit.ExitCode()
		}
		if actual != code || !strings.Contains(string(out), expected) {
			t.Fatalf("%v: got %d %s, expected %d containing %q", args, actual, out, code, expected)
		}
	}
	run(0, "create table customers", "plan", "-f", desired)
	run(0, "create index email_idx", "diff", "-f", desired)
	run(0, "No manifest changes", "diff", "--from", desired, "-f", desired)
	run(2, "schema drift detected", "drift", "-f", desired)
	run(1, "--yes", "apply", "-f", desired)
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("read-only command created database")
	}
	run(0, "Migration committed", "apply", "--db", db, "-f", desired, "--yes")
	run(0, "No schema changes", "drift", "-f", desired)
	run(0, "No schema changes", "apply", "-f", desired, "--yes")
	run(1, "--yes", "rollback")
	run(0, "Rolled back migration", "rollback", "--yes")
	run(1, "no migration", "rollback", "--yes")
	run(2, "schema drift detected", "drift", "-f", desired)
}
