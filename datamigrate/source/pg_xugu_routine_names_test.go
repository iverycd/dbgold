package source

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGXuguRoutineNamesUseDetectedCatalog(t *testing.T) {
	// Exercise the catalogue variants independently of a reported version
	// number, including forks that retain the old flags alongside prokind.
	for _, test := range []struct {
		product, catalog string
		oldFlags         bool
		packageID        bool
	}{
		{product: "postgres", catalog: "pg_catalog"},
		{product: "gaussdb", catalog: "pg_catalog", oldFlags: true, packageID: true},
		{product: "highgo", catalog: "pg_catalog"},
		{product: "vastbase", catalog: "pg_catalog", oldFlags: true},
		{product: "gbase", catalog: "pg_catalog", oldFlags: true, packageID: true},
		{product: "seabox", catalog: "pg_catalog"},
		{product: "kingbase", catalog: "sys_catalog", packageID: true},
	} {
		t.Run(test.product, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			fields := map[string]bool{"pg_proc.prokind": true}
			filter := "n.nspname=$1 AND p.prokind=$2"
			if test.oldFlags {
				fields["pg_proc.proisagg"] = true
				fields["pg_proc.proiswindow"] = true
				filter += " AND NOT p.proisagg AND NOT p.proiswindow"
			}
			if test.packageID {
				fields["pg_proc.propackageid"] = true
				filter += " AND COALESCE(p.propackageid,0)=0"
			}
			reader := &PostgresReader{
				db: db, schema: "MiXeD.Schema",
				profile: PGProfile{Product: test.product, Catalog: test.catalog, Fields: fields},
			}
			catalog := QuotePGIdent(test.catalog)
			query := "SELECT DISTINCT p.proname FROM " + catalog + `."pg_proc" p JOIN ` + catalog +
				`."pg_namespace" n ON n.oid=p.pronamespace WHERE ` + filter + " ORDER BY p.proname"
			mock.ExpectQuery("^"+regexp.QuoteMeta(query)+"$").WithArgs("MiXeD.Schema", "f").
				WillReturnRows(sqlmock.NewRows([]string{"proname"}).AddRow("GetQingDanRCJGL").AddRow("Get_UUID")).RowsWillBeClosed()
			mock.ExpectQuery("^"+regexp.QuoteMeta(query)+"$").WithArgs("MiXeD.Schema", "p").
				WillReturnRows(sqlmock.NewRows([]string{"proname"}).AddRow("GetQingDanRCJGL")).RowsWillBeClosed()

			functions, err := reader.ListPGXuguRoutineNames(t.Context(), "function")
			require.NoError(t, err)
			require.Equal(t, []string{"GetQingDanRCJGL", "Get_UUID"}, functions)
			procedures, err := reader.ListPGXuguRoutineNames(t.Context(), "procedure")
			require.NoError(t, err)
			require.Equal(t, []string{"GetQingDanRCJGL"}, procedures)
		})
	}
}

func TestPGXuguRoutineNamesLegacyAndUnknownCatalog(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := &PostgresReader{
		db: db, schema: "app",
		profile: PGProfile{
			Product: "postgres", Catalog: "pg_catalog",
			Fields: map[string]bool{"pg_proc.proisagg": true, "pg_proc.proiswindow": true},
		},
	}
	const query = `SELECT DISTINCT p.proname FROM "pg_catalog"."pg_proc" p JOIN "pg_catalog"."pg_namespace" n ON n.oid=p.pronamespace WHERE n.nspname=$1 AND NOT p.proisagg AND NOT p.proiswindow ORDER BY p.proname`
	mock.ExpectQuery("^" + regexp.QuoteMeta(query) + "$").WithArgs("app").
		WillReturnRows(sqlmock.NewRows([]string{"proname"}).AddRow("Get_UUID")).RowsWillBeClosed()
	functions, err := reader.ListPGXuguRoutineNames(t.Context(), "function")
	require.NoError(t, err)
	require.Equal(t, []string{"Get_UUID"}, functions)
	procedures, err := reader.ListPGXuguRoutineNames(t.Context(), "procedure")
	require.NoError(t, err)
	require.Empty(t, procedures)

	reader.profile.Product = "gaussdb"
	for _, kind := range []string{"function", "procedure"} {
		names, err := reader.ListPGXuguRoutineNames(t.Context(), kind)
		require.ErrorContains(t, err, "缺少可识别的类型标记")
		require.Nil(t, names)
	}
}

func TestPGXuguRoutineNamesRejectIncompleteInventory(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := &PostgresReader{
		db: db, schema: "app",
		profile: PGProfile{Product: "postgres", Catalog: "pg_catalog", Fields: map[string]bool{"pg_proc.prokind": true}},
	}
	catalogErr := errors.New("source catalog read failed")
	mock.ExpectQuery("SELECT DISTINCT p.proname").WithArgs("app", "f").
		WillReturnRows(sqlmock.NewRows([]string{"proname"}).AddRow("Get_UUID").AddRow("GetScore").RowError(1, catalogErr)).RowsWillBeClosed()
	mock.ExpectQuery("SELECT DISTINCT p.proname").WithArgs("app", "p").WillReturnError(catalogErr)
	for _, kind := range []string{"function", "procedure"} {
		names, err := reader.ListPGXuguRoutineNames(t.Context(), kind)
		require.ErrorIs(t, err, catalogErr)
		require.Nil(t, names)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := reader.ListPGXuguRoutineNames(ctx, "function")
	require.ErrorIs(t, err, context.Canceled)
	_, err = reader.ListPGXuguRoutineNames(t.Context(), "aggregate")
	require.ErrorContains(t, err, "未知的 PG 例程类型")
}
