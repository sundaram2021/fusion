package postgres

import (
	"context"
	"database/sql"

	"github.com/lib/pq"
)

// Inspect pg_catalog under a fixed search_path. Anything we cannot represent
// faithfully, including row security or inheritance, blocks live changes.
const tableQuery = `
SELECT c.relname,c.oid::bigint,
 c.relkind <> 'r' OR c.relpersistence <> 'p' OR c.relrowsecurity OR c.relhasrules
 OR EXISTS (SELECT FROM pg_inherits WHERE inhparent=c.oid OR inhrelid=c.oid)
 OR EXISTS (SELECT FROM pg_trigger WHERE tgrelid=c.oid AND NOT tgisinternal)
 OR EXISTS (SELECT FROM pg_constraint WHERE conrelid=c.oid AND
    (contype NOT IN ('p','u','n','c','f') OR condeferrable OR NOT convalidated OR cardinality(conkey) IS DISTINCT FROM 1))
FROM pg_class c WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p')`

const columnQuery = `
SELECT c.relname,a.attname,a.attnum,format_type(a.atttypid,a.atttypmod),a.attnotnull,
 a.attidentity<>'' OR a.attgenerated<>'' OR a.attcollation<>t.typcollation,
 COALESCE(pg_get_expr(d.adbin,d.adrelid),''),
 pg_get_serial_sequence(format('public.%I', c.relname),a.attname)
FROM pg_attribute a
JOIN pg_class c ON c.oid=a.attrelid
JOIN pg_type t ON t.oid=a.atttypid
LEFT JOIN pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum
WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p')
 AND a.attnum>0 AND NOT a.attisdropped`

const indexQuery = `
SELECT c.relname,x.relname,x.oid::bigint,i.indisunique,COALESCE(con.contype::text,''),
 ARRAY(SELECT a.attname FROM unnest(i.indkey) WITH ORDINALITY k(num,pos)
       JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=k.num ORDER BY k.pos),
 NOT i.indisvalid OR NOT i.indisready,
 am.amname<>'btree' OR i.indpred IS NOT NULL OR i.indisreplident OR i.indisclustered
 OR i.indexprs IS NOT NULL OR i.indnkeyatts<>i.indnatts
 OR COALESCE((to_jsonb(i)->>'indnullsnotdistinct')::boolean,false)
 OR EXISTS (SELECT FROM unnest(i.indkey) WITH ORDINALITY k(num,pos)
    JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=k.num
    JOIN pg_opclass op ON op.oid=i.indclass[k.pos::int-1]
    WHERE i.indoption[k.pos::int-1]<>0 OR NOT op.opcdefault OR i.indcollation[k.pos::int-1]<>a.attcollation)
FROM pg_index i
JOIN pg_class c ON c.oid=i.indrelid
JOIN pg_class x ON x.oid=i.indexrelid
JOIN pg_am am ON am.oid=x.relam
LEFT JOIN pg_constraint con ON con.conrelid=c.oid AND con.conindid=x.oid AND con.contype IN ('p','u')
WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p')`

func inspect(ctx context.Context, tx *sql.Tx) (schema, error) {
	state := schema{}
	rows, err := tx.QueryContext(ctx, tableQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		t := newTable()
		if err := rows.Scan(&name, &t.OID, &t.Unsupported); err != nil {
			return nil, err
		}
		state[name] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.QueryContext(ctx, columnQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name, def string
		var col column
		var unsupported bool
		var sequence sql.NullString
		if err := rows.Scan(&table, &name, &col.Number, &col.Type, &col.Required, &unsupported, &def, &sequence); err != nil {
			return nil, err
		}
		t := state[table]
		if t == nil {
			return nil, errChanged
		}
		col.CurrentTime = def == "CURRENT_TIMESTAMP"
		col.Serial = sequence.Valid && def == "nextval("+pq.QuoteLiteral(sequence.String)+"::regclass)"
		if unsupported || (def != "" && !col.CurrentTime && !col.Serial) || sequence.Valid != col.Serial {
			t.Unsupported = true
		}
		t.Columns[name] = col
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.QueryContext(ctx, indexQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name, kind string
		var idx index
		var unsupported bool
		if err := rows.Scan(&table, &name, &idx.OID, &idx.Unique, &kind, pq.Array(&idx.Columns), &idx.Invalid, &unsupported); err != nil {
			return nil, err
		}
		t := state[table]
		if t == nil {
			return nil, errChanged
		}
		if unsupported || (kind != "" && (len(idx.Columns) != 1 || idx.Invalid)) {
			t.Unsupported = true
		} else if kind == "" {
			t.Indexes[name] = idx
		} else {
			n := idx.Columns[0]
			col, ok := t.Columns[n]
			if !ok {
				return nil, errChanged
			}
			if kind == "p" {
				col.Primary = true
			} else {
				col.Unique = true
			}
			t.Columns[n] = col
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return state, inspectConstraints(ctx, tx, state)
}
