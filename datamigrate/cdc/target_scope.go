package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Catalog reads must remain bounded by the actual source/transaction scope.
// Only trusted catalog constants provide column names. Even table names with
// quotes are ordinary bind parameters.
type scopedPostgresMetadata struct {
	db      targetMetadataReader
	names   []string
	product string
}

func scopedPostgresQuery(query string, count int, product string) (string, error) {
	if count <= 0 || count > damengMetadataBatchSize {
		return "", fmt.Errorf("无效的 PG 系列 CDC 元数据批量大小 %d", count)
	}
	var column string
	switch query {
	case loadTargetTablesSQL, loadTargetColumnsSQL:
		column = "table_name"
	case loadTargetUniqueIndexesSQL:
		column = "target_table.relname"
		if product == "postgres" || product == "" {
			// PostgreSQL 11 added INCLUDE attributes to indkey. Recover only
			// key attributes. Older catalogs lack indnkeyatts altogether.
			query = strings.Replace(query, "i.indkey::text", "i.indkey::text || ':' || COALESCE(row_to_json(i)->>'indnkeyatts',i.indnatts::text)", 1)
		} else if product == "gaussdb" {
			query = strings.Replace(query, "i.indkey::text", "i.indkey::text || ':' || i.indnkeyatts::text", 1)
		}
	case targetBusinessTriggersSQL:
		column = "t.relname"
	default:
		return "", fmt.Errorf("未知 PG 系列 CDC 元数据查询")
	}
	marks := make([]string, count)
	for i := range marks {
		marks[i] = "$" + strconv.Itoa(i+2)
	}
	predicate := " AND " + column + " IN (" + strings.Join(marks, ",") + ")"
	if query == targetBusinessTriggersSQL && (product == "postgres" || product == "") {
		// An insert into the root can fire a trigger on a leaf partition.
		// PostgreSQL LOCK TABLE (without ONLY) locks these descendants too.
		return `WITH RECURSIVE affected(root,relid) AS (
			SELECT t.relname,t.oid FROM pg_catalog.pg_class t JOIN pg_catalog.pg_namespace n ON n.oid=t.relnamespace
			WHERE n.nspname=$1` + predicate + `
			UNION SELECT a.root,i.inhrelid FROM affected a JOIN pg_catalog.pg_inherits i ON i.inhparent=a.relid)
			SELECT a.root,g.tgname FROM affected a JOIN pg_catalog.pg_trigger g ON g.tgrelid=a.relid
			WHERE NOT g.tgisinternal AND g.tgenabled<>'D' ORDER BY a.root,g.tgname`, nil
	}
	if i := strings.LastIndex(query, "ORDER BY "); i >= 0 {
		return query[:i] + predicate + " " + query[i:], nil
	}
	return query + predicate, nil
}

func (s scopedPostgresMetadata) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q, err := scopedPostgresQuery(query, len(s.names), s.product)
	if err != nil {
		return nil, err
	}
	for _, n := range s.names {
		args = append(args, n)
	}
	traceTargetQuery(ctx)
	return s.db.QueryContext(ctx, q, args...)
}

func eachTargetBatch(cfg Config, tables []TableInfo, db targetMetadataReader, f func(targetMetadataReader) error) error {
	for batch := range slices.Chunk(damengTargetNames(cfg, tables), damengMetadataBatchSize) {
		var scoped targetMetadataReader = scopedPostgresMetadata{db: db, names: batch, product: cfg.TargetDBType}
		if cfg.TargetDBType == "dameng" {
			scoped = scopedDamengMetadata{db: db, names: batch}
		}
		if err := f(scoped); err != nil {
			return err
		}
	}
	return nil
}

func loadScopedTargetMetadata(ctx context.Context, db targetMetadataReader, cfg Config, tables []TableInfo, indexes bool) (targetSchemaMetadata, error) {
	result := targetSchemaMetadata{Tables: map[string]*targetTableMetadata{}}
	err := eachTargetBatch(cfg, tables, db, func(scoped targetMetadataReader) error {
		loader := loadPostgresMetadata
		if cfg.TargetDBType == "dameng" {
			loader = loadDamengMetadata
		}
		batch, err := loader(ctx, scoped, targetSchemaName(cfg), indexes)
		if err != nil {
			return err
		}
		for name, table := range batch.Tables {
			result.Tables[name] = table
		}
		return nil
	})
	return result, err
}

func validateTargetNames(cfg Config, tables []TableInfo, limit int) []string {
	if cfg.TargetDBType == "dameng" {
		return validateDamengNames(cfg, tables)
	}
	var issues []string
	validate := func(label, name string, seen map[string]string) {
		mapped := targetObjectName(cfg, name)
		switch {
		case mapped == "" || !utf8.ValidString(mapped) || strings.ContainsRune(mapped, 0):
			issues = append(issues, fmt.Sprintf("%s %q 不是有效的目标标识符", label, name))
		case limit > 0 && len(mapped) > limit:
			issues = append(issues, fmt.Sprintf("%s %s 的目标标识符超过 %d 字节，不能安全映射", label, name, limit))
		case seen[mapped] != "":
			issues = append(issues, fmt.Sprintf("%s %s 与 %s 映射到相同目标标识符 %s", label, seen[mapped], name, mapped))
		}
		seen[mapped] = name
	}
	seen := map[string]string{}
	for _, t := range tables {
		validate("源表", t.Name, seen)
		if targetTableName(cfg, t.Name) == CheckpointTableName {
			issues = append(issues, "源表名与 CDC 保留表冲突: "+t.Name)
		}
		cols := map[string]string{}
		for _, col := range t.Columns {
			validate("源表 "+t.Name+" 的列", col, cols)
		}
	}
	return issues
}

func targetIdentifierLimit(ctx context.Context, db *sql.DB, cfg Config) (int, error) {
	if cfg.TargetDBType == "dameng" {
		return 0, nil
	}
	var limit int
	if err := db.QueryRowContext(ctx, `SHOW max_identifier_length`).Scan(&limit); err != nil {
		return 0, fmt.Errorf("读取目标标识符长度限制失败: %w", err)
	}
	if limit <= 0 || len(cfg.TargetSchema) > limit {
		return 0, fmt.Errorf("目标模式名 %s 与标识符长度限制 %d 不匹配", cfg.TargetSchema, limit)
	}
	return limit, nil
}

// This is an execution guard. It never changes the locator selected when the
// checkpoint was established and is separate from optional constraint checks.
func validateFrozenTarget(ctx context.Context, applier targetApplier, tables []TableInfo) error {
	var cfg Config
	var db *sql.DB
	switch a := applier.(type) {
	case *PostgresApplier:
		cfg, db = a.cfg, a.db
	case *DamengApplier:
		cfg, db = a.cfg, a.db
	default:
		return fmt.Errorf("CDC 目标不支持定位校验")
	}
	if len(tables) == 0 {
		return fmt.Errorf("没有有效的 CDC 目标表")
	}
	limit, err := targetIdentifierLimit(ctx, db, cfg)
	if err != nil {
		return err
	}
	if issues := validateTargetNames(cfg, tables, limit); len(issues) > 0 {
		return fmt.Errorf("CDC 目标名称无效: %s", strings.Join(issues, "、"))
	}
	meta, err := loadScopedTargetMetadata(ctx, db, cfg, tables, true)
	if err != nil {
		return err
	}
	return checkFrozenLocators(cfg, tables, meta)
}

func checkFrozenLocators(cfg Config, tables []TableInfo, meta targetSchemaMetadata) error {
	for i := range tables {
		t := &tables[i]
		target := meta.Tables[targetTableName(cfg, t.Name)]
		if target == nil {
			return fmt.Errorf("CDC 目标表 %s 不存在", t.Name)
		}
		for _, c := range t.Columns {
			if !target.ColumnNames[targetObjectName(cfg, c)] {
				return fmt.Errorf("CDC 目标表 %s 缺少列 %s", t.Name, c)
			}
		}
		if err := checkTargetPrecision(cfg, *t, target); err != nil {
			return err
		}
		valid := false
		switch t.LocatorStrategy {
		case LocatorPrimaryKey:
			valid = slices.Equal(t.LocatorColumns, columnNamesAt(t, t.PrimaryKey))
		case LocatorUniqueKey:
			for _, idx := range t.UniqueIndexes {
				if idx.Name == t.LocatorIndex && slices.Equal(t.LocatorColumns, idx.Columns) {
					valid = true
					break
				}
			}
		case LocatorFullRow:
			if slices.Equal(t.LocatorColumns, t.Columns) && len(t.Columns) > 0 {
				continue
			}
		}
		if !valid || len(t.LocatorColumns) == 0 {
			return fmt.Errorf("表 %s 冻结定位策略与源结构不一致", t.Name)
		}
		names := make([]string, len(t.LocatorColumns))
		for j, col := range t.LocatorColumns {
			names[j] = targetObjectName(cfg, col)
		}
		if !slices.ContainsFunc(target.UniqueSets, func(key []string) bool { return sameColumnSet(key, names) }) {
			return fmt.Errorf("表 %s 冻结定位键 %v 已失去唯一性保障，停止写入并保留检查点", t.Name, names)
		}
	}
	return nil
}

const postgresObjectIDSQL = `SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')`
const damengObjectIDSQL = `SELECT OBJECT_ID FROM ALL_OBJECTS WHERE OWNER=? AND OBJECT_NAME=? AND OBJECT_TYPE='TABLE'`

// TargetObjectID captures the identity of a table just created by this job.
// table is the original MySQL name. An unknown identity never authorizes DROP.
func TargetObjectID(ctx context.Context, cfg Config, table string) (int64, error) {
	lookup, closeTracker, err := NewObjectTracker(cfg)
	if err != nil {
		return 0, err
	}
	defer closeTracker()
	return lookup(ctx, table)
}

// NewObjectTracker shares one bounded connection pool for all successful
// CREATE callbacks of the same snapshot. Never re-read an object's identity
// to grant cleanup authority after the review has been published.
func NewObjectTracker(cfg Config) (func(context.Context, string) (int64, error), func(), error) {
	db, err := openTargetDB(cfg)
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	q := postgresObjectIDSQL
	if cfg.TargetDBType == "dameng" {
		q = damengObjectIDSQL
	}
	lookup := func(ctx context.Context, table string) (int64, error) {
		var id int64
		err := db.QueryRowContext(ctx, q, targetSchemaName(cfg), targetTableName(cfg, table)).Scan(&id)
		if err != nil {
			return 0, fmt.Errorf("核对新建目标表 %s 的对象 ID 失败: %w", table, err)
		}
		if id <= 0 {
			return 0, fmt.Errorf("目标表 %s 的对象 ID 无效", table)
		}
		return id, nil
	}
	return lookup, func() { _ = db.Close() }, nil
}
