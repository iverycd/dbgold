package oracle

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExportSelectedSchemaAndLegacyOracleOwner(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	d := &Driver{db: db}
	for _, owner := range []string{"Sales", "SALES"} {
		routines, triggers := d.ExtractSchemaRoutines, d.ExtractSchemaTriggers
		if owner == "SALES" {
			routines, triggers = d.ExtractRoutines, d.ExtractTriggers
		}
		mock.ExpectQuery("FROM ALL_SOURCE WHERE OWNER = :1 AND TYPE IN").WithArgs(owner).
			WillReturnRows(sqlmock.NewRows([]string{"NAME", "TYPE", "TEXT"}))
		_, err = routines("Sales")
		require.NoError(t, err)
		mock.ExpectQuery("FROM ALL_SOURCE WHERE OWNER = :1 AND TYPE = 'TRIGGER'").WithArgs(owner).
			WillReturnRows(sqlmock.NewRows([]string{"NAME", "TEXT"}))
		_, err = triggers("Sales")
		require.NoError(t, err)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWrapPLSQLSource(t *testing.T) {
	assert.Equal(t,
		"CREATE OR REPLACE TRIGGER orders_bi BEFORE INSERT ON orders BEGIN NULL; END;\n/",
		wrapPLSQLSource("TRIGGER orders_bi BEFORE INSERT ON orders BEGIN NULL; END;\n/\n"),
	)
}
