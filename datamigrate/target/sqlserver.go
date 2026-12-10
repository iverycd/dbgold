package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	"encoding/xml"
	"fmt"
	_ "github.com/microsoft/go-mssqldb"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Filtered indexes require NUMERIC_ROUNDABORT OFF. Values are already validated
// by ConvertSQLServer; INSERT parameters are explicitly cast to target types.
const sqlServerDDLSettings = `SET ANSI_NULLS ON; SET ANSI_PADDING ON; SET ANSI_WARNINGS ON; SET ARITHABORT ON; SET CONCAT_NULL_YIELDS_NULL ON; SET QUOTED_IDENTIFIER ON; SET NUMERIC_ROUNDABORT OFF; SET XACT_ABORT ON;`

type SQLServerWriter struct {
	db     *sql.DB
	schema string
	dia    *dialect.SQLServerDialect
	// Set only on a dedicated recovery Writer, after inspecting the repaired table.
	recoveryCasts map[string]map[string]string
}

var _ Writer = (*SQLServerWriter)(nil)

func NewSQLServer(dsn, schema string, pool ConnPoolConfig) (*SQLServerWriter, error) {
	if schema == "" {
		schema = "dbo"
	}
	if e := dialect.ValidateSQLServerName(schema); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlserver", dsn)
	if e != nil {
		return nil, e
	}
	pool.applyTo(db)
	if e = db.Ping(); e != nil {
		db.Close()
		return nil, e
	}
	w := &SQLServerWriter{db: db, schema: schema, dia: dialect.NewSQLServer()}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exists, e := w.SchemaExists(ctx, schema)
	if e != nil || !exists {
		db.Close()
		if e == nil {
			e = fmt.Errorf("目标 Schema %s 不存在", schema)
		}
		return nil, e
	}
	return w, nil
}
func (w *SQLServerWriter) DBType() string           { return "sqlserver" }
func (w *SQLServerWriter) Dialect() dialect.Dialect { return w.dia }
func (w *SQLServerWriter) EffectiveSchema() string  { return w.schema }
func (w *SQLServerWriter) Close() error             { return w.db.Close() }
func (w *SQLServerWriter) SetSourceType(src string) { w.dia.SetSourceType(src) }

func (w *SQLServerWriter) SQLServerVersion(ctx context.Context) (major, minor int, err error) {
	var version string
	if err := w.db.QueryRowContext(ctx, `SELECT CONVERT(varchar(128),SERVERPROPERTY('ProductVersion'))`).Scan(&version); err != nil {
		return 0, 0, err
	}
	segments := strings.Split(version, ".")
	if len(segments) < 2 {
		return 0, 0, fmt.Errorf("无法识别 SQL Server 版本 %q", version)
	}
	major, a := strconv.Atoi(segments[0])
	minor, b := strconv.Atoi(segments[1])
	if a != nil || b != nil || major <= 0 || minor < 0 {
		return 0, 0, fmt.Errorf("无法识别 SQL Server 版本 %q", version)
	}
	return major, minor, nil
}
func (w *SQLServerWriter) SchemaExists(ctx context.Context, s string) (bool, error) {
	var n int
	e := w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sys.schemas WHERE name=@p1", s).Scan(&n)
	return n == 1, e
}
func (w *SQLServerWriter) CountRows(ctx context.Context, t string) (int64, error) {
	var n int64
	e := w.db.QueryRowContext(ctx, "SELECT COUNT_BIG(*) FROM "+w.dia.QualifyTable(w.schema, t)).Scan(&n)
	return n, e
}
func (w *SQLServerWriter) AlterDistribute(context.Context, string, []string) error {
	return fmt.Errorf("SQL Server 不支持分布式选项")
}
func (w *SQLServerWriter) ChangeOwner(context.Context, string, string, string) error {
	return fmt.Errorf("SQL Server 不支持迁移 owner 选项")
}

// Dedicated connections are discarded on close: neither failures nor pooled
// reuse can leak identity or SET state to another migration batch.
func (w *SQLServerWriter) session(ctx context.Context) (*sql.Conn, func(), error) {
	c, e := w.db.Conn(ctx)
	if e != nil {
		return nil, nil, e
	}
	close := func() { _ = c.Raw(func(any) error { return driver.ErrBadConn }); _ = c.Close() }
	if _, e = c.ExecContext(ctx, sqlServerDDLSettings); e != nil {
		close()
		return nil, nil, e
	}
	return c, close, nil
}
func (w *SQLServerWriter) execStatements(ctx context.Context, ss []dialect.Statement) error {
	c, close, e := w.session(ctx)
	if e != nil {
		return e
	}
	defer close()
	tx, e := c.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	return execObservedTransaction(ctx, tx, ss)
}
func (w *SQLServerWriter) CreateTable(ctx context.Context, s []dialect.Statement) error {
	return w.execStatements(ctx, s)
}
func (w *SQLServerWriter) CreateIndex(ctx context.Context, i source.IndexInfo) error {
	if e := w.dia.ValidateIndex(i); e != nil {
		return e
	}
	return w.execStatements(ctx, w.dia.IndexStatements(w.schema, i))
}
func (w *SQLServerWriter) CreateForeignKey(ctx context.Context, f source.FKInfo) error {
	if e := w.dia.ValidateForeignKey(f); e != nil {
		return e
	}
	return w.execStatements(ctx, w.dia.ForeignKeyStatements(w.schema, f))
}
func (w *SQLServerWriter) CreateView(ctx context.Context, v source.ViewInfo) error {
	return w.execStatements(ctx, w.dia.ViewStatements(w.schema, v))
}
func (w *SQLServerWriter) CreateComment(ctx context.Context, c source.CommentInfo) error {
	return w.execStatements(ctx, w.dia.CommentStatements(w.schema, c))
}
func (w *SQLServerWriter) CreateSequence(ctx context.Context, s source.SequenceInfo, owner string) error {
	if s.Unsupported != "" {
		return fmt.Errorf("%s", s.Unsupported)
	}
	if s.Native != nil {
		return w.createSQLServerNativeSequence(ctx, s)
	}
	col, ok := w.dia.Column(s.TableName, s.ColumnName)
	src := w.dia.SourceType()
	if !ok || !dialect.SQLServerHasIdentity(col, src) {
		return fmt.Errorf("自增列不存在: %s.%s", s.TableName, s.ColumnName)
	}
	next := s.StartValueText
	if next == "" {
		next = fmt.Sprint(s.StartValue)
	}
	n, ok := new(big.Int).SetString(next, 10)
	if !ok || (src == "" || src == "mysql") && n.Sign() < 1 {
		return fmt.Errorf("自增起点无效: %s", next)
	}
	if _, e := valueconv.ConvertSQLServerForSource(n.String(), col, src); e != nil {
		return e
	}
	ss := w.dia.SequenceStatements(w.schema, s, owner)
	if len(ss) == 0 {
		return fmt.Errorf("自增重置 SQL 为空")
	}
	return w.execStatements(ctx, ss)
}

func (w *SQLServerWriter) CopyData(ctx context.Context, table string, cols, types []string, rows [][]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	if len(cols) == 0 || len(cols) > 1024 {
		return fmt.Errorf("无效列数")
	}
	info := make([]source.ColumnInfo, len(cols))
	castTypes := make([]string, len(cols))
	src := w.dia.SourceType()
	identity := false
	for i, n := range cols {
		c, ok := w.dia.Column(table, n)
		if !ok {
			return fmt.Errorf("缺少写入列元数据: %s.%s", table, n)
		}
		info[i] = c
		identity = identity || dialect.SQLServerHasIdentity(c, src)
		mapped, err := w.dia.ColumnType(c)
		if err != nil {
			return err
		}
		if actual := w.recoveryCasts[table][n]; actual != "" {
			mapped = actual
		}
		castTypes[i] = mapped
	}
	conn, close, e := w.session(ctx)
	if e != nil {
		return e
	}
	defer close()
	tx, e := conn.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	q := w.dia.QualifyTable(w.schema, table)
	if identity {
		if _, e = executeTargetSQL(ctx, tx, "SET IDENTITY_INSERT "+q+" ON"); e != nil {
			return e
		}
		defer func() {
			_ = tx.Rollback()
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = conn.ExecContext(cleanup, "SET IDENTITY_INSERT "+q+" OFF")
		}()
	}
	names := make([]string, len(cols))
	for i, n := range cols {
		names[i] = w.dia.QuoteIdent(n)
	}
	batch := min(1000, 2000/len(cols))
	for off := 0; off < len(rows); off += batch {
		stop := min(off+batch, len(rows))
		values := []string{}
		args := []interface{}{}
		for ri := off; ri < stop; ri++ {
			if len(rows[ri]) != len(cols) {
				return fmt.Errorf("表 %s 行 %d 列数不匹配", table, ri+1)
			}
			ps := make([]string, len(cols))
			for ci, v := range rows[ri] {
				cv, err := valueconv.ConvertSQLServerForSource(v, info[ci], src)
				if err != nil {
					return fmt.Errorf("表 %s 批次行 %d: %w", table, ri+1, err)
				}
				args = append(args, cv)
				ps[ci] = fmt.Sprintf("CAST(@p%d AS %s)", len(args), castTypes[ci])
			}
			values = append(values, "("+strings.Join(ps, ",")+")")
		}
		if _, e = executeTargetSQL(ctx, tx, "INSERT INTO "+q+" ("+strings.Join(names, ",")+") VALUES "+strings.Join(values, ","), args...); e != nil {
			return e
		}
	}
	if identity {
		if _, e = executeTargetSQL(ctx, tx, "SET IDENTITY_INSERT "+q+" OFF"); e != nil {
			return e
		}
	}
	return commitTargetWrite(tx)
}

// SQLServerNameError retains every original input spelling affected by a name
// validation or target-collation conflict. Callers can block those identities
// without guessing equivalence using case folding or trimming.
type SQLServerNameError struct {
	Names []string
	Cause error
}

func (e *SQLServerNameError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "目标排序规则下对象名冲突: " + strings.Join(e.Names, ", ")
}

func (e *SQLServerNameError) Unwrap() error { return e.Cause }

// CheckNames compares with the actual target collation (including accents and
// case), rather than guessing equivalence using Go strings.ToLower.
func (w *SQLServerWriter) CheckNames(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	var xmlText strings.Builder
	xmlText.WriteString("<names>")
	for _, n := range names {
		if e := dialect.ValidateSQLServerName(n); e != nil {
			return &SQLServerNameError{Names: []string{n}, Cause: e}
		}
		xmlText.WriteString("<n>")
		if e := xml.EscapeText(&xmlText, []byte(n)); e != nil {
			return &SQLServerNameError{Names: []string{n}, Cause: e}
		}
		xmlText.WriteString("</n>")
	}
	xmlText.WriteString("</names>")
	rows, e := w.db.QueryContext(ctx, `DECLARE @x xml=CAST(@p1 AS xml); SELECT n FROM (SELECT v.value('.', 'nvarchar(128)') AS n, COUNT(*) OVER (PARTITION BY v.value('.', 'nvarchar(128)') COLLATE DATABASE_DEFAULT) AS occurrences FROM @x.nodes('/names/n') AS t(v)) q WHERE occurrences>1`, xmlText.String())
	if e != nil {
		return e
	}
	defer rows.Close()
	var conflicts []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		conflicts = append(conflicts, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return &SQLServerNameError{Names: conflicts}
	}
	return nil
}

// ValidateExisting is required for append/object modes. Exact types and
// capacities avoid implicit narrowing casts against user-created targets.
func (w *SQLServerWriter) ValidateExisting(ctx context.Context, info *source.TableDDLInfo) error {
	deferConstraints := ConstraintChecksDeferred(ctx)
	rows, e := w.db.QueryContext(ctx, `SELECT c.name,t.name,c.max_length,c.precision,c.scale,c.is_nullable,c.is_identity,c.is_computed FROM sys.columns c JOIN sys.types t ON c.user_type_id=t.user_type_id WHERE c.object_id=OBJECT_ID(@p1) ORDER BY c.column_id`, w.dia.QualifyTable(w.schema, info.TableName))
	if e != nil {
		return e
	}
	defer rows.Close()
	type column struct {
		name, typ                    string
		length, precision, scale     int64
		nullable, identity, computed bool
	}
	found := map[string]column{}
	for rows.Next() {
		var c column
		if e = rows.Scan(&c.name, &c.typ, &c.length, &c.precision, &c.scale, &c.nullable, &c.identity, &c.computed); e != nil {
			return e
		}
		found[c.name] = c
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if e = rows.Close(); e != nil {
		return e
	}
	if len(found) != len(info.Columns) {
		return fmt.Errorf("目标表 %s 不存在或列数不一致", info.TableName)
	}
	for _, c := range info.Columns {
		actual, ok := found[c.Name]
		if !ok {
			return fmt.Errorf("目标缺少列 %s.%s", info.TableName, c.Name)
		}
		want, e := w.dia.ColumnType(c)
		if e != nil {
			return e
		}
		got := strings.ToUpper(actual.typ)
		switch got {
		case "NVARCHAR":
			if actual.length < 0 {
				got += "(MAX)"
			} else {
				got += fmt.Sprintf("(%d)", actual.length/2)
			}
		case "VARBINARY":
			if actual.length < 0 {
				got += "(MAX)"
			} else {
				got += fmt.Sprintf("(%d)", actual.length)
			}
		case "DECIMAL", "NUMERIC":
			got = fmt.Sprintf("DECIMAL(%d,%d)", actual.precision, actual.scale)
		case "DATETIME2", "DATETIMEOFFSET", "TIME":
			got += fmt.Sprintf("(%d)", actual.scale)
		case "FLOAT":
			got = fmt.Sprintf("FLOAT(%d)", actual.precision)
		}
		nullabilityMismatch := !deferConstraints && actual.nullable != c.IsNullable
		if got != want || actual.computed || nullabilityMismatch || actual.identity != dialect.SQLServerHasIdentity(c, w.dia.SourceType()) {
			return fmt.Errorf("目标列 %s.%s 类型/可空/自增不匹配: %s，预期 %s", info.TableName, c.Name, got, want)
		}
		if e := w.validateSQLServerIdentityIncrement(ctx, info.TableName, c); e != nil {
			return e
		}
	}
	return nil
}

func (w *SQLServerWriter) validateSQLServerIdentityIncrement(ctx context.Context, table string, c source.ColumnInfo) error {
	if c.SQLServerIdentityIncrement == "" {
		return nil
	}
	var got string
	if err := w.db.QueryRowContext(ctx, `SELECT CONVERT(varchar(50),increment_value) FROM sys.identity_columns WHERE object_id=OBJECT_ID(@p1,N'U') AND name=@p2`, w.dia.QualifyTable(w.schema, table), c.Name).Scan(&got); err != nil {
		return err
	}
	if got != c.SQLServerIdentityIncrement {
		return fmt.Errorf("目标列 %s.%s 的 IDENTITY 步长为 %s，预期 %s", table, c.Name, got, c.SQLServerIdentityIncrement)
	}
	return nil
}

func (w *SQLServerWriter) SQLServerExistingDecimal(ctx context.Context, table, column string) (precision, scale int64, err error) {
	err = w.db.QueryRowContext(ctx, `SELECT c.precision,c.scale FROM sys.columns c JOIN sys.types t ON c.user_type_id=t.user_type_id WHERE c.object_id=OBJECT_ID(@p1,N'U') AND c.name=@p2 AND c.is_computed=0 AND t.name IN ('decimal','numeric')`, w.dia.QualifyTable(w.schema, table), column).Scan(&precision, &scale)
	if err == sql.ErrNoRows {
		err = fmt.Errorf("目标列 %s.%s 不是可写 DECIMAL/NUMERIC", table, column)
	}
	return precision, scale, err
}

// RebuildDependencies observes all foreign keys before returning any DROP.
// An out-of-scope referencing table prevents rebuilding its referenced table.
func (w *SQLServerWriter) RebuildDependencies(ctx context.Context, tables map[string]bool) ([]dialect.Statement, error) {
	rows, e := w.db.QueryContext(ctx, `SELECT ps.name,p.name,f.name,rs.name,r.name FROM sys.foreign_keys f JOIN sys.tables p ON p.object_id=f.parent_object_id JOIN sys.schemas ps ON ps.schema_id=p.schema_id JOIN sys.tables r ON r.object_id=f.referenced_object_id JOIN sys.schemas rs ON rs.schema_id=r.schema_id`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	ss := []dialect.Statement{}
	for rows.Next() {
		var ps, p, n, rs, r string
		if e = rows.Scan(&ps, &p, &n, &rs, &r); e != nil {
			return nil, e
		}
		if rs == w.schema && tables[r] {
			if ps != w.schema || !tables[p] {
				return nil, &SQLServerDependencyError{Table: r, Reason: fmt.Sprintf("范围外外键 %s.%s.%s 引用 %s，未删除任何外键", ps, p, n, r)}
			}
			ss = append(ss, dialect.Statement{SQL: "ALTER TABLE " + w.dia.QualifyTable(ps, p) + " DROP CONSTRAINT " + w.dia.QuoteIdent(n)})
		}
	}
	return ss, rows.Err()
}
func (w *SQLServerWriter) DropDependencies(ctx context.Context, ss []dialect.Statement) error {
	if len(ss) == 0 {
		return nil
	}
	return w.execStatements(ctx, ss)
}

type SQLServerDependencyError struct{ Table, Reason string }

func (e *SQLServerDependencyError) Error() string { return e.Reason }
func (w *SQLServerWriter) ObjectExists(ctx context.Context, name string) (bool, error) {
	var n int
	e := w.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sys.objects WHERE object_id=OBJECT_ID(@p1) AND type IN ('U','V')", w.dia.QualifyTable(w.schema, name)).Scan(&n)
	return n > 0, e
}
