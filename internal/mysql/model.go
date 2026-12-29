package mysql

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	spec "github.com/sundaram2021/fusionDB/cmdControllers/mysql"
	"gopkg.in/yaml.v2"
)

const journal = "_fusion_mysql_revisions"

type schema map[string]*table
type table struct {
	Collation   string
	ColumnOrder []string
	Columns     map[string]column
	Indexes     map[string]index
	Foreign     map[string]foreignKey `json:",omitempty"`
	Unsupported bool
}
type column struct {
	Type                                 string
	Nullable, Primary, Auto, CurrentTime bool
}
type index struct {
	Unique  bool
	Columns []string
}

func newTable(collation string) *table {
	return &table{Collation: collation, Columns: map[string]column{}, Indexes: map[string]index{}}
}

var (
	simpleType   = regexp.MustCompile(`^(?:tinyint|smallint|mediumint|int|bigint)(?: unsigned)?$|^(?:float|double|date|datetime|timestamp|time|text|mediumtext|longtext|blob|longblob)$`)
	sizedType    = regexp.MustCompile(`^(char|varchar|varbinary)\(([1-9][0-9]{0,3})\)$`)
	decimal      = regexp.MustCompile(`^decimal\(([1-9][0-9]?), ?([0-9]|[1-9][0-9])\)$`)
	displayWidth = regexp.MustCompile(`^(tinyint|smallint|mediumint|int|bigint)\([0-9]+\)( unsigned)?$`)
)

func columnType(input string) string {
	typ := strings.ToLower(strings.TrimSpace(input))
	switch typ {
	case "integer":
		return "int"
	case "bool", "boolean":
		return "tinyint"
	}
	if simpleType.MatchString(typ) {
		return typ
	}
	if m := sizedType.FindStringSubmatch(typ); m != nil {
		n, _ := strconv.Atoi(m[2])
		if m[1] != "char" || n <= 255 {
			return typ
		}
	}
	if m := decimal.FindStringSubmatch(typ); m != nil {
		p, _ := strconv.Atoi(m[1])
		s, _ := strconv.Atoi(m[2])
		if p <= 65 && s <= 30 && s <= p {
			return fmt.Sprintf("decimal(%d,%d)", p, s)
		}
	}
	return ""
}

func desired(data []byte) (schema, error) {
	var doc struct {
		Database string
		Spec     spec.Database
	}
	if yaml.Unmarshal(data, &doc) != nil || !strings.EqualFold(strings.TrimSpace(doc.Database), "mysql") {
		return nil, errors.New("MySQL URL requires a MySQL manifest")
	}
	s := doc.Spec
	collation := strings.ToLower(s.Collation)
	if !strings.EqualFold(s.Charset, "utf8mb4") || !identifier.MatchString(collation) || !strings.HasPrefix(collation, "utf8mb4_") {
		return nil, errors.New("use utf8mb4 and a matching utf8mb4 collation")
	}
	if len(s.Tables) == 0 || len(s.Partitions) > 0 || (s.Engine != "" && !strings.EqualFold(s.Engine, "innodb")) {
		return nil, errors.New("live MySQL requires unpartitioned InnoDB tables")
	}
	result := schema{}
	seen := map[string]bool{journal: true}
	for _, t := range s.Tables {
		key := strings.ToLower(t.Name)
		if !identifier.MatchString(t.Name) || seen[key] {
			return nil, errors.New("invalid, duplicate or reserved MySQL table name")
		}
		seen[key] = true
		if len(t.Constraints) > 0 || (t.Engine != "" && !strings.EqualFold(t.Engine, "innodb")) {
			return nil, fmt.Errorf("%s: expected InnoDB without custom checks", t.Name)
		}
		tab := newTable(collation)
		keys := 0
		cols, idxs := map[string]bool{}, map[string]bool{"primary": true}
		for _, c := range t.Columns {
			k := strings.ToLower(c.Name)
			if !identifier.MatchString(c.Name) || cols[k] {
				return nil, fmt.Errorf("%s: invalid or duplicate column", t.Name)
			}
			cols[k] = true
			col := column{Type: columnType(c.Type), Nullable: c.Nullable, Primary: c.PrimaryKey, Auto: c.AutoIncrement, CurrentTime: c.Default != nil}
			if col.Type == "" {
				return nil, fmt.Errorf("%s.%s: unsupported column type", t.Name, c.Name)
			}
			if col.Primary {
				keys++
				if c.Nullable || c.Unique {
					return nil, errors.New("primary keys are already required and unique")
				}
			}
			if col.Auto && (!col.Primary || !strings.HasSuffix(strings.TrimSuffix(col.Type, " unsigned"), "int")) {
				return nil, errors.New("auto_increment requires an integer primary key")
			}
			if col.CurrentTime && ((col.Type != "datetime" && col.Type != "timestamp") || !strings.EqualFold(fmt.Sprint(c.Default), "current_timestamp")) {
				return nil, errors.New("only CURRENT_TIMESTAMP defaults on DATETIME and TIMESTAMP are supported")
			}
			tab.Columns[c.Name] = col
			tab.ColumnOrder = append(tab.ColumnOrder, c.Name)
			if c.Unique {
				if idxs[k] {
					return nil, errors.New("reserved unique key name")
				}
				tab.Indexes[c.Name] = index{true, []string{c.Name}}
				idxs[k] = true
			}
		}
		if keys != 1 {
			return nil, fmt.Errorf("%s: declare one primary key column", t.Name)
		}
		for _, i := range t.Indexes {
			k := strings.ToLower(i.Name)
			if !identifier.MatchString(i.Name) || idxs[k] || len(i.Columns) == 0 {
				return nil, fmt.Errorf("%s: invalid or duplicate index", t.Name)
			}
			idxs[k] = true
			names := map[string]bool{}
			for _, c := range i.Columns {
				if _, ok := tab.Columns[c]; !ok || names[c] {
					return nil, fmt.Errorf("%s: unknown or repeated index column", i.Name)
				}
				names[c] = true
			}
			tab.Indexes[i.Name] = index{i.Unique, i.Columns}
		}
		result[t.Name] = tab
	}
	if err := foreignKeys(result, s.Tables); err != nil {
		return nil, err
	}
	return result, nil
}

func sorted[T any](m map[string]T) []string {
	var names []string
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Even names read from information_schema and the revision table are quoted.
func q(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

func (c column) definition(name string) string {
	sql := q(name) + " " + c.Type
	if c.Nullable {
		sql += " NULL"
	} else {
		sql += " NOT NULL"
	}
	if c.Auto {
		sql += " AUTO_INCREMENT"
	}
	if c.CurrentTime {
		sql += " DEFAULT CURRENT_TIMESTAMP"
	}
	if c.Primary {
		sql += " PRIMARY KEY"
	}
	return sql
}

func (i index) definition(name string) string {
	prefix := "INDEX "
	if i.Unique {
		prefix = "UNIQUE INDEX "
	}
	var cols []string
	for _, name := range i.Columns {
		cols = append(cols, q(name))
	}
	return prefix + q(name) + " (" + strings.Join(cols, ", ") + ")"
}

type change struct {
	table, sql string
}

// Each step is a single CREATE or ALTER statement. MySQL implicitly commits
// DDL, so every restart point is a complete prefix of this ordered list.
func plan(live, want schema) (steps []change, blocked []string) {
	for _, n := range sorted(live) {
		if want[n] == nil {
			blocked = append(blocked, "unexpected table "+q(n))
		}
	}
	names, err := ordered(want)
	if err != nil {
		return nil, []string{err.Error()}
	}
	for _, n := range names {
		t, old := want[n], live[n]
		var defs []string
		if old == nil {
			for _, c := range t.ColumnOrder {
				defs = append(defs, t.Columns[c].definition(c))
			}
			for _, i := range sorted(t.Indexes) {
				defs = append(defs, t.Indexes[i].definition(i))
			}
			for _, name := range sorted(t.Foreign) {
				defs = append(defs, t.Foreign[name].definition(name))
			}
			steps = append(steps, change{n, "CREATE TABLE " + q(n) + " (" + strings.Join(defs, ", ") + ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=" + t.Collation})
			continue
		}
		if old.Unsupported || old.Collation != t.Collation {
			blocked = append(blocked, "unsupported structure or collation on "+q(n))
		}
		for pos, c := range old.ColumnOrder {
			if pos >= len(t.ColumnOrder) || t.ColumnOrder[pos] != c || old.Columns[c] != t.Columns[c] {
				blocked = append(blocked, "removed, reordered or changed column "+q(n)+"."+q(c))
			}
		}
		for _, c := range t.ColumnOrder {
			if _, ok := old.Columns[c]; ok {
				continue
			}
			col := t.Columns[c]
			if !col.Nullable || col.CurrentTime {
				blocked = append(blocked, "new column must be nullable without a default "+q(n)+"."+q(c))
				continue
			}
			defs = append(defs, "ADD COLUMN "+col.definition(c))
		}
		for _, i := range sorted(old.Indexes) {
			if !reflect.DeepEqual(old.Indexes[i], t.Indexes[i]) {
				blocked = append(blocked, "removed or changed index "+q(n)+"."+q(i))
			}
		}
		for _, i := range sorted(t.Indexes) {
			if _, ok := old.Indexes[i]; !ok {
				defs = append(defs, "ADD "+t.Indexes[i].definition(i))
			}
		}
		for _, name := range sorted(old.Foreign) {
			if old.Foreign[name] != t.Foreign[name] {
				blocked = append(blocked, "removed or changed foreign key "+q(name))
			}
		}
		for _, name := range sorted(t.Foreign) {
			if _, ok := old.Foreign[name]; !ok {
				defs = append(defs, "ADD "+t.Foreign[name].definition(name))
			}
		}
		if len(defs) > 0 {
			steps = append(steps, change{n, "ALTER TABLE " + q(n) + " " + strings.Join(defs, ", ")})
		}
	}
	return steps, blocked
}

// ValidateLive compiles an already validated manifest without opening the target.
func ValidateLive(data []byte) error { _, err := desired(data); return err }
