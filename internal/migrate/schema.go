// Package migrate implements transactional SQLite migrations. All SQL is generated
// from typed fields and an intentionally narrow grammar.
package migrate

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/sundaram2021/fusionDB/cmdControllers/sqlite"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"gopkg.in/yaml.v2"
)

var (
	identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	columnType = regexp.MustCompile(`^(INTEGER|INT|TEXT|REAL|BLOB|BOOLEAN|DATE|TIME|DATETIME|TIMESTAMP|NUMERIC|VARCHAR\([0-9]+\)|DECIMAL\([0-9]+, ?[0-9]+\))$`)
	likeCheck  = regexp.MustCompile(`(?i)^([A-Za-z_][A-Za-z0-9_]*)\s+LIKE\s+'([^']*)'$`)
)

type schema struct {
	tables  []table
	indexes []index
}
type table struct {
	name        string
	columns     []column
	constraints []string
}
type column struct {
	name, ddl string
	canAdd    bool
}
type index struct{ name, table, ddl string }

func allowed(name string) bool {
	lower := strings.ToLower(name)
	return identifier.MatchString(name) && !strings.HasPrefix(lower, "sqlite_") && !strings.HasPrefix(lower, "_fusion_")
}

func quote(s string) string   { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func compile(data []byte) (schema, error) {
	var result schema
	if err := manifest.Validate(data); err != nil {
		return result, err
	}
	var doc struct {
		Database string
		Spec     sqlite.Database
	}
	if err := yaml.Unmarshal(data, &doc); err != nil || !strings.EqualFold(doc.Database, "sqlite") {
		return result, errors.New("a local database path requires a SQLite manifest")
	}
	if len(doc.Spec.Partitions) > 0 || doc.Spec.Collation != "" || !strings.EqualFold(strings.ReplaceAll(doc.Spec.Charset, "-", ""), "UTF8") {
		return result, errors.New("live SQLite requires UTF8, no custom collation and no partitions")
	}
	tables := make(map[string]map[string]sqlite.Column)
	names := make(map[string]bool)
	for _, t := range doc.Spec.Tables {
		if !allowed(t.Name) || names[strings.ToLower(t.Name)] {
			return result, errors.New("invalid, duplicate or reserved table name")
		}
		names[strings.ToLower(t.Name)] = true
		cols := make(map[string]sqlite.Column)
		seen := make(map[string]bool)
		for _, c := range t.Columns {
			if !allowed(c.Name) || seen[strings.ToLower(c.Name)] {
				return result, fmt.Errorf("invalid or duplicate column in %s", t.Name)
			}
			seen[strings.ToLower(c.Name)] = true
			cols[c.Name] = c
		}
		tables[t.Name] = cols
	}
	for _, t := range doc.Spec.Tables {
		item := table{name: t.Name}
		cols := tables[t.Name]
		keys := 0
		for _, c := range t.Columns {
			col, key, err := compileColumn(c)
			if err != nil {
				return result, fmt.Errorf("%s.%s: %w", t.Name, c.Name, err)
			}
			if key {
				keys++
			}
			item.columns = append(item.columns, col)
		}
		if keys != 1 {
			return result, fmt.Errorf("%s requires one primary key for live migrations", t.Name)
		}
		for _, idx := range t.Indexes {
			if !allowed(idx.Name) || names[strings.ToLower(idx.Name)] || len(idx.Columns) == 0 {
				return result, fmt.Errorf("invalid or duplicate index in %s", t.Name)
			}
			names[strings.ToLower(idx.Name)] = true
			var columns []string
			for _, col := range idx.Columns {
				if _, ok := cols[col]; !ok {
					return result, fmt.Errorf("unknown column for index %s", idx.Name)
				}
				columns = append(columns, quote(col))
			}
			prefix := "CREATE INDEX "
			if idx.Unique {
				prefix = "CREATE UNIQUE INDEX "
			}
			result.indexes = append(result.indexes, index{idx.Name, t.Name, prefix + quote(idx.Name) + " ON " + quote(t.Name) + " (" + strings.Join(columns, ", ") + ")"})
		}
		for _, fk := range t.ForeignKeys {
			_, local := cols[fk.Column]
			parent, remote := tables[fk.References.Table][fk.References.Column]
			if !allowed(fk.Name) || !local || !remote || !(parent.PrimaryKey || parent.Unique || strings.HasPrefix(strings.ToUpper(strings.Join(strings.Fields(parent.Type), " ")), "INTEGER PRIMARY KEY")) {
				return result, fmt.Errorf("invalid foreign key or missing unique target in %s", t.Name)
			}
			clause := "CONSTRAINT " + quote(fk.Name) + " FOREIGN KEY (" + quote(fk.Column) + ") REFERENCES " + quote(fk.References.Table) + " (" + quote(fk.References.Column) + ")"
			for _, part := range []struct{ event, action string }{{"DELETE", fk.OnDelete}, {"UPDATE", fk.OnUpdate}} {
				action := strings.ToUpper(part.action)
				switch action {
				case "":
				case "NO ACTION", "RESTRICT", "SET NULL", "SET DEFAULT", "CASCADE":
					clause += " ON " + part.event + " " + action
				default:
					return result, fmt.Errorf("unsupported foreign key action in %s", t.Name)
				}
			}
			item.constraints = append(item.constraints, clause)
		}
		for _, check := range t.Constraints {
			m := likeCheck.FindStringSubmatch(check.Expression)
			if !allowed(check.Name) || m == nil || cols[m[1]].Name == "" || strings.ContainsRune(check.Expression, 0) {
				return result, fmt.Errorf("only column LIKE 'pattern' checks are supported in %s", t.Name)
			}
			item.constraints = append(item.constraints, "CONSTRAINT "+quote(check.Name)+" CHECK ("+quote(m[1])+" LIKE "+literal(m[2])+")")
		}
		result.tables = append(result.tables, item)
	}
	return result, nil
}

func compileColumn(c sqlite.Column) (column, bool, error) {
	col := column{name: c.Name}
	typ := strings.ToUpper(strings.Join(strings.Fields(c.Type), " "))
	if typ == "INTEGER PRIMARY KEY" || typ == "INTEGER PRIMARY KEY AUTOINCREMENT" {
		c.PrimaryKey = true
		c.AutoIncrement = c.AutoIncrement || strings.HasSuffix(typ, "AUTOINCREMENT")
		typ = "INTEGER"
	}
	inlineTime := strings.HasSuffix(typ, " DEFAULT CURRENT_TIMESTAMP")
	if inlineTime {
		typ = strings.TrimSuffix(typ, " DEFAULT CURRENT_TIMESTAMP")
	}
	if !columnType.MatchString(typ) || (c.AutoIncrement && (!c.PrimaryKey || typ != "INTEGER")) || (inlineTime && c.Default != nil) {
		return col, false, errors.New("unsupported column type, default or auto_increment")
	}
	col.ddl = quote(c.Name) + " " + typ
	if c.PrimaryKey {
		col.ddl += " PRIMARY KEY"
	}
	if c.AutoIncrement {
		col.ddl += " AUTOINCREMENT"
	}
	if !c.Nullable && (!c.PrimaryKey || typ != "INTEGER") {
		col.ddl += " NOT NULL"
	}
	if c.Unique {
		col.ddl += " UNIQUE"
	}
	if inlineTime {
		col.ddl += " DEFAULT CURRENT_TIMESTAMP"
	}
	if c.Default != nil {
		switch v := c.Default.(type) {
		case int, int64, uint64:
			col.ddl += " DEFAULT " + fmt.Sprint(v)
		case bool:
			if v {
				col.ddl += " DEFAULT 1"
			} else {
				col.ddl += " DEFAULT 0"
			}
		case string:
			if strings.ContainsRune(v, 0) {
				return col, false, errors.New("invalid default")
			}
			col.ddl += " DEFAULT " + literal(v)
		default:
			return col, false, errors.New("default must be a string, integer or boolean")
		}
	}
	col.canAdd = c.Nullable && !c.PrimaryKey && !c.Unique && c.Default == nil && !inlineTime
	return col, c.PrimaryKey, nil
}

func (t table) createSQL(columns []column) string {
	var parts []string
	for _, col := range columns {
		parts = append(parts, col.ddl)
	}
	parts = append(parts, t.constraints...)
	return "CREATE TABLE " + quote(t.name) + " (" + strings.Join(parts, ", ") + ")"
}

// ValidateLive compiles an already validated manifest without opening the target.
func ValidateLive(data []byte) error { _, err := compile(data); return err }
