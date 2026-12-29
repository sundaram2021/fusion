package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	spec "github.com/sundaram2021/fusionDB/cmdControllers/mysql"
)

type foreignKey struct{ Column, Parent, Key, Delete, Update string }

func rule(s string) string {
	switch s = strings.ToUpper(strings.TrimSpace(s)); s {
	case "", "RESTRICT", "NO ACTION":
		return "RESTRICT"
	case "SET NULL", "CASCADE":
		return s
	}
	return ""
}

func (k foreignKey) definition(name string) string {
	return "CONSTRAINT " + q(name) + " FOREIGN KEY (" + q(k.Column) + ") REFERENCES " + q(k.Parent) + " (" + q(k.Key) + ") ON DELETE " + k.Delete + " ON UPDATE " + k.Update
}

func (t *table) addForeign(name string, k foreignKey) bool {
	if t.Foreign == nil {
		t.Foreign = map[string]foreignKey{}
	}
	if _, ok := t.Foreign[name]; ok {
		return false
	}
	t.Foreign[name] = k
	return true
}

// Requiring an explicit supporting index keeps implicit indexes out of the
// journal, including when an ALTER is interrupted before a subsequent table.
func foreignKeys(s schema, tables []spec.Table) error {
	seen := map[string]bool{}
	for _, spec := range tables {
		t := s[spec.Name]
		for _, fk := range spec.ForeignKeys {
			name := strings.ToLower(fk.Name)
			k := foreignKey{fk.Column, fk.References.Table, fk.References.Column, rule(fk.OnDelete), rule(fk.OnUpdate)}
			p := s[k.Parent]
			col := t.Columns[k.Column]
			if seen[name] || !identifier.MatchString(fk.Name) || p == nil || col.Type == "" || !p.Columns[k.Key].Primary ||
				col.Type != p.Columns[k.Key].Type || k.Delete == "" || k.Update == "" ||
				(!col.Nullable && (k.Delete == "SET NULL" || k.Update == "SET NULL")) {
				return fmt.Errorf("%s: invalid foreign key, action or primary key target", spec.Name)
			}
			seen[name] = true
			indexed := col.Primary
			for _, index := range t.Indexes {
				if index.Columns[0] == k.Column {
					indexed = true
				}
			}
			if !indexed {
				return fmt.Errorf("%s: add an explicit index starting with the foreign key column", spec.Name)
			}
			t.addForeign(fk.Name, k)
		}
	}
	_, err := ordered(s)
	return err
}

// The same deterministic parent-first order drives planning, prefix
// verification after a crash and reverse-order rollback.
func ordered(s schema) ([]string, error) {
	var result []string
	seen := map[string]bool{}
	var visit func(string) error
	visit = func(n string) error {
		if done, exists := seen[n]; exists {
			if !done {
				return errors.New("cyclic MySQL foreign keys are unsupported")
			}
			return nil
		}
		t := s[n]
		if t == nil {
			return errDiverged
		}
		seen[n] = false
		for _, name := range sorted(t.Foreign) {
			if err := visit(t.Foreign[name].Parent); err != nil {
				return err
			}
		}
		seen[n] = true
		result = append(result, n)
		return nil
	}
	for _, n := range sorted(s) {
		if err := visit(n); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func inspectForeign(ctx context.Context, c *sql.Conn, s schema) error {
	return rows(ctx, c, `SELECT k.TABLE_NAME,k.CONSTRAINT_NAME,k.COLUMN_NAME,k.REFERENCED_TABLE_NAME,
        k.REFERENCED_COLUMN_NAME,r.DELETE_RULE,r.UPDATE_RULE,k.REFERENCED_TABLE_SCHEMA=DATABASE()
        FROM information_schema.KEY_COLUMN_USAGE k JOIN information_schema.REFERENTIAL_CONSTRAINTS r
          ON k.CONSTRAINT_SCHEMA=r.CONSTRAINT_SCHEMA AND k.TABLE_NAME=r.TABLE_NAME AND k.CONSTRAINT_NAME=r.CONSTRAINT_NAME
        WHERE k.TABLE_SCHEMA=DATABASE() AND k.REFERENCED_TABLE_NAME IS NOT NULL`, func(row *sql.Rows) error {
		var table, name string
		var k foreignKey
		var local bool
		if err := row.Scan(&table, &name, &k.Column, &k.Parent, &k.Key, &k.Delete, &k.Update, &local); err != nil {
			return dbError(err)
		}
		t := s[table]
		if t == nil {
			return errDiverged
		}
		k.Delete, k.Update = rule(k.Delete), rule(k.Update)
		if !local || k.Delete == "" || k.Update == "" || !t.addForeign(name, k) {
			t.Unsupported = true
		}
		return nil
	})
}
