package datamigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

type nativeBatchReader interface {
	NativeIndexesForTables(context.Context, []string) ([]source.IndexInfo, error)
	GetCommentsForTables(context.Context, []string) ([]source.CommentInfo, error)
}

var _ nativeBatchReader = (*source.MySQLReader)(nil)

// The batch only lives for one planning step. In particular, no catalog
// answers or SHOW CREATE connections are shared with execution or recovery.
type nativePlanBatch struct {
	*Migrator
	names []string
	bulk  bool
}

func (b nativePlanBatch) active() []*nativeMySQLTable {
	tables := make([]*nativeMySQLTable, 0, len(b.names))
	for _, name := range b.names {
		if t := b.mysqlNative.tables[name]; t.Status != "blocked" {
			tables = append(tables, t)
		}
	}
	return tables
}

func (b nativePlanBatch) each(ctx context.Context, check func(*nativeMySQLTable) error) error {
	for _, t := range b.active() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := check(t); err != nil {
			if isMigrationTaskError(err) {
				return err
			}
			b.blockPartitionTable(t.PartitionTableResult, err)
		}
	}
	return ctx.Err()
}

type nativeTableInfo struct {
	kind, engine, collation string
}

func (n *nativeMySQLRun) catalogSide(target bool) (*sql.DB, nativeMySQLProfile, func(*nativeMySQLTable) string) {
	if target {
		return n.dst, n.to, func(t *nativeMySQLTable) string { return t.Target }
	}
	return n.src, n.from, func(t *nativeMySQLTable) string { return t.SourceTable }
}

func (p nativeMySQLProfile) key(name string) string {
	if p.fold != 0 {
		return strings.ToLower(name)
	}
	return name
}

func nativeScope(schema string, names []string) (string, []any) {
	args := make([]any, len(names)+1)
	args[0] = schema
	for i, name := range names {
		args[i+1] = name
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + ")", args
}

func nativeTableCatalog(ctx context.Context, db *sql.DB, profile nativeMySQLProfile, names []string) (map[string]nativeTableInfo, error) {
	filter, args := nativeScope(profile.schema, names)
	rows, err := db.QueryContext(ctx, "SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,COALESCE(ENGINE,''),COALESCE(TABLE_COLLATION,'') FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME IN "+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[string]nativeTableInfo, len(names))
	for rows.Next() {
		var schema, table string
		var meta nativeTableInfo
		if err := rows.Scan(&schema, &table, &meta.kind, &meta.engine, &meta.collation); err != nil {
			return nil, err
		}
		if profile.key(schema) != profile.key(profile.schema) {
			continue
		}
		key := profile.key(table)
		if _, duplicate := found[key]; duplicate {
			return nil, fmt.Errorf("MySQL 目录中表名 %s 不唯一", table)
		}
		found[key] = meta
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return found, nil
}

// Use a successful empty answer only for target absence. A missing source
// entry, an incomplete result set, or an unsupported query gets a local retry.
func (b nativePlanBatch) tableInfo(ctx context.Context, target bool) (map[string]nativeTableInfo, error) {
	db, profile, name := b.mysqlNative.catalogSide(target)
	var catalog map[string]nativeTableInfo
	if b.bulk {
		var names []string
		for _, t := range b.active() {
			names = append(names, name(t))
		}
		if len(names) > 0 {
			var err error
			catalog, err = nativeTableCatalog(ctx, db, profile, names)
			if isMigrationTaskError(err) {
				return nil, err
			}
		}
	}
	out := make(map[string]nativeTableInfo, len(b.names))
	err := b.each(ctx, func(t *nativeMySQLTable) error {
		table := name(t)
		meta, exists := catalog[profile.key(table)]
		if catalog == nil || !exists && !target {
			var err error
			meta.kind, meta.engine, meta.collation, err = nativeTableMetadata(ctx, db, profile.schema, table)
			if err != nil && !target {
				return fmt.Errorf("读取源表 %s: %w", table, err)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			exists = err == nil
		}
		if target {
			build := !b.cfg.objectMode() && b.cfg.Content != "data_only"
			switch {
			case exists && meta.kind != "BASE TABLE":
				return fmt.Errorf("目标同名对象不是普通表，已保留 %s", table)
			case build && exists && !b.cfg.OverwriteExisting:
				return fmt.Errorf("目标同名表 %s 已存在，未启用覆盖重建，已保留原表", table)
			case !build && !exists:
				return fmt.Errorf("目标表 %s 不存在，请先建表", table)
			}
		} else {
			if meta.kind != "BASE TABLE" {
				return fmt.Errorf("%s 不是源表", table)
			}
			if !b.cfg.objectMode() && b.cfg.Content != "schema_only" && !strings.EqualFold(meta.engine, "InnoDB") {
				return fmt.Errorf("源表存储引擎 %s 不支持按批回滚，仅可迁移表结构", meta.engine)
			}
		}
		if exists {
			out[table] = meta
		}
		return nil
	})
	return out, err
}

// Do not call any code requiring a second connection until the whole batch
// has released its session. Individual SHOW failures stay local to the table.
func (b nativePlanBatch) definitions(ctx context.Context, target bool, existing map[string]nativeTableInfo) (map[string]string, error) {
	db, profile, tableName := b.mysqlNative.catalogSide(target)
	count := 0
	for _, t := range b.active() {
		if _, ok := existing[t.Target]; !target || ok {
			count++
		}
	}
	if count == 0 {
		return nil, ctx.Err()
	}
	ddls := make(map[string]string, count)
	read := func(conn *sql.Conn) error {
		return b.each(ctx, func(t *nativeMySQLTable) error {
			name := tableName(t)
			if _, ok := existing[name]; target && !ok {
				return nil
			}
			var ddl string
			var err error
			if conn == nil {
				ddl, err = nativeShowCreate(ctx, db, profile.schema, name)
			} else {
				ddl, err = readNativeShowCreate(ctx, conn, profile.schema, name)
			}
			if err != nil {
				return err
			}
			ddls[name] = ddl
			return nil
		})
	}
	if count > 1 {
		err := withNativeShowSession(ctx, db, read)
		if err == nil || isMigrationTaskError(err) {
			return ddls, err
		}
		// A session setup error may be local to one pooled connection.
	}
	return ddls, read(nil)
}

func (b nativePlanBatch) plan(ctx context.Context) error {
	targets, err := b.tableInfo(ctx, true)
	if err != nil {
		return err
	}
	appendOnly := !b.cfg.objectMode() && b.cfg.Content == "data_only"
	if appendOnly {
		if err := b.loadConditions(ctx, targets); err != nil {
			return err
		}
	}
	sources, err := b.tableInfo(ctx, false)
	if err != nil {
		return err
	}
	ddls, err := b.definitions(ctx, false, nil)
	if err != nil {
		return err
	}
	if err := b.each(ctx, func(t *nativeMySQLTable) error {
		t.sourceDefinition = ddls[t.SourceTable]
		return b.planNativeDefinition(ctx, t, sources[t.SourceTable].collation)
	}); err != nil {
		return err
	}
	if !b.cfg.objectMode() && !appendOnly && len(targets) > 0 {
		old, err := b.definitions(ctx, true, targets)
		if err != nil {
			return err
		}
		for _, t := range b.active() {
			t.oldDDL = old[t.Target]
		}
	}
	// Use the optional column batch reader only for ordinary tables. The
	// per-table reader remains authoritative for missing or incomplete data.
	var columns map[string]*source.TableDDLInfo
	if reader, ok := b.reader.(interface {
		AssessmentTableDDLInfos(context.Context, []string) (map[string]*source.TableDDLInfo, error)
	}); b.bulk && ok {
		var ordinary []string
		for _, t := range b.active() {
			if !t.ddl.Partitioned {
				ordinary = append(ordinary, t.SourceTable)
			}
		}
		if len(ordinary) > 0 {
			columns, err = reader.AssessmentTableDDLInfos(ctx, ordinary)
			if isMigrationTaskError(err) {
				return err
			}
			if err != nil {
				columns = nil
			}
		}
	}
	if err := b.each(ctx, func(t *nativeMySQLTable) error {
		return b.planNativeColumns(ctx, t, columns[t.SourceTable])
	}); err != nil {
		return err
	}
	if appendOnly {
		if err := b.appendChecks(ctx, targets); err != nil {
			return err
		}
	}
	for _, t := range b.active() {
		for _, fk := range t.ddl.ForeignKeys {
			b.mysqlNative.foreignKeys = append(b.mysqlNative.foreignKeys, source.FKInfo{TableName: t.SourceTable, RefTable: fk.RefTable})
		}
	}
	if b.nativeTriggersRequested() {
		return b.triggers(ctx)
	}
	return nil
}

// The DDL remains authoritative. Catalog details are also needed to populate
// the independent repair entries for inline indexes and comments.
func (b nativePlanBatch) objects(ctx context.Context) error {
	indexes := make(map[string][]source.IndexInfo)
	comments := make(map[string][]source.CommentInfo)
	if b.bulk && b.cfg.Content != "data_only" {
		r := b.reader.(nativeBatchReader)
		var indexed, annotated []string
		for _, t := range b.active() {
			if len(t.ddl.Indexes) > 0 {
				indexed = append(indexed, t.SourceTable)
			}
			if t.ddl.hasComments() {
				annotated = append(annotated, t.SourceTable)
			}
		}
		if len(indexed) > 0 {
			rows, err := r.NativeIndexesForTables(ctx, indexed)
			if isMigrationTaskError(err) {
				return err
			}
			for _, idx := range rows {
				indexes[idx.TableName] = append(indexes[idx.TableName], idx)
			}
		}
		if len(annotated) > 0 {
			rows, err := r.GetCommentsForTables(ctx, annotated)
			if isMigrationTaskError(err) {
				return err
			}
			for _, cm := range rows {
				comments[cm.TableName] = append(comments[cm.TableName], cm)
			}
		}
	}
	return b.each(ctx, func(t *nativeMySQLTable) error {
		return b.nativeObjectsForTable(ctx, t, indexes[t.SourceTable], comments[t.SourceTable])
	})
}
