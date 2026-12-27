package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/stretchr/testify/require"
)

type sqlServerMySQLFixture struct {
	src, dst       *sql.DB
	reader         *source.SQLServerReader
	writer         *target.MySQLWriter
	prefix, schema string
}

// Both ends must be dedicated test databases. Only the generated table names
// are ever included in migration jobs or removed by cleanup.
func newSQLServerMySQLFixture(t testing.TB) *sqlServerMySQLFixture {
	t.Helper()
	srcDSN, dstDSN := os.Getenv("DBGOLD_SQLSERVER_MYSQL_SOURCE_DSN"), os.Getenv("DBGOLD_SQLSERVER_MYSQL_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" || os.Getenv("DBGOLD_SQLSERVER_MYSQL_ALLOW_DDL") != "1" {
		t.Skip("requires dedicated DBGOLD_SQLSERVER_MYSQL_SOURCE_DSN and DBGOLD_SQLSERVER_MYSQL_TARGET_DSN with DBGOLD_SQLSERVER_MYSQL_ALLOW_DDL=1")
	}
	srcCfg, err := msdsn.Parse(srcDSN)
	if err != nil || !strings.HasPrefix(strings.ToLower(srcCfg.Database), "dbgold_") {
		t.Fatal("SQL Server test DSN must select a dedicated dbgold_ database")
	}
	f := newSQLServerMySQLTarget(t)
	f.src = openMigrationTestDB(t, "sqlserver", srcDSN, "SELECT DB_NAME()", srcCfg.Database)
	f.reader, err = source.NewSQLServer(srcDSN, srcCfg.Database, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.reader.Close()) })
	return f
}

func openMigrationTestDB(t testing.TB, product, dsn, query, database string) *sql.DB {
	t.Helper()
	db, err := sql.Open(product, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var actual string
	require.NoError(t, db.QueryRowContext(t.Context(), query).Scan(&actual))
	require.True(t, strings.EqualFold(actual, database), "connected %s database must match the dedicated test DSN", product)
	return db
}

func newSQLServerMySQLTarget(t testing.TB) *sqlServerMySQLFixture {
	t.Helper()
	dstDSN := os.Getenv("DBGOLD_SQLSERVER_MYSQL_TARGET_DSN")
	if dstDSN == "" || os.Getenv("DBGOLD_SQLSERVER_MYSQL_ALLOW_DDL") != "1" {
		t.Skip("requires DBGOLD_SQLSERVER_MYSQL_TARGET_DSN and DBGOLD_SQLSERVER_MYSQL_ALLOW_DDL=1")
	}
	dstCfg, err := mysql.ParseDSN(dstDSN)
	if err != nil || !strings.HasPrefix(strings.ToLower(dstCfg.DBName), "dbgold_") {
		t.Fatal("MySQL test DSN must select a dedicated dbgold_ database")
	}
	if dstCfg.Params == nil {
		dstCfg.Params = make(map[string]string)
	}
	dstCfg.Params["charset"] = "utf8mb4"
	dstCfg.ParseTime, dstCfg.MultiStatements = true, false
	dstDSN = dstCfg.FormatDSN()
	f := &sqlServerMySQLFixture{
		dst:    openMigrationTestDB(t, "mysql", dstDSN, "SELECT DATABASE()", dstCfg.DBName),
		schema: dstCfg.DBName, prefix: fmt.Sprintf("dbgold_s2m_%x", time.Now().UnixNano()),
	}
	f.writer, err = target.NewMySQLContext(t.Context(), dstDSN, f.schema, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.writer.Close()) })
	return f
}

func (f *sqlServerMySQLFixture) create(t testing.TB, suffix, definition string) string {
	t.Helper()
	name := f.prefix + suffix
	var n int
	require.NoError(t, f.dst.QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", name).Scan(&n))
	require.Zero(t, n, "refusing to overwrite an existing fixture name")
	_, err := f.src.ExecContext(t.Context(), "CREATE TABLE [dbo].["+name+"] ("+definition+")")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := f.dst.ExecContext(ctx, "DROP TABLE IF EXISTS `"+name+"`"); err != nil {
			t.Errorf("clean up MySQL fixture %s: %v", name, err)
		}
		if _, err := f.src.ExecContext(ctx, "DROP TABLE [dbo].["+name+"]"); err != nil {
			t.Errorf("clean up SQL Server fixture %s: %v", name, err)
		}
	})
	return name
}

func (f *sqlServerMySQLFixture) migrator(content string, tables ...string) *Migrator {
	return NewMigrator(f.reader, f.writer, &Job{LogCh: make(chan string, 1024)}, Config{
		Mode: "include", Filter: strings.Join(tables, ","), Content: content,
		TargetDBType: "mysql", TargetSchema: f.schema, PageSize: 2,
		MaxParallel: 2, IntraTableParallel: 2, ValidateData: true,
	})
}

func TestSQLServerMySQLIntegration(t *testing.T) {
	f := newSQLServerMySQLFixture(t)
	ctx := t.Context()
	typed := f.create(t, "_typed", `[id] int IDENTITY(0,1) NOT NULL PRIMARY KEY,
 [guid] uniqueidentifier NOT NULL, [txt] nvarchar(60) NOT NULL,
 [tm] time(7) NOT NULL, [stamp] datetime2(7) NOT NULL, [amount] decimal(22,4) NOT NULL,
 [payload] varbinary(16) NULL`)
	_, err := f.src.ExecContext(ctx, "INSERT INTO [dbo].["+typed+"] ([guid],[txt],[tm],[stamp],[amount],[payload]) VALUES "+
		`('00112233-4455-6677-8899-AABBCCDDEEFF',N'甲'+NCHAR(0)+N'乙','00:00:00','2024-02-29T23:59:59.1234560',9007199254740993.1234,0x00FF00),
		 (NEWID(),N'','12:34:56.9876540','2024-03-01T00:00:00',-0.0001,NULL),
		 (NEWID(),N'deleted','11:00:00','2024-03-02T00:00:00',0,NULL)`)
	require.NoError(t, err)
	_, err = f.src.ExecContext(ctx, "DELETE FROM [dbo].["+typed+"] WHERE [id]=2")
	require.NoError(t, err)
	heap := f.create(t, "_heap", "[n] int NOT NULL, [txt] nvarchar(20) NULL")
	_, err = f.src.ExecContext(ctx, "INSERT INTO [dbo].["+heap+"] VALUES (1,N'a'),(1,N'a'),(2,NULL),(3,N'b'),(1,N'a'),(3,N'')")
	require.NoError(t, err)

	full := f.migrator("both", typed, heap).Run(ctx)
	require.False(t, full.HasFailures(), "%+v", full)
	require.NotNil(t, full.DataValidation)
	require.Equal(t, validation.StatusPassed, full.DataValidation.Status)
	require.ElementsMatch(t, []TableRowCount{
		{Table: typed, Src: 2, Dst: 2, Match: true},
		{Table: heap, Src: 6, Dst: 6, Match: true},
	}, full.RowCounts)
	var guid, txt, tm, stamp, amount, payload string
	require.NoError(t, f.dst.QueryRowContext(ctx,
		"SELECT guid,txt,TIME_FORMAT(tm,'%H:%i:%s.%f'),DATE_FORMAT(stamp,'%Y-%m-%d %H:%i:%s.%f'),CAST(amount AS CHAR),HEX(payload) FROM `"+typed+"` WHERE id=0").
		Scan(&guid, &txt, &tm, &stamp, &amount, &payload))
	require.Equal(t, []string{"00112233-4455-6677-8899-AABBCCDDEEFF", "甲\x00乙", "00:00:00.000000", "2024-02-29 23:59:59.123456", "9007199254740993.1234", "00FF00"},
		[]string{guid, txt, tm, stamp, amount, payload})
	result, err := f.dst.ExecContext(ctx, "INSERT INTO `"+typed+"` (guid,txt,tm,stamp,amount) SELECT guid,txt,tm,stamp,amount FROM `"+typed+"` WHERE id=1")
	require.NoError(t, err)
	next, err := result.LastInsertId()
	require.NoError(t, err)
	require.EqualValues(t, 3, next, "the deleted SQL Server identity must not be reused")

	appendReport := f.migrator("data_only", heap).Run(ctx)
	require.False(t, appendReport.HasFailures(), "%+v", appendReport)
	require.Equal(t, []TableRowCount{{Table: heap, Src: 6, Dst: 6, Match: true}}, appendReport.RowCounts)
	require.NotNil(t, appendReport.DataValidation)
	require.Equal(t, validation.StatusPassed, appendReport.DataValidation.Status)
	require.Len(t, appendReport.DataValidation.Tables, 1)
	require.EqualValues(t, 6, appendReport.DataValidation.Tables[0].TargetRows)
	var total, duplicates int
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*), SUM(n=1) FROM `"+heap+"`").Scan(&total, &duplicates))
	require.Equal(t, 12, total)
	require.Equal(t, 6, duplicates)

	// An include-mode append lets the existing target key reject the duplicate.
	duplicate := f.migrator("data_only", typed).Run(ctx)
	require.Equal(t, 1, duplicate.Data.Failed, "%+v", duplicate)
	require.NotEmpty(t, duplicate.Data.Items)
	require.NotNil(t, duplicate.Data.Items[0].DriverError)
	require.Equal(t, "1062", duplicate.Data.Items[0].DriverError.Code)
	require.NotEmpty(t, duplicate.Data.Items[0].DriverError.Message)

	// A nonzero seventh fractional digit must block the table before DROP.
	_, err = f.src.ExecContext(ctx, "UPDATE [dbo].["+typed+"] SET [tm]='01:02:03.1234567' WHERE [id]=0")
	require.NoError(t, err)
	blocked := f.migrator("both", typed).Run(ctx)
	require.True(t, blocked.HasFailures())
	require.NotNil(t, blocked.PartitionMigration)
	require.Len(t, blocked.PartitionMigration.Tables, 1)
	require.Equal(t, "blocked", blocked.PartitionMigration.Tables[0].Status)
	require.Contains(t, blocked.PartitionMigration.Tables[0].Error, "小数秒")
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+typed+"`").Scan(&total))
	require.Equal(t, 3, total)
}

// End-to-end time includes preflight, table recreation and count checks.
// rows/s measures only the data-copy phase. Fixture creation is outside both.
func BenchmarkSQLServerMySQLMillionRows(b *testing.B) {
	if os.Getenv("DBGOLD_SQLSERVER_MYSQL_BENCHMARK") != "1" {
		b.Skip("requires DBGOLD_SQLSERVER_MYSQL_BENCHMARK=1")
	}
	f := newSQLServerMySQLFixture(b)
	table := f.create(b, "_million", "[id] int NOT NULL, [txt] nvarchar(32) NOT NULL")
	_, err := f.src.ExecContext(b.Context(), `WITH digits(n) AS (
 SELECT n FROM (VALUES (0),(1),(2),(3),(4),(5),(6),(7),(8),(9)) AS v(n)
), numbers(n) AS (
 SELECT a.n + b.n*10 + c.n*100 + d.n*1000 + e.n*10000 + f.n*100000
 FROM digits a CROSS JOIN digits b CROSS JOIN digits c CROSS JOIN digits d CROSS JOIN digits e CROSS JOIN digits f
)
INSERT INTO [dbo].[`+table+`] SELECT n, N'测试' + CONVERT(nvarchar(10), n) FROM numbers`)
	require.NoError(b, err)
	var start time.Time
	var elapsed time.Duration
	for b.Loop() {
		m := f.migrator("both", table)
		m.cfg.PageSize, m.cfg.IntraTableParallel, m.cfg.ValidateData = 20000, 8, false
		m.observeDataCopy = func(name string, begin bool) {
			if name == "" {
				if begin {
					start = time.Now()
				} else {
					elapsed += time.Since(start)
				}
			}
		}
		report := m.Run(b.Context())
		require.False(b, report.HasFailures(), "%+v", report)
		require.Equal(b, []TableRowCount{{Table: table, Src: 1_000_000, Dst: 1_000_000, Match: true}}, report.RowCounts)
	}
	require.Positive(b, elapsed)
	b.ReportMetric(float64(b.N)*1_000_000/elapsed.Seconds(), "rows/s")
	var distinct int
	require.NoError(b, f.dst.QueryRowContext(b.Context(), "SELECT COUNT(DISTINCT id) FROM `"+table+"`").Scan(&distinct))
	require.Equal(b, 1_000_000, distinct)
}

// This variant exercises the real target, including the migration planner and
// validation scanner, even on builders without a licensed SQL Server.
func TestSQLServerMySQLTargetIntegration(t *testing.T) {
	f := newSQLServerMySQLTarget(t)
	ctx := t.Context()
	table := f.prefix + "_stream"
	var n int
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", table).Scan(&n))
	require.Zero(t, n)
	t.Cleanup(func() {
		_, err := f.dst.Exec("DROP TABLE IF EXISTS `" + table + "`")
		require.NoError(t, err)
	})
	r, _, _ := streamFixture()
	r.tables = []string{table}
	info := r.ddl["Users"]
	info.TableName = table
	r.ddl[table] = info
	r.rows[table] = [][]any{{int64(1), "A\x00B "}, {int64(1), "A\x00B "}, {int64(2), "😀"}}
	cfg := Config{Mode: "include", Filter: table, Content: "both", PageSize: 2, IntraTableParallel: 2, MaxParallel: 1, TargetSchema: f.schema, LowerCaseNames: true, ValidateData: true, CaptureRepair: true}
	run := func() MigrationReport {
		return NewMigrator(r, f.writer, &Job{LogCh: make(chan string, 1024)}, cfg).Run(ctx)
	}
	for _, mode := range []string{"both", "data_only"} {
		cfg.Content = mode
		rep := run()
		require.False(t, rep.HasFailures(), "%+v validation=%+v", rep, rep.DataValidation)
		require.Equal(t, []TableRowCount{{Table: table, Src: 3, Dst: 3, Match: true}}, rep.RowCounts)
		require.Equal(t, validation.StatusPassed, rep.DataValidation.Status)
	}
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+table+"` WHERE HEX(`text`)='41004220'").Scan(&n))
	require.Equal(t, 4, n)

	// A single failed statement must roll back all earlier chunks of this
	// batch. An existing primary key is deliberately left for MySQL to enforce.
	_, err := f.dst.ExecContext(ctx, "TRUNCATE TABLE `"+table+"`")
	require.NoError(t, err)
	_, err = f.dst.ExecContext(ctx, "ALTER TABLE `"+table+"` ADD PRIMARY KEY(id)")
	require.NoError(t, err)
	cfg.PageSize, cfg.IntraTableParallel, cfg.ValidateData = 501, 1, false
	rows := make([][]any, 1002)
	for i := range rows {
		rows[i] = []any{int64(i), "value"}
	}
	rows[1001][0] = int64(0)
	r.rows[table] = rows
	rep := run()
	require.Equal(t, 1, rep.Data.Failed, "%+v", rep)
	failure := rep.Data.Items[0]
	require.EqualValues(t, 501, failure.CommittedRows)
	require.EqualValues(t, 2, failure.FailedPage)
	require.NotNil(t, failure.DriverError, "%+v", failure)
	require.Equal(t, "1062", failure.DriverError.Code)
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+table+"`").Scan(&n))
	require.Equal(t, 501, n)
}

func TestSQLServerMySQLTargetTypedIntegration(t *testing.T) {
	f := newSQLServerMySQLTarget(t)
	ctx := t.Context()
	table := f.prefix + "_identity"
	var n int
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", table).Scan(&n))
	require.Zero(t, n)
	t.Cleanup(func() { _, err := f.dst.Exec("DROP TABLE IF EXISTS `" + table + "`"); require.NoError(t, err) })
	r, _, _ := streamFixture()
	r.tables = []string{table}
	last := int64(20)
	id := &source.IdentityInfo{Seed: 0, Increment: 1, Last: &last}
	raw := "(newid())"
	r.ddl[table] = &source.TableDDLInfo{TableName: table, Columns: []source.ColumnInfo{
		{Name: "ID", DataType: "int", IdentityInfo: id, Extra: "auto_increment"},
		{Name: "Guid", DataType: "uniqueidentifier", Default: &raw},
		{Name: "Amount", DataType: "decimal", Precision: 22, Scale: 4},
		{Name: "T", DataType: "time", DateTimePrecision: 7},
		{Name: "D", DataType: "datetime2", DateTimePrecision: 7},
		{Name: "Payload", DataType: "varbinary", Length: 8},
	}}
	r.keys = []source.IndexInfo{{TableName: table, IndexName: "PK", IsPrimary: true, IsUnique: true, Columns: []string{"ID"}}}
	r.comments = []source.CommentInfo{{TableName: table, ColumnName: "ID", Comment: "编号 'ID'"}}
	r.sequences = []source.SequenceInfo{{TableName: table, ColumnName: "ID", IdentityInfo: id}}
	r.rows[table] = [][]any{{int64(0), []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}, []byte("9007199254740993.1234"), time.Time{}, time.Date(2024, 2, 29, 1, 2, 3, 123456000, time.UTC), []byte{0, 255, 0}}}
	cfg := Config{Mode: "include", Filter: table, Content: "both", TargetSchema: f.schema, LowerCaseNames: true, CaptureRepair: true}
	rep := NewMigrator(r, f.writer, &Job{LogCh: make(chan string, 1024)}, cfg).Run(ctx)
	require.False(t, rep.HasFailures(), "%+v", rep)
	require.Equal(t, 1, rep.Sequences.Success, "%+v", rep)
	require.NotEmpty(t, rep.Warnings)
	var guid, amount, tm, stamp, payload string
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT guid,CAST(amount AS CHAR),TIME_FORMAT(t,'%H:%i:%s.%f'),DATE_FORMAT(d,'%Y-%m-%d %H:%i:%s.%f'),HEX(payload) FROM `"+table+"` WHERE id=0").Scan(&guid, &amount, &tm, &stamp, &payload))
	require.Equal(t, []string{"00112233-4455-6677-8899-AABBCCDDEEFF", "9007199254740993.1234", "00:00:00.000000", "2024-02-29 01:02:03.123456", "00FF00"}, []string{guid, amount, tm, stamp, payload})
	res, err := f.dst.ExecContext(ctx, "INSERT INTO `"+table+"` (guid,amount,t,d,payload) SELECT guid,amount,t,d,payload FROM `"+table+"`")
	require.NoError(t, err)
	next, err := res.LastInsertId()
	require.NoError(t, err)
	require.EqualValues(t, 21, next)
	var comment string
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME='id'", table).Scan(&comment))
	require.Equal(t, "编号 'ID'", comment)
	// Simulate an explicit full-reload repair using the stored schema and a
	// newer identity counter. Only the isolated fixture may be truncated.
	require.NotNil(t, rep.RepairManifest)
	obj := rep.RepairManifest.Objects[0]
	require.Equal(t, "table", obj.Kind)
	obj.DataStatus = "failed"
	last = 50
	preview, err := PreviewRecovery(ctx, r, f.writer, cfg, obj, nil, nil)
	require.NoError(t, err)
	recovery, err := RunRecovery(ctx, r, f.writer, cfg, preview, true, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, recovery.CommittedRows)
	require.Equal(t, []string{table, table}, r.scanned)

	cfg.Content = "data_only"
	last = 100
	r.rows[table][0][0] = int64(51)
	rep = NewMigrator(r, f.writer, &Job{LogCh: make(chan string, 1024)}, cfg).Run(ctx)
	require.False(t, rep.HasFailures(), "%+v", rep)
	require.Equal(t, 1, rep.Sequences.Success)
	res, err = f.dst.ExecContext(ctx, "INSERT INTO `"+table+"` (guid,amount,t,d,payload) SELECT guid,amount,t,d,payload FROM `"+table+"` WHERE id=51")
	require.NoError(t, err)
	next, err = res.LastInsertId()
	require.NoError(t, err)
	require.EqualValues(t, 101, next)

	view := f.prefix + "_view"
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", view).Scan(&n))
	require.Zero(t, n)
	t.Cleanup(func() { _, err := f.dst.Exec("DROP VIEW IF EXISTS `" + view + "`"); require.NoError(t, err) })
	r.views = []source.ViewInfo{{ViewName: view, Definition: "CREATE VIEW [dbo].[" + view + "] AS SELECT TOP (1) [ID], N'MiXeD' AS [Label] FROM [dbo].[" + table + "] ORDER BY [ID]"}}
	cfg.Content, cfg.ViewNames = "schema_only", []string{view}
	viewReport, results := NewMigrator(r, f.writer, &Job{LogCh: make(chan string, 1024)}, cfg).RunSelectedViews(ctx)
	require.Equal(t, 1, viewReport.Views.Success, "%+v", results)
	var label string
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT label FROM `"+view+"` WHERE id=0").Scan(&label))
	require.Equal(t, "MiXeD", label)

}

// Compare the legacy row-at-a-time writer and the parameterized multi-row
// writer using identical values, schema, transaction size and connection.
func BenchmarkSQLServerMySQLTargetWrite(b *testing.B) {
	if os.Getenv("DBGOLD_SQLSERVER_MYSQL_BENCHMARK") != "1" {
		b.Skip("requires DBGOLD_SQLSERVER_MYSQL_BENCHMARK=1")
	}
	f := newSQLServerMySQLTarget(b)
	name := f.prefix + "_bench"
	_, err := f.dst.ExecContext(b.Context(), "CREATE TABLE `"+name+"` (id BIGINT, txt VARCHAR(32)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4")
	require.NoError(b, err)
	b.Cleanup(func() { _, err := f.dst.Exec("DROP TABLE `" + name + "`"); require.NoError(b, err) })
	cols, types := []string{"id", "txt"}, []string{"BIGINT", "NVARCHAR"}
	rows := make([][]any, 10000)
	for i := range rows {
		rows[i] = []any{int64(i), fmt.Sprintf("测试%d", i)}
	}
	for _, test := range []struct {
		name, src string
		pages     int
	}{{"row", "mysql", 1}, {"batch", "sqlserver", 1}, {"batch_million", "sqlserver", 100}} {
		b.Run(test.name, func(b *testing.B) {
			_, err := f.dst.ExecContext(b.Context(), "TRUNCATE TABLE `"+name+"`")
			require.NoError(b, err)
			f.writer.SetSourceType(test.src)
			for b.Loop() {
				for range test.pages {
					if err := f.writer.CopyData(b.Context(), name, cols, types, rows); err != nil {
						b.Fatal(err)
					}
				}
			}
			want := b.N * test.pages * len(rows)
			b.ReportMetric(float64(want)/b.Elapsed().Seconds(), "rows/s")
			var count int
			require.NoError(b, f.dst.QueryRowContext(b.Context(), "SELECT COUNT(*) FROM `"+name+"`").Scan(&count))
			require.Equal(b, want, count)
		})
	}
}

func TestSQLServerMySQLTargetRetainedReferencesIntegration(t *testing.T) {
	f := newSQLServerMySQLTarget(t)
	ctx := t.Context()
	parent, child, other := f.prefix+"_parent", f.prefix+"_child", f.prefix+"_other"
	exec := func(query string) { _, err := f.dst.ExecContext(ctx, query); require.NoError(t, err) }
	for _, name := range []string{parent, other, child} {
		exec("CREATE TABLE `" + name + "` (id INT PRIMARY KEY, txt VARCHAR(100) NOT NULL) ENGINE=InnoDB")
		t.Cleanup(func() { _, err := f.dst.Exec("DROP TABLE IF EXISTS `" + name + "`"); require.NoError(t, err) })
		exec("INSERT INTO `" + name + "` VALUES (1,'old')")
	}
	exec("ALTER TABLE `" + child + "` ADD FOREIGN KEY (id) REFERENCES `" + parent + "` (id)")
	r, _, _ := streamFixture()
	r.tables = []string{parent, other}
	for _, name := range r.tables {
		r.ddl[name] = &source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{{Name: "id", DataType: "int"}, {Name: "txt", DataType: "nvarchar", Length: 100}}}
		r.rows[name] = [][]any{{int64(2), "new"}}
	}
	cfg := Config{Mode: "include", Filter: parent + "," + other, Content: "both", TargetSchema: f.schema, MaxParallel: 1, CaptureRepair: true}
	run := func() MigrationReport {
		return NewMigrator(r, f.writer, &Job{LogCh: make(chan string, 1024)}, cfg).Run(ctx)
	}
	report := run()
	require.Equal(t, 1, report.Tables.Success, "%+v", report)
	require.Equal(t, 1, report.Tables.Failed)
	require.NotNil(t, report.Tables.Items[0].DriverError)
	require.Equal(t, []string{other}, r.scanned)
	var txt string
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT txt FROM `"+parent+"` WHERE id=1").Scan(&txt))
	require.Equal(t, "old", txt)
	_, err := f.dst.ExecContext(ctx, "DELETE FROM `"+parent+"` WHERE id=1")
	require.Error(t, err, "the original FK must still be enforced")
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT txt FROM `"+other+"` WHERE id=2").Scan(&txt))
	require.Equal(t, "new", txt)

	// A trigger on an unrelated target cannot block this append.
	exec("CREATE TRIGGER `" + f.prefix + "_rewrite` BEFORE INSERT ON `" + other + "` FOR EACH ROW SET NEW.txt='modified'")
	cfg.Filter, cfg.Content = parent, "data_only"
	report = run()
	require.False(t, report.HasFailures(), "%+v", report)
	cfg.Filter = other
	report = run()
	require.True(t, report.HasFailures())
	require.Contains(t, report.Tables.Items[0].Error, "触发器")
	require.Equal(t, []string{other, parent}, r.scanned)
}

type sqlServerRangeReader struct{ *sqlServerPartitionFixture }

func (r *sqlServerRangeReader) CountPartitionRows(_ context.Context, table string, _ *source.PartitionSpec) (map[string]int64, error) {
	counts := partitionFlowCounts(r.rows[table], "Src")
	return map[string]int64{"1": counts["Src.Low"], "2": counts["Src.High"]}, nil
}

func TestSQLServerMySQLTargetPartitionIntegration(t *testing.T) {
	f := newSQLServerMySQLTarget(t)
	ctx := t.Context()
	table := f.prefix + "_partitioned"
	var n int
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", table).Scan(&n))
	require.Zero(t, n)
	t.Cleanup(func() { _, err := f.dst.Exec("DROP TABLE IF EXISTS `" + table + "`"); require.NoError(t, err) })
	_, base, _ := newPartitionFlow(t, table)
	r := &sqlServerRangeReader{&sqlServerPartitionFixture{base}}
	spec := partitionFlowSpec()
	spec.Method, spec.Algorithm, spec.RowMovement = "RANGE", "sqlserver-range:PF", "enabled"
	spec.Partitions[0].Name, spec.Partitions[1].Name = "1", "2"
	r.specs[table] = spec
	r.rows[table] = [][]any{{1}, {1}, {9}, {10}, {11}}
	for _, mode := range []string{"both", "data_only"} {
		cfg := Config{Mode: "include", Filter: table, Content: mode, TargetSchema: f.schema, PageSize: 2, IntraTableParallel: 2, CaptureRepair: true}
		rep := NewMigrator(r, f.writer, &Job{LogCh: make(chan string, 1024)}, cfg).Run(ctx)
		require.False(t, rep.HasFailures(), "%+v", rep)
		require.Equal(t, []TableRowCount{{Table: table, Src: 5, Dst: 5, Match: true}}, rep.RowCounts)
		require.Len(t, rep.PartitionMigration.Tables, 1)
		result := rep.PartitionMigration.Tables[0]
		require.Equal(t, "succeeded", result.Status)
		require.EqualValues(t, 5, result.committed)
		if mode == "data_only" {
			require.Len(t, result.Baseline, 2)
		}
	}
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+table+"`").Scan(&n))
	require.Equal(t, 10, n)
}

// A matching dbo table has deliberately incompatible columns and a different
// row count. The SQL Server catalog, copy and validation must all use sales.
func TestSQLServerMySQLSelectedSchemaIntegration(t *testing.T) {
	f := newSQLServerMySQLFixture(t)
	ctx := t.Context()
	table := f.create(t, "_orders", "[wrong_column] int NOT NULL")
	_, err := f.src.ExecContext(ctx, "INSERT INTO [dbo].["+table+"] VALUES (999)")
	require.NoError(t, err)
	schema := f.prefix + "_sales"
	create := func(ddl, cleanup string) {
		t.Helper()
		_, err := f.src.ExecContext(ctx, ddl)
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, err := f.src.ExecContext(ctx, cleanup)
			require.NoError(t, err)
		})
	}
	create("CREATE SCHEMA ["+schema+"]", "DROP SCHEMA ["+schema+"]")
	qualified := "[" + schema + "].[" + table + "]"
	create("CREATE TABLE "+qualified+" ([id] int NOT NULL PRIMARY KEY)", "DROP TABLE "+qualified)
	_, err = f.src.ExecContext(ctx, "INSERT INTO "+qualified+" VALUES (11),(22)")
	require.NoError(t, err)

	r := source.WithSQLServerSchema(f.reader, schema).(*source.SQLServerReader)
	info, err := r.GetTableDDLInfo(ctx, table)
	require.NoError(t, err)
	require.Len(t, info.Columns, 1)
	require.Equal(t, "id", info.Columns[0].Name)
	count, err := r.CountRows(ctx, table)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	_, _, page, err := r.ReadPage(ctx, table, []string{"id"}, 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.EqualValues(t, 22, page[0][0])

	f.reader = r
	preview := f.migrator("both", table).PreflightPartitions(ctx)
	require.True(t, preview.Ready, "issues=%+v fatal=%s", preview.Issues, preview.FatalError)
	full := f.migrator("both", table).Run(ctx)
	require.False(t, full.HasFailures(), "%+v", full)
	require.Equal(t, []TableRowCount{{Table: table, Src: 2, Dst: 2, Match: true}}, full.RowCounts)
	require.NotNil(t, full.DataValidation)
	require.Equal(t, validation.StatusPassed, full.DataValidation.Status)
	var total int
	require.NoError(t, f.dst.QueryRowContext(ctx, "SELECT SUM(id) FROM `"+table+"`").Scan(&total))
	require.Equal(t, 33, total)
}
