package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	pg "github.com/sundaram2021/fusionDB/cmdControllers/postgresql"
)

// A constraint is a typed description. No expression text is carried into DDL.
type constraint struct {
	OID                                 int64
	Column, Parent, Key, Delete, Update string
	Op, Value                           string
}

var comparison = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]{0,62})\s*(<=|>=|<>|=|<|>)\s*(0|[1-9][0-9]{0,8})$`)

func action(s string) string {
	switch s = strings.ToUpper(strings.TrimSpace(s)); s {
	case "":
		return "NO ACTION"
	case "NO ACTION", "CASCADE", "RESTRICT", "SET NULL":
		return s
	}
	return ""
}

func (t *table) addConstraint(name string, c constraint) bool {
	if !identifier.MatchString(name) || t.Columns[c.Column].Type == "" {
		return false
	}
	if t.Constraints == nil {
		t.Constraints = make(map[string]constraint)
	}
	if _, exists := t.Constraints[name]; exists {
		return false
	}
	t.Constraints[name] = c
	return true
}

func constraints(s schema, spec pg.Table) error {
	t := s[spec.Name]
	for _, fk := range spec.ForeignKeys {
		parent := s[fk.References.Table]
		if parent == nil {
			return fmt.Errorf("%s: unknown referenced table", spec.Name)
		}
		col, key := t.Columns[fk.Column], parent.Columns[fk.References.Column]
		c := constraint{Column: fk.Column, Parent: fk.References.Table, Key: fk.References.Column,
			Delete: action(fk.OnDelete), Update: action(fk.OnUpdate)}
		if (!key.Primary && !key.Unique) || key.Type != col.Type || c.Delete == "" || c.Update == "" ||
			(col.Required && (c.Delete == "SET NULL" || c.Update == "SET NULL")) || !t.addConstraint(fk.Name, c) {
			return fmt.Errorf("%s: invalid foreign key, target, action or name", spec.Name)
		}
	}
	for _, chk := range spec.Constraints {
		m := comparison.FindStringSubmatch(strings.TrimSpace(chk.Expression))
		if m == nil {
			return fmt.Errorf("%s: use an integer column comparison with a non-negative integer up to nine digits", spec.Name)
		}
		typ := t.Columns[m[1]].Type
		if (typ != "integer" && typ != "bigint" && typ != "smallint") ||
			!t.addConstraint(chk.Name, constraint{Column: m[1], Op: m[2], Value: m[3]}) {
			return fmt.Errorf("%s: invalid check name or integer column", spec.Name)
		}
	}
	return nil
}

func (c constraint) definition() string {
	if c.Parent != "" {
		return "FOREIGN KEY (" + quote(c.Column) + ") REFERENCES " + relation(c.Parent) + " (" + quote(c.Key) + ") ON DELETE " + c.Delete + " ON UPDATE " + c.Update
	}
	return "CHECK (" + quote(c.Column) + " " + c.Op + " " + c.Value + ")"
}

// Add constraints last so both tables exist even for mutual references.
// Rollback walks the reverse order before removing any new columns or tables.
func planConstraints(live, want schema) (changes []change, blocked []string) {
	for _, n := range sorted(want) {
		old := live[n]
		if old == nil {
			old = newTable()
		}
		for _, name := range sorted(old.Constraints) {
			existing := old.Constraints[name]
			existing.OID = 0
			if existing != want[n].Constraints[name] {
				blocked = append(blocked, "removed or changed constraint "+quote(n)+"."+quote(name))
			}
		}
		for _, name := range sorted(want[n].Constraints) {
			if _, ok := old.Constraints[name]; ok {
				continue
			}
			c := want[n].Constraints[name]
			changes = append(changes, change{Table: n, Constraint: name, sql: "ALTER TABLE " + relation(n) + " ADD CONSTRAINT " + quote(name) + " " + c.definition()})
		}
	}
	return
}

const constraintsSQL = `
SELECT t.relname,k.conname,k.oid::bigint,k.contype::text,a.attname,
 COALESCE(p.relname,''),COALESCE(b.attname,''), k.confdeltype::text,k.confupdtype::text,
 COALESCE(pg_get_expr(k.conbin,k.conrelid),''),
 k.connoinherit AND k.contype='c' OR (k.contype='f' AND
     (p.relnamespace <> 'public'::regnamespace OR k.confmatchtype<>'s' OR cardinality(k.confkey)<>1))
FROM pg_constraint k JOIN pg_class t ON t.oid=k.conrelid
JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=k.conkey[1]
LEFT JOIN pg_class p ON p.oid=k.confrelid
LEFT JOIN pg_attribute b ON b.attrelid=p.oid AND b.attnum=k.confkey[1]
WHERE t.relnamespace='public'::regnamespace AND t.relkind IN ('r','p') AND k.contype IN ('c','f')`

func inspectConstraints(ctx context.Context, tx *sql.Tx, state schema) error {
	rows, err := tx.QueryContext(ctx, constraintsSQL)
	if err != nil {
		return err
	}
	defer rows.Close()
	actions := map[string]string{"a": "NO ACTION", "r": "RESTRICT", "c": "CASCADE", "n": "SET NULL"}
	for rows.Next() {
		var n, name, kind, del, upd, expr string
		var c constraint
		var bad bool
		if err := rows.Scan(&n, &name, &c.OID, &kind, &c.Column, &c.Parent, &c.Key, &del, &upd, &expr, &bad); err != nil {
			return err
		}
		t := state[n]
		if t == nil {
			return errChanged
		}
		if kind == "f" {
			c.Delete, c.Update = actions[del], actions[upd]
			bad = bad || c.Delete == "" || c.Update == ""
		} else {
			// Accept only the exact simple comparison PostgreSQL deparses.
			expr = strings.TrimSuffix(strings.TrimPrefix(expr, "("), ")")
			expr = strings.TrimPrefix(expr, quote(c.Column)+" ")
			if !strings.HasPrefix(expr, c.Column+" ") {
				expr = c.Column + " " + expr
			}
			m := comparison.FindStringSubmatch(expr)
			if m == nil || m[1] != c.Column {
				t.Unsupported = true
				continue
			}
			c.Op, c.Value = m[2], m[3]
		}
		if bad || !t.addConstraint(name, c) {
			t.Unsupported = true
		}
	}
	return rows.Err()
}
