package datamigrate

import (
	"context"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLCreateMissingOnlyPreservesExistingTable(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	r := &pgPlanReader{snapshot: &source.PGSnapshot{
		Profile: source.PGProfile{Schema: "public"},
		Tables: []source.PGTable{
			pgPartialTable("Existing", "int4"),
			pgPartialTable("Missing", "int4"),
		},
	}}
	w := &pgReplacementWriter{pgPartialWriter: &pgPartialWriter{pgPlanWriter: pgPlanWriter{db: db}}}
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectQuery(`SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,ENGINE`).WithArgs("target").WillReturnRows(
		sqlmock.NewRows([]string{"schema", "name", "kind", "engine"}).AddRow("target", "Existing", "BASE TABLE", "InnoDB"),
	)
	mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT SELECT, CREATE ON *.* TO 'test'@'localhost'"))
	expectPGTextRecheck(mock)
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Content: "schema_only", CreateMissingOnly: true})
	report := m.Run(context.Background())
	require.True(t, report.Preflight.CanStart)
	require.Equal(t, 1, report.Tables.Success)
	require.Equal(t, 1, report.Tables.Failed)
	require.ErrorContains(t, report.Preflight.blocked[tableRef("Existing")], "目标同名对象已存在")
	require.Len(t, w.calls, 1)
	require.Contains(t, w.calls[0], "CREATE TABLE `target`.`Missing`")
	require.Zero(t, w.fkReads)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGMySQLCreateMissingOnlyRejectsExistingView(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	ref := ObjectRef{Kind: "view", Name: "v"}
	p := &PGMySQLPreflight{Target: target.MySQLProfile{Database: "target"}, Objects: []PlannedObject{
		{Object: ref, Target: "v", Stage: "view", Statements: []dialect.Statement{{SQL: "CREATE VIEW `target`.`v` AS SELECT 1"}}},
	}}
	mock.ExpectQuery(`SELECT TABLE_TYPE FROM information_schema.TABLES`).
		WithArgs("target", "v").WillReturnRows(sqlmock.NewRows([]string{"type"}).AddRow("VIEW"))
	m := &Migrator{cfg: Config{CreateMissingOnly: true}}
	require.NoError(t, m.inspectPGTargetNamesAndViews(context.Background(), p, db, nil, true))
	require.ErrorContains(t, p.blocked[ref], "目标同名对象已存在")
	require.NoError(t, mock.ExpectationsWereMet())
}
