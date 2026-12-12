package datamigrate

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLTriggerVisibility(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	p := nativeMySQLProfile{schema: "sales", user: "loader@domain@localhost"}
	const grantee = "'loader@domain'@'localhost'"
	for _, allowed := range []bool{false, true} {
		mock.ExpectQuery("SELECT.*USER_PRIVILEGES.*SCHEMA_PRIVILEGES.*TABLE_PRIVILEGES").WithArgs(grantee, grantee, "sales", grantee, "sales", "Order").WillReturnRows(sqlmock.NewRows([]string{"visible"}).AddRow(allowed))
		err = p.triggerAccess(t.Context(), db, "Order")
		if !allowed {
			require.ErrorContains(t, err, "TRIGGER")
		} else {
			require.NoError(t, err)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNativeMySQLStrictTableSession(t *testing.T) {
	n := nativeMySQLRun{to: nativeMySQLProfile{mode: "TRADITIONAL,NO_ZERO_IN_DATE,NO_ZERO_DATE,STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION,NO_BACKSLASH_ESCAPES"}}
	require.Equal(t, "STRICT_ALL_TABLES,NO_ENGINE_SUBSTITUTION,NO_AUTO_VALUE_ON_ZERO,STRICT_TRANS_TABLES", n.session().SQLMode)
}
