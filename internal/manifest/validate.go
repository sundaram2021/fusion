// Package manifest checks Fusion's YAML format without opening a database.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/sundaram2021/fusionDB/cmdControllers/mongodb"
	"github.com/sundaram2021/fusionDB/cmdControllers/mysql"
	"github.com/sundaram2021/fusionDB/cmdControllers/postgresql"
	"github.com/sundaram2021/fusionDB/cmdControllers/sqlite"
	"gopkg.in/yaml.v2"
)

var (
	lineNumber = regexp.MustCompile(`\bline [0-9]+\b`)
	sqliteKey  = regexp.MustCompile(`(?i)^\s*INTEGER\s+PRIMARY\s+KEY(\s+AUTOINCREMENT)?\s*$`)
)

// Validate selects the schema using the top-level database discriminator.
// spec.engine may be a storage engine such as InnoDB, not the database type.
func Validate(data []byte) error {
	var header struct{ Database string }
	if err := yaml.Unmarshal(data, &header); err != nil {
		return yamlError(err)
	}

	engine := strings.ToLower(strings.TrimSpace(header.Database))
	if engine == "sqlite" || engine == "postgres" || engine == "postgresql" || engine == "mysql" {
		if _, _, err := Previous(data); err != nil {
			return err
		}
	}
	switch engine {
	case "mysql":
		return check(data, func(name string, db mysql.Database) error {
			db.Name = name
			if len(db.Tables) == 0 {
				return errors.New("spec.tables requires at least one table")
			}
			return mysql.ValidateDatabase(db)
		})
	case "postgresql", "postgres":
		return check(data, func(name string, db postgresql.Database) error {
			db.Name = name
			if len(db.Tables) == 0 {
				return errors.New("spec.tables requires at least one table")
			}
			return postgresql.ValidateDatabase(db)
		})
	case "sqlite":
		return check(data, func(name string, db sqlite.Database) error {
			db.Name = name
			if len(db.Tables) == 0 {
				return errors.New("spec.tables requires at least one table")
			}
			// The SQLite example declares its keys inside the column type.
			for _, table := range db.Tables {
				for i, col := range table.Columns {
					if sqliteKey.MatchString(col.Type) {
						table.Columns[i].PrimaryKey = true
					}
				}
			}
			return sqlite.ValidateDatabase(db)
		})
	case "mongodb":
		return check(data, func(name string, db mongodb.Database) error {
			db.Name = name
			if len(db.Collections) == 0 {
				return errors.New("spec.collections requires at least one collection")
			}
			for _, collection := range db.Collections {
				for _, fk := range collection.ForeignKeys {
					if err := mongodb.ValidateForeignKey(fk); err != nil {
						return err
					}
				}
			}
			return mongodb.ValidateDatabase(db)
		})
	default:
		return errors.New("database must be mysql, postgresql, sqlite or mongodb")
	}
}

func check[T any](data []byte, validate func(string, T) error) error {
	var doc struct {
		Database string
		Metadata struct{ Name string }
		Spec     *T
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.SetStrict(true)
	if err := decoder.Decode(&doc); err != nil {
		return yamlError(err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("expected exactly one YAML document")
	}
	name := strings.TrimSpace(doc.Metadata.Name)
	if name == "" {
		return errors.New("metadata.name is required")
	}
	if doc.Spec == nil {
		return errors.New("spec is required")
	}
	return validate(name, *doc.Spec)
}

// Type errors from the YAML decoder may quote credentials or default values.
func yamlError(err error) error {
	if line := lineNumber.FindString(err.Error()); line != "" {
		return fmt.Errorf("invalid manifest at %s: check syntax, field names and types", line)
	}
	return errors.New("invalid manifest: check YAML syntax, field names and types")
}
