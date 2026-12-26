package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	_ "github.com/go-sql-driver/mysql"
)

func OpenSource(dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	if err = db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type SourceMetadataReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func LoadTables(ctx context.Context, db SourceMetadataReader, database, mode, filter string) ([]TableInfo, error) {
	return loadTables(ctx, db, database, mode, filter, nil)
}

func LoadExactTables(ctx context.Context, db SourceMetadataReader, database string, exact []string) ([]TableInfo, error) {
	return loadTables(ctx, db, database, "all", "", exact)
}

const sourceMetadataBatchSize = 400

func discoverSourceTables(ctx context.Context, db SourceMetadataReader, database, mode, filter string) ([]string, error) {
	var candidates []string
	var allowed map[string]bool
	if mode == "include" {
		if names, literal := datamigrate.LiteralTableNames(filter); literal {
			if len(names) == 0 {
				return nil, fmt.Errorf("没有匹配的源表")
			}
			allowed = make(map[string]bool, len(names))
			for _, name := range names {
				if !allowed[name] {
					allowed[name] = true
					candidates = append(candidates, name)
				}
			}
		}
	}
	// Catalog collations can match more than the original case-sensitive
	// filter. Each literal may be consumed only once across all batches.
	names := make([]string, 0, len(candidates))
	for {
		size := min(len(candidates), sourceMetadataBatchSize)
		batch := candidates[:size]
		scope, args := sourceTableScope(database, batch)
		rows, err := db.QueryContext(ctx, `SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_TYPE='BASE TABLE'`+scopedTableClause("", scope)+` ORDER BY TABLE_NAME`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err = rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			if allowed == nil || allowed[name] {
				names = append(names, name)
				delete(allowed, name)
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err = rows.Close(); err != nil {
			return nil, err
		}
		candidates = candidates[size:]
		if len(candidates) == 0 {
			break
		}
	}
	if allowed != nil {
		return names, nil
	}
	return datamigrate.FilterTables(names, mode, filter), nil
}

func loadTables(ctx context.Context, db SourceMetadataReader, database, mode, filter string, exact []string) ([]TableInfo, error) {
	if exact == nil && mode != "all" {
		names, err := discoverSourceTables(ctx, db, database, mode, filter)
		if err != nil {
			return nil, err
		}
		exact = names
	}
	if exact != nil && len(exact) == 0 {
		return nil, fmt.Errorf("没有匹配的源表")
	}
	const batchSize = sourceMetadataBatchSize
	if len(exact) > batchSize {
		var result []TableInfo
		for offset := 0; offset < len(exact); offset += batchSize {
			batch, err := loadTables(ctx, db, database, mode, filter, exact[offset:min(offset+batchSize, len(exact))])
			if err != nil {
				return nil, err
			}
			result = append(result, batch...)
		}
		return result, nil
	}
	scope, args := sourceTableScope(database, exact)
	rows, err := db.QueryContext(ctx, `SELECT c.TABLE_NAME, c.COLUMN_NAME, c.DATA_TYPE, c.EXTRA, t.ENGINE, c.COLUMN_TYPE, c.CHARACTER_SET_NAME
		FROM information_schema.COLUMNS c JOIN information_schema.TABLES t
		ON t.TABLE_SCHEMA=c.TABLE_SCHEMA AND t.TABLE_NAME=c.TABLE_NAME
		WHERE c.TABLE_SCHEMA = ? AND t.TABLE_TYPE='BASE TABLE'`+scopedTableClause("c.", scope)+` ORDER BY c.TABLE_NAME, c.ORDINAL_POSITION`, args...)
	if err != nil {
		return nil, err
	}
	tableMap := map[string]*TableInfo{}
	var order []string
	for rows.Next() {
		var table, col, typ, extra, definition string
		var engine, charset sql.NullString
		if err := rows.Scan(&table, &col, &typ, &extra, &engine, &definition, &charset); err != nil {
			rows.Close()
			return nil, err
		}
		if tableMap[table] == nil {
			tableMap[table] = &TableInfo{Name: table, Engine: engine.String}
			order = append(order, table)
		}
		t := tableMap[table]
		t.Columns = append(t.Columns, col)
		t.ColumnTypes = append(t.ColumnTypes, strings.ToUpper(typ))
		t.ColumnDefinitions = append(t.ColumnDefinitions, definition)
		t.ColumnCharsets = append(t.ColumnCharsets, charset.String)
		if strings.Contains(strings.ToLower(extra), "auto_increment") {
			t.AutoIncrement = append(t.AutoIncrement, len(t.Columns)-1)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	pkRows, err := db.QueryContext(ctx, `SELECT TABLE_NAME, COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = ? AND CONSTRAINT_NAME = 'PRIMARY'`+scopedTableClause("", scope)+` ORDER BY TABLE_NAME, ORDINAL_POSITION`, args...)
	if err != nil {
		return nil, err
	}
	for pkRows.Next() {
		var table, col string
		if err := pkRows.Scan(&table, &col); err != nil {
			pkRows.Close()
			return nil, err
		}
		t := tableMap[table]
		if t == nil {
			continue
		}
		for i, name := range t.Columns {
			if name == col {
				t.PrimaryKey = append(t.PrimaryKey, i)
				break
			}
		}
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return nil, err
	}
	if err := pkRows.Close(); err != nil {
		return nil, err
	}
	if err := loadScopedUniqueIndexes(ctx, db, tableMap, scope, args); err != nil {
		return nil, err
	}
	selected := order
	if exact != nil {
		available := make(map[string]bool, len(order))
		for _, name := range order {
			available[name] = true
		}
		selected = make([]string, 0, len(exact))
		for _, name := range exact {
			if !available[name] {
				return nil, fmt.Errorf("有效 CDC 表在源库中不存在: %s", name)
			}
			selected = append(selected, name)
		}
	}
	result := make([]TableInfo, 0, len(selected))
	for _, name := range selected {
		if t := tableMap[name]; t != nil {
			result = append(result, *t)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("没有匹配的源表")
	}
	if err := loadCDCSpatialSRIDs(ctx, db, database, result); err != nil {
		return nil, err
	}
	return result, nil
}

func loadCDCSpatialSRIDs(ctx context.Context, db SourceMetadataReader, database string, tables []TableInfo) error {
	for i := range tables {
		table := &tables[i]
		info := &source.TableDDLInfo{TableName: table.Name}
		spatial := false
		for j, dt := range table.ColumnTypes {
			if j >= len(table.Columns) {
				return fmt.Errorf("表 %s 空间列元数据数量不一致", table.Name)
			}
			info.Columns = append(info.Columns, source.ColumnInfo{Name: table.Columns[j], DataType: dt})
			if _, ok := source.MySQLSpatialSubtype(dt); ok {
				spatial = true
			}
		}
		if !spatial {
			continue
		}
		if err := source.LoadMySQLSpatialSRIDs(ctx, db, database, info); err != nil {
			return err
		}
		table.ColumnSpatialSRIDs = make([]*uint32, len(info.Columns))
		for j, column := range info.Columns {
			table.ColumnSpatialSRIDs[j] = column.SpatialSRID
		}
	}
	return nil
}

type uniqueIndexBuilder struct {
	info  UniqueIndexInfo
	valid bool
}

func sourceTableScope(database string, names []string) (string, []any) {
	args := []any{database}
	if len(names) == 0 {
		return "", args
	}
	for _, name := range names {
		args = append(args, name)
	}
	return " IN (?" + strings.Repeat(",?", len(names)-1) + ")", args
}

func scopedTableClause(alias, scope string) string {
	if scope == "" {
		return ""
	}
	return " AND " + alias + "TABLE_NAME" + scope
}

func loadScopedUniqueIndexes(ctx context.Context, db SourceMetadataReader, tables map[string]*TableInfo, scope string, args []any) error {
	rows, err := db.QueryContext(ctx, `SELECT s.TABLE_NAME, s.INDEX_NAME, s.COLUMN_NAME, s.SUB_PART, s.INDEX_TYPE, c.IS_NULLABLE
		FROM information_schema.STATISTICS s
		LEFT JOIN information_schema.COLUMNS c ON c.TABLE_SCHEMA=s.TABLE_SCHEMA AND c.TABLE_NAME=s.TABLE_NAME AND c.COLUMN_NAME=s.COLUMN_NAME
		WHERE s.TABLE_SCHEMA=? AND s.NON_UNIQUE=0 AND s.INDEX_NAME<>'PRIMARY'`+scopedTableClause("s.", scope)+`
		ORDER BY s.TABLE_NAME, s.INDEX_NAME, s.SEQ_IN_INDEX`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	builders := map[string]*uniqueIndexBuilder{}
	var keys []string
	for rows.Next() {
		var table, index, indexType string
		var column, nullable sql.NullString
		var subPart sql.NullInt64
		if err := rows.Scan(&table, &index, &column, &subPart, &indexType, &nullable); err != nil {
			return err
		}
		key := table + "\x00" + index
		builder := builders[key]
		if builder == nil {
			builder = &uniqueIndexBuilder{info: UniqueIndexInfo{Name: index}, valid: true}
			builders[key] = builder
			keys = append(keys, key)
		}
		// COLUMN_NAME is NULL for functional/expression key parts. SUB_PART is
		// non-NULL for prefix indexes. Both are unsafe row locators.
		if !eligibleUniqueIndexPart(column.Valid, column.String, subPart.Valid, indexType, nullable.Valid, nullable.String) {
			builder.valid = false
			continue
		}
		builder.info.Columns = append(builder.info.Columns, column.String)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range keys {
		parts := strings.SplitN(key, "\x00", 2)
		builder := builders[key]
		if builder.valid && len(builder.info.Columns) > 0 && tables[parts[0]] != nil {
			tables[parts[0]].UniqueIndexes = append(tables[parts[0]].UniqueIndexes, builder.info)
		}
	}
	for _, table := range tables {
		sort.Slice(table.UniqueIndexes, func(i, j int) bool {
			if len(table.UniqueIndexes[i].Columns) != len(table.UniqueIndexes[j].Columns) {
				return len(table.UniqueIndexes[i].Columns) < len(table.UniqueIndexes[j].Columns)
			}
			return table.UniqueIndexes[i].Name < table.UniqueIndexes[j].Name
		})
	}
	return nil
}

func eligibleUniqueIndexPart(columnValid bool, column string, hasPrefix bool, indexType string, nullableValid bool, nullable string) bool {
	return columnValid && column != "" && !hasPrefix && strings.EqualFold(indexType, "BTREE") && nullableValid && strings.EqualFold(nullable, "NO")
}

func LocatorStrategiesFromTables(tables []TableInfo) []LocatorStrategy {
	result := make([]LocatorStrategy, 0, len(tables))
	for _, table := range tables {
		result = append(result, LocatorStrategy{Table: table.Name, Strategy: table.LocatorStrategy, Index: table.LocatorIndex, Columns: append([]string(nil), table.LocatorColumns...)})
	}
	return result
}

func ApplyLocatorStrategies(tables []TableInfo, strategies []LocatorStrategy) error {
	byTable := make(map[string]LocatorStrategy, len(strategies))
	for _, strategy := range strategies {
		byTable[strategy.Table] = strategy
	}
	for i := range tables {
		strategy, ok := byTable[tables[i].Name]
		if !ok {
			return fmt.Errorf("表 %s 缺少冻结的 CDC 定位策略", tables[i].Name)
		}
		if strategy.Strategy != LocatorPrimaryKey && strategy.Strategy != LocatorUniqueKey && strategy.Strategy != LocatorFullRow {
			return fmt.Errorf("表 %s 的 CDC 定位策略无效: %s", tables[i].Name, strategy.Strategy)
		}
		for _, column := range strategy.Columns {
			found := false
			for _, actual := range tables[i].Columns {
				if actual == column {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("表 %s 的冻结定位列已不存在: %s", tables[i].Name, column)
			}
		}
		tables[i].LocatorStrategy = strategy.Strategy
		tables[i].LocatorIndex = strategy.Index
		tables[i].LocatorColumns = append([]string(nil), strategy.Columns...)
	}
	return nil
}

// ResolveLocatorStrategies chooses a stable locator for every table. PostgreSQL
// unique indexes (including indexes not backed by information_schema
// constraints) are considered, because the full migrator creates both forms.
func ResolveLocatorStrategies(ctx context.Context, cfg Config, tables []TableInfo) ([]TableInfo, error) {
	db, err := openTargetDB(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err = db.PingContext(ctx); err != nil {
		return nil, err
	}
	metadata, err := loadScopedTargetMetadata(ctx, db, cfg, tables, true)
	if err != nil {
		return nil, err
	}
	return resolveLocatorStrategiesFromMetadata(cfg, tables, metadata), nil
}

func selectUniqueLocator(table *TableInfo, targetUniqueSets [][]string, lower bool) bool {
	return selectConfiguredUniqueLocator(table, targetUniqueSets, Config{LowerCaseNames: lower})
}

func selectConfiguredUniqueLocator(table *TableInfo, targetUniqueSets [][]string, cfg Config) bool {
	candidates := append([]UniqueIndexInfo(nil), table.UniqueIndexes...)
	sort.Slice(candidates, func(i, j int) bool {
		if len(candidates[i].Columns) != len(candidates[j].Columns) {
			return len(candidates[i].Columns) < len(candidates[j].Columns)
		}
		return candidates[i].Name < candidates[j].Name
	})
	for _, candidate := range candidates {
		expected := make([]string, len(candidate.Columns))
		for columnIndex, column := range candidate.Columns {
			expected[columnIndex] = targetObjectName(cfg, column)
		}
		for _, actual := range targetUniqueSets {
			if sameColumnSet(expected, actual) {
				table.LocatorStrategy = LocatorUniqueKey
				table.LocatorIndex = candidate.Name
				table.LocatorColumns = append([]string(nil), candidate.Columns...)
				return true
			}
		}
	}
	return false
}

func columnNamesAt(table *TableInfo, indexes []int) []string {
	columns := make([]string, 0, len(indexes))
	for _, index := range indexes {
		if index >= 0 && index < len(table.Columns) {
			columns = append(columns, table.Columns[index])
		}
	}
	return columns
}

const loadPostgresUniqueColumnSetsSQL = `SELECT i.indexrelid, a.attname
		FROM pg_index i
		JOIN pg_class target_table ON target_table.oid=i.indrelid
		JOIN pg_namespace target_schema ON target_schema.oid=target_table.relnamespace
		JOIN pg_attribute a ON a.attrelid=target_table.oid AND a.attnum=ANY(i.indkey)
		WHERE target_schema.nspname=$1 AND target_table.relname=$2
		AND i.indisunique AND i.indisvalid AND i.indimmediate AND i.indpred IS NULL AND i.indexprs IS NULL
		AND a.attnum > 0
		ORDER BY i.indexrelid, a.attnum`

func loadPostgresUniqueColumnSets(ctx context.Context, db *sql.DB, schema, table string) ([][]string, error) {
	rows, err := db.QueryContext(ctx, loadPostgresUniqueColumnSetsSQL, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result [][]string
	var currentOID int64 = -1
	for rows.Next() {
		var indexOID int64
		var column string
		if err := rows.Scan(&indexOID, &column); err != nil {
			return nil, err
		}
		if indexOID != currentOID {
			result = append(result, nil)
			currentOID = indexOID
		}
		result[len(result)-1] = append(result[len(result)-1], column)
	}
	return result, rows.Err()
}

func LoadConfiguredTables(ctx context.Context, db *sql.DB, cfg Config) ([]TableInfo, error) {
	if cfg.TableNames != nil {
		if len(cfg.TableNames) == 0 {
			return nil, fmt.Errorf("有效 CDC 表清单为空或损坏，已拒绝回退到原始表过滤条件")
		}
		return LoadExactTables(ctx, db, cfg.SourceDatabase, cfg.TableNames)
	}
	return LoadTables(ctx, db, cfg.SourceDatabase, cfg.Mode, cfg.Filter)
}

func tableMap(tables []TableInfo) map[string]*TableInfo {
	m := make(map[string]*TableInfo, len(tables))
	for i := range tables {
		m[tables[i].Name] = &tables[i]
	}
	return m
}
