package target

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func TestRepairTableAlterMySQLColumnBaseline(t *testing.T) {
	for _, exists := range []bool{true, false} {
		t.Run(fmt.Sprint(exists), func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			w := &MySQLWriter{db: db, schema: "app", dia: dialect.NewMySQL()}
			o := repair.Object{Schema: "app", TargetName: "fixture", ColumnMapping: map[string]string{"src_amount": "amount"}, SourceColumns: []source.ColumnInfo{{Name: "src_amount", FormattedType: "numeric"}}}
			mock.ExpectExec(`SET SESSION lock_wait_timeout=5`).WillReturnResult(sqlmock.NewResult(0, 0))
			tables := sqlmock.NewRows([]string{"TABLE_TYPE"})
			mock.ExpectQuery(`SELECT TABLE_TYPE FROM information_schema.TABLES`+mysqlRepairTableScope).
				WithArgs("app", "fixture", "app", "fixture").WillReturnRows(tables)
			if exists {
				tables.AddRow("BASE TABLE")
				mock.ExpectQuery("SHOW COLUMNS FROM `app`.`fixture`").WillReturnRows(sqlmock.NewRows([]string{"Field", "Type", "Null", "Key", "Default", "Extra"}).
					AddRow("amount", "int unsigned", "NO", "", nil, "")).RowsWillBeClosed()
			}
			actual, err := InspectRepairTableTypeTarget(t.Context(), w, o)
			require.NoError(t, err)
			require.Equal(t, exists, actual.Exists)
			if exists {
				require.Equal(t, []repair.TableTypeColumn{{SourceName: "src_amount", SourceType: "numeric", TargetName: "amount", TargetType: "int unsigned"}}, actual.Columns)
			} else {
				require.Empty(t, actual.Columns)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestRepairTableAlterMySQLDictionaryCancellation(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery(`SELECT NAME,CAST(TABLE_ID AS CHAR) FROM information_schema.INNODB_TABLES WHERE NAME=? ORDER BY NAME`).
		WithArgs("app/fixture").WillDelayFor(time.Second).WillReturnRows(sqlmock.NewRows([]string{"NAME", "TABLE_ID"}))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = mysqlRepairAlterDictionaryIdentity(ctx, db, "app/fixture", false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepairTableAlterMySQLSlowDictionaryUsesFrozenCatalogIdentity(t *testing.T) {
	t.Parallel()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	// Keep sqlmock's shared connection factory registered between the private
	// preview and execution sessions, which are both discarded on close.
	keeper, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer keeper.Close()
	w := &MySQLWriter{db: db, schema: "app", dia: dialect.NewMySQL()}
	o := repair.Object{Schema: "app", TargetName: "fixture"}
	const catalog = "CREATE TABLE `fixture` (`amount` int NOT NULL) ENGINE=InnoDB"
	const initialTime = "2025-05-28 10:30:00"
	const replacedTime = "2025-05-29 10:30:00"
	expectCatalog := func(createTime string, older bool) {
		mock.ExpectQuery(mysqlRepairAlterTableFingerprintQuery).WithArgs("app", "fixture", "app", "fixture").
			WillReturnRows(sqlmock.NewRows([]string{"kind", "schema", "name", "engine", "created", "older"}).
				AddRow("BASE TABLE", "app", "fixture", "InnoDB", createTime, older))
		mock.ExpectQuery("SHOW CREATE TABLE `app`.`fixture`").
			WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("fixture", catalog))
	}
	mock.ExpectExec(`SET SESSION lock_wait_timeout=5`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`SET SESSION sql_mode='', sql_quote_show_create=1`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`SET SESSION information_schema_stats_expiry=0`).WillReturnError(&mysql.MySQLError{Number: 1193})
	expectCatalog(initialTime, true)
	mock.ExpectQuery(`SELECT NAME,CAST(TABLE_ID AS CHAR) FROM information_schema.INNODB_TABLES WHERE NAME=? ORDER BY NAME`).
		WithArgs("app/fixture").WillDelayFor(4 * time.Second).WillReturnRows(sqlmock.NewRows([]string{"NAME", "TABLE_ID"}))
	plan, units, err := PlanRepairTableAlter(t.Context(), w, o, map[string]string{"amount": "DECIMAL(18,4)"})
	require.NoError(t, err)
	require.Equal(t, mysqlRepairCatalogIdentity, plan.IdentityMode)
	o.TableAlterPlan = plan

	expectExecutionLock := func() {
		mock.ExpectQuery(`SELECT @@SESSION.sql_mode`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow(""))
		mock.ExpectExec(`SET SESSION sql_mode='', sql_quote_show_create=1`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`SET SESSION lock_wait_timeout=5`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`SET SESSION information_schema_stats_expiry=0`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("LOCK TABLES `app`.`fixture` WRITE").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	expectExecutionLock()
	expectCatalog(replacedTime, true)
	mock.ExpectExec(`UNLOCK TABLES`).WillReturnResult(sqlmock.NewResult(0, 0))
	_, err = ExecuteRepairTableAlter(t.Context(), w, o, units, nil)
	require.ErrorContains(t, err, "目标表定义发生变化")

	expectExecutionLock()
	expectCatalog(initialTime, true)
	mock.ExpectExec(`SET SESSION sql_mode=CONCAT_WS(',', NULLIF(?,''), 'NO_BACKSLASH_ESCAPES'), foreign_key_checks=1`).
		WithArgs("").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(units[0].SQL).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`SET SESSION sql_mode='', sql_quote_show_create=1`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SHOW CREATE TABLE `app`.`fixture`").WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
		AddRow("fixture", "CREATE TABLE `fixture` (`amount` decimal(18,4) NOT NULL) ENGINE=InnoDB"))
	mock.ExpectExec(`UNLOCK TABLES`).WillReturnResult(sqlmock.NewResult(0, 0))
	result, err := ExecuteRepairTableAlter(t.Context(), w, o, units, nil)
	require.NoError(t, err)
	require.Equal(t, "succeeded", result[0].Status)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepairTableAlterMySQLSavedDictionaryIdentityRequiresDictionary(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	o := repair.Object{Schema: "app", TargetName: "fixture", TableAlterPlan: &repair.TableAlterPlan{IdentityMode: mysqlRepairDictionaryIdentity}}
	mock.ExpectQuery(mysqlRepairAlterTableFingerprintQuery).WithArgs("app", "fixture", "app", "fixture").
		WillReturnRows(sqlmock.NewRows([]string{"kind", "schema", "name", "engine", "created", "older"}).
			AddRow("BASE TABLE", "app", "fixture", "InnoDB", "2025-05-28 10:30:00", true))
	mock.ExpectQuery("SHOW CREATE TABLE `app`.`fixture`").WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
		AddRow("fixture", "CREATE TABLE `fixture` (`amount` int) ENGINE=InnoDB"))
	mock.ExpectQuery(`SELECT NAME,CAST(TABLE_ID AS CHAR) FROM information_schema.INNODB_TABLES WHERE NAME=? ORDER BY NAME`).
		WithArgs("app/fixture").WillReturnError(&mysql.MySQLError{Number: 1227})
	_, err = readMySQLRepairAlterLayout(t.Context(), db, db, o, repairAlterReadFingerprint)
	require.ErrorContains(t, err, "无法重新核验已保存的目标表 InnoDB 身份")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNewMySQLContextCancelsInitialHandshake(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	accepted := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			close(accepted)
			<-t.Context().Done()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	w, err := NewMySQLContext(ctx, "root@tcp("+listener.Addr().String()+")/", "app", ConnPoolConfig{})
	require.Nil(t, w)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case <-accepted:
	default:
		t.Fatal("test server did not accept the initial connection")
	}
}

func TestRepairTableAlterMySQLPreservesDeclaration(t *testing.T) {
	const definition = "CREATE TABLE `t` (\n  `c` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'a\\\\b' COMMENT 'old\\' comment',\n  KEY `prefix` (`c`(4))\n) ENGINE=InnoDB AUTO_INCREMENT=5 DEFAULT CHARSET=utf8mb4"
	layout, err := parseMySQLRepairAlterLayout(definition, "t")
	require.NoError(t, err)
	require.Equal(t, map[string]int{"c": 4}, layout.IndexPrefixes)
	require.Equal(t, "old' comment", layout.Columns[0].Info.Comment)
	o := repair.Object{Schema: "db", TargetName: "t"}
	plan, units, err := buildRepairTableAlter(dialect.NewMySQL(), o, layout, map[string]string{"c": "VARCHAR(48)"})
	require.NoError(t, err)
	require.Equal(t, "ALTER TABLE `db`.`t` MODIFY COLUMN `c` VARCHAR(48) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'a\\b' COMMENT 'old'' comment'", units[0].SQL)
	_, _, err = buildRepairTableAlter(dialect.NewMySQL(), o, layout, map[string]string{"c": "VARCHAR(3)"})
	require.ErrorContains(t, err, "索引前缀")

	o.TableAlterPlan = plan
	after := layout
	after.Columns = append([]repairAlterColumn(nil), layout.Columns...)
	after.Columns[0].Declaration = "VARCHAR(48)"
	require.NoError(t, verifyRepairTableAlter(o, layout, after))
	after.Columns[0].Info.Comment = "changed"
	require.ErrorContains(t, verifyRepairTableAlter(o, layout, after), "注释")
}

func TestRepairTableAlterBuildsNativeDDL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dialect dialect.Dialect
		clause  string
	}{
		{"postgres", dialect.NewPostgres("postgres"), `ALTER COLUMN "c" TYPE DECIMAL(18,4) USING CAST("c" AS DECIMAL(18,4))`},
		{"sqlserver", dialect.NewSQLServer(), `ALTER COLUMN [c] DECIMAL(18,4) NOT NULL`},
		{"oracle", dialect.NewOracle(), `MODIFY ("c" DECIMAL(18,4))`},
		{"dameng", dialect.NewDaMeng(), `MODIFY "c" DECIMAL(18,4)`},
		{"oscar", dialect.NewOscar(), `MODIFY "c" DECIMAL(18,4)`},
		{"xugu", dialect.NewXugu(), `ALTER COLUMN "c" DECIMAL(18,4) NOT NULL`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := repair.Object{Schema: "app", TargetName: "t"}
			layout := repairAlterLayout{Family: tc.name, Exists: true, Columns: []repairAlterColumn{
				{Info: source.ColumnInfo{Name: "c"}, Declaration: "INTEGER"},
			}}
			_, units, err := buildRepairTableAlter(tc.dialect, o, layout, map[string]string{"c": "DECIMAL(18,4)"})
			require.NoError(t, err)
			require.Len(t, units, 1)
			qualified := tc.dialect.QualifyTable(o.Schema, o.TargetName)
			if tc.name == "dameng" {
				qualified = `"app"."t"`
			}
			require.Equal(t, "ALTER TABLE "+qualified+" "+tc.clause, units[0].SQL)
		})
	}
}

func TestRepairTableAlterPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PGMYSQL_SOURCE_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_PGMYSQL_SOURCE_DSN for a disposable PostgreSQL fixture")
	}
	ctx := t.Context()
	name := fmt.Sprintf("target_alter_%d", time.Now().UnixNano())
	w, err := NewPostgres(dsn, name, ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	schema := w.Dialect().QuoteIdent(name)
	_, err = w.db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = w.db.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	o := repair.Object{Schema: name, TargetName: "fixture"}
	table := w.Dialect().QualifyTable(name, o.TargetName)
	_, err = w.db.ExecContext(ctx, "CREATE TABLE "+table+` (fraction VARCHAR(20) NOT NULL, note VARCHAR(20) COLLATE "C" NOT NULL DEFAULT 'first')`)
	require.NoError(t, err)
	_, err = w.db.ExecContext(ctx, "COMMENT ON COLUMN "+table+`.note IS 'original comment'`)
	require.NoError(t, err)
	_, err = w.db.ExecContext(ctx, "INSERT INTO "+table+` (fraction) VALUES ('1.25'), ('invalid')`)
	require.NoError(t, err)

	types := map[string]string{"fraction": "DECIMAL(18,4)", "note": "VARCHAR(30)"}
	plan, units, err := PlanRepairTableAlter(ctx, w, o, types)
	require.NoError(t, err)
	o.TableAlterPlan = plan
	_, err = ExecuteRepairTableAlter(ctx, w, o, units, nil)
	require.Error(t, err)
	require.NotNil(t, failure.DriverDiagnostic(err))
	require.Equal(t, "22P02", failure.DriverDiagnostic(err).SQLState)
	_, err = w.db.ExecContext(ctx, "DELETE FROM "+table+` WHERE fraction='invalid'`)
	require.NoError(t, err)
	result, err := ExecuteRepairTableAlter(ctx, w, o, units, nil)
	require.NoError(t, err)
	require.Equal(t, "succeeded", result[0].Status)
	var fraction, note string
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT fraction::text, note FROM "+table).Scan(&fraction, &note))
	require.Equal(t, "1.2500", fraction)
	require.Equal(t, "first", note)
	_, err = ExecuteRepairTableAlter(ctx, w, o, units, nil)
	require.ErrorContains(t, err, "目标表定义发生变化")
}

func TestRepairTableAlterMySQLIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PGMYSQL_TARGET_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_PGMYSQL_TARGET_DSN for a disposable MySQL fixture")
	}
	ctx := t.Context()
	name := fmt.Sprintf("target_alter_%d", time.Now().UnixNano())
	w, err := NewMySQL(dsn, name, ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	schema := w.Dialect().QuoteIdent(name)
	_, err = w.db.ExecContext(ctx, "CREATE DATABASE "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = w.db.ExecContext(context.Background(), "DROP DATABASE "+schema) })
	o := repair.Object{Schema: name, TargetName: "fixture"}
	table := w.Dialect().QualifyTable(name, o.TargetName)
	create := "CREATE TABLE " + table + " (fraction INT NOT NULL DEFAULT 0 COMMENT 'ok', KEY fixture_idx(fraction)) ENGINE=InnoDB"
	started := time.Now()
	baseline, err := InspectRepairTableTypeTarget(ctx, w, o)
	require.NoError(t, err)
	require.False(t, baseline.Exists)
	t.Logf("missing table baseline took %s", time.Since(started))
	_, err = w.db.ExecContext(ctx, create)
	require.NoError(t, err)
	started = time.Now()
	baseline, err = InspectRepairTableTypeTarget(ctx, w, o)
	require.NoError(t, err)
	require.True(t, baseline.Exists)
	require.Len(t, baseline.Columns, 1)
	require.Equal(t, "fraction", baseline.Columns[0].TargetName)
	t.Logf("existing table baseline took %s", time.Since(started))
	types := map[string]string{"fraction": "DECIMAL(18,4)"}
	plan, units, err := PlanRepairTableAlter(ctx, w, o, types)
	require.NoError(t, err)
	o.TableAlterPlan = plan
	_, err = w.db.ExecContext(ctx, "DROP TABLE "+table)
	require.NoError(t, err)
	_, err = w.db.ExecContext(ctx, create)
	require.NoError(t, err)
	_, err = ExecuteRepairTableAlter(ctx, w, o, units, nil)
	require.ErrorContains(t, err, "目标表定义发生变化")
	plan, units, err = PlanRepairTableAlter(ctx, w, o, types)
	require.NoError(t, err)
	o.TableAlterPlan = plan
	_, err = w.db.ExecContext(ctx, "INSERT INTO "+table+" VALUES (7)")
	require.NoError(t, err)
	result, err := ExecuteRepairTableAlter(ctx, w, o, units, nil)
	require.NoError(t, err)
	require.Equal(t, "succeeded", result[0].Status)
	var fraction string
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT fraction FROM "+table).Scan(&fraction))
	require.Equal(t, "7.0000", fraction)

	plan, units, err = PlanRepairTableAlter(ctx, w, o, map[string]string{"fraction": "DECIMAL(4,4)"})
	require.NoError(t, err)
	o.TableAlterPlan = plan
	result, err = ExecuteRepairTableAlter(ctx, w, o, units, nil)
	require.Error(t, err)
	require.Equal(t, "failed", result[0].Status)
	diagnostic := failure.DriverDiagnostic(err)
	require.NotNil(t, diagnostic)
	require.Equal(t, "1264", diagnostic.Code)
	require.Contains(t, diagnostic.Message, "fraction")
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT fraction FROM "+table).Scan(&fraction))
	require.Equal(t, "7.0000", fraction)
}

func TestRepairTableAlterXuguBlocksColumnsWithDependencies(t *testing.T) {
	o := repair.Object{Schema: "app", TargetName: "t"}
	layout := repairAlterLayout{Family: "xugu", Exists: true, ProtectedColumns: map[string]string{}, Columns: []repairAlterColumn{
		{Info: source.ColumnInfo{Name: "Indexed"}, Declaration: "INTEGER"},
		{Info: source.ColumnInfo{Name: "other"}, Declaration: "INTEGER"},
	}}
	markXuguRepairAlterDependencies(&layout, sql.NullString{String: `("Indexed")`, Valid: true}, "索引 weight_idx", false)
	_, _, err := buildRepairTableAlter(dialect.NewXugu(), o, layout, map[string]string{"Indexed": "DECIMAL(20,6)"})
	require.ErrorContains(t, err, "索引 weight_idx")
	_, _, err = buildRepairTableAlter(dialect.NewXugu(), o, layout, map[string]string{"other": "DECIMAL(20,6)"})
	require.NoError(t, err)
}
