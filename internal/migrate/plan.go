package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/sundaram2021/fusionDB/internal/report"
)

const journal = "_fusion_history"
const historySQL = "CREATE TABLE _fusion_history (id INTEGER PRIMARY KEY, before_hash TEXT NOT NULL, after_hash TEXT NOT NULL, changes TEXT NOT NULL)"

type object struct{ Kind, Name, DDL string }
type catalog struct {
	objects map[string]object
	hash    string
	journal bool
}

// Compare tokens without treating whitespace, identifier quotes or SQL keyword
// case as differences. Preserve string literals, including spaces in defaults.
var tokens = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|[a-zA-Z_0-9]+|[^[:space:]]`)

func canonical(sql string) string {
	parts := tokens.FindAllString(sql, -1)
	for i, p := range parts {
		if p[0] == '\'' {
			continue
		}
		if len(p) > 2 && p[0] == '"' && identifier.MatchString(p[1:len(p)-1]) {
			p = p[1 : len(p)-1]
		}
		parts[i] = strings.ToLower(p)
	}
	return strings.Join(parts, "\x00")
}

func inspect(ctx context.Context, tx *sql.Tx) (catalog, error) {
	c := catalog{objects: make(map[string]object)}
	rows, err := tx.QueryContext(ctx, "SELECT type, name, sql FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*' AND sql IS NOT NULL ORDER BY type, name")
	if err != nil {
		return c, err
	}
	defer rows.Close()
	sum := sha256.New()
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.Kind, &o.Name, &o.DDL); err != nil {
			return c, err
		}
		if o.Name == journal {
			if o.Kind != "table" || canonical(o.DDL) != canonical(historySQL) {
				return c, errors.New("incompatible Fusion history table")
			}
			c.journal = true
			continue
		}
		if !allowed(o.Name) {
			return c, errors.New("unsupported or reserved object name in target")
		}
		o.DDL = canonical(o.DDL)
		c.objects[o.Name] = o
		if err := json.NewEncoder(sum).Encode(o); err != nil {
			return c, err
		}
	}
	c.hash = hex.EncodeToString(sum.Sum(nil))
	return c, rows.Err()
}

// The journal stores identifiers, never executable SQL or manifest defaults.
type step struct {
	Kind      string
	Table     string
	Name      string
	From      string `json:",omitempty"`
	statement string
}

type plan struct {
	steps   []step
	blocked []string
}

func (p plan) report(out io.Writer) {
	if len(p.steps) == 0 && len(p.blocked) == 0 {
		fmt.Fprintln(out, "No schema changes")
		return
	}
	for _, s := range p.steps {
		switch s.Kind {
		case "table":
			report.Add(out, "create table", s.Table)
			fmt.Fprintf(out, "+ create table %s\n", s.Table)
		case "column":
			report.Add(out, "add column", s.Table+"."+s.Name)
			fmt.Fprintf(out, "+ add column %s.%s\n", s.Table, s.Name)
		case "retire", "retire index":
			label := "archive and remove column"
			if s.Kind == "retire index" {
				label = "remove index"
			}
			report.Add(out, label, s.Table+"."+s.Name)
			fmt.Fprintln(out, "-", label, s.Table+"."+s.Name)
		case "rename":
			name := s.Table + "." + s.From + " to " + s.Name
			report.Add(out, "rename column", name)
			fmt.Fprintln(out, "~ rename column", name)
		case "index":
			report.Add(out, "create index", s.Table+"."+s.Name)
			fmt.Fprintf(out, "+ create index %s on %s\n", s.Name, s.Table)
		}
	}
	sort.Strings(p.blocked)
	for _, msg := range p.blocked {
		report.Block(out, msg)
		fmt.Fprintln(out, "! blocked:", msg)
	}
}

func compare(ctx context.Context, tx *sql.Tx, wanted schema, live catalog) (plan, error) {
	var p plan
	matched := make(map[string]bool)
	for _, t := range wanted.tables {
		matched[t.name] = true
		obj, exists := live.objects[t.name]
		if !exists {
			p.steps = append(p.steps, step{Kind: "table", Table: t.name, statement: t.createSQL(t.columns)})
			continue
		}
		if obj.Kind != "table" {
			p.blocked = append(p.blocked, t.name+" is not a table")
			continue
		}
		// Project the desired definition onto existing columns. SQLite inserts
		// new columns before constraints, regardless of their manifest position.
		cols := make(map[string]column)
		for _, c := range t.columns {
			cols[c.name] = c
		}
		rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_xinfo(?) ORDER BY cid", t.name)
		if err != nil {
			return p, err
		}
		var existing []column
		extra := false
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return p, err
			}
			if c, ok := cols[name]; ok {
				existing = append(existing, c)
				delete(cols, name)
			} else {
				extra = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return p, err
		}
		if extra || canonical(t.createSQL(existing)) != obj.DDL {
			p.blocked = append(p.blocked, "table "+t.name+" has incompatible columns or constraints")
			continue
		}
		for _, c := range t.columns {
			if _, missing := cols[c.name]; !missing {
				continue
			}
			if !c.canAdd {
				p.blocked = append(p.blocked, "column "+t.name+"."+c.name+" must be nullable without a key or default")
				continue
			}
			p.steps = append(p.steps, step{Kind: "column", Table: t.name, Name: c.name, statement: "ALTER TABLE " + quote(t.name) + " ADD COLUMN " + c.ddl})
		}
	}
	for _, idx := range wanted.indexes {
		matched[idx.name] = true
		obj, exists := live.objects[idx.name]
		if !exists {
			p.steps = append(p.steps, step{Kind: "index", Table: idx.table, Name: idx.name, statement: idx.ddl})
		} else if obj.Kind != "index" || obj.DDL != canonical(idx.ddl) {
			p.blocked = append(p.blocked, "index "+idx.name+" differs")
		}
	}
	for name, obj := range live.objects {
		if !matched[name] {
			p.blocked = append(p.blocked, "unexpected "+obj.Kind+" "+name)
		}
	}
	return p, nil
}
