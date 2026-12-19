package source

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// GetIndexesForTables reads the non-primary indexes used by Oracle → GaussDB.
// Keep each batch in one statement so the index columns and PK markers agree,
// without an anti-join against ALL_CONSTRAINTS or a catalog-wide sort.
func (r *OracleReader) GetIndexesForTables(ctx context.Context, tables []string) ([]IndexInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names := slices.Clone(tables)
	slices.Sort(names)
	var indexes []IndexInfo
	for batch := range slices.Chunk(slices.Compact(names), 500) {
		values, err := r.oracleGaussDBIndexBatch(ctx, batch)
		if err != nil {
			return nil, err
		}
		if indexes == nil {
			indexes = values
		} else {
			indexes = append(indexes, values...)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return indexes, nil
}

func (r *OracleReader) oracleGaussDBIndexBatch(ctx context.Context, tables []string) ([]IndexInfo, error) {
	// go-ora binds positional arguments once per occurrence, including UNION branches.
	args := make([]any, 0, 2*(len(tables)+1))
	scope := func(alias string) string {
		args = append(args, r.owner)
		owner := ":" + strconv.Itoa(len(args))
		binds := make([]string, len(tables))
		for i, table := range tables {
			args = append(args, table)
			binds[i] = ":" + strconv.Itoa(len(args))
		}
		return alias + ".OWNER = " + owner + " AND " + alias + ".TABLE_NAME IN (" + strings.Join(binds, ",") + ")"
	}
	query := `SELECT i.TABLE_NAME, i.INDEX_NAME, ic.COLUMN_NAME, ic.COLUMN_POSITION, i.UNIQUENESS
		FROM ALL_INDEXES i JOIN ALL_IND_COLUMNS ic
		  ON ic.INDEX_OWNER = i.OWNER AND ic.INDEX_NAME = i.INDEX_NAME
		 AND ic.TABLE_OWNER = i.TABLE_OWNER AND ic.TABLE_NAME = i.TABLE_NAME
		WHERE i.TABLE_OWNER = i.OWNER AND ` + scope("i") + `
		UNION ALL
		SELECT c.TABLE_NAME, c.INDEX_NAME, NULL, 0, 'PRIMARY'
		FROM ALL_CONSTRAINTS c
		WHERE c.CONSTRAINT_TYPE = 'P' AND c.INDEX_OWNER = c.OWNER AND c.INDEX_NAME IS NOT NULL
		  AND ` + scope("c")
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type indexID struct{ table, name string }
	type column struct {
		name     string
		position int
	}
	type definition struct {
		unique  bool
		columns []column
	}
	byID := make(map[indexID]*definition)
	for rows.Next() {
		var id indexID
		var name sql.NullString
		var position int
		var kind string
		if err := rows.Scan(&id.table, &id.name, &name, &position, &kind); err != nil {
			return nil, err
		}
		if _, ok := slices.BinarySearch(tables, id.table); !ok {
			continue
		}
		// A PK marker can arrive before or after its physical index columns.
		if kind == "PRIMARY" {
			byID[id] = nil
			continue
		}
		item, found := byID[id]
		if !found {
			item = &definition{unique: strings.EqualFold(kind, "UNIQUE")}
			byID[id] = item
		}
		if item != nil {
			item.columns = append(item.columns, column{name.String, position})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ids := slices.SortedFunc(maps.Keys(byID), func(a, b indexID) int {
		return cmp.Or(cmp.Compare(a.table, b.table), cmp.Compare(a.name, b.name))
	})
	indexes := make([]IndexInfo, 0, len(ids))
	for _, id := range ids {
		item := byID[id]
		if item == nil {
			continue
		}
		columns := make([]string, len(item.columns))
		for _, col := range item.columns {
			if col.name == "" || col.position < 1 || col.position > len(columns) || columns[col.position-1] != "" {
				return nil, fmt.Errorf("Oracle 索引 %s.%s 的列元数据不完整或重复", id.table, id.name)
			}
			columns[col.position-1] = col.name
		}
		indexes = append(indexes, IndexInfo{TableName: id.table, IndexName: id.name, IsUnique: item.unique, Columns: columns})
	}
	return indexes, nil
}
