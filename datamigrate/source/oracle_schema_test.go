package source

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestOracleSelectedOwnerDrivesMetadataAndCounts(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	newBase := func() *OracleReader { return &OracleReader{db: db, owner: "SALES", version: 12} }
	for _, r := range []interface {
		Reader
		BindOracleSchema(string)
		MigrationSchema() string
	}{
		newBase(), WrapOracleForMySQL(newBase()), WrapOracleForDameng(newBase()), WrapOracleForSQLServer(newBase()),
	} {
		require.Equal(t, "SALES", r.MigrationSchema())
		r.BindOracleSchema("Sales")
		require.Equal(t, "Sales", r.MigrationSchema())
		mock.ExpectQuery("FROM ALL_TABLES WHERE OWNER = :1").WithArgs("Sales").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("Orders"))
		names, err := r.ListTables(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{"Orders"}, names)
		mock.ExpectQuery(regexp.QuoteMeta(`SELECT COUNT(*) FROM "Sales"."Orders"`)).
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(7))
		count, err := r.CountRows(t.Context(), "Orders")
		require.NoError(t, err)
		require.EqualValues(t, 7, count)
	}
}
