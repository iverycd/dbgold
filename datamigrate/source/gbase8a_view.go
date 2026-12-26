package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// GBase8aView holds the unmodified SELECT and catalog bindings for one view.
// In particular, an Oracle view's declared output names need not be present in TEXT.
type GBase8aView struct {
	SQL       string
	Columns   []ColumnInfo
	Relations map[string][]ColumnInfo
}

// ReadGBase8aView never retrieves definitions of unselected views. Reading the
// actual dependencies also prevents a deparsed, unqualified reference from
// silently binding to an unrelated table in another schema.
func ReadGBase8aView(ctx context.Context, reader Reader, name string) (GBase8aView, error) {
	v := GBase8aView{Relations: map[string][]ColumnInfo{}}
	var db *sql.DB
	var owner, body, columns, deps string
	switch r := reader.(type) {
	case *OracleReader:
		db, owner = r.db, r.owner
		body = "SELECT TEXT FROM ALL_VIEWS WHERE OWNER=:1 AND VIEW_NAME=:2"
		columns = "SELECT COLUMN_NAME, DATA_TYPE FROM ALL_TAB_COLUMNS WHERE OWNER=:1 AND TABLE_NAME=:2 ORDER BY COLUMN_ID"
		deps = "SELECT DISTINCT REFERENCED_OWNER,REFERENCED_NAME FROM ALL_DEPENDENCIES WHERE OWNER=:1 AND NAME=:2 AND TYPE='VIEW' AND REFERENCED_TYPE IN ('TABLE','VIEW')"
	case *PostgresReader:
		db, owner = r.db, r.schema
		body = "SELECT pg_catalog.pg_get_viewdef(c.oid,true) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind='v'"
		columns = "SELECT a.attname,t.typname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid JOIN pg_catalog.pg_type t ON t.oid=a.atttypid WHERE n.nspname=$1 AND c.relname=$2 AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum"
		deps = `SELECT DISTINCT rn.nspname,rel.relname FROM pg_catalog.pg_class c
            JOIN pg_catalog.pg_namespace ns ON ns.oid=c.relnamespace
            JOIN pg_catalog.pg_rewrite rw ON rw.ev_class=c.oid
            JOIN pg_catalog.pg_depend d ON d.classid='pg_catalog.pg_rewrite'::regclass AND d.objid=rw.oid AND d.refclassid='pg_catalog.pg_class'::regclass
            JOIN pg_catalog.pg_class rel ON rel.oid=d.refobjid
            JOIN pg_catalog.pg_namespace rn ON rn.oid=rel.relnamespace
            WHERE ns.nspname=$1 AND c.relname=$2 AND rel.oid<>c.oid`
	default:
		return v, fmt.Errorf("不支持的视图来源")
	}
	if err := db.QueryRowContext(ctx, body, owner, name).Scan(&v.SQL); err != nil {
		return v, fmt.Errorf("读取源视图 %s: %w", name, err)
	}
	if strings.TrimSpace(v.SQL) == "" {
		return v, fmt.Errorf("源视图 %s 的定义不可见", name)
	}
	readColumns := func(table string) ([]ColumnInfo, error) {
		rows, err := db.QueryContext(ctx, columns, owner, table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var cols []ColumnInfo
		for rows.Next() {
			var c ColumnInfo
			if err := rows.Scan(&c.Name, &c.DataType); err != nil {
				return nil, err
			}
			cols = append(cols, c)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(cols) == 0 {
			return nil, fmt.Errorf("无法读取 %s 的列定义", table)
		}
		return cols, nil
	}
	var err error
	if v.Columns, err = readColumns(name); err != nil {
		return v, err
	}
	rows, err := db.QueryContext(ctx, deps, owner, name)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var schema, table string
		if err = rows.Scan(&schema, &table); err != nil {
			rows.Close()
			return v, err
		}
		if schema != owner {
			rows.Close()
			return v, fmt.Errorf("视图引用其他模式 %s.%s，需人工适配", schema, table)
		}
		v.Relations[table] = nil
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return v, err
	}
	if err = rows.Close(); err != nil {
		return v, err
	}
	for table := range v.Relations {
		if v.Relations[table], err = readColumns(table); err != nil {
			return v, err
		}
	}
	return v, nil
}
