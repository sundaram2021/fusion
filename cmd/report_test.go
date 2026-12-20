package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sundaram2021/fusionDB/internal/report"
)

func TestJSONLifecycle(t *testing.T) {
	db := filepath.Join(t.TempDir(), "hidden-path.sqlite")
	t.Setenv("FUSION_DB", db)
	call := func(op, status string, args ...string) report.Result {
		t.Helper()
		c := migrationCmd(op, "test")
		c.SilenceErrors = true
		var buf bytes.Buffer
		c.SetOut(&buf)
		c.SetArgs(append(args, "--json"))
		err := c.Execute()
		var r report.Result
		if json.Unmarshal(buf.Bytes(), &r) != nil || r.Operation != op || r.Status != status || strings.Contains(buf.String(), "hidden-path") {
			t.Fatal(err, buf.String())
		}
		if isDrift(err) != (status == "drift") || (err == nil) != (status == "ok" || status == "blocked") {
			t.Fatalf("unexpected result %q, %v", status, err)
		}
		return r
	}
	a, b, c := "../examples/shop.yaml", "../examples/shop-v2.yaml", "../examples/shop-v3.yaml"
	call("apply", "error", "-f", a)
	call("history", "ok")
	call("drift", "drift", "-f", b)
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("read-only command created file")
	}
	if r := call("diff", "ok", "--from", a, "-f", b); len(r.Changes) == 0 {
		t.Fatal("missing offline changes")
	}
	call("apply", "ok", "--yes", "-f", a)
	if r := call("plan", "blocked", "-f", c); len(r.Blocked) == 0 {
		t.Fatal("missing block reason")
	}
	if r := call("apply", "ok", "--yes", "-f", b); len(r.Changes) != 2 || r.Engine != "sqlite" {
		t.Fatal(r)
	}
	if r := call("plan", "ok", "-f", c); len(r.Changes) != 1 || r.Changes[0].Action != "rename column" {
		t.Fatal(r)
	}
	call("apply", "ok", "--yes", "-f", c)
	if r := call("history", "ok"); len(r.Revisions) != 3 || r.Revisions[0].ID != 3 || r.Revisions[1].Steps != 2 {
		t.Fatal(r)
	}
	call("rollback", "ok", "--yes")
	call("drift", "ok", "-f", b)
	call("plan", "error", "-f", b, "--db", "mysql://u:hidden-path@localhost/bad?invalid=true")
}

func TestDemoIgnoresEnvironment(t *testing.T) {
	location := filepath.Join(t.TempDir(), "sensitive.db")
	t.Setenv("FUSION_DB", location)
	var out bytes.Buffer
	if err := demo(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "Verified order SHIP-42") != 2 || !strings.Contains(out.String(), "Passed.") {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(location); !os.IsNotExist(err) {
		t.Fatal("demo touched FUSION_DB")
	}
}
