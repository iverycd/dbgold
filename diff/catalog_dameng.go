package diff

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
)

func (c Catalog) hasDamengSetting(setting string) bool {
	return c.Product == "dameng" && strings.Contains("\n"+c.Mode+"\n", "\n"+setting+"\n")
}

func readDamengInventory(ctx context.Context, q Queryer, c *Catalog) error {
	const scope = `SELECT ID,NAME FROM SYS.SYSOBJECTS WHERE TYPE$='SCH' AND NAME=?`
	var id, actualName string
	if err := q.QueryRowContext(ctx, scope, c.Namespace).Scan(&id, &actualName); err != nil {
		return fmt.Errorf("确认达梦 schema: %w", err)
	}
	if actualName != c.Namespace {
		return fmt.Errorf("请使用目录中的准确 schema 名称 %q", actualName)
	}
	const mode = `SELECT CAST(SF_GET_UNICODE_FLAG() AS VARCHAR(20)),CAST(SF_GET_CASE_SENSITIVE_FLAG() AS VARCHAR(20))`
	var charset, caseSensitive string
	if err := q.QueryRowContext(ctx, mode).Scan(&charset, &caseSensitive); err != nil {
		return fmt.Errorf("读取达梦字符集和大小写策略: %w", err)
	}
	var databaseID string
	if err := q.QueryRowContext(ctx, `SELECT CAST(DB_MAGIC AS VARCHAR(80)) FROM V$RLOG`).Scan(&databaseID); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	c.Identity = id + "\n" + databaseID
	c.Mode = "CHARSET=" + charset + "\nCASE_SENSITIVE=" + caseSensitive
	c.IdentifierLimit = 128
	const settings = `SELECT PARA_NAME,PARA_VALUE FROM V$DM_INI WHERE PARA_NAME IN ('COMPATIBLE_MODE','LENGTH_IN_CHAR','CHARACTER_LENGTH_IN_CHAR','NVARCHAR_LENGTH_IN_CHAR','NUMBER_MODE') ORDER BY PARA_NAME`
	var profile strings.Builder
	if err := catalogRows(ctx, q, "读取达梦兼容设置", settings, func(rows *sql.Rows) error {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			return err
		}
		profile.WriteString("\n" + name + "=" + value)
		return nil
	}); err == nil {
		c.Mode += profile.String()
	} else if ctx.Err() != nil {
		return ctx.Err()
	}
	const inventory = `SELECT OBJECT_NAME,OBJECT_TYPE,OBJECT_ID FROM ALL_OBJECTS
WHERE OWNER=? AND OBJECT_TYPE NOT IN ('TABLE PARTITION','TABLE SUBPARTITION','INDEX PARTITION','INDEX SUBPARTITION')
ORDER BY OBJECT_NAME,OBJECT_TYPE,OBJECT_ID`
	return catalogRows(ctx, q, "读取达梦表和对象", inventory, func(rows *sql.Rows) error {
		var name, kind, id string
		if err := rows.Scan(&name, &kind, &id); err != nil {
			return err
		}
		if _, exists := c.Occupied[name]; !exists || kind == "TABLE" {
			c.Occupied[name] = kind
		}
		if kind == "TABLE" {
			c.Tables[name] = &Table{Name: name, Identity: id}
		}
		return nil
	}, c.Namespace)
}

func readDamengDetails(ctx context.Context, q Queryer, c *Catalog, filtered bool) error {
	if len(c.Tables) == 0 {
		return nil
	}
	scope := catalogTableFilter(c, filtered)
	// Avoid a correlated partition lookup for every object (including indexes).
	for _, query := range []string{
		`SELECT TABLE_NAME FROM ALL_TABLES WHERE OWNER=? AND TEMPORARY='Y'`,
		`SELECT TABLE_NAME FROM ALL_PART_TABLES WHERE OWNER=?`,
	} {
		if err := scope.rows(ctx, q, "读取达梦临时表和分区表", query, "TABLE_NAME", "", func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			if t := c.Tables[name]; t != nil {
				t.Unsupported = "临时或分区表需要手工处理"
			}
			return nil
		}, c.Namespace); err != nil {
			return err
		}
	}
	if err := readDamengColumns(ctx, q, c, scope); err != nil {
		return err
	}
	if err := readDamengIdentities(ctx, q, c); err != nil {
		return err
	}
	if err := readDamengComments(ctx, q, c, scope); err != nil {
		return err
	}
	managedIndexes, err := readDamengConstraints(ctx, q, c, scope)
	if err != nil {
		return err
	}
	return readDamengIndexes(ctx, q, c, managedIndexes, scope)
}

func readDamengColumns(ctx context.Context, q Queryer, c *Catalog, scope catalogFilter) error {
	// Read the compatibility view once for the full schema. Joining it back
	// to ALL_OBJECTS and sorting rows with large DATA_DEFAULT values is costly.
	const query = `SELECT c.TABLE_NAME,c.COLUMN_NAME,c.DATA_TYPE,c.COLUMN_ID,c.CHAR_LENGTH,c.DATA_LENGTH,c.DATA_PRECISION,c.DATA_SCALE,c.CHAR_USED,
c.NULLABLE,c.DATA_DEFAULT FROM ALL_TAB_COLUMNS c WHERE c.OWNER=?`
	if err := scope.rows(ctx, q, "读取达梦列定义", query, "c.TABLE_NAME", "", func(rows *sql.Rows) error {
		var table, nullable string
		var column Column
		var length, bytes, precision, scale sql.NullInt64
		var def, units sql.NullString
		if err := rows.Scan(&table, &column.Name, &column.DataType, &column.Ordinal, &length, &bytes, &precision, &scale, &units,
			&nullable, &def); err != nil {
			return err
		}
		t := c.Tables[table]
		if t == nil {
			return nil
		}
		column.Length, column.DataLength, column.Precision, column.Scale = length.Int64, bytes.Int64, precision.Int64, scale.Int64
		column.CharUsed, column.IsNullable = units.String, nullable == "Y"
		if value := strings.TrimSpace(def.String); def.Valid && value != "" {
			column.Default = &value
		}
		column.FormattedType = damengFormattedType(&column)
		t.Columns = append(t.Columns, column)
		return nil
	}, c.Namespace); err != nil {
		return err
	}
	for tables := range slices.Chunk(sortedNames(c.Tables), catalogBatchSize) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := readDamengColumnFlags(ctx, q, c, tables); err != nil {
			return err
		}
	}
	return nil
}

func readDamengColumnFlags(ctx context.Context, q Queryer, c *Catalog, tables []string) error {
	const stage = "读取达梦自增列和生成列"
	const query = `SELECT sc.ID,sc.NAME,CASE WHEN sc.INFO2 & 0x01=0x01 THEN 1 ELSE 0 END,NVL(ci.INFO1,0)
FROM SYS.SYSCOLUMNS sc LEFT JOIN SYS.SYSCOLINFOS ci ON ci.ID=sc.ID AND ci.COLID=sc.COLID WHERE sc.ID IN `
	type columnID struct {
		object int64
		name   string
	}
	// Use actual object IDs and exact column spellings. Native COLID and
	// compatibility COLUMN_ID cannot be assumed to match after dropping columns.
	args := make([]any, 0, len(tables))
	pending := make(map[columnID]*Column)
	for _, name := range tables {
		t := c.Tables[name]
		id, err := strconv.ParseInt(t.Identity, 10, 64)
		if err != nil {
			return &CatalogStageError{stage, fmt.Errorf("表 %q 的对象编号无效: %w", name, err)}
		}
		args = append(args, id)
		slices.SortFunc(t.Columns, func(a, b Column) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
		for i := range t.Columns {
			col := &t.Columns[i]
			key := columnID{id, col.Name}
			if pending[key] != nil || i > 0 && col.Ordinal == t.Columns[i-1].Ordinal {
				return &CatalogStageError{stage, fmt.Errorf("表 %q 的列名或序号重复，请重新比对", name)}
			}
			pending[key] = col
		}
	}
	if err := catalogRows(ctx, q, stage, query+catalogPlaceholders(len(args)), func(rows *sql.Rows) error {
		var id, identity, flags int64
		var name sql.NullString
		if err := rows.Scan(&id, &name, &identity, &flags); err != nil {
			return err
		}
		key := columnID{id, name.String}
		col := pending[key]
		if col == nil {
			return nil
		}
		delete(pending, key)
		if identity == 1 {
			col.Extra = "auto_increment"
		}
		if flags&1 != 0 {
			if col.Default == nil {
				col.Unsupported = "生成列定义不可见"
			} else {
				col.Generated, col.Default = *col.Default, nil
			}
		}
		return nil
	}, args...); err != nil {
		return err
	}
	for _, col := range pending {
		// Never turn an unverified generated expression into a writable default.
		col.Default = nil
		col.Unsupported = "无法确认自增列或生成列属性，请重新比对"
	}
	return nil
}

// IDENT_SEED and IDENT_INCR describe the declaration. The current counter is
// data, so it must never enter the catalog or invalidate a cached DDL preview.
func readDamengIdentities(ctx context.Context, q Queryer, c *Catalog) error {
	type identityColumn struct {
		name string
		col  *Column
	}
	var columns []identityColumn
	for _, name := range sortedNames(c.Tables) {
		t := c.Tables[name]
		if t.Unsupported != "" {
			continue
		}
		var identity *Column
		for i := range t.Columns {
			if t.Columns[i].Extra != "auto_increment" {
				continue
			}
			if identity != nil {
				// Table-level functions cannot distinguish multiple candidates.
				identity = nil
				break
			}
			identity = &t.Columns[i]
		}
		if identity != nil {
			qualified := quote("dameng", c.Namespace) + "." + quote("dameng", name)
			columns = append(columns, identityColumn{qualified, identity})
		}
	}
	// Retrieve pairs in one row per batch. Keep catalog names bound and
	// quoted, even if the exact table spelling contains a dot or a quote.
	const pair = `CAST(IDENT_SEED(?) AS VARCHAR(80)),CAST(IDENT_INCR(?) AS VARCHAR(80))`
	for batch := range slices.Chunk(columns, 100) {
		query := "SELECT " + strings.Repeat(pair+",", len(batch)-1) + pair
		args := make([]any, 0, 2*len(batch))
		values := make([]sql.NullString, 2*len(batch))
		targets := make([]any, 0, len(values))
		for i, v := range batch {
			args = append(args, v.name, v.name)
			targets = append(targets, &values[2*i], &values[2*i+1])
		}
		err := catalogRows(ctx, q, "读取达梦自增起点和步长", query, func(rows *sql.Rows) error {
			return rows.Scan(targets...)
		}, args...)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			// Without visible definitions, native identity DDL needs review.
			continue
		}
		for i, v := range batch {
			seed, e1 := strconv.ParseInt(strings.TrimSpace(values[2*i].String), 10, 64)
			step, e2 := strconv.ParseInt(strings.TrimSpace(values[2*i+1].String), 10, 64)
			if e1 == nil && e2 == nil && step != 0 {
				v.col.IdentityInfo = &source.IdentityInfo{Seed: seed, Increment: step}
			}
		}
	}
	return nil
}

func damengFormattedType(c *Column) string {
	typ := c.DataType
	if strings.Contains(typ, "(") {
		return typ
	}
	switch strings.ToUpper(typ) {
	case "CHAR", "CHARACTER", "VARCHAR", "VARCHAR2", "CHAR VARYING", "CHARACTER VARYING":
		if c.CharUsed == "C" && c.Length > 0 {
			return fmt.Sprintf("%s(%d CHAR)", typ, c.Length)
		}
		if c.DataLength > 0 {
			return fmt.Sprintf("%s(%d)", typ, c.DataLength)
		}
	case "NCHAR", "NVARCHAR", "NVARCHAR2":
		if c.Length > 0 {
			return fmt.Sprintf("%s(%d)", typ, c.Length)
		}
	case "BINARY", "VARBINARY":
		if c.DataLength > 0 {
			return fmt.Sprintf("%s(%d)", typ, c.DataLength)
		}
	case "DECIMAL", "DEC", "NUMERIC", "NUMBER":
		if c.Precision > 0 {
			return fmt.Sprintf("%s(%d,%d)", typ, c.Precision, c.Scale)
		}
	case "TIME", "TIMESTAMP", "DATETIME", "TIME WITH TIME ZONE", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH LOCAL TIME ZONE":
		c.DateTimePrecision = c.Scale
		if i := strings.IndexByte(typ, ' '); i >= 0 {
			return fmt.Sprintf("%s(%d)%s", typ[:i], c.Scale, typ[i:])
		}
		return fmt.Sprintf("%s(%d)", typ, c.Scale)
	}
	return typ
}

func readDamengComments(ctx context.Context, q Queryer, c *Catalog, scope catalogFilter) error {
	const comments = `SELECT TVNAME,COMMENT$ FROM SYS.SYSTABLECOMMENTS WHERE SCHNAME=? AND COMMENT$ IS NOT NULL`
	if err := scope.rows(ctx, q, "读取达梦表注释", comments, "TVNAME", "", func(rows *sql.Rows) error {
		var table, comment string
		if err := rows.Scan(&table, &comment); err != nil {
			return err
		}
		if t := c.Tables[table]; t != nil {
			t.Comment = comment
		}
		return nil
	}, c.Namespace); err != nil {
		return err
	}
	const columns = `SELECT TVNAME,COLNAME,COMMENT$ FROM SYS.SYSCOLUMNCOMMENTS WHERE SCHNAME=? AND COMMENT$ IS NOT NULL`
	byName := make(map[dmObjectID]*Column)
	for name, t := range c.Tables {
		for i := range t.Columns {
			col := &t.Columns[i]
			byName[dmObjectID{name, col.Name}] = col
		}
	}
	return scope.rows(ctx, q, "读取达梦字段注释", columns, "TVNAME", "", func(rows *sql.Rows) error {
		var key dmObjectID
		var comment string
		if err := rows.Scan(&key.table, &key.name, &comment); err != nil {
			return err
		}
		if column := byName[key]; column != nil {
			column.Comment = comment
		}
		return nil
	}, c.Namespace)
}

type dmObjectID struct{ table, name string }

func readDamengConstraints(ctx context.Context, q Queryer, c *Catalog, scope catalogFilter) (map[dmObjectID]bool, error) {
	const query = `SELECT k.TABLE_NAME,k.CONSTRAINT_NAME,k.CONSTRAINT_TYPE,k.INDEX_NAME,k.STATUS,k.VALIDATED,k.SEARCH_CONDITION,
kc.COLUMN_NAME,k.R_OWNER,r.TABLE_NAME,rc.COLUMN_NAME,k.DELETE_RULE
FROM ALL_CONSTRAINTS k
LEFT JOIN ALL_CONS_COLUMNS kc ON kc.OWNER=k.OWNER AND kc.TABLE_NAME=k.TABLE_NAME AND kc.CONSTRAINT_NAME=k.CONSTRAINT_NAME
LEFT JOIN ALL_CONSTRAINTS r ON r.OWNER=k.R_OWNER AND r.CONSTRAINT_NAME=k.R_CONSTRAINT_NAME
LEFT JOIN ALL_CONS_COLUMNS rc ON rc.OWNER=r.OWNER AND rc.CONSTRAINT_NAME=r.CONSTRAINT_NAME AND rc.POSITION=kc.POSITION
WHERE k.OWNER=? AND k.CONSTRAINT_TYPE IN ('P','U','R','C')`
	managedIndexes := make(map[dmObjectID]bool)
	keys := make(map[dmObjectID]*Key)
	var order []dmObjectID
	err := scope.rows(ctx, q, "读取达梦约束", query, "k.TABLE_NAME", "k.TABLE_NAME,k.CONSTRAINT_NAME,kc.POSITION", func(rows *sql.Rows) error {
		var id dmObjectID
		var kind string
		var indexName, status, validated, definition, column, refNamespace, refTable, refColumn, onDelete sql.NullString
		if err := rows.Scan(&id.table, &id.name, &kind, &indexName, &status, &validated, &definition, &column, &refNamespace, &refTable, &refColumn, &onDelete); err != nil {
			return err
		}
		if c.Tables[id.table] == nil {
			return nil
		}
		key := keys[id]
		if key == nil {
			key = &Key{Name: id.name, Definition: definition.String}
			switch kind {
			case "P", "U":
				key.Kind, key.Method = "primary", "btree"
				if kind == "U" {
					key.Kind = "unique"
				}
				if indexName.Valid {
					managedIndexes[dmObjectID{id.table, indexName.String}] = true
				}
			case "R":
				key.Kind, key.OnUpdate, key.OnDelete = "foreign", "NO ACTION", onDelete.String
				key.RefNamespace, key.RefTable = refNamespace.String, refTable.String
			case "C":
				key.Kind, key.Unsupported = "check", "检查约束需要手工处理"
			}
			if status.String != "ENABLED" || validated.Valid && validated.String != "VALIDATED" {
				key.Unsupported = catalogReason(key.Unsupported, "约束未启用或未验证")
			}
			keys[id], order = key, append(order, id)
		}
		if column.Valid {
			key.Columns = append(key.Columns, column.String)
		}
		if key.Kind == "foreign" {
			if !column.Valid || !refNamespace.Valid || !refTable.Valid || !refColumn.Valid || !onDelete.Valid {
				key.Unsupported = catalogReason(key.Unsupported, "外键定义不可见或不完整")
			}
			key.RefColumns = append(key.RefColumns, refColumn.String)
		}
		return nil
	}, c.Namespace)
	if err != nil {
		return nil, err
	}
	if err = readDamengGeneratedNames(ctx, q, c.Namespace, scope, keys, managedIndexes); err != nil {
		return nil, err
	}
	for _, id := range order {
		key := keys[id]
		t := c.Tables[id.table]
		if key.Kind == "check" && dmIntrinsicNotNull(t, key) {
			continue
		}
		if key.Kind != "check" && len(key.Columns) == 0 {
			key.Unsupported = catalogReason(key.Unsupported, "约束列定义不可见或不完整")
		}
		catalogAppendKey(t, *key)
	}
	return managedIndexes, nil
}

func dmIntrinsicNotNull(t *Table, key *Key) bool {
	definition := strings.TrimSpace(key.Definition)
	for len(definition) > 2 && definition[0] == '(' && definition[len(definition)-1] == ')' {
		definition = strings.TrimSpace(definition[1 : len(definition)-1])
	}
	for _, column := range t.Columns {
		if column.IsNullable || len(key.Columns) > 1 || len(key.Columns) == 1 && key.Columns[0] != column.Name {
			continue
		}
		quoted := `"` + strings.ReplaceAll(column.Name, `"`, `""`) + `"`
		for _, prefix := range []string{quoted, column.Name} {
			if strings.HasPrefix(definition, prefix) && strings.EqualFold(strings.Join(strings.Fields(definition[len(prefix):]), " "), "IS NOT NULL") {
				return true
			}
		}
	}
	return false
}

func readDamengIndexes(ctx context.Context, q Queryer, c *Catalog, managedIndexes map[dmObjectID]bool, scope catalogFilter) error {
	const headers = `SELECT TABLE_NAME,INDEX_NAME,OWNER,UNIQUENESS,STATUS,INDEX_TYPE FROM ALL_INDEXES WHERE TABLE_OWNER=?`
	type indexID struct{ owner, table, name string }
	indexes := make(map[indexID]*Key)
	var order []indexID
	if err := scope.rows(ctx, q, "读取达梦索引定义", headers, "TABLE_NAME", "TABLE_NAME,INDEX_NAME", func(rows *sql.Rows) error {
		var id indexID
		var unique, status, method sql.NullString
		if err := rows.Scan(&id.table, &id.name, &id.owner, &unique, &status, &method); err != nil {
			return err
		}
		object := dmObjectID{id.table, id.name}
		if c.Tables[id.table] == nil || id.owner == c.Namespace && managedIndexes[object] {
			return nil
		}
		index := &Key{Name: id.name, Kind: "index", Method: "btree"}
		if unique.String == "UNIQUE" {
			index.Kind = "unique"
		}
		if status.String != "VALID" || method.String != "NORMAL" {
			index.Method = strings.ToLower(method.String)
			index.Unsupported = "特殊、全文、聚簇或不可用索引需要手工处理"
		}
		indexes[id], order = index, append(order, id)
		return nil
	}, c.Namespace); err != nil {
		return err
	}
	if len(indexes) == 0 {
		return nil
	}
	const columns = `SELECT TABLE_NAME,INDEX_NAME,INDEX_OWNER,COLUMN_NAME,DESCEND FROM ALL_IND_COLUMNS WHERE TABLE_OWNER=?`
	if err := scope.rows(ctx, q, "读取达梦索引列", columns, "TABLE_NAME", "TABLE_NAME,INDEX_NAME,COLUMN_POSITION", func(rows *sql.Rows) error {
		var id indexID
		var column, direction sql.NullString
		if err := rows.Scan(&id.table, &id.name, &id.owner, &column, &direction); err != nil {
			return err
		}
		index := indexes[id]
		if index == nil {
			return nil
		}
		if !column.Valid || direction.String != "ASC" && direction.String != "DESC" {
			index.Unsupported = catalogReason(index.Unsupported, "索引列定义不可见或不完整")
		}
		index.Columns = append(index.Columns, column.String)
		index.Descending = append(index.Descending, direction.String == "DESC")
		return nil
	}, c.Namespace); err != nil {
		return err
	}
	for _, id := range order {
		index := indexes[id]
		if len(index.Columns) == 0 {
			index.Unsupported = catalogReason(index.Unsupported, "索引列定义不可见或不完整")
		}
		catalogAppendKey(c.Tables[id.table], *index)
	}
	return nil
}

func readDamengGeneratedNames(ctx context.Context, q Queryer, namespace string, scope catalogFilter, keys map[dmObjectID]*Key, managedIndexes map[dmObjectID]bool) error {
	const query = `SELECT i.ID,i.NAME,t.NAME FROM SYS.SYSOBJECTS i
JOIN SYS.SYSOBJECTS t ON t.ID=i.PID JOIN SYS.SYSOBJECTS s ON s.ID=t.SCHID
WHERE s.TYPE$='SCH' AND s.NAME=? AND ((i.SUBTYPE$='INDEX' AND i.ID BETWEEN 33554432 AND 50331647)
OR (i.SUBTYPE$='CONS' AND i.ID BETWEEN 134217728 AND 150994943))`
	return scope.rows(ctx, q, "确认达梦系统索引和约束名称", query, "t.NAME", "", func(rows *sql.Rows) error {
		var identifier int64
		var id dmObjectID
		if err := rows.Scan(&identifier, &id.name, &id.table); err != nil {
			return err
		}
		// Both the native object range and the exact dictionary-assigned
		// spelling must agree. Never discard a name on its prefix alone.
		switch {
		case identifier >= 33554432 && identifier <= 50331647 && id.name == "INDEX"+strconv.FormatInt(identifier, 10):
			managedIndexes[id] = true
		case identifier >= 134217728 && identifier <= 150994943 && id.name == "CONS"+strconv.FormatInt(identifier, 10):
			if key := keys[id]; key != nil {
				key.GeneratedName = true
			}
		}
		return nil
	}, namespace)
}
