package target

import (
	"errors"
	"regexp"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func expectSQLServerMySQLProfile(m sqlmock.Sqlmock, step int) {
	m.ExpectQuery("SELECT VERSION.*auto_increment_increment").WillReturnRows(sqlmock.NewRows([]string{"version", "fold", "step", "offset"}).AddRow("8.0.30", 0, step, 1))
}

func TestSQLServerMySQLAutoRepairUsesFrozenSourceAndLiveTarget(t *testing.T) {
	for _, tc := range []struct {
		name, current, maximum, want string
	}{
		{"deleted high ID", "4", "3", "101"},
		{"target max", "4", "9007199254740993", "9007199254740994"},
		{"target counter", "502", "3", "502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m := oracleAutoWriter(t)
			w.SetSourceType("sqlserver")
			last := int64(100)
			s := source.SequenceInfo{TableName: "T", ColumnName: "Id", IdentityInfo: &source.IdentityInfo{Seed: 0, Increment: 1, Last: &last}, StartValue: 1}
			obj := repair.Object{Kind: "sequence", Schema: "dst", Sequence: &s}
			expectSQLServerMySQLProfile(m, 1)
			expectAutoColumn(m, "bigint", "auto_increment")
			expectAutoState(m, tc.current, tc.maximum)
			ddl := "ALTER TABLE `dst`.`T` AUTO_INCREMENT = " + tc.want
			m.ExpectExec(regexp.QuoteMeta(ddl)).WillReturnResult(sqlmock.NewResult(0, 0))
			expectAutoCounter(m, tc.want)
			units, err := ExecuteRepair(t.Context(), w, obj, []repair.Unit{{SQL: "ALTER TABLE `dst`.`T` AUTO_INCREMENT = 1", Selected: true}}, nil)
			require.NoError(t, err)
			require.Equal(t, ddl, units[0].SQL)
			require.Equal(t, "succeeded", units[0].Status)
			expectSQLServerMySQLProfile(m, 1)
			expectAutoColumn(m, "bigint", "auto_increment")
			expectAutoState(m, tc.want, tc.maximum)
			expectAutoCounter(m, tc.want)
			result, err := InspectRepair(t.Context(), w, obj)
			require.NoError(t, err)
			require.Equal(t, "succeeded", result.Status)
		})
	}
}

func TestSQLServerMySQLRecoveryOnlyCalibratesExistingAuto(t *testing.T) {
	w, m := oracleAutoWriter(t)
	w.SetSourceType("sqlserver")
	s := source.SequenceInfo{TableName: "T", ColumnName: "Id", IdentityInfo: &source.IdentityInfo{Seed: 9, Increment: 1}}
	for _, extra := range []string{"", "auto_increment"} {
		m.ExpectQuery("SELECT EXTRA FROM").WithArgs("dst", "T", "Id").WillReturnRows(sqlmock.NewRows([]string{"extra"}).AddRow(extra))
		if extra != "" {
			expectSQLServerMySQLProfile(m, 1)
			expectAutoColumn(m, "int", "auto_increment")
			expectAutoState(m, "1", nil)
			m.ExpectExec("ALTER TABLE .* AUTO_INCREMENT = 9").WillReturnResult(sqlmock.NewResult(0, 0))
			expectAutoCounter(m, "9")
		}
		require.NoError(t, CalibrateRecovery(t.Context(), w, "T", []source.SequenceInfo{s}))
	}
	expectSQLServerMySQLProfile(m, 2)
	require.ErrorContains(t, w.CreateSequence(t.Context(), s, ""), "步长")
	s.IdentityInfo.Increment = -1
	require.ErrorContains(t, w.CreateSequence(t.Context(), s, ""), "步长")
}

func TestSQLServerMySQLDropFailureStopsCreateAndRestoresSession(t *testing.T) {
	w, m := oracleAutoWriter(t)
	w.SetSourceType("sqlserver")
	m.ExpectQuery("SELECT @@SESSION.sql_mode,@@SESSION.max_allowed_packet").WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("ANSI_QUOTES", 16777216))
	m.ExpectExec("SET SESSION sql_mode=").WithArgs("ANSI_QUOTES,STRICT_ALL_TABLES,NO_AUTO_VALUE_ON_ZERO,NO_BACKSLASH_ESCAPES").WillReturnResult(sqlmock.NewResult(0, 0))
	original := errors.New("cannot drop referenced table")
	m.ExpectExec("DROP TABLE IF EXISTS").WillReturnError(original)
	m.ExpectExec("SET SESSION sql_mode=").WithArgs("ANSI_QUOTES").WillReturnResult(sqlmock.NewResult(0, 0))
	err := w.CreateTable(t.Context(), []dialect.Statement{{SQL: "DROP TABLE IF EXISTS `dst`.`T`"}, {SQL: "CREATE TABLE `dst`.`T` (`Id` INT)"}})
	require.ErrorIs(t, err, original)
}
