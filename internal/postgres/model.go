package postgres

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/lib/pq"
	pg "github.com/sundaram2021/fusionDB/cmdControllers/postgresql"
	"gopkg.in/yaml.v2"
)

// The manifest and the catalog use the same logical types. The OID and column
// numbers are retained for rollback, so dropping and recreating a table or
// column with the same name cannot impersonate the original object.
type schema map[string]*table
type table struct {
	OID         int64
	Columns     map[string]column
	order       []string // manifest order for CREATE TABLE
	Indexes     map[string]index
	Constraints map[string]constraint `json:",omitempty"`
	Unsupported bool
}
type column struct {
	Number                                         int
	Type                                           string
	Primary, Unique, Required, Serial, CurrentTime bool
}
type index struct {
	Invalid bool `json:",omitempty"`
	OID     int64
	Columns []string
	Unique  bool
}

func newTable() *table {
	return &table{Columns: map[string]column{}, Indexes: map[string]index{}}
}

var (
	identifier  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)
	lengthType  = regexp.MustCompile(`^(?:varchar|character varying)\(([1-9][0-9]{0,5})\)$`)
	numericType = regexp.MustCompile(`^(?:decimal|numeric)\(([1-9][0-9]{0,2}), ?([0-9]{1,3})\)$`)
	types       = map[string]string{
		"smallint": "smallint", "integer": "integer", "int": "integer", "bigint": "bigint",
		"serial": "integer", "bigserial": "bigint", "boolean": "boolean", "bool": "boolean",
		"real": "real", "double precision": "double precision", "text": "text", "date": "date",
		"timestamp": "timestamp without time zone", "timestamp without time zone": "timestamp without time zone",
		"timestamptz": "timestamp with time zone", "timestamp with time zone": "timestamp with time zone",
		"uuid": "uuid", "jsonb": "jsonb", "bytea": "bytea", "numeric": "numeric",
	}
)

func parseColumn(c pg.Column) (column, error) {
	if !identifier.MatchString(c.Name) {
		return column{}, errors.New("invalid column identifier")
	}
	typ := strings.Join(strings.Fields(strings.ToLower(c.Type)), " ")
	inline := strings.HasSuffix(typ, " default current_timestamp")
	typ = strings.TrimSuffix(typ, " default current_timestamp")
	col := column{Type: types[typ], Primary: c.PrimaryKey, Unique: c.Unique,
		Required: !c.Nullable || c.PrimaryKey, Serial: c.AutoIncrement || typ == "serial" || typ == "bigserial",
		CurrentTime: inline || c.Default != nil}
	if m := lengthType.FindStringSubmatch(typ); m != nil {
		col.Type = "character varying(" + m[1] + ")"
	}
	if m := numericType.FindStringSubmatch(typ); m != nil {
		col.Type = "numeric(" + m[1] + "," + m[2] + ")"
	}
	if col.Type == "" {
		return column{}, fmt.Errorf("unsupported type for %s", c.Name)
	}
	if col.Serial && (col.Type != "integer" && col.Type != "bigint" || c.Nullable) {
		return column{}, errors.New("serial columns require a non-null integer or bigint")
	}
	if col.CurrentTime && (!strings.HasPrefix(col.Type, "timestamp") ||
		(inline && c.Default != nil) || (!inline && !strings.EqualFold(fmt.Sprint(c.Default), "CURRENT_TIMESTAMP"))) {
		return column{}, errors.New("only CURRENT_TIMESTAMP defaults on timestamps are supported")
	}
	if col.Primary && (col.Unique || c.Nullable) {
		return column{}, errors.New("a primary key is already unique and required")
	}
	return col, nil
}

func desired(data []byte) (schema, error) {
	var doc struct {
		Database string
		Spec     pg.Database
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return nil, errors.New("cannot decode PostgreSQL manifest")
	}
	switch strings.ToLower(strings.TrimSpace(doc.Database)) {
	case "postgres", "postgresql":
	default:
		return nil, errors.New("PostgreSQL URL requires a PostgreSQL manifest")
	}
	if len(doc.Spec.Tables) == 0 || len(doc.Spec.Partitions) > 0 {
		return nil, errors.New("live PostgreSQL requires ordinary, non-partitioned tables")
	}
	s := schema{}
	names := map[string]bool{}
	for _, t := range doc.Spec.Tables {
		if !identifier.MatchString(t.Name) || names[t.Name] {
			return nil, errors.New("invalid or duplicate PostgreSQL table name")
		}
		names[t.Name] = true
		tab := newTable()
		keys := 0
		for _, c := range t.Columns {
			col, err := parseColumn(c)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", t.Name, err)
			}
			if _, ok := tab.Columns[c.Name]; ok {
				return nil, fmt.Errorf("%s: duplicate column %s", t.Name, c.Name)
			}
			tab.Columns[c.Name] = col
			tab.order = append(tab.order, c.Name)
			if col.Primary {
				keys++
			}
		}
		if keys != 1 {
			return nil, fmt.Errorf("%s: specify exactly one primary key column", t.Name)
		}
		for _, idx := range t.Indexes {
			if !identifier.MatchString(idx.Name) || names[idx.Name] || len(idx.Columns) == 0 {
				return nil, fmt.Errorf("%s: invalid or duplicate index", t.Name)
			}
			names[idx.Name] = true
			for _, n := range idx.Columns {
				if _, ok := tab.Columns[n]; !ok {
					return nil, fmt.Errorf("%s: index %s references an unknown column", t.Name, idx.Name)
				}
			}
			tab.Indexes[idx.Name] = index{Columns: idx.Columns, Unique: idx.Unique}
		}
		s[t.Name] = tab
	}
	for _, t := range doc.Spec.Tables {
		if err := constraints(s, t); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func quote(s string) string    { return pq.QuoteIdentifier(s) }
func relation(s string) string { return "public." + quote(s) }

func (c column) definition(name string) string {
	typ := c.Type
	if c.Serial {
		typ = "serial"
		if c.Type == "bigint" {
			typ = "bigserial"
		}
	}
	sql := quote(name) + " " + typ
	if c.CurrentTime {
		sql += " DEFAULT CURRENT_TIMESTAMP"
	}
	if c.Required && !c.Serial {
		sql += " NOT NULL"
	}
	if c.Primary {
		sql += " PRIMARY KEY"
	}
	if c.Unique {
		sql += " UNIQUE"
	}
	return sql
}

func sorted[T any](m map[string]T) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

type change struct {
	sql                  string
	Table, Column, Index string
	Constraint           string `json:",omitempty"`
	From                 string `json:",omitempty"`
}

// plan only emits SQL for additive changes. All other differences are
// reported separately and prevent the entire migration from executing.
func plan(live, want schema) (changes []change, blocked []string) {
	for _, n := range sorted(live) {
		if want[n] == nil {
			blocked = append(blocked, "unexpected table "+quote(n))
		}
	}
	for _, n := range sorted(want) {
		t, old := want[n], live[n]
		if old == nil {
			defs := []string{}
			for _, name := range t.order {
				defs = append(defs, t.Columns[name].definition(name))
			}
			changes = append(changes, change{sql: "CREATE TABLE " + relation(n) + " (" + strings.Join(defs, ", ") + ")", Table: n})
			old = newTable()
		} else {
			if old.Unsupported {
				blocked = append(blocked, "unsupported schema objects on "+quote(n))
			}
			for _, name := range sorted(old.Columns) {
				if _, ok := t.Columns[name]; !ok {
					blocked = append(blocked, "unexpected column "+quote(n)+"."+quote(name))
				}
			}
			for _, name := range t.order {
				c := t.Columns[name]
				prior, ok := old.Columns[name]
				prior.Number = 0
				if !ok && !c.Required && !c.CurrentTime {
					changes = append(changes, change{sql: "ALTER TABLE " + relation(n) + " ADD COLUMN " + c.definition(name), Table: n, Column: name})
				} else if !ok || prior != c {
					blocked = append(blocked, "incompatible or required column "+quote(n)+"."+quote(name))
				}
			}
		}
		for _, name := range sorted(old.Indexes) {
			if _, ok := t.Indexes[name]; !ok {
				blocked = append(blocked, "unexpected index "+quote(name))
			}
		}
		for _, name := range sorted(t.Indexes) {
			idx := t.Indexes[name]
			if existing, ok := old.Indexes[name]; ok {
				existing.OID = 0
				if !reflect.DeepEqual(existing, idx) {
					blocked = append(blocked, "different index "+quote(name))
				}
				continue
			}
			keyword := "CREATE INDEX "
			if idx.Unique {
				keyword = "CREATE UNIQUE INDEX "
			}
			cols := []string{}
			for _, col := range idx.Columns {
				cols = append(cols, quote(col))
			}
			changes = append(changes, change{sql: keyword + quote(name) + " ON " + relation(n) + " (" + strings.Join(cols, ", ") + ")", Table: n, Index: name})
		}
	}
	additional, conflicts := planConstraints(live, want)
	return append(changes, additional...), append(blocked, conflicts...)
}

// ValidateLive compiles an already validated manifest without opening the target.
func ValidateLive(data []byte) error { _, err := desired(data); return err }
