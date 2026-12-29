package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runValidate(args ...string) (string, error) {
	var output bytes.Buffer
	cmd := newValidateCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	err := cmd.Execute()
	return output.String(), err
}

func TestValidateExamples(t *testing.T) {
	for _, example := range []string{
		"mysql/mysql.yaml",
		"postgresql/postgres.yaml",
		"sqlite/sqlite.yaml",
		"mongodb/mongodb.yaml",
	} {
		t.Run(example, func(t *testing.T) {
			path := filepath.Join("..", "cmdControllers", example)
			output, err := runValidate("-f", path)
			if err != nil || output != "Manifest valid\n" {
				t.Fatalf("validate failed: %v, output %q", err, output)
			}
		})
	}
}

func TestValidateInput(t *testing.T) {
	const valid = `database: postgresql
metadata: {name: shop}
spec:
  charset: UTF8
  collation: C
  tables:
    - name: orders
      columns:
        - {name: id, type: INT, primary_key: true}
        - {name: token, type: TEXT, default: sensitive-value}
`
	const mongo = `database: mongodb
metadata: {name: shop}
spec:
  engine: MongoDB
  collections:
    - name: orders
      documents:
        - id: {type: ObjectId}
`
	for _, tc := range []struct {
		name, data, wantError string
	}{
		{"valid", valid, ""},
		{"mongo", mongo, ""},
		{"bad database", strings.Replace(valid, "postgresql", "other", 1), "database must be"},
		{"empty name", strings.Replace(valid, "shop", "'  '", 1), "metadata.name"},
		{"missing spec", "database: sqlite\nmetadata: {name: x}", "spec is required"},
		{"no tables", "database: mysql\nmetadata: {name: x}\nspec: {}", "spec.tables"},
		{"missing collation", strings.Replace(valid, "collation: C", "", 1), "collation is required"},
		{"missing key", strings.Replace(valid, "primary_key: true", "primary_key: false", 1), "primary key"},
		{"bad foreign key", valid + "      foreign_keys: [{name: fk}]\n", "foreign key attributes"},
		{"missing document type", strings.Replace(mongo, "type: ObjectId", "", 1), "document field and type"},
		{"bad YAML", "database: [", "invalid manifest"},
		{"typo", strings.Replace(valid, "primary_key", "primaryKey", 1), "invalid manifest at line"},
		{"bad type", strings.Replace(valid, "true", "sensitive-value", 1), "invalid manifest at line"},
		{"duplicate key", "database: mysql\n" + valid, "invalid manifest"},
		{"multiple documents", valid + "---\n" + valid, "exactly one YAML document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "manifest.yaml")
			if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			output, err := runValidate("--file", path)
			if strings.Contains(output, "sensitive-value") {
				t.Fatal("file contents leaked through diagnostics")
			}
			if tc.wantError == "" {
				if err != nil || output != "Manifest valid\n" {
					t.Fatalf("unexpected validation result: %v %q", err, output)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(output, "Manifest valid") {
				t.Fatalf("want error containing %q, got %v %q", tc.wantError, err, output)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.data {
				t.Fatal("validation changed the manifest")
			}
		})
	}
}

func TestValidateArguments(t *testing.T) {
	for _, args := range [][]string{
		{}, {"-f", ""}, {"-f", filepath.Join(t.TempDir(), "missing.yaml")}, {"-f", "a", "extra"},
	} {
		if _, err := runValidate(args...); err == nil {
			t.Errorf("expected command failure for %q", args)
		}
	}
}

func TestLiveSupportOffline(t *testing.T) {
	t.Setenv("FUSION_DB", "unreachable")
	for _, file := range []string{"examples/ledger.yaml", "cmdControllers/mysql/live.yaml", "examples/mongo.yaml", "examples/shop-v2.yaml"} {
		if _, err := runValidate("--live", "-f", "../"+file); err != nil {
			t.Fatal(file, err)
		}
	}
	if _, err := runValidate("--live", "-f", "../cmdControllers/postgresql/postgres.yaml"); err == nil {
		t.Fatal("accepted partitioning")
	}
}
