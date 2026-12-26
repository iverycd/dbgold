package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// OracleGBase8aReader leaves the shared Oracle reader untouched. Each plan
// owns the sequence bindings and diagnostics of the tables it actually reads.
type OracleGBase8aReader struct {
	*OracleReader
	dataOnly bool
	plans    sync.Map // table name -> oracle8aMetadata, immutable after discovery
}

type oracle8aMetadata struct {
	auto     oracle8aBinding
	warnings []string
}

func NewOracleGBase8aReader(r *OracleReader, dataOnly bool) *OracleGBase8aReader {
	return &OracleGBase8aReader{OracleReader: r, dataOnly: dataOnly}
}

var _ GBase8aTableSource = (*OracleGBase8aReader)(nil)

func (r *OracleGBase8aReader) CheckGBase8aSource(ctx context.Context) (string, error) {
	var owner string
	if err := r.db.QueryRowContext(ctx, "SELECT USERNAME FROM ALL_USERS WHERE USERNAME=:1", r.owner).Scan(&owner); err != nil {
		return "", fmt.Errorf("读取 Oracle 用户 %s 失败: %w", r.owner, err)
	}
	return fmt.Sprintf("Oracle %d", r.version), nil
}

// A materialized view has a backing table in ALL_TABLES. Do not copy that
// table or physical IOT overflow structures as independent logical roots.
const oracle8aTables = `SELECT TABLE_NAME FROM ALL_TABLES t
 WHERE t.OWNER=:1 AND t.TEMPORARY='N' AND t.NESTED='NO' AND t.SECONDARY='N'
 AND (t.IOT_TYPE IS NULL OR t.IOT_TYPE='IOT')
 AND NOT EXISTS (SELECT 1 FROM ALL_MVIEWS v WHERE v.OWNER=t.OWNER AND v.MVIEW_NAME=t.TABLE_NAME)`

func (r *OracleGBase8aReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	return scopedSQLTables(ctx, r.db.QueryContext, r.owner, names, oracle8aTables, true)
}

func (r *OracleGBase8aReader) ListTables(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, oracle8aTables+" ORDER BY TABLE_NAME", r.owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

func (r *OracleGBase8aReader) tableName(table string) string {
	return quoteOracleIdentifier(r.owner) + "." + quoteOracleIdentifier(table)
}

func (r *OracleGBase8aReader) GetTableSourceDDL(ctx context.Context, table string) (string, error) {
	var ddl string
	if err := r.db.QueryRowContext(ctx, `SELECT DBMS_METADATA.GET_DDL('TABLE',:1,:2) FROM DUAL`, table, r.owner).Scan(&ddl); err != nil {
		return "", fmt.Errorf("读取 Oracle 表 %s 的源 DDL 失败，请检查 DBMS_METADATA 权限: %w", table, err)
	}
	if strings.TrimSpace(ddl) == "" {
		return "", fmt.Errorf("表 %s 的 Oracle 源 DDL 为空", table)
	}
	// Table DDL includes constraint indexes, but not independent indexes.
	rows, err := r.db.QueryContext(ctx, `SELECT DBMS_METADATA.GET_DDL('INDEX',i.INDEX_NAME,i.OWNER)
 FROM ALL_INDEXES i WHERE i.TABLE_OWNER=:1 AND i.TABLE_NAME=:2
 AND i.INDEX_TYPE NOT IN ('LOB','IOT - TOP') AND i.GENERATED='N'
 AND NOT EXISTS (SELECT 1 FROM ALL_CONSTRAINTS k WHERE k.INDEX_OWNER=i.OWNER
 AND k.INDEX_NAME=i.INDEX_NAME AND k.CONSTRAINT_TYPE IN ('P','U')) ORDER BY i.OWNER,i.INDEX_NAME`, r.owner, table)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	definitions := []string{strings.TrimSpace(ddl)}
	for rows.Next() {
		var index string
		if err := rows.Scan(&index); err != nil {
			return "", err
		}
		definitions = append(definitions, strings.TrimSpace(index))
	}
	return strings.Join(definitions, ";\n"), rows.Err()
}

func (r *OracleGBase8aReader) GetCommentsForTables(ctx context.Context, tables []string) ([]CommentInfo, error) {
	var comments []CommentInfo
	for _, table := range tables {
		rows, err := r.db.QueryContext(ctx, `SELECT NULL,COMMENTS FROM ALL_TAB_COMMENTS
 WHERE OWNER=:1 AND TABLE_NAME=:2 AND COMMENTS IS NOT NULL UNION ALL
 SELECT COLUMN_NAME,COMMENTS FROM ALL_COL_COMMENTS
 WHERE OWNER=:3 AND TABLE_NAME=:4 AND COMMENTS IS NOT NULL`, r.owner, table, r.owner, table)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name sql.NullString
			var text string
			if err := rows.Scan(&name, &text); err != nil {
				rows.Close()
				return nil, err
			}
			comments = append(comments, CommentInfo{TableName: table, ColumnName: name.String, Comment: text})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return comments, nil
}

func (r *OracleGBase8aReader) GBase8aTable(ctx context.Context, table string) (*TableDDLInfo, error) {
	if table == "" {
		return nil, fmt.Errorf("读取 Oracle 表定义需要指定表名")
	}
	// Reuse the table-scoped dictionary reader for byte/character semantics,
	// virtual columns and 12c+ identities. Do not reuse stale DDL across plans.
	reader := &OracleDamengReader{OracleReader: r.OracleReader, readDefaultOnNull: r.version >= 12}
	info, err := reader.GetTableDDLInfo(ctx, table)
	if err != nil {
		return nil, err
	}
	profiles, err := r.mapColumns(info)
	if err != nil {
		return nil, err
	}
	info.Partition, err = r.PartitionMetadata(ctx, table)
	if err != nil {
		return nil, err
	}
	if p := info.Partition; p != nil {
		if p.Unsupported != "" {
			return nil, fmt.Errorf("Oracle 表 %s 的分区定义不可核验: %s", table, p.Unsupported)
		}
		// Reject unsupported physical scans before profiling unrelated
		// numeric columns or looking for triggers on a blocked table.
		if p.Method != "RANGE" && p.Method != "LIST" || len(p.Keys) != 1 || p.Keys[0].Column == "" || p.Automatic != "" || p.Interval != nil {
			return nil, fmt.Errorf("表 %s 的 Oracle %s 分区无法按单列静态 RANGE 或 LIST 分区迁移", table, p.Method)
		}
		for _, leaf := range p.Partitions {
			if leaf.Subpartition != nil {
				return nil, fmt.Errorf("表 %s 含有无法等价保留的 Oracle 子分区", table)
			}
		}
		if profiles[p.Keys[0].Column] != nil {
			return nil, fmt.Errorf("Oracle 分区键 %s 没有固定十进制精度，不能按现有数据推断路由", p.Keys[0].Column)
		}
	}
	meta := oracle8aMetadata{}
	if err := r.profileNumbers(ctx, info, profiles, &meta); err != nil {
		return nil, err
	}
	if !r.dataOnly {
		comments, err := r.GetCommentsForTables(ctx, []string{table})
		if err != nil {
			return nil, fmt.Errorf("读取 Oracle 表 %s 的注释: %w", table, err)
		}
		byName := make(map[string]string, len(comments))
		for _, v := range comments {
			byName[v.ColumnName] = v.Comment
		}
		info.Comment = byName[""]
		for i := range info.Columns {
			info.Columns[i].Comment = byName[info.Columns[i].Name]
		}
		if err := r.discoverAuto(ctx, info, &meta); err != nil {
			return nil, err
		}
	}
	r.plans.Store(table, meta)
	return info, nil
}

func (r *OracleGBase8aReader) GBase8aWarnings(table string) []string {
	if v, ok := r.plans.Load(table); ok {
		return slices.Clone(v.(oracle8aMetadata).warnings)
	}
	return nil
}

func (r *OracleGBase8aReader) GBase8aForeignKeys(ctx context.Context, table string) ([]FKInfo, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT c.CONSTRAINT_NAME,cc.COLUMN_NAME,c.R_OWNER,p.TABLE_NAME,pc.COLUMN_NAME,c.DELETE_RULE
 FROM ALL_CONSTRAINTS c JOIN ALL_CONS_COLUMNS cc ON c.OWNER=cc.OWNER AND c.CONSTRAINT_NAME=cc.CONSTRAINT_NAME
 LEFT JOIN ALL_CONSTRAINTS p ON c.R_OWNER=p.OWNER AND c.R_CONSTRAINT_NAME=p.CONSTRAINT_NAME
 LEFT JOIN ALL_CONS_COLUMNS pc ON p.OWNER=pc.OWNER AND p.CONSTRAINT_NAME=pc.CONSTRAINT_NAME AND cc.POSITION=pc.POSITION
 WHERE c.CONSTRAINT_TYPE='R' AND c.OWNER=:1 AND c.TABLE_NAME=:2 ORDER BY c.CONSTRAINT_NAME,cc.POSITION`, r.owner, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []FKInfo
	for rows.Next() {
		var name, col, owner, onDelete string
		var parent, ref sql.NullString
		if err := rows.Scan(&name, &col, &owner, &parent, &ref, &onDelete); err != nil {
			return nil, err
		}
		if len(keys) == 0 || keys[len(keys)-1].ConstraintName != name {
			keys = append(keys, FKInfo{ConstraintName: name, TableName: table, RefSchema: owner, RefTable: parent.String, OnDelete: onDelete, OnUpdate: "NO ACTION"})
		}
		key := &keys[len(keys)-1]
		key.Columns = append(key.Columns, col)
		key.RefColumns = append(key.RefColumns, ref.String)
	}
	return keys, rows.Err()
}

func (r *OracleGBase8aReader) PartitionHasChecks(ctx context.Context, table string) (bool, error) {
	// SEARCH_CONDITION is a LONG, so exclude implicit NOT NULL declarations
	// after reading the selected table rather than filtering LONG in SQL.
	rows, err := r.db.QueryContext(ctx, `SELECT c.SEARCH_CONDITION,k.COLUMN_NAME FROM ALL_CONSTRAINTS c
 LEFT JOIN ALL_CONS_COLUMNS k ON c.OWNER=k.OWNER AND c.CONSTRAINT_NAME=k.CONSTRAINT_NAME
 WHERE c.OWNER=:1 AND c.TABLE_NAME=:2 AND c.CONSTRAINT_TYPE='C'`, r.owner, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var condition, col sql.NullString
		if err := rows.Scan(&condition, &col); err != nil {
			return false, err
		}
		if !col.Valid || strings.TrimSpace(condition.String) != quoteOracleIdentifier(col.String)+" IS NOT NULL" {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (r *OracleGBase8aReader) PartitionIndexes(ctx context.Context, table string) ([]IndexInfo, error) {
	indexes, err := r.OracleReader.PartitionIndexes(ctx, table)
	if err != nil {
		return nil, err
	}
	out := indexes[:0]
	for _, idx := range indexes {
		if idx.Method == "LOB" {
			continue
		}
		if idx.Method == "NORMAL" {
			idx.Method = "BTREE"
		}
		out = append(out, idx)
	}
	return out, nil
}

func (r *OracleGBase8aReader) GBase8aLeafCounts(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	if spec != nil {
		return r.CountPartitionRows(ctx, table, spec)
	}
	var n int64
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+r.tableName(table)).Scan(&n); err != nil {
		return nil, err
	}
	return map[string]int64{"": n}, nil
}
