package diff

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func readMySQLInventory(ctx context.Context, q Queryer, c *Catalog) error {
	const profile = `SELECT @@hostname,@@port,@@server_id,@@version,@@lower_case_table_names,@@session.sql_mode,DEFAULT_CHARACTER_SET_NAME,DEFAULT_COLLATION_NAME,@@innodb_page_size
FROM information_schema.SCHEMATA WHERE BINARY SCHEMA_NAME=BINARY ?`
	var host, port, server, version, charset, collation string
	if err := q.QueryRowContext(ctx, profile, c.Namespace).Scan(&host, &port, &server, &version, &c.CaseMode, &c.Mode, &charset, &collation, &c.MySQLPageSize); err != nil {
		return &CatalogStageError{"确认数据库及大小写策略", err}
	}
	c.Identity = strings.Join([]string{host, port, server, version, charset, collation}, "\n")
	c.MySQLVersion, c.MySQLCharset, c.MySQLCollation = version, charset, collation
	c.IdentifierLimit = 64
	c.mysql = &mySQLConstraintInventory{}
	const inventory = `SELECT TABLE_NAME,TABLE_TYPE FROM information_schema.TABLES
WHERE TABLE_SCHEMA=? AND BINARY TABLE_SCHEMA=BINARY ?`
	return catalogRows(ctx, q, "读取表和视图", inventory, func(rows *sql.Rows) error {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		c.Occupied[name] = kind
		if kind == "BASE TABLE" {
			c.Tables[name] = &Table{Name: name}
		}
		return nil
	}, c.Namespace, c.Namespace)
}

func readMySQLDetails(ctx context.Context, q Queryer, c *Catalog, filtered bool) error {
	if len(c.Tables) == 0 {
		return nil
	}
	scope := catalogTableFilter(c, filtered)
	seen := make(map[string]bool, len(c.Tables))
	const properties = `SELECT t.TABLE_NAME,t.ENGINE,t.CREATE_TIME,t.CREATE_OPTIONS,t.TABLE_COMMENT,t.TABLE_COLLATION,co.CHARACTER_SET_NAME,t.ROW_FORMAT
FROM information_schema.TABLES t LEFT JOIN information_schema.COLLATIONS co ON co.COLLATION_NAME=t.TABLE_COLLATION
WHERE t.TABLE_SCHEMA=? AND BINARY t.TABLE_SCHEMA=BINARY ? AND t.TABLE_TYPE='BASE TABLE'`
	if err := scope.rows(ctx, q, "读取 MySQL 表属性", properties, "BINARY t.TABLE_NAME", "", func(rows *sql.Rows) error {
		var name string
		var engine, created, options, comment, collation, charset, format sql.NullString
		if err := rows.Scan(&name, &engine, &created, &options, &comment, &collation, &charset, &format); err != nil {
			return err
		}
		t := c.Tables[name]
		if t == nil {
			return nil
		}
		seen[name] = true
		t.MySQLRowFormat = format.String
		t.Identity, t.Comment, t.Engine, t.Charset, t.Collation = created.String, comment.String, engine.String, charset.String, collation.String
		if !strings.EqualFold(engine.String, "InnoDB") {
			t.Unsupported = "存储引擎暂不支持自动应用"
		}
		if strings.Contains(strings.ToLower(options.String), "partitioned") {
			t.Unsupported = catalogReason(t.Unsupported, "分区表需要手工处理")
		}
		return nil
	}, c.Namespace, c.Namespace); err != nil {
		return err
	}
	if len(seen) != len(c.Tables) {
		return &CatalogStageError{"读取 MySQL 表属性", errors.New("读取时表已消失或类型已变化，请重新比对")}
	}
	if err := readMySQLColumns(ctx, q, c, scope); err != nil {
		return err
	}
	if err := readMySQLKeys(ctx, q, c, scope); err != nil {
		return err
	}
	return readMySQLForeignKeys(ctx, q, c, filtered)
}

func readMySQLColumns(ctx context.Context, q Queryer, c *Catalog, scope catalogFilter) error {
	const query = `SELECT TABLE_NAME,COLUMN_NAME,DATA_TYPE,COLUMN_TYPE,ORDINAL_POSITION,CHARACTER_MAXIMUM_LENGTH,NUMERIC_PRECISION,NUMERIC_SCALE,DATETIME_PRECISION,
IS_NULLABLE,COLUMN_DEFAULT,EXTRA,GENERATION_EXPRESSION,COLUMN_COMMENT,CHARACTER_SET_NAME,COLLATION_NAME
FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND BINARY TABLE_SCHEMA=BINARY ?`
	return scope.rows(ctx, q, "读取列定义", query, "BINARY TABLE_NAME", "BINARY TABLE_NAME,ORDINAL_POSITION", func(rows *sql.Rows) error {
		var table, nullable string
		var column Column
		var length, precision, scale, temporal sql.NullInt64
		var def, extra, generated, comment, charset, collation sql.NullString
		if err := rows.Scan(&table, &column.Name, &column.DataType, &column.FormattedType, &column.Ordinal, &length, &precision, &scale, &temporal,
			&nullable, &def, &extra, &generated, &comment, &charset, &collation); err != nil {
			return err
		}
		t := c.Tables[table]
		if t == nil {
			return nil
		}
		column.Length, column.Precision, column.Scale, column.DateTimePrecision = length.Int64, precision.Int64, scale.Int64, temporal.Int64
		column.IsNullable, column.Extra, column.Generated = nullable == "YES", extra.String, generated.String
		column.Comment, column.Charset, column.Collation = comment.String, charset.String, collation.String
		if def.Valid {
			column.Default = &def.String
		}
		if strings.Contains(strings.ToUpper(extra.String), "GENERATED") && !strings.EqualFold(extra.String, "DEFAULT_GENERATED") && generated.String == "" {
			column.Unsupported = "生成列定义不可见"
		}
		t.Columns = append(t.Columns, column)
		return nil
	}, c.Namespace, c.Namespace)
}

func readMySQLKeys(ctx context.Context, q Queryer, c *Catalog, scope catalogFilter) error {
	const supported = `SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='information_schema' AND TABLE_NAME='STATISTICS' AND COLUMN_NAME='IS_VISIBLE'`
	var visibleField int
	if err := q.QueryRowContext(ctx, supported).Scan(&visibleField); err != nil {
		return &CatalogStageError{"读取索引目录能力", err}
	}
	visible := "'YES'"
	if visibleField > 0 {
		visible = "IS_VISIBLE"
	}
	query := `SELECT TABLE_NAME,INDEX_NAME,COLUMN_NAME,NON_UNIQUE,SUB_PART,INDEX_TYPE,COLLATION,` + visible + `
FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=? AND BINARY TABLE_SCHEMA=BINARY ?`
	type indexID struct{ table, name string }
	byID := make(map[indexID]*Key)
	var order []indexID
	err := scope.rows(ctx, q, "读取主键、唯一键和索引", query, "BINARY TABLE_NAME", "BINARY TABLE_NAME,BINARY INDEX_NAME,SEQ_IN_INDEX", func(rows *sql.Rows) error {
		var id indexID
		var column, direction sql.NullString
		var prefix sql.NullInt64
		var nonUnique int
		var method, visibility string
		if err := rows.Scan(&id.table, &id.name, &column, &nonUnique, &prefix, &method, &direction, &visibility); err != nil {
			return err
		}
		if c.Tables[id.table] == nil {
			return nil
		}
		key := byID[id]
		if key == nil {
			kind := "index"
			switch {
			case id.name == "PRIMARY":
				kind = "primary"
			case nonUnique == 0:
				kind = "unique"
			}
			key = &Key{Name: id.name, Kind: kind, Method: strings.ToLower(method)}
			byID[id] = key
			order = append(order, id)
		}
		if !column.Valid {
			key.Unsupported = catalogReason(key.Unsupported, "表达式索引需要手工处理")
		}
		if key.Method != "btree" || direction.String != "A" && direction.String != "D" {
			key.Unsupported = catalogReason(key.Unsupported, "特殊索引方法或排序规则需要手工处理")
		}
		if visibility != "YES" {
			key.Unsupported = catalogReason(key.Unsupported, "不可见索引需要手工处理")
		}
		key.Columns = append(key.Columns, column.String)
		key.Descending = append(key.Descending, direction.String == "D")
		if prefix.Valid || key.PrefixLengths != nil {
			if key.PrefixLengths == nil {
				key.PrefixLengths = make([]int, len(key.Columns)-1)
			}
			key.PrefixLengths = append(key.PrefixLengths, int(prefix.Int64))
		}
		return nil
	}, c.Namespace, c.Namespace)
	if err != nil {
		return err
	}
	for _, id := range order {
		catalogAppendKey(c.Tables[id.table], *byID[id])
	}
	return nil
}

type mySQLConstraintID struct{ table, name string }

type mySQLConstraintName struct{ name, kind string }

// All subsets of one inventory share this read-only name list. CHECK clauses
// have no table name, so ambiguity must be counted across the whole schema.
type mySQLConstraintInventory struct {
	byTable map[string][]mySQLConstraintName
	checks  map[string]int
}

func (c *Catalog) loadMySQLConstraints(ctx context.Context, q Queryer) error {
	if c.mysql == nil {
		c.mysql = &mySQLConstraintInventory{}
	}
	if c.mysql.byTable != nil {
		return ctx.Err()
	}
	const query = `SELECT TABLE_NAME,CONSTRAINT_NAME,CONSTRAINT_TYPE
FROM information_schema.TABLE_CONSTRAINTS
WHERE TABLE_SCHEMA=? AND BINARY TABLE_SCHEMA=BINARY ? AND CONSTRAINT_TYPE IN ('FOREIGN KEY','CHECK')
ORDER BY BINARY TABLE_NAME,BINARY CONSTRAINT_NAME,CONSTRAINT_TYPE`
	byTable := make(map[string][]mySQLConstraintName)
	checks := make(map[string]int)
	if err := catalogRows(ctx, q, "读取外键和检查约束清单", query, func(rows *sql.Rows) error {
		var table string
		var key mySQLConstraintName
		if err := rows.Scan(&table, &key.name, &key.kind); err != nil {
			return err
		}
		if key.kind == "CHECK" {
			checks[key.name]++
		}
		byTable[table] = append(byTable[table], key)
		return nil
	}, c.Namespace, c.Namespace); err != nil {
		return err
	}
	c.mysql.byTable, c.mysql.checks = byTable, checks
	return nil
}

func (c *Catalog) eachMySQLConstraint(ctx context.Context, q Queryer, visit func(table, name, kind string)) error {
	if err := c.loadMySQLConstraints(ctx, q); err != nil {
		return err
	}
	for table, keys := range c.mysql.byTable {
		for _, k := range keys {
			visit(table, k.name, k.kind)
		}
	}
	return ctx.Err()
}

func readMySQLForeignKeys(ctx context.Context, q Queryer, c *Catalog, filtered bool) error {
	if err := c.loadMySQLConstraints(ctx, q); err != nil {
		return err
	}
	type tableKey struct {
		table *Table
		key   *Key
	}
	var ordered []tableKey
	foreign := make(map[mySQLConstraintID]*Key)
	wantedChecks := make(map[string]bool)
	foreignTables := make(map[string]bool)
	for name, table := range c.Tables {
		for _, k := range c.mysql.byTable[name] {
			key := &Key{Name: k.name, Kind: "foreign"}
			if k.kind == "CHECK" {
				key.Kind, key.Unsupported = "check", "检查约束需要手工处理"
				wantedChecks[k.name] = true
			} else {
				foreign[mySQLConstraintID{name, k.name}] = key
				foreignTables[name] = true
			}
			ordered = append(ordered, tableKey{table, key})
		}
	}
	if len(foreign) > 0 {
		var scope catalogFilter
		if filtered {
			scope = sortedNames(foreignTables)
		}
		if err := readMySQLForeignKeyDetails(ctx, q, c.Namespace, foreign, scope); err != nil {
			return err
		}
	}
	var clauses map[string]string
	if len(wantedChecks) > 0 {
		var scope catalogFilter
		if filtered {
			scope = sortedNames(wantedChecks)
		}
		var err error
		clauses, err = readMySQLCheckDefinitions(ctx, q, c.Namespace, c.mysql.checks, scope)
		if err != nil {
			return err
		}
	}
	for _, item := range ordered {
		key := item.key
		if key.Kind == "check" {
			key.Definition = clauses[key.Name]
			if strings.TrimSpace(key.Definition) == "" {
				key.Definition = ""
				key.Unsupported = "检查约束定义不可见，需人工核查"
			}
		}
		if key.Kind == "foreign" && (len(key.Columns) == 0 || key.OnUpdate == "" || key.OnDelete == "") {
			key.Unsupported = "外键定义不可见或不完整"
		}
		catalogAppendKey(item.table, *key)
	}
	return nil
}

func readMySQLCheckDefinitions(ctx context.Context, q Queryer, namespace string, names map[string]int, scope catalogFilter) (map[string]string, error) {
	const query = `SELECT CONSTRAINT_NAME,CHECK_CLAUSE
FROM information_schema.CHECK_CONSTRAINTS
WHERE CONSTRAINT_SCHEMA=? AND BINARY CONSTRAINT_SCHEMA=BINARY ?`
	const stage = "读取检查约束定义"
	clauses := make(map[string]string)
	err := scope.rows(ctx, q, stage, query, "BINARY CONSTRAINT_NAME", "", func(rows *sql.Rows) error {
		var name string
		var clause sql.NullString
		if err := rows.Scan(&name, &clause); err != nil {
			return err
		}
		if names[name] == 1 {
			if _, duplicate := clauses[name]; duplicate {
				clauses[name] = ""
			} else {
				clauses[name] = clause.String
			}
		}
		return nil
	}, namespace, namespace)
	if ctx.Err() != nil {
		return nil, &CatalogStageError{stage, ctx.Err()}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if err != nil {
		// Some MySQL-compatible servers omit this view or restrict its
		// visibility. Never publish partial definitions from a failed read.
		return nil, nil
	}
	return clauses, nil
}

func readMySQLForeignKeyDetails(ctx context.Context, q Queryer, namespace string, foreign map[mySQLConstraintID]*Key, scope catalogFilter) error {
	const rules = `SELECT TABLE_NAME,CONSTRAINT_NAME,UPDATE_RULE,DELETE_RULE
FROM information_schema.REFERENTIAL_CONSTRAINTS
WHERE CONSTRAINT_SCHEMA=? AND BINARY CONSTRAINT_SCHEMA=BINARY ?`
	if err := scope.rows(ctx, q, "读取外键引用规则", rules, "BINARY TABLE_NAME", "", func(rows *sql.Rows) error {
		var id mySQLConstraintID
		var onUpdate, onDelete sql.NullString
		if err := rows.Scan(&id.table, &id.name, &onUpdate, &onDelete); err != nil {
			return err
		}
		if key := foreign[id]; key != nil {
			key.OnUpdate, key.OnDelete = onUpdate.String, onDelete.String
		}
		return nil
	}, namespace, namespace); err != nil {
		return err
	}

	const columns = `SELECT TABLE_NAME,CONSTRAINT_NAME,COLUMN_NAME,REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME,REFERENCED_COLUMN_NAME,ORDINAL_POSITION
FROM information_schema.KEY_COLUMN_USAGE
WHERE TABLE_SCHEMA=? AND BINARY TABLE_SCHEMA=BINARY ? AND REFERENCED_TABLE_NAME IS NOT NULL`
	return scope.rows(ctx, q, "读取外键列映射", columns, "BINARY TABLE_NAME", "BINARY TABLE_NAME,BINARY CONSTRAINT_NAME,ORDINAL_POSITION", func(rows *sql.Rows) error {
		var id mySQLConstraintID
		var column, refNamespace, refTable, refColumn sql.NullString
		var ordinal sql.NullInt64
		if err := rows.Scan(&id.table, &id.name, &column, &refNamespace, &refTable, &refColumn, &ordinal); err != nil {
			return err
		}
		key := foreign[id]
		if key == nil {
			return nil
		}
		if len(key.Columns) == 0 {
			key.RefNamespace, key.RefTable = refNamespace.String, refTable.String
		}
		if !column.Valid || !refColumn.Valid || !refNamespace.Valid || !refTable.Valid ||
			!ordinal.Valid || ordinal.Int64 != int64(len(key.Columns)+1) ||
			key.RefNamespace != refNamespace.String || key.RefTable != refTable.String {
			key.Unsupported = "外键定义不可见或不完整"
		}
		key.Columns = append(key.Columns, column.String)
		key.RefColumns = append(key.RefColumns, refColumn.String)
		return nil
	}, namespace, namespace)
}
