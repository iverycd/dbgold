// datamigrate/source/mysql.go
package source

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"dbgold/datamigrate/validation"

	"github.com/go-sql-driver/mysql"
)

func (r *MySQLReader) MigrationSchema() string { return r.dbName }

// ConnPoolConfig 连接池配置，零值表示使用默认值（MaxOpenConns=50, MaxIdleConns=25, ConnMaxLifetime=1h）
type ConnPoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

func (c ConnPoolConfig) applyTo(db *sql.DB) {
	maxOpen := c.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 50
	}
	maxIdle := c.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 25
	}
	lifetime := c.ConnMaxLifetime
	if lifetime <= 0 {
		lifetime = time.Hour
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(lifetime)
}

// MySQLReader 实现 Reader 接口，连接到 MySQL 数据库
type MySQLReader struct {
	pgTypes         bool
	pgBits          sync.Map // table -> BIT column declarations, including their widths
	oracleTarget    bool
	xuguTarget      bool
	damengTarget    bool
	db              *sql.DB
	dbName          string
	snapshotTx      *sql.Tx
	snapshotTables  []string
	snapshotCursors map[string]*snapshotCursor
	xuguReadPlans   sync.Map // table name -> mysqlXuguReadPlan
}

type snapshotCursor struct {
	rows      *sql.Rows
	columns   []string
	typeNames []string
	read      int64
}

// BinlogPosition identifies the first binlog event that follows a snapshot.
type BinlogPosition struct {
	File string
	Pos  uint32
	GTID string
}

// NewMySQL 创建并连接 MySQL Reader
// dsn 格式：user:password@tcp(host:port)/dbname?parseTime=true
func NewMySQL(dsn, dbName string, pool ConnPoolConfig) (*MySQLReader, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	pool.applyTo(db)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	return &MySQLReader{db: db, dbName: dbName}, nil
}

func (r *MySQLReader) Close() error {
	r.closeSnapshotCursors()
	if r.snapshotTx != nil {
		_ = r.snapshotTx.Rollback()
		r.snapshotTx = nil
	}
	return r.db.Close()
}
func (r *MySQLReader) DBType() string { return "mysql" }

func (r *MySQLReader) PoolStats() sql.DBStats { return r.db.Stats() }

func (r *MySQLReader) queryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if r.snapshotTx != nil {
		return r.snapshotTx.QueryContext(ctx, query, args...)
	}
	return r.db.QueryContext(ctx, query, args...)
}

func (r *MySQLReader) queryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if r.snapshotTx != nil {
		return r.snapshotTx.QueryRowContext(ctx, query, args...)
	}
	return r.db.QueryRowContext(ctx, query, args...)
}

// CaptureConsistentSnapshot briefly takes a global read lock, establishes a
// repeatable-read snapshot on a dedicated transaction, and captures its binlog
// position. Call FinishSnapshot after all snapshot reads complete.
func (r *MySQLReader) CaptureConsistentSnapshot(ctx context.Context) (BinlogPosition, error) {
	return r.CaptureConsistentSnapshotWithMetadata(ctx, nil)
}

// CaptureConsistentSnapshotWithMetadata runs capture under the global read lock.
// The callback may pin table metadata on tx until FinishSnapshot.
func (r *MySQLReader) CaptureConsistentSnapshotWithMetadata(ctx context.Context, capture func(*sql.Tx) error) (BinlogPosition, error) {
	return r.captureSnapshot(ctx, capture, nil)
}

// CaptureSelectedSnapshot establishes a read view on a pinned table only.
// The callback must call PinSnapshotTables under the same global read lock.
func (r *MySQLReader) CaptureSelectedSnapshot(ctx context.Context, capture func(*sql.Tx) error) (BinlogPosition, time.Duration, error) {
	var held time.Duration
	p, err := r.captureSnapshot(ctx, capture, &held)
	return p, held, err
}

func (r *MySQLReader) captureSnapshot(ctx context.Context, capture func(*sql.Tx) error, held *time.Duration) (BinlogPosition, error) {
	if r.snapshotTx != nil {
		return BinlogPosition{}, fmt.Errorf("snapshot already active")
	}
	lockConn, err := r.db.Conn(ctx)
	if err != nil {
		return BinlogPosition{}, err
	}
	defer lockConn.Close()
	if _, err = lockConn.ExecContext(ctx, "FLUSH TABLES WITH READ LOCK"); err != nil {
		return BinlogPosition{}, fmt.Errorf("acquire snapshot read lock: %w", err)
	}
	lockStart := time.Now()
	locked := true
	defer func() {
		if locked {
			_, _ = lockConn.ExecContext(context.Background(), "UNLOCK TABLES")
		}
	}()

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return BinlogPosition{}, err
	}
	r.snapshotTx = tx
	r.snapshotTables = nil
	r.snapshotCursors = make(map[string]*snapshotCursor)
	// A consistent read establishes the InnoDB read view while writes are locked.
	var firstTable string
	if held != nil {
		if capture == nil {
			err = fmt.Errorf("missing snapshot table selection")
		} else if err = capture(tx); err == nil {
			if len(r.snapshotTables) == 0 {
				err = fmt.Errorf("没有匹配的源表")
			} else {
				firstTable = r.snapshotTables[0]
			}
		}
		capture = nil
	} else {
		err = tx.QueryRowContext(ctx, `SELECT TABLE_NAME FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' AND ENGINE = 'InnoDB' ORDER BY TABLE_NAME LIMIT 1`, r.dbName).Scan(&firstTable)
	}
	if err == nil {
		var one int
		if err = tx.QueryRowContext(ctx, fmt.Sprintf("SELECT 1 FROM `%s` LIMIT 1", strings.ReplaceAll(firstTable, "`", "``"))).Scan(&one); err != nil && err != sql.ErrNoRows {
			_ = tx.Rollback()
			r.snapshotTx = nil
			return BinlogPosition{}, err
		}
	} else if err == sql.ErrNoRows {
		_ = tx.Rollback()
		r.snapshotTx = nil
		return BinlogPosition{}, fmt.Errorf("consistent snapshot requires at least one InnoDB table")
	} else {
		_ = tx.Rollback()
		r.snapshotTx = nil
		return BinlogPosition{}, err
	}
	if capture != nil {
		if err = capture(tx); err != nil {
			_ = tx.Rollback()
			r.snapshotTx = nil
			return BinlogPosition{}, fmt.Errorf("capture snapshot metadata: %w", err)
		}
	}
	pos, err := readBinlogPosition(ctx, lockConn)
	if err != nil {
		_ = tx.Rollback()
		r.snapshotTx = nil
		return BinlogPosition{}, err
	}
	if _, err = lockConn.ExecContext(ctx, "UNLOCK TABLES"); err != nil {
		_ = tx.Rollback()
		r.snapshotTx = nil
		return BinlogPosition{}, err
	}
	locked = false
	if held != nil {
		*held = time.Since(lockStart)
	}
	return pos, nil
}

// QueryMySQLBinlogStatus uses the current command first. Only a syntax
// rejection from an older server warrants retrying the legacy spelling.
func QueryMySQLBinlogStatus(ctx context.Context, conn interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (*sql.Rows, error) {
	rows, err := conn.QueryContext(ctx, "SHOW BINARY LOG STATUS")
	var serverErr *mysql.MySQLError
	if errors.As(err, &serverErr) && serverErr.Number == 1064 && ctx.Err() == nil {
		return conn.QueryContext(ctx, "SHOW MASTER STATUS")
	}
	return rows, err
}

func readBinlogPosition(ctx context.Context, conn *sql.Conn) (BinlogPosition, error) {
	rows, err := QueryMySQLBinlogStatus(ctx, conn)
	if err != nil {
		return BinlogPosition{}, fmt.Errorf("read binlog position: %w", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil || !rows.Next() {
		return BinlogPosition{}, fmt.Errorf("binary logging is disabled or position is unavailable")
	}
	values := make([]sql.RawBytes, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return BinlogPosition{}, err
	}
	var p BinlogPosition
	for i, col := range cols {
		switch strings.ToLower(col) {
		case "file":
			p.File = string(values[i])
		case "position":
			var n uint64
			_, _ = fmt.Sscan(string(values[i]), &n)
			p.Pos = uint32(n)
		case "executed_gtid_set":
			p.GTID = strings.TrimSpace(string(values[i]))
		}
	}
	if p.File == "" {
		return BinlogPosition{}, fmt.Errorf("binlog file is unavailable")
	}
	return p, nil
}

// PinSnapshotTables freezes the table manifest and retains MySQL metadata
// locks on every selected table (including empty tables) until snapshot end.
// Call while CaptureConsistentSnapshotWithMetadata holds its global lock.
func (r *MySQLReader) PinSnapshotTables(ctx context.Context, names []string) error {
	if r.snapshotTx == nil || len(names) == 0 {
		return fmt.Errorf("pin tables requires an active snapshot and nonempty scope")
	}
	for _, name := range names {
		rows, err := r.snapshotTx.QueryContext(ctx, "SELECT * FROM `"+strings.ReplaceAll(r.dbName, "`", "``")+"`.`"+strings.ReplaceAll(name, "`", "``")+"` LIMIT 0")
		if err != nil {
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
	}
	r.snapshotTables = append([]string(nil), names...)
	return nil
}

func (r *MySQLReader) FinishSnapshot() error {
	if r.snapshotTx == nil {
		return nil
	}
	r.closeSnapshotCursors()
	err := r.snapshotTx.Commit()
	r.snapshotTx = nil
	r.snapshotTables = nil
	return err
}

func (r *MySQLReader) ListDatabases(ctx context.Context) ([]string, error) {
	rows, err := r.queryContext(ctx,
		`SELECT SCHEMA_NAME FROM information_schema.SCHEMATA
		 WHERE SCHEMA_NAME NOT IN ('information_schema','mysql','performance_schema','sys')
		 ORDER BY SCHEMA_NAME`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dbs []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		dbs = append(dbs, name)
	}
	return dbs, rows.Err()
}

func (r *MySQLReader) ListTables(ctx context.Context) ([]string, error) {
	if r.snapshotTx != nil && r.snapshotTables != nil {
		return append([]string(nil), r.snapshotTables...), nil
	}
	rows, err := r.queryContext(ctx,
		`SELECT TABLE_NAME FROM information_schema.TABLES
		 WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'
		 ORDER BY TABLE_NAME`, r.dbName)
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

const mysqlDDLColumnFields = `COLUMN_NAME, DATA_TYPE, CHARACTER_MAXIMUM_LENGTH,
		        NUMERIC_PRECISION, NUMERIC_SCALE, IS_NULLABLE, COLUMN_DEFAULT, EXTRA, DATETIME_PRECISION, COLUMN_TYPE`

var mysqlCharDeclaration = regexp.MustCompile(`(?i)^\s*(char|varchar)\s*\(\s*([0-9]+)\s*\)\s*$`)

func mysqlDeclaredCharLength(col ColumnInfo) (int64, bool) {
	dt := strings.TrimSpace(col.DataType)
	if !strings.EqualFold(dt, "char") && !strings.EqualFold(dt, "varchar") {
		return 0, false
	}
	m := mysqlCharDeclaration.FindStringSubmatch(col.FormattedType)
	if m == nil || !strings.EqualFold(m[1], dt) {
		return 0, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	return n, err == nil
}

// IsMySQLZeroLengthChar requires an explicit declaration. A missing
// CHARACTER_MAXIMUM_LENGTH also yields Length == 0.
func IsMySQLZeroLengthChar(col ColumnInfo) bool {
	if col.Length != 0 {
		return false
	}
	n, ok := mysqlDeclaredCharLength(col)
	return ok && n == 0
}

// MySQLCharLength recovers missing positive CHAR/VARCHAR lengths from COLUMN_TYPE.
// Unknown lengths retain their original value for the target's existing policy.
func MySQLCharLength(col ColumnInfo) int64 {
	if col.Length <= 0 {
		if n, ok := mysqlDeclaredCharLength(col); ok && n > 0 {
			return n
		}
	}
	return col.Length
}

// The assessment batch query prefixes these columns with schema and table.
func scanMySQLDDLColumn(rows *sql.Rows, prefix ...any) (ColumnInfo, error) {
	var col ColumnInfo
	var nullable string
	var length, precision, scale, dateTimePrecision sql.NullInt64
	var defaultVal sql.NullString
	dest := append(prefix, &col.Name, &col.DataType, &length, &precision, &scale,
		&nullable, &defaultVal, &col.Extra, &dateTimePrecision, &col.FormattedType)
	if err := rows.Scan(dest...); err != nil {
		return ColumnInfo{}, err
	}
	col.Length, col.Precision, col.Scale = length.Int64, precision.Int64, scale.Int64
	col.Length = MySQLCharLength(col)
	col.DateTimePrecision = dateTimePrecision.Int64
	col.IsNullable = strings.EqualFold(nullable, "YES")
	if defaultVal.Valid {
		col.Default = &defaultVal.String
	}
	return col, nil
}

func (r *MySQLReader) GetTableDDLInfo(ctx context.Context, table string) (*TableDDLInfo, error) {
	if r.xuguTarget {
		return r.xuguTableInfo(ctx, table)
	}
	if r.oracleTarget {
		return r.oracleTableInfo(ctx, table)
	}
	rows, err := r.queryContext(ctx,
		`SELECT `+mysqlDDLColumnFields+`
		 FROM information_schema.COLUMNS
		 WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		 ORDER BY ORDINAL_POSITION`, r.dbName, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	info := &TableDDLInfo{TableName: table}
	for rows.Next() {
		col, err := scanMySQLDDLColumn(rows)
		if err != nil {
			return nil, err
		}
		info.Columns = append(info.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if r.pgTypes {
		r.rememberPGBitTypes(info)
	}
	if err := r.loadMySQLSpatialSRIDs(ctx, info); err != nil {
		return nil, err
	}
	return info, nil
}

func (r *MySQLReader) GetPrimaryKey(ctx context.Context, table string) ([]string, error) {
	rows, err := r.queryContext(ctx,
		`SELECT COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'
		 ORDER BY ORDINAL_POSITION`, r.dbName, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pks []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, err
		}
		pks = append(pks, col)
	}
	return pks, rows.Err()
}

func (r *MySQLReader) GetPrimaryKeys(ctx context.Context) ([]IndexInfo, error) {
	rows, err := r.queryContext(ctx,
		`SELECT TABLE_NAME, COLUMN_NAME
		 FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = ? AND CONSTRAINT_NAME = 'PRIMARY'
		 ORDER BY TABLE_NAME, ORDINAL_POSITION`, r.dbName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pkMap := map[string]*IndexInfo{}
	var order []string
	for rows.Next() {
		var table, col string
		if err := rows.Scan(&table, &col); err != nil {
			return nil, err
		}
		if _, ok := pkMap[table]; !ok {
			pkMap[table] = &IndexInfo{
				TableName: table,
				IndexName: "PRIMARY",
				IsPrimary: true,
				IsUnique:  true,
			}
			order = append(order, table)
		}
		pkMap[table].Columns = append(pkMap[table].Columns, col)
	}
	result := make([]IndexInfo, 0, len(order))
	for _, k := range order {
		result = append(result, *pkMap[k])
	}
	return result, rows.Err()
}

func (r *MySQLReader) ReadPage(ctx context.Context, table string, pkCols []string, offset, limit int64) ([]string, []string, [][]interface{}, error) {
	if r.rawMySQLValues() {
		return r.readOraclePage(ctx, table, pkCols, offset, limit)
	}
	if r.snapshotTx != nil && len(pkCols) == 0 {
		return r.readSnapshotCursorPage(ctx, table, offset, limit)
	}
	quotedTable := mysqlOracleIdent(table)
	var query string
	if len(pkCols) > 0 {
		quotedPKs := make([]string, len(pkCols))
		joinConds := make([]string, len(pkCols))
		for i, col := range pkCols {
			quotedCol := mysqlOracleIdent(col)
			quotedPKs[i] = quotedCol
			joinConds[i] = fmt.Sprintf("temp.%s = t.%s", quotedCol, quotedCol)
		}
		pkList := strings.Join(quotedPKs, ", ")
		query = fmt.Sprintf(
			`SELECT t.* FROM (SELECT %s FROM %s ORDER BY %s LIMIT %d, %d) temp LEFT JOIN %s t ON %s`,
			pkList, quotedTable, pkList, offset, limit, quotedTable, strings.Join(joinConds, " AND "))
	} else {
		query = fmt.Sprintf(`SELECT * FROM %s LIMIT %d, %d`, quotedTable, offset, limit)
	}
	rows, err := r.queryContext(ctx, query)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, nil, err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, nil, err
	}
	// 预计算每列的类型名（大写），用于后续按类型分支处理
	colTypeName := make([]string, len(colTypes))
	for i, ct := range colTypes {
		colTypeName[i] = strings.ToUpper(ct.DatabaseTypeName())
	}
	var result [][]interface{}
	for rows.Next() {
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, nil, err
		}
		normalizeMySQLValues(vals, colTypeName)
		result = append(result, vals)
	}
	return cols, r.pgColumnTypes(table, cols, colTypeName), result, rows.Err()
}

// readSnapshotCursorPage streams a keyless table from one stable result set.
// OFFSET pagination without ORDER BY has no ordering guarantee; ordering all
// columns would require an expensive full sort for every page. A cursor keeps
// the repeatable-read snapshot correct while retaining bounded page memory.
func (r *MySQLReader) readSnapshotCursorPage(ctx context.Context, table string, offset, limit int64) ([]string, []string, [][]interface{}, error) {
	if limit <= 0 {
		return nil, nil, nil, fmt.Errorf("snapshot page limit must be positive")
	}
	cursor := r.snapshotCursors[table]
	if cursor == nil {
		if offset != 0 {
			return nil, nil, nil, fmt.Errorf("snapshot cursor for %s must start at offset 0", table)
		}
		rows, err := r.snapshotTx.QueryContext(ctx, "SELECT * FROM "+mysqlOracleIdent(table))
		if err != nil {
			return nil, nil, nil, err
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		columnTypes, err := rows.ColumnTypes()
		if err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		typeNames := make([]string, len(columnTypes))
		for i, columnType := range columnTypes {
			typeNames[i] = strings.ToUpper(columnType.DatabaseTypeName())
		}
		cursor = &snapshotCursor{rows: rows, columns: columns, typeNames: typeNames}
		r.snapshotCursors[table] = cursor
	}
	if offset != cursor.read {
		return nil, nil, nil, fmt.Errorf("non-sequential snapshot cursor for %s: offset=%d read=%d", table, offset, cursor.read)
	}
	result := make([][]interface{}, 0, limit)
	for int64(len(result)) < limit && cursor.rows.Next() {
		values := make([]interface{}, len(cursor.columns))
		pointers := make([]interface{}, len(cursor.columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := cursor.rows.Scan(pointers...); err != nil {
			cursor.rows.Close()
			delete(r.snapshotCursors, table)
			return nil, nil, nil, err
		}
		normalizeMySQLValues(values, cursor.typeNames)
		result = append(result, values)
		cursor.read++
	}
	if err := cursor.rows.Err(); err != nil {
		cursor.rows.Close()
		delete(r.snapshotCursors, table)
		return nil, nil, nil, err
	}
	if int64(len(result)) < limit {
		cursor.rows.Close()
		delete(r.snapshotCursors, table)
	}
	return cursor.columns, r.pgColumnTypes(table, cursor.columns, cursor.typeNames), result, nil
}

func normalizeMySQLValues(values []interface{}, typeNames []string) {
	for i, value := range values {
		bytes, ok := value.([]byte)
		if !ok {
			continue
		}
		databaseType := typeNames[i]
		switch {
		case strings.Contains(databaseType, "BLOB") || strings.Contains(databaseType, "BINARY"):
		case databaseType == "BIT" || databaseType == "GEOMETRY":
		default:
			values[i] = strings.ReplaceAll(string(bytes), "\x00", "")
		}
	}
}

func (r *MySQLReader) closeSnapshotCursors() {
	for table, cursor := range r.snapshotCursors {
		_ = cursor.rows.Close()
		delete(r.snapshotCursors, table)
	}
	r.snapshotCursors = nil
}

func (r *MySQLReader) GetSequences(ctx context.Context) ([]SequenceInfo, error) {
	if r.rawMySQLValues() {
		return r.oracleSequences(ctx)
	}
	// 大库（数千表/数万列）场景下，TABLES JOIN COLUMNS 的单条查询会极慢（最慢达 1 小时），
	// 拆成两条单视图查询、在内存合并，实测可降到毫秒级。

	// 查询 1：取每张表的自增起始值（AUTO_INCREMENT），存入 map
	startRows, err := r.queryContext(ctx,
		`SELECT TABLE_NAME, AUTO_INCREMENT
		 FROM information_schema.TABLES
		 WHERE TABLE_SCHEMA = ? AND AUTO_INCREMENT IS NOT NULL`, r.dbName)
	if err != nil {
		return nil, err
	}
	startMap := map[string]int64{}
	for startRows.Next() {
		var table string
		var autoInc sql.NullInt64
		if err := startRows.Scan(&table, &autoInc); err != nil {
			startRows.Close()
			return nil, err
		}
		if autoInc.Valid {
			startMap[table] = autoInc.Int64
		}
	}
	if err := startRows.Err(); err != nil {
		startRows.Close()
		return nil, err
	}
	startRows.Close()

	// 查询 2：取自增列名（权威的"哪些表哪些列是自增列"列表），边读边合并起始值
	colRows, err := r.queryContext(ctx,
		`SELECT TABLE_NAME, COLUMN_NAME
		 FROM information_schema.COLUMNS
		 WHERE TABLE_SCHEMA = ? AND EXTRA = 'auto_increment'`, r.dbName)
	if err != nil {
		return nil, err
	}
	defer colRows.Close()
	var seqs []SequenceInfo
	for colRows.Next() {
		var s SequenceInfo
		if err := colRows.Scan(&s.TableName, &s.ColumnName); err != nil {
			return nil, err
		}
		if start, ok := startMap[s.TableName]; ok {
			s.StartValue = start
		} else {
			s.StartValue = 1
		}
		seqs = append(seqs, s)
	}
	return seqs, colRows.Err()
}

func (r *MySQLReader) GetIndexes(ctx context.Context) ([]IndexInfo, error) {
	return r.getIndexes(ctx, false, false, "")
}

// GetIndexesForPG retains raw functional keys and full-text keys for PostgreSQL planning.
func (r *MySQLReader) GetIndexesForPG(ctx context.Context) ([]IndexInfo, error) {
	return r.getIndexes(ctx, true, true, "")
}

func (r *MySQLReader) getIndexes(ctx context.Context, forPG, withExpression bool, partitionTable string) ([]IndexInfo, error) {
	query := `SELECT TABLE_NAME, INDEX_NAME, COLUMN_NAME, NON_UNIQUE, SUB_PART, INDEX_TYPE, COLLATION`
	if withExpression {
		query += `, EXPRESSION`
	}
	args := []any{r.dbName}
	if partitionTable != "" {
		query += `, SEQ_IN_INDEX FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`
		args = append(args, partitionTable)
	} else {
		query += ` FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND INDEX_NAME != 'PRIMARY'`
	}
	query += ` ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`
	rows, err := r.queryContext(ctx, query, args...)
	if err != nil {
		// MySQL versions without functional keys lack this catalog column.
		var mysqlErr *mysql.MySQLError
		if withExpression && errors.As(err, &mysqlErr) && mysqlErr.Number == 1054 && strings.Contains(strings.ToUpper(mysqlErr.Message), "'EXPRESSION'") {
			return r.getIndexes(ctx, forPG, false, partitionTable)
		}
		return nil, err
	}
	defer rows.Close()
	type indexKey struct{ table, name string }
	indexMap := map[indexKey]int{}
	var indexes []IndexInfo
	for rows.Next() {
		var table, name, method string
		var column, collation, expression sql.NullString
		var prefix sql.NullInt64
		var nonUnique int
		fields := []any{&table, &name, &column, &nonUnique, &prefix, &method, &collation}
		if withExpression {
			fields = append(fields, &expression)
		}
		var ordinal int
		if partitionTable != "" {
			fields = append(fields, &ordinal)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, err
		}
		if partitionTable != "" && table != partitionTable {
			continue
		}
		key := indexKey{table: table, name: name}
		i, ok := indexMap[key]
		if !ok {
			i = len(indexes)
			indexMap[key] = i
			indexes = append(indexes, IndexInfo{TableName: table, IndexName: name, IsUnique: nonUnique == 0, Method: method})
		}
		idx := &indexes[i]
		if partitionTable != "" {
			idx.Locality, idx.IsPrimary = "local", name == "PRIMARY"
			if idx.Unsupported == "" && (ordinal != len(idx.Columns)+1 || !column.Valid) {
				idx.Unsupported = "分区索引包含表达式或不完整列顺序"
			}
			if idx.IsPrimary && prefix.Valid {
				idx.Unsupported = "分区索引含不支持的前缀键"
			}
		}
		fulltext := strings.EqualFold(method, "FULLTEXT")
		ascending := strings.EqualFold(collation.String, "A")
		descending := strings.EqualFold(collation.String, "D")
		if ok {
			// A functional part must be the entire index key to reach the planner.
			idx.MySQLExpression = ""
		} else if !column.Valid && expression.Valid && strings.TrimSpace(expression.String) != "" &&
			idx.IsUnique && strings.EqualFold(method, "BTREE") && (ascending || descending) && !prefix.Valid {
			idx.MySQLExpression = expression.String
		}
		if IsMySQLSpatialIndex(method) && column.Valid && !expression.Valid && (!prefix.Valid || prefix.Int64 == 32) &&
			(idx.Unsupported == "" || idx.Unsupported == MySQLSpatialIndexUnsupported) {
			// Retain complete keys for the PG spatial planner while every other
			// target continues to see the explicit unsupported marker.
			// MySQL reports the fixed 32-byte MBR as SUB_PART for SPATIAL
			// indexes; it is not a truncated source-column prefix.
			idx.Unsupported = MySQLSpatialIndexUnsupported
			idx.Columns = append(idx.Columns, column.String)
			continue
		}
		var reason string
		switch {
		case !column.Valid || expression.Valid:
			reason = "函数/表达式索引"
		case prefix.Valid && (prefix.Int64 <= 0 || !strings.EqualFold(method, "BTREE")):
			reason = "前缀索引"
		case forPG && fulltext && (idx.IsUnique || nonUnique != 1 || column.String == ""):
			reason = "定义异常的全文索引"
		case (forPG || r.damengTarget) && fulltext:
			// FULLTEXT keys have no B-tree ordering; COLLATION is normally NULL.
		case !strings.EqualFold(method, "BTREE"):
			reason = "空间或其他非 BTREE 索引"
		case !ascending && !descending:
			reason = "排序方向未知的索引"
		}
		if reason != "" {
			if idx.Unsupported == "" || idx.Unsupported == MySQLSpatialIndexUnsupported {
				idx.Unsupported = "暂不支持 MySQL " + reason + "的等价转换，请根据源端定义手工适配"
			}
			idx.Columns, idx.Descending, idx.MySQLPrefixLengths = nil, nil, nil
		} else if idx.Unsupported == "" {
			idx.Columns = append(idx.Columns, column.String)
			idx.addMySQLPrefix(prefix)
			if !fulltext {
				idx.Descending = append(idx.Descending, descending)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Check index-wide constraints after all keys have been collected.
	for i := range indexes {
		idx := &indexes[i]
		if IsMySQLSpatialIndex(idx.Method) && idx.Unsupported == MySQLSpatialIndexUnsupported && (len(idx.Columns) != 1 || idx.IsUnique) {
			idx.Unsupported = "暂不支持 MySQL 多列或唯一空间索引的等价转换，请根据源端定义手工适配"
			idx.Columns = nil
		}
		if r.damengTarget && !forPG && strings.EqualFold(idx.Method, "FULLTEXT") && idx.Unsupported == "" && len(idx.Columns) > 1 {
			idx.Unsupported = "暂不支持 MySQL 多列全文索引的自动转换，达梦 CONTEXT INDEX 仅支持单个文本列，请根据源端定义手工适配"
			idx.Columns, idx.Descending, idx.MySQLPrefixLengths = nil, nil, nil
		}
	}
	return indexes, nil
}

// Keep the array absent for ordinary indexes and positional for mixed keys.
func (idx *IndexInfo) addMySQLPrefix(prefix sql.NullInt64) {
	if idx.MySQLPrefixLengths == nil && !prefix.Valid {
		return
	}
	if idx.MySQLPrefixLengths == nil {
		idx.MySQLPrefixLengths = make([]int, len(idx.Columns)-1)
	}
	idx.MySQLPrefixLengths = append(idx.MySQLPrefixLengths, int(prefix.Int64))
}

// GetTableSourceDDL 按需读取源表完整定义，供无法自动转换的对象人工适配。
// 返回 SHOW CREATE TABLE 的原始 DDL，不做大小写或目标方言转换。
func (r *MySQLReader) GetTableSourceDDL(ctx context.Context, table string) (string, error) {
	query := fmt.Sprintf("SHOW CREATE TABLE `%s`.`%s`",
		strings.ReplaceAll(r.dbName, "`", "``"), strings.ReplaceAll(table, "`", "``"))
	var name, ddl string
	if err := r.queryRowContext(ctx, query).Scan(&name, &ddl); err != nil {
		return "", err
	}
	return ddl, nil
}

func (r *MySQLReader) GetForeignKeys(ctx context.Context) ([]FKInfo, error) {
	return r.getForeignKeys(ctx, r.rawMySQLValues())
}

func (r *MySQLReader) getForeignKeys(ctx context.Context, requireRuleMetadata bool) ([]FKInfo, error) {
	return r.mysqlForeignKeysInScope(ctx, requireRuleMetadata, "")
}

func (r *MySQLReader) mysqlForeignKeysInScope(ctx context.Context, requireRuleMetadata bool, selectedTable string) ([]FKInfo, error) {
	// Split the catalog reads to avoid a slow join on large MySQL databases.
	type constraintKey struct {
		table string
		name  string
	}
	type fkMeta struct {
		refTable string
		onDelete string
		onUpdate string
	}
	scope, args := "", []any{r.dbName}
	if selectedTable != "" {
		scope = " AND TABLE_NAME = ?"
		args = append(args, selectedTable)
	}
	metaRows, err := r.queryContext(ctx,
		`SELECT CONSTRAINT_NAME, TABLE_NAME, REFERENCED_TABLE_NAME, DELETE_RULE, UPDATE_RULE
		 FROM information_schema.REFERENTIAL_CONSTRAINTS
		 WHERE CONSTRAINT_SCHEMA = ?`+scope, args...)
	if err != nil {
		return nil, err
	}
	metadata := map[constraintKey]fkMeta{}
	for metaRows.Next() {
		var name, table, refTable, onDelete, onUpdate string
		if err := metaRows.Scan(&name, &table, &refTable, &onDelete, &onUpdate); err != nil {
			metaRows.Close()
			return nil, err
		}
		if selectedTable != "" && table != selectedTable {
			continue
		}
		metadata[constraintKey{table, name}] = fkMeta{refTable: refTable, onDelete: onDelete, onUpdate: onUpdate}
	}
	if err := metaRows.Err(); err != nil {
		metaRows.Close()
		return nil, err
	}
	metaRows.Close()

	// The raw readers formerly used an inner join, which also returns no
	// column details when the schema has no corresponding constraints.
	if requireRuleMetadata && len(metadata) == 0 {
		return nil, nil
	}

	rows, err := r.queryContext(ctx,
		`SELECT TABLE_NAME, CONSTRAINT_NAME, COLUMN_NAME, REFERENCED_TABLE_SCHEMA,
		        REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
		 FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = ?`+scope+`
		   AND REFERENCED_TABLE_NAME IS NOT NULL
		 ORDER BY TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	indexes := map[constraintKey]int{}
	var result []FKInfo
	if !requireRuleMetadata {
		result = make([]FKInfo, 0, len(metadata))
	}
	for rows.Next() {
		var table, name, col, refTable, refCol string
		var refSchema sql.NullString
		if err := rows.Scan(&table, &name, &col, &refSchema, &refTable, &refCol); err != nil {
			return nil, err
		}
		if selectedTable != "" && table != selectedTable {
			continue
		}
		key := constraintKey{table, name}
		index, exists := indexes[key]
		if !exists {
			meta, hasRule := metadata[key]
			if requireRuleMetadata && !hasRule {
				continue
			}
			fk := FKInfo{
				TableName: table, ConstraintName: name, RefTable: refTable,
				OnDelete: meta.onDelete, OnUpdate: meta.onUpdate,
			}
			if requireRuleMetadata {
				fk.RefSchema = refSchema.String
				if fk.RefSchema != r.dbName {
					fk.Unsupported = "暂不支持跨 MySQL database 外键"
				}
			} else if meta.refTable != "" {
				fk.RefTable = meta.refTable
			}
			index = len(result)
			indexes[key] = index
			result = append(result, fk)
		}
		result[index].Columns = append(result[index].Columns, col)
		result[index].RefColumns = append(result[index].RefColumns, refCol)
	}
	return result, rows.Err()
}

func (r *MySQLReader) GetViews(ctx context.Context) ([]ViewInfo, error) {
	// Target-independent callers (including the view picker) read the catalog verbatim.
	return r.GetViewsForTarget(ctx, "")
}

func (r *MySQLReader) getPGViews(ctx context.Context) ([]ViewInfo, error) {
	// 在 MySQL 端做基础清理：去反引号、去 schema 前缀、去 convert/using utf8mb4
	rows, err := r.queryContext(ctx,
		`SELECT table_name,
		        replace(replace(replace(replace(VIEW_DEFINITION,
		            '`+"`"+`',''),
		            concat(table_schema,'.'),''),
		            'convert(',''),
		            'using utf8mb4)','') AS view_def
		 FROM information_schema.VIEWS
		 WHERE TABLE_SCHEMA = ?`, r.dbName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var views []ViewInfo
	for rows.Next() {
		var v ViewInfo
		if err := rows.Scan(&v.ViewName, &v.Definition); err != nil {
			return nil, err
		}
		v.Definition = transformViewDef(v.Definition)
		if v.ViewName == "view_portal_myitem" {
			v.Definition = regexp.MustCompile(`(?i)\(portal_item\.DISABLED\s*=\s*0\)`).
				ReplaceAllString(v.Definition, "(portal_item.DISABLED = '0')")
		}
		if v.ViewName == "view_cns_jxkh_rule_item" {
			v.Definition = regexp.MustCompile(`(?i)\(b\.ISUSED\s*=\s*1\)`).
				ReplaceAllString(v.Definition, "(b.ISUSED = '1')")
		}
		views = append(views, v)
	}
	return views, rows.Err()
}

// transformViewDef 将 MySQL 视图定义改写为 PostgreSQL 兼容语法
func transformViewDef(def string) string {
	// 1. 处理 MySQL FROM 子句中的嵌套括号和隐式 CROSS JOIN 语法
	def = rewriteFromParen(def)
	// ifnull → coalesce
	def = regexp.MustCompile(`(?i)\bifnull\s*\(`).ReplaceAllString(def, "coalesce(")
	// isnull(x) → (x IS NULL)
	def = regexp.MustCompile(`(?i)\bisnull\s*\(([^)]+)\)`).ReplaceAllString(def, "($1 IS NULL)")
	// to_days(x) → (x::date - '0001-01-01'::date + 366)，与 MySQL TO_DAYS 语义一致
	def = regexp.MustCompile(`(?i)\bto_days\s*\(([^)]+)\)`).ReplaceAllString(def, "(($1)::date - '0001-01-01'::date + 366)")
	// group_concat(x separator 'sep') → string_agg(x, 'sep')
	def = regexp.MustCompile(`(?i)\bgroup_concat\s*\((.+?)\s+separator\s+('[^']*')\s*\)`).ReplaceAllString(def, "string_agg($1, $2)")
	def = regexp.MustCompile(`(?i)\bgroup_concat\s*\(`).ReplaceAllString(def, "string_agg(")
	// date_format → to_char，替换常见格式符
	def = regexp.MustCompile(`(?i)\bdate_format\s*\(`).ReplaceAllString(def, "to_char(")
	def = strings.NewReplacer("%Y", "YYYY", "%m", "MM", "%d", "DD", "%H", "HH24", "%i", "MI", "%s", "SS").Replace(def)
	// if(cond, a, b) → CASE WHEN cond THEN a ELSE b END
	def = regexp.MustCompile(`(?i)\bif\s*\(([^,]+),\s*([^,]+),\s*([^)]+)\)`).ReplaceAllString(def, "CASE WHEN $1 THEN $2 ELSE $3 END")
	// 去掉 CHARSET 子句
	def = regexp.MustCompile(`(?i)\s+charset\s+\w+`).ReplaceAllString(def, "")
	// uuid() → gen_random_uuid()
	def = regexp.MustCompile(`(?i)\buuid\s*\(\s*\)`).ReplaceAllString(def, "gen_random_uuid()")
	// CONVERT(expr, type) → expr（MySQL 类型转换，PostgreSQL 直接用原值）
	def = regexp.MustCompile(`(?i)\bCONVERT\s*\(\s*([^,]+?)\s*,\s*\w+(?:\s*\(\s*[\d\s,]*\s*\))?\s*\)`).ReplaceAllString(def, "$1")
	return def
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func stripOuterParens(s string) string {
	s = strings.TrimSpace(s)
	if len(s) == 0 || s[0] != '(' {
		return s
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				if i == len(s)-1 {
					return strings.TrimSpace(s[1 : len(s)-1])
				}
				return s
			}
		}
	}
	return s
}

func fullyStripOuterParens(s string) string {
	for {
		stripped := stripOuterParens(s)
		if stripped == s {
			return s
		}
		s = stripped
	}
}

type joinPart struct {
	raw      string
	joinType string
}

func splitTopLevelJoin(s string) []joinPart {
	upper := strings.ToUpper(s)
	depth := 0
	start := 0
	var parts []joinPart
	pendingJoinType := ""
	i := 0
	for i < len(s) {
		ch := s[i]
		if ch == '(' {
			depth++
			i++
			continue
		}
		if ch == ')' {
			depth--
			i++
			continue
		}
		if depth == 0 && i+4 <= len(upper) && upper[i:i+4] == "JOIN" {
			if i > 0 && isWordChar(s[i-1]) {
				i++
				continue
			}
			if i+4 < len(s) && isWordChar(s[i+4]) {
				i++
				continue
			}
			seg := strings.TrimSpace(s[start:i])
			jt := ""
			for _, q := range []string{"LEFT OUTER", "RIGHT OUTER", "FULL OUTER", "LEFT", "RIGHT", "INNER", "CROSS", "FULL"} {
				segUpper := strings.ToUpper(seg)
				if strings.HasSuffix(segUpper, " "+q) || segUpper == q {
					seg = strings.TrimSpace(seg[:len(seg)-len(q)])
					jt = q
					break
				}
			}
			parts = append(parts, joinPart{raw: seg, joinType: pendingJoinType})
			pendingJoinType = jt
			i += 4
			start = i
			continue
		}
		i++
	}
	parts = append(parts, joinPart{raw: strings.TrimSpace(s[start:]), joinType: pendingJoinType})
	return parts
}

func findTopLevelKeyword(s, kw string) int {
	upper := strings.ToUpper(s)
	kwUpper := strings.ToUpper(kw)
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth == 0 && i+len(kw) <= len(s) && upper[i:i+len(kwUpper)] == kwUpper {
			if i > 0 && isWordChar(s[i-1]) {
				continue
			}
			if i+len(kw) < len(s) && isWordChar(s[i+len(kw)]) {
				continue
			}
			return i
		}
	}
	return -1
}

func buildFromClause(parts []joinPart) string {
	if len(parts) == 0 {
		return ""
	}
	var resolveSegment func(seg string) string
	resolveSegment = func(seg string) string {
		seg = strings.TrimSpace(seg)
		stripped := stripOuterParens(seg)
		if stripped == seg {
			return seg
		}
		subParts := splitTopLevelJoin(stripped)
		return buildFromClause(subParts)
	}
	result := resolveSegment(parts[0].raw)
	for _, p := range parts[1:] {
		raw := strings.TrimSpace(p.raw)
		jt := p.joinType
		if jt == "" {
			jt = "INNER"
		}
		strippedRaw := stripOuterParens(raw)
		if strippedRaw != raw {
			sub := resolveSegment(raw)
			result += " " + sub
			continue
		}
		onIdx := findTopLevelKeyword(raw, "ON")
		usingIdx := findTopLevelKeyword(raw, "USING")
		switch {
		case onIdx >= 0:
			tableRef := strings.TrimSpace(raw[:onIdx])
			onExpr := strings.TrimSpace(raw[onIdx+2:])
			result += " " + jt + " JOIN " + tableRef + " ON " + onExpr
		case usingIdx >= 0:
			tableRef := strings.TrimSpace(raw[:usingIdx])
			usingExpr := strings.TrimSpace(raw[usingIdx+5:])
			result += " " + jt + " JOIN " + tableRef + " USING " + usingExpr
		default:
			result += " CROSS JOIN " + resolveSegment(raw)
		}
	}
	return result
}

func rewriteFromParen(def string) string {
	reFindFrom := regexp.MustCompile(`(?i)\bFROM\s*\(`)
	reStartsWithSelect := regexp.MustCompile(`(?i)^SELECT\b`)
	pos := 0
	for pos < len(def) {
		loc := reFindFrom.FindStringIndex(def[pos:])
		if loc == nil {
			return def
		}
		absFromStart := pos + loc[0]
		openIdx := pos + loc[1] - 1
		depth := 0
		closeIdx := -1
		for i := openIdx; i < len(def); i++ {
			switch def[i] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					closeIdx = i
				}
			}
			if closeIdx >= 0 {
				break
			}
		}
		if closeIdx < 0 {
			return def
		}
		inner := def[openIdx+1 : closeIdx]
		trimmed := strings.TrimSpace(fullyStripOuterParens(inner))
		if reStartsWithSelect.MatchString(trimmed) {
			pos = closeIdx + 1
			continue
		}
		parts := splitTopLevelJoin(trimmed)
		rewritten := buildFromClause(parts)
		before := def[:absFromStart]
		after := def[closeIdx+1:]
		def = before + "FROM " + rewritten + after
		pos = absFromStart
	}
	return def
}

// GetTriggerCount 查询 information_schema.TRIGGERS 返回触发器总数
func (r *MySQLReader) GetTriggerCount(ctx context.Context) (int, error) {
	var count int
	err := r.queryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?`,
		r.dbName,
	).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// CountRows 返回指定表的行数
func (r *MySQLReader) CountRows(ctx context.Context, table string) (int64, error) {
	quotedTable := mysqlOracleIdent(table)
	if r.rawMySQLValues() || validation.NativeMySQLEnabled(ctx) {
		quotedTable = mysqlOracleIdent(r.dbName) + "." + quotedTable
	}
	var count int64
	err := r.queryRowContext(ctx, "SELECT COUNT(*) FROM "+quotedTable).Scan(&count)
	return count, err
}

const mysqlTableComments = `SELECT TABLE_NAME, '' AS COLUMN_NAME, TABLE_COMMENT AS COMMENT
	FROM information_schema.TABLES
	WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' AND TABLE_COMMENT <> ''`
const mysqlColumnComments = `SELECT TABLE_NAME, COLUMN_NAME, COLUMN_COMMENT AS COMMENT
	FROM information_schema.COLUMNS
	WHERE TABLE_SCHEMA = ? AND COLUMN_COMMENT <> ''`

// GetComments 返回表注释和列注释，保留源库原始大小写。
func (r *MySQLReader) GetComments(ctx context.Context) ([]CommentInfo, error) {
	const query = mysqlTableComments + " UNION ALL " + mysqlColumnComments + " ORDER BY TABLE_NAME, COLUMN_NAME"
	return scanCommentRows(r.queryContext(ctx, query, r.dbName, r.dbName))
}

func (r *MySQLReader) GetCommentsForTables(ctx context.Context, tables []string) ([]CommentInfo, error) {
	return scopedSQLComments(ctx, r.queryContext, r.dbName, tables, mysqlTableComments, mysqlColumnComments, "TABLE_NAME")
}
