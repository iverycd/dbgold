package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

type competingMySQLWriter struct {
	*target.MySQLWriter
	createCompetingTable func(context.Context) error
	insertCompetingRow   func(context.Context) error
}

func (w *competingMySQLWriter) CreateTable(ctx context.Context, statements []dialect.Statement) error {
	for _, stmt := range statements {
		if strings.HasPrefix(stmt.SQL, "CREATE TABLE ") && w.createCompetingTable != nil {
			if err := w.createCompetingTable(ctx); err != nil {
				return fmt.Errorf("fixture could not create competing table: %w", err)
			}
			w.createCompetingTable = nil
			break
		}
	}
	return w.MySQLWriter.CreateTable(ctx, statements)
}

func (w *competingMySQLWriter) CopyData(ctx context.Context, table string, columns, types []string, rows [][]any) error {
	if w.insertCompetingRow != nil {
		if err := w.insertCompetingRow(ctx); err != nil {
			return fmt.Errorf("fixture could not insert competing row: %w", err)
		}
		w.insertCompetingRow = nil
	}
	return w.MySQLWriter.CopyData(ctx, table, columns, types, rows)
}

func TestMigrationReportsOriginalDriverErrorsIntegration(t *testing.T) {
	pgDSN, myDSN := os.Getenv("DBGOLD_PGMYSQL_SOURCE_DSN"), os.Getenv("DBGOLD_PGMYSQL_TARGET_DSN")
	if pgDSN == "" || myDSN == "" {
		t.Skip("set PG and MySQL DSNs for disposable driver-error fixtures")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pg, err := sql.Open("postgres", pgDSN)
	require.NoError(t, err)
	defer pg.Close()
	my, err := sql.Open("mysql", myDSN)
	require.NoError(t, err)
	defer my.Close()
	name := fmt.Sprintf("dbgold_driver_%d", time.Now().UnixNano())
	pgSchema, myDatabase := `"`+name+`"`, "`"+name+"`"
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+pgSchema)
	require.NoError(t, err)
	defer pg.ExecContext(context.Background(), "DROP SCHEMA "+pgSchema+" CASCADE")
	_, err = my.ExecContext(ctx, "CREATE DATABASE "+myDatabase+" CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	require.NoError(t, err)
	defer my.ExecContext(context.Background(), "DROP DATABASE "+myDatabase)

	pgReader, err := source.NewPostgresProductForMySQL("postgres", "postgres", pgDSN, name, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer pgReader.Close()
	myWriter, err := target.NewMySQL(myDSN, name, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer myWriter.Close()

	t.Run("MySQL CREATE TABLE conflict after successful preflight", func(t *testing.T) {
		_, err := pg.ExecContext(ctx, "CREATE TABLE "+pgSchema+`."ddl_case" (id INT PRIMARY KEY)`)
		require.NoError(t, err)
		w := &competingMySQLWriter{MySQLWriter: myWriter, createCompetingTable: func(ctx context.Context) error {
			_, err := my.ExecContext(ctx, "CREATE TABLE "+myDatabase+".ddl_case (operator_value INT)")
			return err
		}}
		cfg := Config{Mode: "include", Filter: "ddl_case", Content: "schema_only", TargetSchema: name, CaptureRepair: true}
		report := NewMigrator(pgReader, w, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
		require.True(t, report.Preflight.Ready, "%+v", report.Preflight.Issues)
		require.Len(t, report.Tables.Items, 1)
		item := report.Tables.Items[0]
		require.Equal(t, "execute", item.Stage)
		require.Contains(t, item.Error, "执行 MySQL DDL")
		require.NotNil(t, item.DriverError)
		require.Equal(t, "1050", item.DriverError.Code)
		require.Equal(t, "42S01", item.DriverError.SQLState)
		require.Contains(t, item.DriverError.Message, "already exists")
		require.NotContains(t, item.DriverError.Message, "CREATE TABLE")
		require.NotNil(t, report.RepairManifest)
		foundFailedUnit := false
		for _, object := range report.RepairManifest.Objects {
			if object.Kind != "table" || object.SourceName != "ddl_case" {
				continue
			}
			require.Equal(t, item.DriverError, object.OriginalDriverError)
			for _, unit := range object.Units {
				if unit.Status == "failed" {
					foundFailedUnit = true
					require.Equal(t, item.DriverError, unit.DriverError)
				}
			}
		}
		require.True(t, foundFailedUnit)
		var count int
		require.NoError(t, my.QueryRowContext(ctx, "SELECT COUNT(operator_value) FROM "+myDatabase+".ddl_case").Scan(&count))
	})

	t.Run("MySQL duplicate INSERT during data copy", func(t *testing.T) {
		_, err := pg.ExecContext(ctx, "CREATE TABLE "+pgSchema+`."dml_case" (id INT PRIMARY KEY)`)
		require.NoError(t, err)
		_, err = pg.ExecContext(ctx, "INSERT INTO "+pgSchema+`."dml_case" VALUES (1)`)
		require.NoError(t, err)
		_, err = my.ExecContext(ctx, "CREATE TABLE "+myDatabase+".dml_case (id INT PRIMARY KEY) ENGINE=InnoDB ROW_FORMAT=DYNAMIC")
		require.NoError(t, err)
		w := &competingMySQLWriter{MySQLWriter: myWriter, insertCompetingRow: func(ctx context.Context) error {
			_, err := my.ExecContext(ctx, "INSERT INTO "+myDatabase+".dml_case VALUES (1)")
			return err
		}}
		cfg := Config{Mode: "include", Filter: "dml_case", Content: "data_only", TargetSchema: name, PageSize: 1}
		report := NewMigrator(pgReader, w, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
		require.True(t, report.Preflight.Ready, "%+v", report.Preflight.Issues)
		require.Len(t, report.Data.Items, 1)
		item := report.Data.Items[0]
		require.Contains(t, item.Error, "第 1 批失败，已提交 0 行")
		require.NotNil(t, item.DriverError)
		require.Equal(t, "1062", item.DriverError.Code)
		require.Equal(t, "23000", item.DriverError.SQLState)
		require.Contains(t, item.DriverError.Message, "Duplicate entry")
		require.Len(t, report.DataIssues, 1)
		require.Equal(t, item.DriverError, report.DataIssues[0].DriverError)
	})

	t.Run("PostgreSQL COPY preserves the server line and detail", func(t *testing.T) {
		_, err := my.ExecContext(ctx, "CREATE TABLE "+myDatabase+".copy_case (id INT PRIMARY KEY, amount DECIMAL(10,2))")
		require.NoError(t, err)
		_, err = my.ExecContext(ctx, "INSERT INTO "+myDatabase+".copy_case VALUES (1,1000.00)")
		require.NoError(t, err)
		_, err = pg.ExecContext(ctx, "CREATE TABLE "+pgSchema+`."copy_case" (id INT PRIMARY KEY, amount NUMERIC(5,2))`)
		require.NoError(t, err)
		mysqlSource, err := mysql.ParseDSN(myDSN)
		require.NoError(t, err)
		mysqlSource.DBName = name
		r, err := source.NewMySQL(mysqlSource.FormatDSN(), name, source.ConnPoolConfig{})
		require.NoError(t, err)
		defer r.Close()
		w, err := target.NewPostgres(pgDSN, name, target.ConnPoolConfig{})
		require.NoError(t, err)
		defer w.Close()
		cfg := Config{Mode: "include", Filter: "copy_case", Content: "data_only", TargetSchema: name, MySQLReadStrategy: "stream", PageSize: 1, MaxParallel: 1}
		report := NewMigrator(r, w, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
		require.Len(t, report.Data.Items, 1, "%+v", report)
		item := report.Data.Items[0]
		require.Contains(t, item.Error, "第 1 批写入失败")
		require.NotNil(t, item.DriverError)
		require.Equal(t, "22003", item.DriverError.SQLState)
		require.Contains(t, item.DriverError.Message, "numeric field overflow")
		require.Contains(t, item.DriverError.Detail, "precision 5, scale 2")
		require.Contains(t, item.DriverError.Context, "line 1, column amount")
		require.Contains(t, item.Error, item.DriverError.Context)
		require.Len(t, report.DataIssues, 1)
		encoded, err := json.Marshal(report)
		require.NoError(t, err)
		var restored MigrationReport
		require.NoError(t, json.Unmarshal(encoded, &restored))
		require.Equal(t, item.DriverError, restored.Data.Items[0].DriverError)
		require.Equal(t, item.DriverError, restored.DataIssues[0].DriverError)
	})
}
