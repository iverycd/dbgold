package source

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLSnapshotScopesViewDefinitionsAndTriggerIdentities(t *testing.T) {
	for _, tc := range []struct {
		name         string
		options      PGMySQLSnapshotOptions
		viewSQL      string
		viewArgs     []driver.Value
		viewRows     *sqlmock.Rows
		wantViews    []string
		wantViewCols bool
	}{
		{
			name:    "skip views and triggers",
			options: PGMySQLSnapshotOptions{ViewDefinitions: []string{}},
		},
		{
			name:      "saved excluded view identity only",
			options:   PGMySQLSnapshotOptions{ViewDefinitions: []string{}, ViewIdentities: []string{"ExcludedView"}},
			viewSQL:   `^SELECT c.relname,NULL::text FROM .+ AND ` + regexp.QuoteMeta(`c.relname::text=ANY($2::text[])`),
			viewArgs:  []driver.Value{"App", `{"ExcludedView"}`},
			viewRows:  sqlmock.NewRows([]string{"name", "definition"}).AddRow("ExcludedView", nil),
			wantViews: []string{"ExcludedView"},
		},
		{
			name:         "selected view plus saved exclusion",
			options:      PGMySQLSnapshotOptions{ReadTriggers: true, ViewDefinitions: []string{"SelectedView"}, ViewIdentities: []string{"ExcludedView"}},
			viewSQL:      `^` + regexp.QuoteMeta(`SELECT c.relname,CASE WHEN c.relname::text=ANY($2::text[]) THEN pg_get_viewdef(c.oid,true) END FROM `) + `.+ AND ` + regexp.QuoteMeta(`(c.relname::text=ANY($2::text[]) OR c.relname::text=ANY($3::text[]))`),
			viewArgs:     []driver.Value{"App", `{"SelectedView"}`, `{"ExcludedView"}`},
			viewRows:     sqlmock.NewRows([]string{"name", "definition"}).AddRow("ExcludedView", nil).AddRow("SelectedView", `SELECT "Id" FROM "Table";`),
			wantViews:    []string{"ExcludedView", "SelectedView"},
			wantViewCols: true,
		},
		{
			name:         "selected view only",
			options:      PGMySQLSnapshotOptions{ViewDefinitions: []string{"SelectedView"}},
			viewSQL:      `^` + regexp.QuoteMeta(`SELECT c.relname,pg_get_viewdef(c.oid,true) FROM `) + `.+ AND ` + regexp.QuoteMeta(`c.relname::text=ANY($2::text[])`),
			viewArgs:     []driver.Value{"App", `{"SelectedView"}`},
			viewRows:     sqlmock.NewRows([]string{"name", "definition"}).AddRow("SelectedView", `SELECT "Id" FROM "Table";`),
			wantViews:    []string{"SelectedView"},
			wantViewCols: true,
		},
		{
			name:         "all view definitions",
			options:      PGMySQLSnapshotOptions{ReadTriggers: true},
			viewSQL:      `^` + regexp.QuoteMeta(`SELECT c.relname,pg_get_viewdef(c.oid,true) FROM `) + `[^$]+` + regexp.QuoteMeta(`n.nspname=$1 AND c.relkind='v' ORDER BY c.relname`),
			viewArgs:     []driver.Value{"App"},
			viewRows:     sqlmock.NewRows([]string{"name", "definition"}).AddRow("SelectedView", `SELECT "Id" FROM "Table";`),
			wantViews:    []string{"SelectedView"},
			wantViewCols: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Catalog: "pg_catalog"}}
			mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind`).WithArgs("App").WillReturnRows(pgSnapshotIdentityRows().AddRow(1, "Table", "r", false, nil, true, false)).RowsWillBeClosed()
			expectPGSnapshotTableMetadata(mock, "App", "Table")
			if tc.options.ReadTriggers {
				mock.ExpectQuery(`^SELECT t.relname,g.tgname FROM .*NOT g.tgisinternal`).WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}).AddRow("Table", "Audit")).RowsWillBeClosed()
			}
			if tc.viewSQL != "" {
				mock.ExpectQuery(tc.viewSQL).WithArgs(tc.viewArgs...).WillReturnRows(tc.viewRows).RowsWillBeClosed()
			}
			if tc.wantViewCols {
				mock.ExpectQuery(`SELECT a.attnum,a.attname,t.typname`).WithArgs("App", "SelectedView").WillReturnRows(sqlmock.NewRows([]string{"ordinal", "name", "type", "typeKind", "typeSchema", "mod", "nullable", "default", "identity", "generated", "comment", "formatted"}).AddRow(1, "Id", "int8", "b", "pg_catalog", -1, false, nil, "", "", nil, "bigint")).RowsWillBeClosed()
			}
			mock.ExpectQuery(`SELECT c.oid,n.nspname,c.relname`).WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"oid", "schema", "name"})).RowsWillBeClosed()

			snap, err := r.ReadPGMySQLSnapshot(context.Background(), tc.options)
			require.NoError(t, err)
			require.Len(t, snap.Tables, 1)
			require.Len(t, snap.Views, len(tc.wantViews))
			for i, name := range tc.wantViews {
				view := snap.Views[i]
				require.Equal(t, name, view.ViewName)
				if name == "SelectedView" {
					require.Equal(t, `SELECT "Id" FROM "Table"`, view.Definition)
					require.Len(t, view.Columns, 1)
				} else {
					require.Empty(t, view.Definition)
					require.Empty(t, view.Columns)
					require.Empty(t, view.Unsupported)
				}
			}
			if tc.options.ReadTriggers {
				require.Equal(t, []PGObject{{Kind: "trigger", Table: "Table", Name: "Audit", Reason: "触发器需要人工适配"}}, snap.Objects)
			} else {
				require.Empty(t, snap.Objects)
			}
		})
	}
}

func TestPGMySQLSnapshotReportsScopedViewStreamError(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Catalog: "pg_catalog"}}
	mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind`).WithArgs("App").WillReturnRows(pgSnapshotIdentityRows().AddRow(1, "Table", "r", false, nil, true, false)).RowsWillBeClosed()
	expectPGSnapshotTableMetadata(mock, "App", "")
	sourceErr := errors.New("source view definition failed")
	mock.ExpectQuery(`SELECT c.relname,pg_get_viewdef`).WithArgs("App", `{"SelectedView"}`).WillReturnRows(sqlmock.NewRows([]string{"name", "definition"}).AddRow("SelectedView", nil).RowError(0, sourceErr)).RowsWillBeClosed()

	snap, err := r.ReadPGMySQLSnapshot(context.Background(), PGMySQLSnapshotOptions{Tables: []string{}, ViewDefinitions: []string{"SelectedView"}})
	require.Nil(t, snap)
	require.ErrorIs(t, err, sourceErr)
	require.ErrorContains(t, err, "读取源库视图元数据")
}

func TestPGMySQLSelectedDataSnapshotReadsOnlyCopyKeys(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Catalog: "pg_catalog"}}
	const selected = `{"Child"}`
	tablePredicate := regexp.QuoteMeta(`t.relname::text=ANY($2::text[])`)
	relationPredicate := regexp.QuoteMeta(`c.relname::text=ANY($2::text[])`)
	mock.ExpectQuery(`SELECT c.oid,c.relname,c.relkind.+`+relationPredicate).WithArgs("App", selected).
		WillReturnRows(pgSnapshotIdentityRows().AddRow(1, "Child", "r", false, nil, true, false))
	mock.ExpectQuery(`SELECT t.relname,i.relname,ix.indkey.+ AND ix.indisprimary AND `+tablePredicate).WithArgs("App", selected).
		WillReturnRows(sqlmock.NewRows([]string{"table", "index", "keys", "unique", "primary", "method", "expr", "partial", "nkeys", "total", "nulls", "valid", "immediate", "options", "definition"}).
			AddRow("Child", "child_pk", "1", true, true, "btree", false, false, 1, 1, false, true, true, "0", ""))
	mock.ExpectQuery(`SELECT c.relname,a.attnum,a.attname.+`+relationPredicate).WithArgs("App", selected).
		WillReturnRows(sqlmock.NewRows([]string{"table", "ordinal", "name"}).AddRow("Child", 1, "id"))
	mock.ExpectQuery(`SELECT c.conname,t.relname,rn.nspname,rt.relname FROM .+`+tablePredicate).WithArgs("App", selected).
		WillReturnRows(sqlmock.NewRows([]string{"fk", "table", "parent_schema", "parent"}).AddRow("fk_parent", "Child", "App", "Parent"))
	mock.ExpectQuery(`SELECT a.attnum,a.attname,t.typname`).WithArgs("App", "Child").
		WillReturnRows(sqlmock.NewRows([]string{"ordinal", "name", "type", "typeKind", "typeSchema", "mod", "nullable", "default", "identity", "generated", "comment", "formatted"}).
			AddRow(1, "id", "int8", "b", "pg_catalog", -1, false, nil, "", "", nil, "bigint"))
	mock.ExpectQuery(`SELECT c.oid,n.nspname,c.relname`).WithArgs("App").
		WillReturnRows(sqlmock.NewRows([]string{"oid", "schema", "name"}))

	snapshot, err := r.ReadPGMySQLSnapshot(t.Context(), PGMySQLSnapshotOptions{
		Tables: []string{"Child"}, ScopeTableMetadata: true, DataOnly: true, ViewDefinitions: []string{},
	})

	require.NoError(t, err)
	require.Len(t, snapshot.Tables, 1)
	require.Equal(t, []string{"id"}, snapshot.Tables[0].Indexes[0].Columns)
	require.Equal(t, []FKInfo{{TableName: "Child", RefTable: "Parent", RefSchema: "App", ConstraintName: "fk_parent"}}, snapshot.Tables[0].ForeignKeys)
}

func TestPGMySQLProfileDoesNotRequireUnusedMetadataFormatters(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	r := &PostgresReader{db: db, schema: "App", metadataMode: pgMetadataMySQL}
	mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("KingbaseES V8"))
	fields := sqlmock.NewRows([]string{"table", "column"})
	for _, field := range [][2]string{{"pg_class", "relname"}, {"pg_attribute", "attname"}, {"pg_attribute", "atttypid"}, {"pg_type", "typtype"}, {"pg_index", "indkey"}, {"pg_constraint", "conkey"}, {"pg_constraint", "confkey"}, {"pg_depend", "refobjid"}} {
		fields.AddRow(field[0], field[1])
	}
	mock.ExpectQuery(`SELECT c.relname, a.attname FROM pg_catalog.pg_attribute`).WithArgs("pg_catalog").WillReturnRows(fields)
	functions := sqlmock.NewRows([]string{"name", "allowed"})
	for _, name := range []string{"pg_get_expr", "pg_get_indexdef", "pg_get_constraintdef", "col_description", "obj_description", "format_type", "has_table_privilege"} {
		functions.AddRow(name, true)
	}
	functions.AddRow("oidvectortypes", false).AddRow("pg_get_triggerdef", false).AddRow("pg_get_viewdef", false)
	mock.ExpectQuery(`SELECT p.proname,has_function_privilege`).WithArgs("pg_catalog").WillReturnRows(functions)
	mock.ExpectQuery(`SELECT EXISTS`).WithArgs("App").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(`SELECT name,setting FROM`).WillReturnRows(sqlmock.NewRows([]string{"name", "setting"}))

	require.NoError(t, r.detectProfile(context.Background(), "kingbase"))
	require.Equal(t, "kingbase", r.PGProfile().Product)
	require.False(t, r.PGProfile().Functions["pg_get_viewdef"])
}

func TestPGListViewNamesReadsOnlyTheOrderedNames(t *testing.T) {
	for _, tc := range []struct {
		name  string
		names []string
	}{
		{name: "accessible views", names: []string{"MixedCaseView", "other_view"}},
		{name: "empty", names: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := &PostgresReader{db: db, schema: "App"}
			rows := sqlmock.NewRows([]string{"table_name"})
			for _, name := range tc.names {
				rows.AddRow(name)
			}
			mock.ExpectQuery(`^` + regexp.QuoteMeta(`SELECT table_name FROM information_schema.views WHERE table_schema = $1 ORDER BY table_name`) + `$`).WithArgs("App").WillReturnRows(rows).RowsWillBeClosed()
			names, err := r.ListViewNames(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.names, names)
		})
	}
}
