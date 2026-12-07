package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/source"
	xg "gitee.com/XuguDB/go-xugu-driver"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type xuguTestConnector struct {
	driver.Connector
	connections []*xuguTestConnection
	execErr     error
}

func (c *xuguTestConnector) Connect(context.Context) (driver.Conn, error) {
	conn := &xuguTestConnection{execErr: c.execErr}
	c.connections = append(c.connections, conn)
	return conn, nil
}

type xuguTestConnection struct {
	driver.Conn
	commands []string
	execErr  error
	closed   bool
}

func (c *xuguTestConnection) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.commands = append(c.commands, query)
	return driver.RowsAffected(0), c.execErr
}

func (c *xuguTestConnection) Close() error {
	c.closed = true
	return nil
}

func TestXuguWriterSetsNativeModeOnEveryPhysicalConnection(t *testing.T) {
	base := &xuguTestConnector{}
	db := sql.OpenDB(xuguWriteConnector{base})
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxIdleConns(0)
	for range 2 {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}
	require.Len(t, base.connections, 2)
	for _, conn := range base.connections {
		require.Equal(t, []string{
			"SET COMPATIBLE_MODE TO 'NONE'",
			"SET CHAR_SET TO UTF8",
			"SET NULL NULL",
			"SET IDENTITY_MODE TO DEFAULT_IDENTITY_MODE",
		}, conn.commands)
	}
}

func TestXuguWriterClosesConnectionWhenNativeModeFails(t *testing.T) {
	denied := errors.New("目标拒绝设置会话兼容模式")
	base := &xuguTestConnector{execErr: denied}
	connector := xuguWriteConnector{base}
	conn, err := connector.Connect(t.Context())
	require.Nil(t, conn)
	require.ErrorIs(t, err, denied)
	require.ErrorContains(t, err, "SET COMPATIBLE_MODE TO 'NONE'")
	require.Len(t, base.connections, 1)
	require.True(t, base.connections[0].closed)
	require.Equal(t, []string{"SET COMPATIBLE_MODE TO 'NONE'"}, base.connections[0].commands)
}

func TestXuguWriterReadsTransactionLimit(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db}
	for _, value := range []int{0, 500, 10000} {
		mock.ExpectQuery("SHOW max_trans_modify").WillReturnRows(sqlmock.NewRows([]string{"MAX_TRANS_MODIFY"}).AddRow(value))
		limit, err := w.MySQLXuguTransactionLimit(t.Context())
		require.NoError(t, err)
		require.Equal(t, value, limit)
	}
	mock.ExpectQuery("SHOW max_trans_modify").WillReturnRows(sqlmock.NewRows([]string{"MAX_TRANS_MODIFY"}).AddRow(-1))
	_, err = w.MySQLXuguTransactionLimit(t.Context())
	require.ErrorContains(t, err, "返回无效值")
	denied := errors.New("permission denied")
	mock.ExpectQuery("SHOW max_trans_modify").WillReturnError(denied)
	_, err = w.MySQLXuguTransactionLimit(t.Context())
	require.ErrorIs(t, err, denied)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterRollsBackWholePageOnTransactionLimit(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "Id", DataType: "int"}}}
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
	rows := make([][]any, 129)
	for i := range rows {
		rows[i] = []any{i + 1}
	}
	const insert = `INSERT INTO "Dst"."T" ("Id") VALUES `
	limit := &xg.ServerError{Code: "E14024", Message: "事务内变更操作次数超过最大许可值128"}
	mock.ExpectBegin()
	mock.ExpectExec(insert + strings.Repeat("(?),", 127) + "(?)").WillReturnResult(sqlmock.NewResult(0, 128))
	mock.ExpectExec(insert + "(?)").WithArgs(129).WillReturnError(limit)
	mock.ExpectRollback()
	err = w.CopyData(t.Context(), "T", []string{"Id"}, nil, rows)
	require.ErrorIs(t, err, limit)
	require.ErrorContains(t, err, "本批 129 行未提交")
	require.ErrorContains(t, err, "调低每批行数")
	require.False(t, failure.IsTaskError(err))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterBatchesExactValuesAndRollsBack(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	info := &source.TableDDLInfo{TableName: "Mixed", Columns: []source.ColumnInfo{
		{Name: "Id", DataType: "bigint", FormattedType: "bigint unsigned"},
		{Name: "Flag", DataType: "bit", FormattedType: "bit(1)"},
		{Name: "Bits", DataType: "bit", FormattedType: "bit(9)"},
		{Name: "Bin", DataType: "blob", IsNullable: true},
		{Name: "Label", DataType: "text", IsNullable: true},
		{Name: "Amount", DataType: "decimal", Precision: 30, Scale: 5},
	}}
	ctx := context.Background()
	require.NoError(t, w.PrepareMySQLXugu(ctx, info, strings.ToLower, false))
	cols := []string{"id", "flag", "bits", "bin", "label", "amount"}
	rows := [][]any{
		{uint64(math.MaxInt64), []byte{1}, []byte{1, 2}, []byte{}, "", "99999999999999999999.10001"},
		{uint64(5), []byte{0}, []byte{0, 0}, []byte{0}, nil, "0.00"},
	}
	const query = `INSERT INTO "Dst"."mixed" ("id", "flag", "bits", "bin", "label", "amount") VALUES (?,?,B'100000010',X'','',?),(?,?,B'000000000',?,?,?)`
	mock.ExpectBegin()
	mock.ExpectExec(query).WithArgs(int64(math.MaxInt64), true, "99999999999999999999.10001", int64(5), false, []byte{0}, nil, "0.00000").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(ctx, "mixed", cols, nil, rows))
	// The first SQL frame has executed by the time a later row overflows.
	many := make([][]any, 129)
	for i := range many {
		many[i] = rows[0]
	}
	many[128] = append([]any{}, rows[0]...)
	many[128][0] = uint64(math.MaxInt64) + 1
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO "Dst"."mixed" ("id", "flag", "bits", "bin", "label", "amount") VALUES ` + strings.TrimSuffix(strings.Repeat("(?,?,B'100000010',X'','',?),", 128), ",")).WillReturnResult(sqlmock.NewResult(0, 128))
	mock.ExpectRollback()
	err = w.CopyData(ctx, "mixed", cols, nil, many)
	require.ErrorContains(t, err, "列 id")
	require.ErrorContains(t, err, "BIGINT")
	mock.ExpectBegin()
	mock.ExpectExec(query).WillReturnError(errors.New("失去连接"))
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyData(ctx, "mixed", cols, nil, rows), "失去连接")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterLimitsSQLParametersPerCommand(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	info := &source.TableDDLInfo{TableName: "Wide"}
	var names, quoted, placeholders []string
	var row []any
	var rowArgs []driver.Value
	for i := range 23 {
		name := fmt.Sprintf("Col%d", i)
		info.Columns = append(info.Columns, source.ColumnInfo{Name: name, DataType: "int"})
		names = append(names, name)
		quoted = append(quoted, w.Dialect().QuoteIdent(name))
		placeholders = append(placeholders, "?")
		row = append(row, int64(i))
		rowArgs = append(rowArgs, int64(i))
	}
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
	rows := make([][]any, 90)
	for i := range rows {
		rows[i] = row
	}
	header := `INSERT INTO "Dst"."Wide" (` + strings.Join(quoted, ", ") + ") VALUES "
	tuple := "(" + strings.Join(placeholders, ",") + ")"
	var firstArgs []driver.Value
	for range 89 {
		firstArgs = append(firstArgs, rowArgs...)
	}
	require.Len(t, firstArgs, 2047)
	firstCommand := header + strings.TrimSuffix(strings.Repeat(tuple+",", 89), ",")
	mock.ExpectBegin()
	mock.ExpectExec(firstCommand).WithArgs(firstArgs...).WillReturnResult(sqlmock.NewResult(0, 89))
	mock.ExpectExec(header + tuple).WithArgs(rowArgs...).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(t.Context(), "Wide", names, nil, rows))

	mock.ExpectBegin()
	mock.ExpectExec(firstCommand).WithArgs(firstArgs...).WillReturnResult(sqlmock.NewResult(0, 89))
	mock.ExpectExec(header + tuple).WithArgs(rowArgs...).WillReturnError(driver.ErrBadConn)
	mock.ExpectRollback()
	err = w.CopyData(t.Context(), "Wide", names, nil, rows)
	require.ErrorIs(t, err, driver.ErrBadConn)
	require.ErrorContains(t, err, "第 90–90 行（23 个绑定参数）")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterBindsTrailingSpacesAsReceived(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	info := &source.TableDDLInfo{TableName: "Mixed", Columns: []source.ColumnInfo{
		{Name: "Label", DataType: "varchar", Length: 20},
		{Name: "Fixed", DataType: "char", Length: 20},
	}}
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, strings.ToLower, false))
	columns := []string{"label", "fixed"}
	rows := [][]any{{[]byte("  caption\t "), "unchanged "}, {"   ", "second"}}
	const command = `INSERT INTO "Dst"."mixed" ("label", "fixed") VALUES (?,?),(?,?)`
	mock.ExpectBegin()
	mock.ExpectExec(command).WithArgs("  caption\t ", "unchanged ", "   ", "second").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(t.Context(), "mixed", columns, nil, rows))

	mock.ExpectBegin()
	mock.ExpectExec(command).WithArgs("  caption\t ", "unchanged ", "   ", "second").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit().WillReturnError(driver.ErrBadConn)
	err = w.CopyData(t.Context(), "mixed", columns, nil, rows)
	require.ErrorIs(t, err, driver.ErrBadConn)
	require.ErrorContains(t, err, "提交结果未知")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterDistinguishesEnumZeroFromAnEmptyLabel(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	info := &source.TableDDLInfo{TableName: "Choices", Columns: []source.ColumnInfo{
		{Name: "Label", DataType: "enum", FormattedType: "enum('','Ready','Soon')", Length: 5, IsNullable: true},
	}}
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
	columns := []string{"Label"}
	rows := [][]any{{source.MySQLXuguEnumOrdinal(1)}, {source.MySQLXuguEnumOrdinal(2)}, {[]byte("Soon")}, {nil}}
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO "Dst"."Choices" ("Label") VALUES (''),(?),(?),(?)`).
		WithArgs("Ready", "Soon", nil).WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(t.Context(), "Choices", columns, nil, rows))
	for _, ordinal := range []source.MySQLXuguEnumOrdinal{0, -1, 4, math.MaxInt64} {
		mock.ExpectBegin()
		mock.ExpectRollback()
		err := w.CopyData(t.Context(), "Choices", columns, nil, [][]any{{ordinal}})
		require.ErrorContains(t, err, fmt.Sprintf("含未定义 ENUM 序号 %d", ordinal))
	}
	mock.ExpectBegin()
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyData(t.Context(), "Choices", columns, nil, [][]any{{"Other"}}), "含未定义 ENUM 值")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterStartupAndTablePreparationSkipCharset(t *testing.T) {
	for _, schema := range []string{"", "Dst"} {
		name := "selected schema"
		if schema == "" {
			name = "default schema"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual), sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectPing()
			if schema == "" {
				mock.ExpectQuery("SHOW CURRENT SCHEMA").WillReturnRows(sqlmock.NewRows([]string{"SCHEMA_NAME"}).AddRow("Dst"))
			} else {
				mock.ExpectQuery("SELECT SCHEMA_NAME FROM ALL_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=?").WithArgs(schema).
					WillReturnRows(sqlmock.NewRows([]string{"SCHEMA_NAME"}).AddRow(schema))
			}
			w, err := initXuguWriter(t.Context(), db, schema)
			require.NoError(t, err)
			require.Equal(t, "Dst", w.EffectiveSchema())
			if schema != "" {
				mock.ExpectQuery("SELECT COUNT(*) FROM ALL_SCHEMAS WHERE DB_ID=CURRENT_DB_ID AND SCHEMA_NAME=?").WithArgs(schema).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				exists, err := w.SchemaExists(t.Context(), schema)
				require.NoError(t, err)
				require.True(t, exists)
			}
			defaultValue := "😀"
			info := &source.TableDDLInfo{TableName: "Events", Columns: []source.ColumnInfo{
				{Name: "caption", DataType: "varchar", Length: 20, Default: &defaultValue},
			}}
			require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestXuguWriterDataOnlyChecksPhysicalDescriptors(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "S"}
	ctx := context.Background()
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "ID", DataType: "int", Extra: "auto_increment", XuguIdentityNext: "101"},
		{Name: "AMT", DataType: "decimal", Precision: 24, Scale: 5},
		{Name: "NAME", DataType: "varchar", Length: 80, IsNullable: true},
	}}
	makeRows := func(p int64, next int64) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"name", "type", "scale", "varying", "not_null", "identity", "generated", "timestamp", "default", "ordinal", "on_null", "next", "step", "cycle"}).
			AddRow("ID", "INTEGER", -1, false, true, true, false, "n", nil, 0, 0, next, 1, false).
			AddRow("AMT", "NUMERIC", p*65536+5, false, true, false, false, "n", nil, 1, 0, nil, nil, nil).
			AddRow("NAME", "CHAR", 120, true, false, false, nil, "n", nil, 2, 0, nil, nil, nil)
	}
	mock.ExpectQuery(xuguColumnCatalog).WithArgs("S", "T").WillReturnRows(makeRows(25, 101))
	require.NoError(t, w.PrepareMySQLXugu(ctx, info, nil, true))
	mock.ExpectQuery(xuguColumnCatalog).WithArgs("S", "T").WillReturnRows(makeRows(23, 101))
	require.ErrorContains(t, w.PrepareMySQLXugu(ctx, info, nil, true), "列 AMT")
	mock.ExpectQuery(xuguColumnCatalog).WithArgs("S", "T").WillReturnRows(makeRows(25, 9))
	require.ErrorContains(t, w.PrepareMySQLXugu(ctx, info, nil, true), "续号")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterUsesCappedNumericForDefaultsAndAppend(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "S"}
	ctx := t.Context()
	maxValue := "99999999." + strings.Repeat("9", 30)
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "AMT", DataType: "decimal", FormattedType: "decimal(65,30)", Precision: 65, Scale: 30, Default: &maxValue},
	}}
	statements, err := w.Dialect().CreateTableStatements("S", info, "mysql", dialect.TypeOpt{}, nil)
	require.NoError(t, err)
	require.Len(t, statements, 2)
	require.Contains(t, statements[1].SQL, "NUMERIC(38,30) NOT NULL DEFAULT "+maxValue)

	catalog := func(precision, scale int) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"name", "type", "scale", "varying", "not_null", "identity", "generated", "timestamp", "default", "ordinal", "on_null", "next", "step", "cycle"}).
			AddRow("AMT", "NUMERIC", precision*65536+scale, false, true, false, false, "n", nil, 0, 0, nil, nil, nil)
	}
	mock.ExpectQuery(xuguColumnCatalog).WithArgs("S", "T").WillReturnRows(catalog(38, 30))
	require.NoError(t, w.PrepareMySQLXugu(ctx, info, nil, true))
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO "S"."T" ("AMT") VALUES (?)`).WithArgs("-" + maxValue).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(ctx, "T", []string{"AMT"}, nil, [][]any{{[]byte("-" + maxValue)}}))

	mock.ExpectBegin()
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyData(ctx, "T", []string{"AMT"}, nil, [][]any{{[]byte("100000000")}}), "NUMERIC(38,30)")
	for _, target := range []*sqlmock.Rows{catalog(37, 30), catalog(38, 29)} {
		mock.ExpectQuery(xuguColumnCatalog).WithArgs("S", "T").WillReturnRows(target)
		require.ErrorContains(t, w.PrepareMySQLXugu(ctx, info, nil, true), "需要 NUMERIC(38,30)")
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguVerifiesSubmillisecondResolutionBeforeDDL(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "S"}
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "t", DataType: "time", DateTimePrecision: 6}}}
	q := "SELECT CASE WHEN CAST(? AS TIME(6)) <> CAST(? AS TIME(6)) THEN 1 ELSE 0 END FROM DUAL"
	for _, result := range []int{0, 1} {
		mock.ExpectQuery(q).WithArgs("01:02:03.111111", "01:02:03.111112").WillReturnRows(sqlmock.NewRows([]string{"distinct"}).AddRow(result))
		err = w.PrepareMySQLXugu(context.Background(), info, nil, false)
		if result == 0 {
			require.ErrorContains(t, err, "最小小数秒")
		} else {
			require.NoError(t, err)
		}
	}
	require.NoError(t, w.PrepareMySQLXugu(context.Background(), info, nil, false))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterSendsUTF8WithoutCharsetQueries(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "S"}
	value := "简体中文😀"
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "caption", DataType: "varchar", Length: 20, Default: &value},
	}}
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
	statements, err := w.Dialect().CreateTableStatements("S", info, "mysql", dialect.TypeOpt{}, nil)
	require.NoError(t, err)
	require.Len(t, statements, 2)
	require.Contains(t, statements[0].SQL, `DROP TABLE IF EXISTS "S"."T"`)
	require.Contains(t, statements[1].SQL, value)
	for _, statement := range statements {
		mock.ExpectExec(statement.SQL).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	require.NoError(t, w.CreateTable(t.Context(), statements))

	columns := []string{"caption"}
	const insert = `INSERT INTO "S"."T" ("caption") VALUES `
	mock.ExpectBegin()
	mock.ExpectExec(insert + "(?)").WithArgs(value).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(t.Context(), "T", columns, nil, [][]any{{value}}))

	// A server refusal in the second frame must roll back the entire page.
	rows := make([][]any, 129)
	for i := range rows[:128] {
		rows[i] = []any{""}
	}
	rows[128] = []any{value}
	rejected := errors.New("虚谷拒绝写入字符")
	mock.ExpectBegin()
	mock.ExpectExec(insert + strings.TrimSuffix(strings.Repeat("(''),", 128), ",")).
		WillReturnResult(sqlmock.NewResult(0, 128))
	mock.ExpectExec(insert + "(?)").WithArgs(value).WillReturnError(rejected)
	mock.ExpectRollback()
	require.ErrorIs(t, w.CopyData(t.Context(), "T", columns, nil, rows), rejected)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestXuguWriterRejectsInvalidUTF8(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "S"}
	invalidUTF8 := "\xff"
	statements := []dialect.Statement{
		{SQL: `DROP TABLE IF EXISTS "S"."T"`},
		{SQL: `CREATE TABLE "S"."T" ("` + invalidUTF8 + `" VARCHAR(20))`},
	}
	require.ErrorContains(t, w.CreateTable(t.Context(), statements), "虚谷对象定义含有无效 UTF-8 字符")

	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "caption", DataType: "varchar", Length: 20},
	}}
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
	mock.ExpectBegin()
	mock.ExpectRollback()
	err = w.CopyData(t.Context(), "T", []string{"caption"}, nil, [][]any{{invalidUTF8}})
	require.ErrorContains(t, err, "表 T 列 caption 第 1 行: 无效 UTF-8 文本")

	info.TableName = invalidUTF8
	require.NoError(t, w.PrepareMySQLXugu(t.Context(), info, nil, false))
	err = w.CopyData(t.Context(), invalidUTF8, []string{"caption"}, nil, [][]any{{""}})
	require.ErrorContains(t, err, "写入标识符含有无效 UTF-8 字符")
	require.NoError(t, mock.ExpectationsWereMet())
}
