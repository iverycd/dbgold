package source

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func oracle8aNumber(column string) string {
	return "TO_CHAR(" + quoteOracleIdentifier(column) + ",'TM9','NLS_NUMERIC_CHARACTERS=''.,''')"
}

// Oracle exposes FLOAT as a subtype of NUMBER, with binary precision in the
// dictionary. It must follow the exact decimal path, not BINARY_FLOAT.
func oracle8aType(c *ColumnInfo) (profile bool, err error) {
	kind := oracleDamengProjectionType(*c)
	c.FormattedType = OracleDamengSourceType(*c)
	switch kind {
	case "NUMBER", "DECIMAL", "DEC", "NUMERIC", "INTEGER", "INT", "SMALLINT", "FLOAT", "REAL", "DOUBLE PRECISION":
		if c.Precision == 0 || kind == "FLOAT" || kind == "REAL" || kind == "DOUBLE PRECISION" {
			c.DataType = "decimal"
			return true, nil
		}
		c.FormattedType = fmt.Sprintf("%s(%d,%d)", c.FormattedType, c.Precision, c.Scale)
		return false, gbase8aNumericColumn(c, c.Precision, c.Scale)
	case "BINARY_DOUBLE", "BINARY_FLOAT":
		c.DataType = "double"
	case "VARCHAR", "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR":
		if c.Length <= 0 {
			return false, fmt.Errorf("列 %s 的 %s 长度不明确", c.Name, c.FormattedType)
		}
		c.DataType = "varchar"
	case "CLOB", "NCLOB", "LONG", "XMLTYPE", "SYS.XMLTYPE":
		c.DataType = "longtext"
	case "BLOB", "LONG RAW":
		c.DataType = "longblob"
	case "RAW":
		c.DataType, c.Length = "varbinary", c.DataLength
	case "ROWID", "UROWID":
		c.DataType, c.Length = "varchar", 4000
	case "DATE":
		c.DataType = "datetime"
	case "TIMESTAMP", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH LOCAL TIME ZONE":
		if c.DateTimePrecision < 0 || c.DateTimePrecision > 6 {
			return false, fmt.Errorf("列 %s 的 %s 超过 GBase 8a 微秒精度", c.Name, c.FormattedType)
		}
		c.DataType = "datetime"
		if strings.Contains(kind, "TIME ZONE") {
			c.DataType = "timestamp"
		}
	default:
		return false, fmt.Errorf("列 %s 的 Oracle 类型 %s 无法无损转换到 GBase 8a", c.Name, c.FormattedType)
	}
	return false, nil
}

func oracle8aDefault(c *ColumnInfo) {
	if c.Generated != "" || c.Identity != "" {
		c.Default = nil
	}
	if c.Default == nil {
		return
	}
	raw := strings.TrimSpace(*c.Default)
	if strings.EqualFold(raw, "NULL") || raw == "''" || strings.EqualFold(raw, "N''") {
		c.Default = nil
		return
	}
	// The GCluster dialect expects literal values, not SQL expressions.
	// Retain an unsupported expression solely for the plan's warning.
	unsupported := func() { c.Extra = strings.TrimSpace(c.Extra + " default_generated") }
	if c.DefaultOnNull {
		unsupported()
		return
	}
	switch c.DataType {
	case "varchar", "longtext":
		if oracleDMLiteral.MatchString(raw) {
			raw = strings.TrimPrefix(strings.TrimPrefix(raw, "N"), "n")
			value := strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
			c.Default = &value
			return
		}
	case "smallint", "int", "bigint", "decimal", "double":
		if v, err := gbase8aDecimalText(raw); err == nil {
			c.Default = &v
			return
		}
	case "datetime":
		if strings.HasPrefix(strings.ToUpper(raw), "DATE ") {
			if d, err := time.Parse("'2006-01-02'", strings.TrimSpace(raw[5:])); err == nil {
				v := d.Format("2006-01-02 15:04:05")
				c.Default = &v
				return
			}
		}
	}
	unsupported()
}

func (r *OracleGBase8aReader) mapColumns(info *TableDDLInfo) (map[string]*gbase8aNumericProfile, error) {
	profiles := map[string]*gbase8aNumericProfile{}
	for i := range info.Columns {
		c := &info.Columns[i]
		profile, err := oracle8aType(c)
		if err != nil {
			return nil, err
		}
		if r.dataOnly {
			c.Default = nil
		}
		oracle8aDefault(c)
		if profile {
			p := &gbase8aNumericProfile{}
			if c.Default != nil && !strings.Contains(c.Extra, "default_generated") {
				if err := p.observe(*c.Default); err != nil {
					return nil, fmt.Errorf("列 %s 的默认值: %w", c.Name, err)
				}
			}
			profiles[c.Name] = p
		}
	}
	return profiles, nil
}

func (r *OracleGBase8aReader) profileNumbers(ctx context.Context, info *TableDDLInfo, profiles map[string]*gbase8aNumericProfile, meta *oracle8aMetadata) error {
	var names []string
	for _, c := range info.Columns {
		if profiles[c.Name] != nil {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	// One scan of only the unbounded numeric columns. Use decimal strings
	// even for values outside int64 or the exact integer range of float64.
	err := sqlServerDecimalProfile(ctx, r.db, r.tableName(info.TableName), names, oracle8aNumber, func(name string, value any) error {
		if err := profiles[name].observe(value); err != nil {
			return fmt.Errorf("Oracle 列 %s: %w", name, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := range info.Columns {
		c := &info.Columns[i]
		if p := profiles[c.Name]; p != nil {
			if err := p.apply(c); err != nil {
				return err
			}
			if !r.dataOnly {
				reason := fmt.Sprintf("列 %s 的 %s 未固定十进制精度，按现有值和常量默认值推断为 %s（精度 %d，标度 %d）", c.Name, c.FormattedType, strings.ToUpper(c.DataType), c.Precision, c.Scale)
				if !p.seen {
					reason = fmt.Sprintf("列 %s 未声明十进制精度且没有非空值，按 DECIMAL(65,30) 建表", c.Name)
				}
				meta.warnings = append(meta.warnings, reason)
			}
		}
	}
	return nil
}

func oracle8aExact(c ColumnInfo) bool {
	switch c.DataType {
	case "smallint", "int", "bigint", "decimal":
		return true
	}
	return false
}

func oracle8aProjection(c ColumnInfo) string {
	name := quoteOracleIdentifier(c.Name)
	if oracle8aExact(c) {
		return oracle8aNumber(c.Name) + " AS " + name
	}
	expr := name
	switch c.DataType {
	case "datetime", "timestamp":
		format := "SYYYY-MM-DD HH24:MI:SS"
		if !strings.EqualFold(c.FormattedType, "DATE") {
			format += ".FF6"
		}
		if c.DataType == "timestamp" {
			expr += " AT TIME ZONE '+00:00'"
		}
		expr = "TRIM(TO_CHAR(" + expr + ",'" + format + "','NLS_DATE_LANGUAGE=English'))"
	default:
		switch strings.ToUpper(c.FormattedType) {
		case "XMLTYPE", "SYS.XMLTYPE":
			expr = "XMLSERIALIZE(CONTENT " + name + " AS CLOB)"
		case "ROWID":
			expr = "ROWIDTOCHAR(" + name + ")"
		case "UROWID":
			expr = "CAST(" + name + " AS VARCHAR2(4000 BYTE))"
		default:
			return name
		}
	}
	return expr + " AS " + name
}

func (r *OracleGBase8aReader) StreamGBase8aRows(ctx context.Context, table, partition string, columns []ColumnInfo,
	batchSize int, consume func([][]any) error) error {
	if table == "" || len(columns) == 0 || batchSize <= 0 || consume == nil {
		return fmt.Errorf("表 %s 的 Oracle → GBase 8a 读取参数无效", table)
	}
	exprs, types := make([]string, len(columns)), make([]string, len(columns))
	var exact, lobs []int
	var markers []string
	for i, c := range columns {
		exprs[i], types[i] = oracle8aProjection(c), c.FormattedType
		if oracle8aExact(c) {
			exact = append(exact, i)
		}
		switch strings.ToUpper(c.FormattedType) {
		case "CLOB", "NCLOB", "BLOB":
			name := quoteOracleIdentifier(c.Name)
			markers = append(markers, "CASE WHEN "+name+" IS NULL THEN 'N' WHEN DBMS_LOB.GETLENGTH("+name+")=0 THEN 'E' ELSE 'V' END")
			lobs = append(lobs, i)
		}
	}
	// go-ora returns nil for both empty and NULL LOBs on 11g. Read their
	// states in the same cursor so rows cannot drift between projections.
	if len(lobs) > 0 {
		exprs = append(exprs, strings.Join(markers, "||")+" AS DBG_LOB_STATE")
		types = append(types, "VARCHAR2")
	}
	query := "SELECT " + strings.Join(exprs, ",") + " FROM " + r.tableName(table)
	if partition != "" {
		query += " PARTITION (" + quoteOracleIdentifier(partition) + ")"
	}
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	// Large LOBs should not multiply by the page size.
	opt := streamRowFormat{emptyNilBytes: true, maxBatchBytes: 8 << 20, isolateLargeRows: true}
	return streamSQLBatches(ctx, rows, batchSize, types, opt, partitionTextValues, func(_, _ []string, batch [][]any) error {
		for n, row := range batch {
			if len(lobs) != 0 {
				states, ok := row[len(columns)].(string)
				if !ok || len(states) != len(lobs) {
					return fmt.Errorf("Oracle 表 %s 的 LOB 状态不完整", table)
				}
				for j, i := range lobs {
					switch states[j] {
					case 'E':
						if columns[i].DataType == "longblob" {
							row[i] = []byte{}
						} else {
							row[i] = ""
						}
					case 'N':
						row[i] = nil
					case 'V':
						if row[i] == nil {
							return fmt.Errorf("Oracle 列 %s.%s 的非空 LOB 读取失败", table, columns[i].Name)
						}
					default:
						return fmt.Errorf("Oracle 列 %s.%s 的 LOB 状态无效", table, columns[i].Name)
					}
				}
				batch[n] = row[:len(columns):len(columns)]
			}
			for _, i := range exact {
				if row[i] == nil {
					continue
				}
				v, err := gbase8aDecimalText(row[i])
				if err != nil {
					return fmt.Errorf("Oracle 列 %s.%s: %w", table, columns[i].Name, err)
				}
				row[i] = v
			}
		}
		if err := consume(batch); err != nil {
			return err
		}
		return ctx.Err()
	})
}
