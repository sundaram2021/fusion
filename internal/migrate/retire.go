package migrate

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"reflect"

	"github.com/sundaram2021/fusionDB/internal/report"
)

type retirement struct {
	prior   []byte
	archive string
}

// Retire is deliberately separate from ordinary apply. Both complete manifests
// must describe exactly one supported removal and no unrelated changes.
func Retire(ctx context.Context, op string, data []byte, target string, yes bool, out io.Writer, prior []byte, archive string) error {
	if op != "plan" && op != "apply" || len(prior) == 0 {
		return errors.New("plan or apply a retirement with the previous manifest")
	}
	if op == "apply" && (!report.Approved(ctx) || archive == "") {
		return errors.New("retirement requires a reviewed plan and an archive")
	}
	return run(ctx, op, data, target, yes, out, &retirement{prior, archive})
}

func retirePlan(ctx context.Context, tx *sql.Tx, prior []byte, desired schema, live catalog) (plan, error) {
	old, err := compile(prior)
	if err != nil {
		return plan{}, err
	}
	before, err := compare(ctx, tx, old, live)
	if err != nil {
		return plan{}, err
	}
	if len(before.steps)+len(before.blocked) > 0 {
		return plan{blocked: []string{"retirement requires an exact match with the prior schema"}}, nil
	}
	unsupported := plan{blocked: []string{"retire one nullable column without a key, default or dependent constraint and only its single-column nonunique indexes"}}
	var removed step
	for i, t := range old.tables {
		if i >= len(desired.tables) || t.name != desired.tables[i].name {
			return unsupported, nil
		}
		want := desired.tables[i]
		var kept []column
		for _, c := range t.columns {
			if len(kept) < len(want.columns) && c == want.columns[len(kept)] {
				kept = append(kept, c)
				continue
			}
			if removed.Table != "" || !c.canAdd {
				return unsupported, nil
			}
			removed = step{Kind: "retire", Table: t.name, Name: c.name, statement: "ALTER TABLE " + quote(t.name) + " DROP COLUMN " + quote(c.name)}
		}
		old.tables[i].columns = kept
	}
	if removed.Table == "" {
		return unsupported, nil
	}
	var p plan
	var kept []index
	for _, idx := range old.indexes {
		if idx.table == removed.Table && idx.ddl == "CREATE INDEX "+quote(idx.name)+" ON "+quote(idx.table)+" ("+quote(removed.Name)+")" {
			p.steps = append(p.steps, step{Kind: "retire index", Table: idx.table, Name: idx.name, statement: "DROP INDEX " + quote(idx.name)})
		} else {
			kept = append(kept, idx)
		}
	}
	old.indexes = kept
	if !reflect.DeepEqual(old, desired) {
		return unsupported, nil
	}
	p.steps = append(p.steps, removed)
	return p, nil
}
