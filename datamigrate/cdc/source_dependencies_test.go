package cdc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func cascadeRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "CONSTRAINT_NAME", "UNIQUE_CONSTRAINT_SCHEMA", "REFERENCED_TABLE_NAME", "UPDATE_RULE", "DELETE_RULE"})
}

func TestReverseCascadesFreezeScopeAcrossSchemasAndCycles(t *testing.T) {
	db, mock := newSequenceMock(t)
	q := sourceDependenciesSQL + "?,?)"
	mock.ExpectQuery(q).WithArgs("shop", "Mixed", "").WillReturnRows(cascadeRows().
		AddRow("shop", "mixed", "other", "x", "ignore", "CASCADE", "CASCADE").
		AddRow("shop", "Mixed", "only_restrict", "x", "skip", "NO ACTION", "RESTRICT").
		AddRow("shop", "Mixed", "to_region", "geo", "region", "CASCADE", "RESTRICT"))
	mock.ExpectQuery(q).WithArgs("geo", "region", "").WillReturnRows(cascadeRows().
		AddRow("geo", "region", "to_country", "geo", "country", "RESTRICT", "SET NULL"))
	mock.ExpectQuery(q).WithArgs("geo", "country", "").WillReturnRows(cascadeRows().
		AddRow("geo", "country", "to_region", "geo", "region", "RESTRICT", "CASCADE"))

	snapshot, err := NewSourceSchemaWithDependencies(t.Context(), db, "shop", schemaTestTables())
	require.NoError(t, err)
	require.True(t, snapshot.DependenciesKnown)
	require.Len(t, snapshot.Dependencies, 3)
	require.NoError(t, snapshot.Validate("shop"))
	again, err := snapshot.Select("shop", []string{"Mixed"})
	require.NoError(t, err)
	require.Equal(t, snapshot.Hash, again.Hash)
	scope := sourceDependencyScope("shop", []string{"Mixed"}, snapshot.Dependencies)
	require.Len(t, scope.watched, 3)
	require.Equal(t, changeDelete, scope.unsafe[sourceTable{"geo", "country"}])
	require.Equal(t, changeUpdate|changeDelete, scope.unsafe[sourceTable{"geo", "region"}])
	require.NoError(t, scope.rowImpact(sourceTable{"geo", "country"}, replication.UPDATE_ROWS_EVENTv2, true))
	require.ErrorContains(t, scope.rowImpact(sourceTable{"geo", "country"}, replication.DELETE_ROWS_EVENTv2, false), "级联")
	require.NoError(t, scope.rowImpact(sourceTable{"geo", "country"}, replication.WRITE_ROWS_EVENTv2, true))
	again.Dependencies[0].OnDelete = "RESTRICT"
	require.ErrorContains(t, again.Validate("shop"), "摘要")
	require.NoError(t, snapshot.Validate("shop"))
}

func TestFrozenScopeReducesDependenciesWhenTableExcluded(t *testing.T) {
	tables := append(schemaTestTables(), schemaTestTables()[0])
	tables[1].Name = "parent"
	original, err := NewSourceSchema("app", tables)
	require.NoError(t, err)
	child, parent := sourceTable{"app", "Mixed"}, sourceTable{"app", "parent"}
	snapshot := original.withDependencies([]sourceDependency{
		{Child: child, Parent: parent, Name: "fk", OnDelete: "CASCADE", OnUpdate: "RESTRICT"},
	})
	require.False(t, original.DependenciesKnown)
	require.NotEqual(t, original.Hash, snapshot.Hash)
	selected, err := snapshot.Select("app", []string{"parent"})
	require.NoError(t, err)
	require.Empty(t, selected.Dependencies)
	scope := sourceDependencyScope("app", []string{"Mixed", "parent"}, snapshot.Dependencies)
	require.Empty(t, scope.unsafe)
	selected, err = snapshot.Select("app", []string{"Mixed"})
	require.NoError(t, err)
	require.Len(t, selected.Dependencies, 1)
	scope = sourceDependencyScope("app", []string{"Mixed"}, selected.Dependencies)
	require.Equal(t, changeDelete, scope.unsafe[parent])
	legacy, err := original.Select("app", []string{"Mixed", "parent"})
	require.NoError(t, err)
	require.Equal(t, original.Hash, legacy.Hash)
}

func TestReverseCascadesFailClosedOnMissingMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		want string
	}{
		{"no table", cascadeRows(), "不可见"},
		{"missing rules", cascadeRows().AddRow("app", "Mixed", "fk", nil, nil, nil, nil), "级联规则"},
		{"unknown rules", cascadeRows().AddRow("app", "Mixed", "fk", "db", "parent", "RESTRICT", "UNKNOWN"), "级联规则"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newSequenceMock(t)
			mock.ExpectQuery(sourceDependenciesSQL+"?,?)").WithArgs("app", "Mixed", "").WillReturnRows(tc.rows)
			_, err := NewSourceSchemaWithDependencies(t.Context(), db, "app", schemaTestTables())
			require.ErrorContains(t, err, tc.want)
		})
	}
	db, _ := newSequenceMock(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := readSourceDependencies(ctx, db, "app", []string{"Mixed"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestRestoreFrozenAndLegacySourceDependencies(t *testing.T) {
	cfg := Config{SourceDatabase: "shop", TableNames: []string{"Mixed"}}
	tables := schemaTestTables()
	legacy, err := NewSourceSchema("shop", tables)
	require.NoError(t, err)
	dep := sourceDependency{Child: sourceTable{"shop", "Mixed"}, Parent: sourceTable{"geo", "parent"}, Name: "fk", OnDelete: "CASCADE", OnUpdate: "RESTRICT"}
	frozen := legacy.withDependencies([]sourceDependency{dep})
	for _, snapshot := range []SourceSchemaSnapshot{legacy, frozen} {
		db, mock := newSequenceMock(t)
		if !snapshot.DependenciesKnown {
			q := sourceDependenciesSQL + "?,?)"
			mock.ExpectQuery(q).WithArgs("shop", "Mixed", "").WillReturnRows(cascadeRows().
				AddRow("shop", "Mixed", "fk", "geo", "parent", "RESTRICT", "CASCADE"))
			// DELETE-only propagation does not require inspecting this
			// ancestor's UPDATE-only parent.
			mock.ExpectQuery(q).WithArgs("geo", "parent", "").WillReturnRows(cascadeRows().
				AddRow("geo", "parent", "fk2", "other", "ignore", "CASCADE", "RESTRICT"))
			mock.ExpectQuery("SHOW BINARY LOG STATUS").WillReturnRows(sqlmock.NewRows([]string{"File", "Position"}).AddRow("log.1", 24))
		}
		state := newTransactionState(cfg, tables, Position{File: "log.1", Pos: 24})
		require.NoError(t, state.loadDependencies(t.Context(), db, snapshot, cfg))
		require.Equal(t, map[sourceTable]sourceAction{dep.Parent: changeDelete}, state.scope.unsafe)
		require.NoError(t, snapshot.Validate("shop"))
	}
}

func TestBinlogStatusVisibilityAndPosition(t *testing.T) {
	for _, tc := range []struct {
		name             string
		include, exclude any
		visible          bool
	}{
		{"unfiltered", "", "", true}, {"do DB", "app", "", false}, {"ignore DB", "", "app", false}, {"unknown", nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newSequenceMock(t)
			mock.ExpectQuery("SHOW BINARY LOG STATUS").WillReturnError(&mysql.MySQLError{Number: 1064})
			mock.ExpectQuery("SHOW MASTER STATUS").WillReturnRows(sqlmock.NewRows([]string{"Position", "File", "Executed_Gtid_Set", "Binlog_Do_DB", "Binlog_Ignore_DB"}).
				AddRow("84", "bin.000001", "  set ", tc.include, tc.exclude))
			status, err := readSourceLogStatus(t.Context(), db)
			require.NoError(t, err)
			require.Equal(t, Position{File: "bin.000001", Pos: 84, GTID: "set"}, status.position)
			require.Equal(t, tc.visible, status.requireUnfiltered() == nil)
		})
	}
	db, mock := newSequenceMock(t)
	mock.ExpectQuery("SHOW BINARY LOG STATUS").WillReturnRows(sqlmock.NewRows([]string{"File", "Position"}).AddRow("bin.000001", 123))
	status, err := readSourceLogStatus(t.Context(), db)
	require.NoError(t, err)
	require.ErrorContains(t, status.requireUnfiltered(), "过滤")
	mock.ExpectQuery("SHOW BINARY LOG STATUS").WillReturnRows(sqlmock.NewRows([]string{"File", "Position"}).AddRow("bin.000001", "4294967296"))
	_, _, _, err = ReadSourcePosition(t.Context(), db)
	require.ErrorContains(t, err, "文件位置无效")
}

func TestReadTableCutoverScopeChecksLiveClosureAndVisibility(t *testing.T) {
	snapshot, err := NewSourceSchema("app", schemaTestTables())
	require.NoError(t, err)
	cfg := Config{SourceDatabase: "app", TableNames: []string{"Mixed"}, SourceUUID: "source"}
	for _, tc := range []struct {
		name, filter string
		changed      bool
		want         string
	}{
		{"unchanged", "", false, ""}, {"ignored db", "other", false, "过滤"}, {"closure change", "", true, "冻结快照"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newSequenceMock(t)
			mock.ExpectQuery("SELECT @@GLOBAL.server_uuid").WillReturnRows(sqlmock.NewRows([]string{"uuid"}).AddRow("source"))
			mock.ExpectQuery("SELECT @@GLOBAL.log_bin,@@GLOBAL.binlog_format,@@GLOBAL.binlog_row_image,@@GLOBAL.gtid_mode").
				WillReturnRows(sqlmock.NewRows([]string{"bin", "format", "image", "gtid"}).AddRow("1", "ROW", "FULL", "OFF"))
			mock.ExpectQuery(sourceDependenciesSQL+"?,?)").WithArgs("app", "Mixed", "").
				WillReturnRows(cascadeRows().AddRow("app", "Mixed", nil, nil, nil, nil, nil))
			var deps []sourceDependency
			if tc.changed {
				deps = []sourceDependency{{Child: sourceTable{"app", "Mixed"}, Parent: sourceTable{"geo", "parent"}, OnDelete: "CASCADE"}}
			} else {
				mock.ExpectQuery("SHOW BINARY LOG STATUS").WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB"}).AddRow("bin.000001", 84, "", tc.filter))
			}
			scope, pos, err := readTableCutoverScope(t.Context(), db, cfg, snapshot.withDependencies(deps))
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Zero(t, pos)
			} else {
				require.NoError(t, err)
				require.Equal(t, Position{File: "bin.000001", Pos: 84}, pos)
				require.True(t, scope.selected[sourceTable{"app", "Mixed"}])
			}
		})
	}
}

func TestSourceStatusPreservesPermissionError(t *testing.T) {
	db, mock := newSequenceMock(t)
	denied := &mysql.MySQLError{Number: 1227, Message: "denied"}
	mock.ExpectQuery("SHOW BINARY LOG STATUS").WillReturnError(denied)
	_, err := readSourceLogStatus(t.Context(), db)
	require.ErrorIs(t, err, denied)
}
