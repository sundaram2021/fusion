package manifest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffFourEngines(t *testing.T) {
	for _, sample := range []string{"postgresql/postgres.yaml", "sqlite/sqlite.yaml", "mysql/mysql.yaml", "mongodb/mongodb.yaml"} {
		t.Run(sample, func(t *testing.T) {
			old, err := os.ReadFile(filepath.Join("..", "..", "cmdControllers", sample))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			next := bytes.Replace(old, []byte("max_connections: "), []byte("max_connections: 123"), 1)
			if err := Diff(old, next, &out); err != nil {
				t.Fatal(err)
			}
			if out.String() != "~ spec.options.max_connections\n" {
				t.Fatal(out.String())
			}
		})
	}
}

func TestDiffTracksNamesAndHidesDefaults(t *testing.T) {
	const prefix = "database: sqlite\nmetadata: {name: demo}\nspec:\n  charset: UTF8\n  tables:\n    - name: users\n      columns:\n"
	const id = "        - {name: id, type: INT, primary_key: true}\n"
	const token = "        - {name: token, type: TEXT, default: sensitive-value}\n"
	var out bytes.Buffer
	if err := Diff([]byte(prefix+id+token), []byte(prefix+strings.Replace(token, "sensitive-value", "second-value", 1)+id), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != `~ spec.tables["users"].columns["token"].default`+"\n" {
		t.Fatal(out.String())
	}
}
