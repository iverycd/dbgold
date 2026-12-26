package source

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestAssessmentRelatedSQLServerScopeRequiresFrozenIDs(t *testing.T) {
	r, mock := mysqlSourceSQLServer(t)
	require.False(t, r.RestrictSQLServerMySQLAssessmentScope([]string{"Orders"}))
	mock.ExpectQuery("sys.partition_schemes").WithArgs("Orders", "orders", "Dup", "Missing").WillReturnRows(
		mysqlSourceTables().AddRow("Orders", "dbo", 12, false).AddRow("orders", "dbo", 15, false).
			AddRow("Dup", "dbo", 19, false).AddRow("Dup", "sales", 21, false))
	require.NoError(t, r.PrepareSQLServerMySQLScope(t.Context(), []string{"Orders", "orders", "Dup", "Missing"}))
	require.False(t, r.RestrictSQLServerMySQLAssessmentScope(nil))
	for _, name := range []string{"Dup", "Missing", "ORDERS"} {
		require.False(t, r.RestrictSQLServerMySQLAssessmentScope([]string{"Orders", name}))
	}
	require.True(t, r.RestrictSQLServerMySQLAssessmentScope([]string{"Orders"}))
	require.False(t, r.RestrictSQLServerMySQLAssessmentScope([]string{"orders"}))
	mock.ExpectQuery(`FROM sys.indexes i.*WHERE i.object_id IN \(@p1\)`).WithArgs(12).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, err := r.GetPrimaryKeys(t.Context())
	require.NoError(t, err)
	_, err = r.GetIndexes(t.Context())
	require.NoError(t, err)
	mock.ExpectQuery(`FROM sys.foreign_keys.*f.parent_object_id IN \(@p1\) OR f.referenced_object_id IN \(@p1\)`).
		WithArgs(12).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, err = r.GetForeignKeys(t.Context())
	require.NoError(t, err)
}
