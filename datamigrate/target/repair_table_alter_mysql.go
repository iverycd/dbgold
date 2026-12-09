package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"github.com/go-sql-driver/mysql"
)

const mysqlRepairTableScope = ` WHERE TABLE_SCHEMA=? AND TABLE_NAME=?
AND (@@lower_case_table_names<>0 OR (BINARY TABLE_SCHEMA=BINARY ? AND BINARY TABLE_NAME=BINARY ?))`

const mysqlRepairAlterTableFingerprintQuery = `SELECT TABLE_TYPE,TABLE_SCHEMA,TABLE_NAME,COALESCE(ENGINE,''),COALESCE(CAST(CREATE_TIME AS CHAR),''),
COALESCE(CREATE_TIME<CURRENT_TIMESTAMP,FALSE)
FROM information_schema.TABLES` + mysqlRepairTableScope

const (
	mysqlRepairDictionaryIdentity = "mysql_dictionary"
	mysqlRepairCatalogIdentity    = "mysql_catalog"
)

// Opening the editor needs names and types only. SHOW COLUMNS looks up the
// qualified table and avoids opening the server-wide InnoDB dictionary.
func readMySQLRepairAlterColumns(ctx context.Context, q repairAlterCatalog, o repair.Object) (repairAlterLayout, error) {
	layout := repairAlterLayout{Family: "mysql"}
	var tableType string
	err := q.QueryRowContext(ctx, `SELECT TABLE_TYPE FROM information_schema.TABLES`+mysqlRepairTableScope, o.Schema, o.TargetName, o.Schema, o.TargetName).Scan(&tableType)
	if errors.Is(err, sql.ErrNoRows) {
		return layout, nil
	}
	if err != nil {
		return layout, fmt.Errorf("读取目标表状态: %w", err)
	}
	if tableType != "BASE TABLE" {
		return layout, fmt.Errorf("目标同名对象不是普通表")
	}
	qualified := dialect.NewMySQL().QualifyTable(o.Schema, o.TargetName)
	rows, err := q.QueryContext(ctx, "SHOW COLUMNS FROM "+qualified)
	if err != nil {
		return layout, fmt.Errorf("读取目标列类型: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c repairAlterColumn
		var nullable, key, extra string
		var defaultValue sql.NullString
		if err = rows.Scan(&c.Info.Name, &c.Declaration, &nullable, &key, &defaultValue, &extra); err != nil {
			return layout, err
		}
		layout.Columns = append(layout.Columns, c)
	}
	if err = rows.Err(); err != nil {
		return layout, fmt.Errorf("读取目标列类型: %w", err)
	}
	if len(layout.Columns) == 0 {
		return layout, fmt.Errorf("目标表的列信息不可见")
	}
	layout.Exists = true
	return layout, nil
}

func readMySQLRepairAlterLayout(ctx context.Context, q repairAlterCatalog, db *sql.DB, o repair.Object, mode repairAlterReadMode) (repairAlterLayout, error) {
	var tableType, schema, name, engine, created string
	var createdBeforeRead bool
	if mode != repairAlterReadVerification {
		err := q.QueryRowContext(ctx, mysqlRepairAlterTableFingerprintQuery, o.Schema, o.TargetName, o.Schema, o.TargetName).Scan(&tableType, &schema, &name, &engine, &created, &createdBeforeRead)
		if errors.Is(err, sql.ErrNoRows) {
			return repairAlterLayout{Family: "mysql"}, nil
		}
		if err != nil {
			return repairAlterLayout{}, err
		}
		if tableType != "BASE TABLE" {
			return repairAlterLayout{}, fmt.Errorf("目标同名对象不是普通表")
		}
	}
	qualified := dialect.NewMySQL().QualifyTable(o.Schema, o.TargetName)
	var shown, ddl string
	if err := q.QueryRowContext(ctx, "SHOW CREATE TABLE "+qualified).Scan(&shown, &ddl); err != nil {
		return repairAlterLayout{}, fmt.Errorf("读取目标表完整声明: %w", err)
	}
	if shown != o.TargetName {
		var caseMode int
		if err := q.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&caseMode); err != nil {
			return repairAlterLayout{}, err
		}
		if caseMode == 0 || !strings.EqualFold(shown, o.TargetName) {
			return repairAlterLayout{}, fmt.Errorf("目标表身份与 SHOW CREATE 返回值不一致")
		}
	}
	layout, err := parseMySQLRepairAlterLayout(ddl, shown)
	if err != nil || mode == repairAlterReadVerification {
		return layout, err
	}
	dictionaryName := schema + "/" + name
	innodb := strings.EqualFold(engine, "InnoDB")
	var ids string
	if mode == repairAlterReadPreview {
		if innodb {
			ids, err = mysqlRepairAlterPreviewIdentity(ctx, db, dictionaryName, layout.mysqlPartitioned)
			if err != nil {
				return layout, fmt.Errorf("核验目标表 InnoDB 身份: %w", err)
			}
		}
		layout.mysqlIdentityMode = mysqlRepairCatalogIdentity
		if ids != "" {
			layout.mysqlIdentityMode = mysqlRepairDictionaryIdentity
		}
	} else {
		layout.mysqlIdentityMode = o.TableAlterPlan.IdentityMode
	}
	switch layout.mysqlIdentityMode {
	case mysqlRepairCatalogIdentity:
		// A different table created after this read cannot share the earlier
		// second-level creation timestamp. The full SHOW CREATE is also bound.
		if engine == "" || created == "" || strings.HasPrefix(created, "0000-") || !createdBeforeRead {
			return layout, fmt.Errorf("目标表缺少可核验的创建时间，或刚刚创建，请重新生成 ALTER SQL")
		}
	case "", mysqlRepairDictionaryIdentity:
		if innodb && mode == repairAlterReadFingerprint {
			ids, err = mysqlRepairAlterDictionaryIdentity(ctx, q, dictionaryName, layout.mysqlPartitioned)
		}
		if err != nil {
			return layout, fmt.Errorf("无法重新核验目标表 InnoDB 身份，请重新生成 ALTER SQL: %w", err)
		}
		if layout.mysqlIdentityMode == mysqlRepairDictionaryIdentity && ids == "" {
			return layout, fmt.Errorf("无法重新核验已保存的目标表 InnoDB 身份，请重新生成 ALTER SQL")
		}
	default:
		return layout, fmt.Errorf("目标表身份核验方式已失效，请重新生成 ALTER SQL")
	}
	layout.PhysicalIdentity = engine + ":" + created
	if ids != "" {
		layout.PhysicalIdentity += ":" + ids
	}
	return layout, nil
}

// MySQL 8 may cache TABLES.CREATE_TIME. This private session must read live
// metadata. MySQL 5.7 already does so and has no cache setting.
func mysqlRepairAlterLiveTableStats(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "SET SESSION information_schema_stats_expiry=0")
	var driverError *mysql.MySQLError
	if err != nil && !(errors.As(err, &driverError) && driverError.Number == 1193) {
		return fmt.Errorf("读取目标表实时目录时无法关闭会话缓存: %w", err)
	}
	return nil
}

func mysqlRepairAlterPreviewIdentity(ctx context.Context, db *sql.DB, name string, partitioned bool) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	conn, closeSession, err := disposableRepairConnection(probe, db)
	var ids string
	if err == nil {
		defer closeSession()
		ids, err = mysqlRepairAlterDictionaryIdentity(probe, conn, name, partitioned)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var driverError *mysql.MySQLError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &driverError) && (driverError.Number == 1205 || driverError.Number == 3024) {
		return "", nil
	}
	return ids, err
}

// InnoDB exposes a new table or partition identity after DROP/CREATE, even
// when its replacement has the same second-level creation time and schema.
// The dictionary requires PROCESS privileges on several MySQL releases.
func mysqlRepairAlterDictionaryIdentity(ctx context.Context, q repairAlterCatalog, name string, partitioned bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	where := ` WHERE NAME=?`
	args := []any{name}
	if partitioned {
		where += ` OR NAME LIKE ? ESCAPE '=' OR NAME LIKE ? ESCAPE '='`
		prefix := strings.NewReplacer("=", "==", "%", "=%", "_", "=_").Replace(name)
		args = append(args, prefix+"#P#%", prefix+"#p#%")
	}
	for _, table := range []string{"INNODB_TABLES", "INNODB_SYS_TABLES"} {
		query := `SELECT NAME,CAST(TABLE_ID AS CHAR) FROM information_schema.` + table + where + ` ORDER BY NAME`
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			var driverError *mysql.MySQLError
			if errors.As(err, &driverError) {
				switch driverError.Number {
				case 1109, 1146:
					continue
				case 1044, 1142, 1227:
					return "", nil
				}
			}
			return "", err
		}
		var ids []string
		for rows.Next() {
			var found, id string
			if err = rows.Scan(&found, &id); err != nil {
				break
			}
			part, underTable := strings.CutPrefix(found, name)
			if found == name || partitioned && underTable && len(part) > 3 && strings.EqualFold(part[:3], "#p#") {
				ids = append(ids, id)
			}
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", err
		}
		return strings.Join(ids, ","), nil
	}
	return "", nil
}

func parseMySQLRepairAlterLayout(ddl, name string) (repairAlterLayout, error) {
	ts, err := scanRepairMySQLTokens(ddl, true)
	if err != nil {
		return repairAlterLayout{}, err
	}
	if len(ts) < 6 || !strings.EqualFold(ts[0].value, "CREATE") || !strings.EqualFold(ts[1].value, "TABLE") ||
		ts[2].kind != 'q' || ts[2].value != name || ts[3].value != "(" {
		return repairAlterLayout{}, fmt.Errorf("无法确认 SHOW CREATE TABLE 的表定义")
	}
	layout := repairAlterLayout{Family: "mysql", Identity: name, Exists: true, IndexPrefixes: map[string]int{}}
	var tableAttributes []string
	start, close := 4, -1
	for i := start; i < len(ts); i++ {
		token := ts[i]
		if token.kind != 'p' || !(token.value == "," && token.depth == 1 || token.value == ")" && token.depth == 0) {
			continue
		}
		if start < i {
			if ts[start].kind == 'q' {
				column, err := parseMySQLRepairAlterColumn(ddl, ts[start:i], token.start)
				if err != nil {
					return layout, err
				}
				layout.Columns = append(layout.Columns, column)
			} else {
				tableAttributes = append(tableAttributes, strings.TrimSpace(ddl[ts[start].start:token.start]))
				readMySQLRepairIndexPrefixes(ddl, ts[start:i], layout.IndexPrefixes)
			}
		}
		start = i + 1
		if token.value == ")" {
			close = i
			break
		}
	}
	if close < 0 || len(layout.Columns) == 0 {
		return layout, fmt.Errorf("无法确认 SHOW CREATE TABLE 的列清单")
	}
	layout.Description = mysqlRepairAlterStructure(ddl, ts[close+1:])
	for _, token := range ts[close+1:] {
		if token.kind == 'w' && strings.EqualFold(token.value, "PARTITION") || token.kind == 'v' && mysqlRepairPartitionOption.MatchString(token.value) {
			layout.mysqlPartitioned = true
			break
		}
	}
	tableAttributes = append(tableAttributes, layout.Description[ts[close].end:])
	layout.TableAttributes = strings.Join(tableAttributes, "\n")
	return layout, nil
}

var mysqlRepairPartitionOption = regexp.MustCompile(`(?i)^/\*![0-9]+\s+PARTITION\b`)

func readMySQLRepairIndexPrefixes(ddl string, ts []repairMySQLToken, prefixes map[string]int) {
	switch strings.ToUpper(ts[0].value) {
	case "KEY", "INDEX", "UNIQUE", "PRIMARY", "FULLTEXT", "SPATIAL":
	default:
		return
	}
	for i, t := range ts {
		if t.kind != 'q' || t.depth != 2 || i+3 >= len(ts) || ts[i+1].value != "(" {
			continue
		}
		end := i + 2
		for end < len(ts) && ts[end].depth > 2 {
			end++
		}
		if end >= len(ts) || ts[end].value != ")" {
			continue
		}
		if n, err := strconv.Atoi(ddl[ts[i+1].end:ts[end].start]); err == nil && n > prefixes[t.value] {
			prefixes[t.value] = n
		}
	}
}

var mysqlRepairAlterStringLength = regexp.MustCompile(`^(?:char|varchar|binary|varbinary)\(([0-9]+)\)$`)

func parseMySQLRepairAlterColumn(ddl string, ts []repairMySQLToken, end int) (repairAlterColumn, error) {
	if len(ts) < 2 || ts[1].kind != 'w' {
		return repairAlterColumn{}, fmt.Errorf("目标列 %s 的声明无法识别", ts[0].value)
	}
	c := repairAlterColumn{Info: source.ColumnInfo{Name: ts[0].value, IsNullable: true}}
	attr := len(ts)
	for i := 2; i < len(ts); i++ {
		if ts[i].depth != 1 {
			continue
		}
		if ts[i].kind == 'v' {
			attr = i
			break
		}
		if ts[i].kind != 'w' {
			continue
		}
		if isMySQLRepairColumnAttribute(ts[i].value) {
			attr = i
		}
		if attr != len(ts) {
			break
		}
	}

	typeEnd := ts[attr-1].end
	c.Declaration = strings.TrimSpace(mysqlRepairRender(ddl, ts[1].start, typeEnd, ts[1:attr], nil))
	var remove, selected []mysqlRepairAttributeRange
	for i := attr; i < len(ts); i++ {
		t := ts[i]
		if t.kind != 'w' || t.depth != 1 {
			continue
		}
		switch strings.ToUpper(t.value) {
		case "NOT":
			if i+1 < len(ts) && strings.EqualFold(ts[i+1].value, "NULL") {
				c.Info.IsNullable = false
			}
		case "AUTO_INCREMENT":
			c.Info.Identity = "auto_increment"
		case "GENERATED", "AS":
			c.Info.Generated = "generated"
		case "DEFAULT":
			if i+1 >= len(ts) {
				return c, fmt.Errorf("目标列 %s 的默认值无法识别", c.Info.Name)
			}
			j := i + 2
			for j < len(ts) && !(ts[j].depth == 1 && (ts[j].kind == 'v' || ts[j].kind == 'w' && isMySQLRepairColumnAttribute(ts[j].value))) {
				j++
			}
			value := strings.TrimSpace(mysqlRepairRender(ddl, ts[i+1].start, ts[j-1].end, ts[i+1:j], nil))
			c.Info.Default = &value
			selected = append(selected, mysqlRepairAttributeRange{t.start, ts[j-1].end})
			i = j - 1
		case "COMMENT":
			if i+1 < len(ts) && ts[i+1].kind == 's' {
				c.Info.Comment = ts[i+1].value
				i++
			}
		case "CHARACTER":
			if i+2 < len(ts) && strings.EqualFold(ts[i+1].value, "SET") {
				c.Charset = ts[i+2].value
				remove = append(remove, mysqlRepairAttributeRange{t.start, ts[i+2].end})
				selected = append(selected, remove[len(remove)-1])
				i += 2
			}
		case "COLLATE":
			if i+1 < len(ts) {
				c.Collation = ts[i+1].value
				remove = append(remove, mysqlRepairAttributeRange{t.start, ts[i+1].end})
				selected = append(selected, remove[len(remove)-1])
				i++
			}
		}
	}
	c.Attributes = mysqlRepairRender(ddl, typeEnd, end, ts[attr:], nil)
	c.AttributesWithoutCharset = mysqlRepairRender(ddl, typeEnd, end, ts[attr:], remove)
	c.OtherAttributes = mysqlRepairRender(ddl, typeEnd, end, ts[attr:], selected)
	return c, nil
}

func isMySQLRepairColumnAttribute(word string) bool {
	switch strings.ToUpper(word) {
	case "NOT", "NULL", "DEFAULT", "AUTO_INCREMENT", "UNIQUE", "PRIMARY", "COMMENT", "COLLATE", "CHARACTER", "GENERATED", "AS", "ON",
		"VISIBLE", "INVISIBLE", "STORAGE", "COLUMN_FORMAT", "REFERENCES", "CHECK", "SRID", "ENGINE_ATTRIBUTE", "SECONDARY_ENGINE_ATTRIBUTE", "CONSTRAINT":
		return true
	}
	return false
}

type mysqlRepairAttributeRange struct{ start, end int }

func mysqlRepairRender(ddl string, start, end int, ts []repairMySQLToken, remove []mysqlRepairAttributeRange) string {
	var out strings.Builder
	pos := start
	for _, t := range ts {
		if t.start < pos {
			continue
		}
		if len(remove) != 0 && t.start == remove[0].start {
			out.WriteString(ddl[pos:t.start])
			pos = remove[0].end
			remove = remove[1:]
			continue
		}
		if t.kind == 's' {
			out.WriteString(ddl[pos:t.start])
			out.WriteString(sqlsyntax.QuoteString(t.value))
			pos = t.end
		}
	}
	out.WriteString(ddl[pos:end])
	if body := strings.TrimSpace(out.String()); body != "" {
		return " " + body
	}
	return ""
}

func mysqlRepairAlterAttributes(c repairAlterColumn, targetType string) string {
	if isRepairAlterCharacterType(targetType) {
		return c.Attributes
	}
	return c.AttributesWithoutCharset
}

// Row writes can move the next AUTO_INCREMENT value between preview and
// execution. The dedicated session holds structural locks, and this fingerprint
// deliberately omits only that volatile table option.
func mysqlRepairAlterStructure(ddl string, tail []repairMySQLToken) string {
	for i, t := range tail {
		if t.kind != 'w' || !strings.EqualFold(t.value, "AUTO_INCREMENT") || i+2 >= len(tail) || tail[i+1].value != "=" {
			continue
		}
		pos := tail[i+2].start
		for pos < len(ddl) && ddl[pos] >= '0' && ddl[pos] <= '9' {
			pos++
		}
		if pos > tail[i+2].start {
			return strings.TrimRight(ddl[:t.start], " \t") + ddl[pos:]
		}
	}
	return ddl
}
