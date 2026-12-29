package mysql

import (
	"context"
	"database/sql"
	"errors"
)

var errDiverged = errors.New("MySQL schema differs from the recorded revision, review the live schema before continuing")

func rows(ctx context.Context, c *sql.Conn, query string, scan func(*sql.Rows) error) error {
	r, err := c.QueryContext(ctx, query)
	if err != nil {
		return dbError(err)
	}
	defer r.Close()
	for r.Next() {
		if err := scan(r); err != nil {
			return err
		}
	}
	if err := r.Err(); err != nil {
		return dbError(err)
	}
	return nil
}

const tablesSQL = `
SELECT t.TABLE_NAME,COALESCE(t.TABLE_COLLATION,''),
       COALESCE(t.ENGINE,'') <> 'InnoDB' OR t.TABLE_TYPE <> 'BASE TABLE'
       OR EXISTS(SELECT 1 FROM information_schema.TABLE_CONSTRAINTS k
           WHERE k.TABLE_SCHEMA=DATABASE() AND k.TABLE_NAME=t.TABLE_NAME
           AND k.CONSTRAINT_TYPE NOT IN ('PRIMARY KEY','UNIQUE','FOREIGN KEY'))
       OR EXISTS(SELECT 1 FROM information_schema.TRIGGERS g
           WHERE g.TRIGGER_SCHEMA=DATABASE() AND g.EVENT_OBJECT_TABLE=t.TABLE_NAME)
       OR EXISTS(SELECT 1 FROM information_schema.PARTITIONS p
           WHERE p.TABLE_SCHEMA=DATABASE() AND p.TABLE_NAME=t.TABLE_NAME AND p.PARTITION_NAME IS NOT NULL)
FROM information_schema.TABLES t WHERE t.TABLE_SCHEMA=DATABASE()`

const columnsSQL = `
SELECT TABLE_NAME,COLUMN_NAME,LOWER(COLUMN_TYPE),IS_NULLABLE='YES',COLUMN_KEY='PRI',
       LOWER(EXTRA),LOWER(COLUMN_DEFAULT),COALESCE(COLLATION_NAME,''),VERSION() LIKE '%MariaDB%'
FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() ORDER BY TABLE_NAME,ORDINAL_POSITION`

func inspect(ctx context.Context, c *sql.Conn) (schema, error) {
	result := schema{}
	err := rows(ctx, c, tablesSQL, func(r *sql.Rows) error {
		var name string
		t := newTable("")
		if err := r.Scan(&name, &t.Collation, &t.Unsupported); err != nil {
			return dbError(err)
		}
		if name != journal {
			result[name] = t
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = rows(ctx, c, columnsSQL, func(r *sql.Rows) error {
		var name, n, extra, collation string
		var def sql.NullString
		var maria bool
		var col column
		if err := r.Scan(&name, &n, &col.Type, &col.Nullable, &col.Primary, &extra, &def, &collation, &maria); err != nil {
			return dbError(err)
		}
		if name == journal {
			return nil
		}
		t := result[name]
		if t == nil {
			return errDiverged
		}
		col.Type = displayWidth.ReplaceAllString(col.Type, "$1$2")
		col.Auto = extra == "auto_increment"
		col.CurrentTime = def.String == "current_timestamp" || def.String == "current_timestamp()"
		if (def.Valid && !(maria && def.String == "null") && !col.CurrentTime) ||
			(extra != "" && !col.Auto && !(col.CurrentTime && extra == "default_generated")) ||
			(collation != "" && collation != t.Collation) {
			t.Unsupported = true
		}
		t.ColumnOrder = append(t.ColumnOrder, n)
		t.Columns[n] = col
		return nil
	})
	if err != nil {
		return nil, err
	}

	// MariaDB calls hidden indexes "ignored". Older servers expose neither.
	visible := "1"
	err = rows(ctx, c, `SELECT UPPER(COLUMN_NAME) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='information_schema'
		AND UPPER(TABLE_NAME)='STATISTICS' AND UPPER(COLUMN_NAME) IN ('IS_VISIBLE','IGNORED')`, func(r *sql.Rows) error {
		var field string
		if err := r.Scan(&field); err != nil {
			return dbError(err)
		}
		if field == "IS_VISIBLE" {
			visible = "IS_VISIBLE='YES'"
		} else {
			visible = "IGNORED='NO'"
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = rows(ctx, c, `SELECT TABLE_NAME,INDEX_NAME,COALESCE(COLUMN_NAME,''),NON_UNIQUE=0,
		INDEX_TYPE='BTREE' AND SUB_PART IS NULL AND COALESCE(COLLATION,'')='A' AND `+visible+`
		FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=DATABASE() ORDER BY TABLE_NAME,INDEX_NAME,SEQ_IN_INDEX`,
		func(r *sql.Rows) error {
			var name, i, col string
			var unique, supported bool
			if err := r.Scan(&name, &i, &col, &unique, &supported); err != nil {
				return dbError(err)
			}
			if name == journal {
				return nil
			}
			t := result[name]
			if t == nil {
				return errDiverged
			}
			if !supported || col == "" {
				t.Unsupported = true
			}
			if i != "PRIMARY" {
				idx := t.Indexes[i]
				idx.Unique = unique
				idx.Columns = append(idx.Columns, col)
				t.Indexes[i] = idx
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return result, inspectForeign(ctx, c, result)
}
